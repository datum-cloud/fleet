// Package storetest is the conformance suite of httpsboot.WindowStore. Every
// store runs it, so the endpoint's rules hold over any of them.
//
// Every value the suite stores is one the BootWindow kind accepts, so a store
// backed by the API can run it against a real API server.
package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"k8s.io/utils/ptr"
)

// Now is the clock of the suite's windows: each is live for an hour from it.
var Now = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// Options tune a run.
type Options struct {
	// RaceRounds is how many times each race repeats; zero is 20.
	RaceRounds int
	// Racers is how many callers race; zero is 32.
	Racers int
}

// Key is the window key the suite keeps the window called name under.
func Key(name string) string { return httpsboot.WindowKey(name) }

// Window is a window called name that is live for an hour from Now.
func Window(name, device string, macs ...string) httpsboot.Window {
	return httpsboot.Window{Key: Key(name), Device: device, Operation: name, Fence: 1, Kind: httpsboot.WindowKindInstall, MACs: macs, Opened: Now,
		LoaderDigest: "sha256:" + httpsboot.SecretSHA256("loader"),
		ImageDigest:  "sha256:" + httpsboot.SecretSHA256("image"),
		RootSHA256:   httpsboot.SecretSHA256("root"), BootAddress: netip.MustParseAddr("192.0.2.10"),
		FetchExpires: Now.Add(15 * time.Minute), ReportExpires: Now.Add(time.Hour),
		BootSHA256: httpsboot.SecretSHA256("boot-" + name), CapabilitySHA256: httpsboot.SecretSHA256("capability-" + name), TokenSHA256: httpsboot.SecretSHA256("token-" + name)}
}

// Secrets is the plaintext of the window called name.
func Secrets(name string) httpsboot.WindowSecrets {
	return httpsboot.WindowSecrets{Boot: "boot-" + name, Capability: "capability-" + name, Config: []byte("config-" + name)}
}

func mustCreate(t *testing.T, store httpsboot.WindowStore, name, device string, macs ...string) httpsboot.Window {
	t.Helper()
	created, err := store.Create(t.Context(), Window(name, device, macs...), Secrets(name), httpsboot.Admission{Now: Now})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func stamp(at time.Time) *time.Time { return &at }

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

// Run runs the suite. Each test gets its own empty store from newStore.
func Run(t *testing.T, newStore func(t *testing.T) httpsboot.WindowStore, options Options) {
	if options.RaceRounds == 0 {
		options.RaceRounds = 20
	}
	if options.Racers == 0 {
		options.Racers = 32
	}
	t.Run("a create that loses says what it lost to", func(t *testing.T) { createReportsWhatItLostTo(t, newStore(t)) })
	t.Run("a create is admitted past ended windows", func(t *testing.T) { createAdmitsPastEndedWindows(t, newStore(t)) })
	t.Run("sites share MACs and not Devices", func(t *testing.T) { sitesShareMACsAndNotDevices(t, newStore(t)) })
	t.Run("an update from a stale snapshot is refused", func(t *testing.T) { updateRefusesAStaleSnapshot(t, newStore(t)) })
	t.Run("a race has one winner", func(t *testing.T) { racesHaveOneWinner(t, newStore, options) })
	t.Run("two creators at the room limit", func(t *testing.T) { roomHasOneWinner(t, newStore, options) })
	t.Run("a snapshot shares nothing", func(t *testing.T) { snapshotsShareNothing(t, newStore(t)) })
	t.Run("a window keeps every field", func(t *testing.T) { windowsKeepEveryField(t, newStore(t)) })
	t.Run("windows are found and their secrets dropped", func(t *testing.T) { findsWindowsAndDropsSecrets(t, newStore(t)) })
	t.Run("a late drop or delete leaves the next window alone", func(t *testing.T) { lateCallsLeaveTheNextWindowAlone(t, newStore(t)) })
	t.Run("a window never ends before it was asked to", func(t *testing.T) { windowsNeverEndEarly(t, newStore(t)) })
}

// A store may keep whole seconds. A window whose times fall inside a second
// still never ends before the time it was given, never at or before its
// open, and is at most a second off.
func windowsNeverEndEarly(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	for n, times := range [][3]time.Duration{
		{200 * time.Millisecond, 700 * time.Millisecond, 900 * time.Millisecond},
		{999 * time.Millisecond, time.Second + 1, time.Hour + 1},
		{1, time.Second - 1, time.Hour - 1},
	} {
		name := strconv.Itoa(n)
		window := Window(name, "default/"+name, macOf(n))
		window.Opened, window.FetchExpires, window.ReportExpires = Now.Add(times[0]), Now.Add(times[1]), Now.Add(times[2])
		created, err := store.Create(ctx, window, Secrets(name), httpsboot.Admission{Now: window.Opened})
		if err != nil {
			t.Fatal(err)
		}
		read, err := store.Get(ctx, window.Key)
		if err != nil {
			t.Fatal(err)
		}
		for what, got := range map[string]httpsboot.Window{"created": created, "read back": read} {
			late := func(stored, given time.Time) bool { return stored.Before(given) || stored.Sub(given) >= time.Second }
			switch {
			case late(got.FetchExpires, window.FetchExpires) || late(got.ReportExpires, window.ReportExpires):
				t.Errorf("window %d %s ends its fetch at %s and its report at %s, asked for %s and %s", n, what, got.FetchExpires.Sub(Now), got.ReportExpires.Sub(Now), times[1], times[2])
			case got.Opened.After(window.Opened) || window.Opened.Sub(got.Opened) >= time.Second:
				t.Errorf("window %d %s opened at %s, asked for %s", n, what, got.Opened.Sub(Now), times[0])
			case !got.FetchExpires.After(got.Opened) || got.ReportExpires.Before(got.FetchExpires):
				t.Errorf("window %d %s ends its fetch at or before its open, or its report before its fetch", n, what)
			case !got.FetchOpen(window.FetchExpires.Add(-1)) || !got.ReportOpen(window.ReportExpires.Add(-1)):
				t.Errorf("window %d %s is over while the one asked for is open", n, what)
			}
		}
	}
}

// A create that loses says what it lost to, in the order the endpoint
// answers: the key first, then the Device or a MAC, then room.
func createReportsWhatItLostTo(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01", "aa:aa:aa:aa:aa:02")
	for name, test := range map[string]struct {
		window httpsboot.Window
		max    int
		want   error
	}{
		"the key":            {Window("a", "default/two", "aa:aa:aa:aa:aa:09"), 0, httpsboot.ErrStoreExists},
		"the key before all": {Window("a", "default/one", "aa:aa:aa:aa:aa:01"), 1, httpsboot.ErrStoreExists},
		"the Device":         {Window("b", "default/one", "aa:aa:aa:aa:aa:09"), 0, httpsboot.ErrStoreHeld},
		"one MAC":            {Window("b", "default/two", "aa:aa:aa:aa:aa:09", "aa:aa:aa:aa:aa:02"), 0, httpsboot.ErrStoreHeld},
		"held before room":   {Window("b", "default/one", "aa:aa:aa:aa:aa:09"), 1, httpsboot.ErrStoreHeld},
		"room":               {Window("b", "default/two", "aa:aa:aa:aa:aa:09"), 1, httpsboot.ErrStoreFull},
	} {
		if _, err := store.Create(ctx, test.window, Secrets("b"), httpsboot.Admission{Now: Now, MaxLive: test.max}); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}
	if windows, _ := store.List(ctx, httpsboot.WindowSelector{}); len(windows) != 1 {
		t.Fatalf("a refused create kept a window: %d", len(windows))
	}
	if kept, _ := store.Secrets(ctx, Key("a")); kept.Boot != "boot-a" {
		t.Fatal("a refused create replaced the kept window's secrets")
	}
}

// Only live windows hold a Device, a MAC and a slot. The key stays taken
// until the window is deleted.
func createAdmitsPastEndedWindows(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	expired := mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01")
	closed := mustCreate(t, store, "b", "default/two", "aa:aa:aa:aa:aa:02")
	closed.Closed, closed.ClosedAt = true, Now
	if _, err := store.Update(ctx, closed); err != nil {
		t.Fatal(err)
	}
	admission := httpsboot.Admission{Now: Now, MaxLive: 2}
	if _, err := store.Create(ctx, Window("c", "default/two", "aa:aa:aa:aa:aa:02"), Secrets("c"), admission); err != nil {
		t.Fatalf("a closed window held its Device: %v", err)
	}
	if _, err := store.Create(ctx, Window("d", "default/one", "aa:aa:aa:aa:aa:01"), Secrets("d"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
		t.Fatalf("a live window did not hold its Device: %v", err)
	}
	admission.Now = expired.ReportExpires
	if _, err := store.Create(ctx, Window("d", "default/one", "aa:aa:aa:aa:aa:01"), Secrets("d"), admission); err != nil {
		t.Fatalf("an expired window held its Device: %v", err)
	}
	if _, err := store.Create(ctx, Window("a", "default/nine", "aa:aa:aa:aa:aa:09"), Secrets("a"), admission); !errors.Is(err, httpsboot.ErrStoreExists) {
		t.Fatalf("an ended window's key was free: %v", err)
	}
	if err := store.Delete(ctx, expired.Key, expired.BootSHA256); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(ctx, Window("a", "default/nine", "aa:aa:aa:aa:aa:09"), Secrets("a"), admission); err != nil {
		t.Fatalf("a deleted window's key was taken: %v", err)
	}
}

// A MAC is held against every site. A Device is held against the same site's
// windows and against one that records no site, which may be any site's.
func sitesShareMACsAndNotDevices(t *testing.T, store httpsboot.WindowStore) {
	create := func(name, site, device, mac string) error {
		window := Window(name, device, mac)
		window.Site = site
		_, err := store.Create(t.Context(), window, Secrets(name), httpsboot.Admission{Now: Now})
		return err
	}
	if err := create("a", "site-a", "default/one", "aa:aa:aa:aa:aa:01"); err != nil {
		t.Fatal(err)
	}
	for _, site := range []string{"site-a", "site-b", ""} {
		if err := create("b", site, "default/other", "aa:aa:aa:aa:aa:01"); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a second window for the MAC opened by %q: %v", site, err)
		}
	}
	if err := create("b", "site-b", "default/one", "aa:aa:aa:aa:aa:02"); err != nil {
		t.Fatalf("another site's window held the Device's name: %v", err)
	}
	for _, site := range []string{"site-a", "site-b", ""} {
		if err := create("c", site, "default/one", "aa:aa:aa:aa:aa:03"); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a second window for the Device opened by %q: %v", site, err)
		}
	}
	if err := create("d", "", "default/two", "aa:aa:aa:aa:aa:04"); err != nil {
		t.Fatal(err)
	}
	if err := create("e", "site-a", "default/two", "aa:aa:aa:aa:aa:05"); !errors.Is(err, httpsboot.ErrStoreHeld) {
		t.Fatalf("a window that records no site did not hold its Device: %v", err)
	}
}

// An update from a stale snapshot changes nothing and says so.
func updateRefusesAStaleSnapshot(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	first := mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01")
	second := first.Clone()

	first.Source = netip.MustParseAddr("192.0.2.1")
	stored, err := store.Update(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Revision == first.Revision || stored.Source != first.Source {
		t.Fatalf("the stored snapshot: %+v", stored)
	}
	second.Source = netip.MustParseAddr("192.0.2.2")
	if _, err := store.Update(ctx, second); !errors.Is(err, httpsboot.ErrStoreConflict) {
		t.Fatalf("a stale update: %v", err)
	}
	if _, err := store.Update(ctx, first); !errors.Is(err, httpsboot.ErrStoreConflict) {
		t.Fatalf("a repeat of a written update: %v", err)
	}
	if kept, _ := store.Get(ctx, first.Key); kept.Source != first.Source || kept.Revision != stored.Revision {
		t.Fatalf("a refused update changed the window: %+v", kept)
	}
	stored.Served.Loader = true
	if stored, err = store.Update(ctx, stored); err != nil {
		t.Fatalf("an update from the newest snapshot: %v", err)
	}
	if err := store.Delete(ctx, stored.Key, stored.BootSHA256); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(ctx, stored); !errors.Is(err, httpsboot.ErrStoreNotFound) {
		t.Fatalf("an update of a deleted window: %v", err)
	}
	// A window opened again under the key is another window: a snapshot of
	// the old one never writes to it.
	mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01")
	if _, err := store.Update(ctx, stored); !errors.Is(err, httpsboot.ErrStoreConflict) {
		t.Fatalf("an old window's snapshot wrote to the next window: %v", err)
	}
}

// race runs attempt from every racer at once and fails unless exactly one
// wins and every other one loses with lost.
func race(t *testing.T, racers int, attempt func(n int) error, lost error) {
	t.Helper()
	var won, refused atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for n := range racers {
		wg.Go(func() {
			<-start
			switch err := attempt(n); {
			case err == nil:
				won.Add(1)
			case errors.Is(err, lost):
				refused.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	if won.Load() != 1 || int(refused.Load()) != racers-1 {
		t.Fatalf("%d won and %d lost with %v", won.Load(), refused.Load(), lost)
	}
}

// Of many writers holding the same snapshot exactly one wins, and of many
// creates of one key, one Device or one MAC exactly one wins and is the only
// window kept.
func racesHaveOneWinner(t *testing.T, newStore func(t *testing.T) httpsboot.WindowStore, options Options) {
	ctx := t.Context()
	admission := httpsboot.Admission{Now: Now}
	for round := range options.RaceRounds {
		store := newStore(t)
		snapshot := mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01")
		race(t, options.Racers, func(n int) error {
			pin := snapshot.Clone()
			pin.Source = netip.AddrFrom4([4]byte{192, 0, 2, byte(n + 1)})
			_, err := store.Update(ctx, pin)
			return err
		}, httpsboot.ErrStoreConflict)
		race(t, options.Racers, func(n int) error {
			_, err := store.Create(ctx, Window("b", "default/b"+strconv.Itoa(n), macOf(n)), Secrets("b"), admission)
			return err
		}, httpsboot.ErrStoreExists)
		race(t, options.Racers, func(n int) error {
			name := "c" + strconv.Itoa(n)
			_, err := store.Create(ctx, Window(name, "default/shared", macOf(100+n)), Secrets(name), admission)
			return err
		}, httpsboot.ErrStoreHeld)
		race(t, options.Racers, func(n int) error {
			name := "d" + strconv.Itoa(n)
			_, err := store.Create(ctx, Window(name, "default/d"+strconv.Itoa(n), "aa:aa:aa:aa:ff:ff"), Secrets(name), admission)
			return err
		}, httpsboot.ErrStoreHeld)
		// The window raced over, and one winner each of the key, the Device
		// and the MAC: a create that lost kept nothing.
		windows, err := store.List(ctx, httpsboot.WindowSelector{})
		if err != nil {
			t.Fatal(err)
		}
		if len(windows) != 4 {
			t.Fatalf("round %d: the races left %d windows, want 4", round, len(windows))
		}
		for _, w := range windows {
			if kept, err := store.Secrets(ctx, w.Key); err != nil || httpsboot.SecretSHA256(kept.Boot) != w.BootSHA256 {
				t.Fatalf("round %d: a winner does not keep its own secrets: %v", round, err)
			}
		}
	}
}

// Of many creates of unrelated windows when one slot is left, exactly one
// wins and the others find no room.
func roomHasOneWinner(t *testing.T, newStore func(t *testing.T) httpsboot.WindowStore, options Options) {
	ctx := t.Context()
	for round := range options.RaceRounds {
		store := newStore(t)
		mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01")
		race(t, options.Racers, func(n int) error {
			name := "e" + strconv.Itoa(n)
			_, err := store.Create(ctx, Window(name, "default/e"+strconv.Itoa(n), macOf(200+n)), Secrets(name), httpsboot.Admission{Now: Now, MaxLive: 2})
			return err
		}, httpsboot.ErrStoreFull)
		if windows, _ := store.List(ctx, httpsboot.WindowSelector{}); len(windows) != 2 {
			t.Fatalf("round %d: %d windows are kept where two have room", round, len(windows))
		}
	}
}

func macOf(n int) string {
	const hex = "0123456789abcdef"
	return "aa:aa:aa:aa:" + string([]byte{hex[n>>12&15], hex[n>>8&15], ':', hex[n>>4&15], hex[n&15]})
}

const (
	exampleUUID   = "00000000-0000-4000-8000-000000000001"
	exampleBootID = "00000000-0000-4000-8000-000000000002"
)

// A snapshot is the holder's own: changing it, or what was handed to the
// store, changes nothing the store keeps.
func snapshotsShareNothing(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	window := Window("a", "default/one", "aa:aa:aa:aa:aa:01")
	window.Kind, window.BurnIn = httpsboot.WindowKindBurnIn, &httpsboot.BurnInStatus{State: httpsboot.BurnInRunning, RunStartedAt: stamp(Now),
		Report: &httpsboot.BurnInVerdict{Result: httpsboot.BurnInPassed, SystemUUID: exampleUUID, CPUs: 2, TestedBytes: 1 << 30, Passes: 1}, ReportReceivedAt: stamp(Now), From: "192.0.2.1"}
	secrets := Secrets("a")
	created, err := store.Create(ctx, window, secrets, httpsboot.Admission{Now: Now})
	if err != nil {
		t.Fatal(err)
	}
	spoil := func(w httpsboot.Window, s httpsboot.WindowSecrets) {
		w.MACs[0], w.BurnIn.State, w.BurnIn.Report.Result = "spoiled", "spoiled", "spoiled"
		*w.BurnIn.RunStartedAt = time.Time{}
		s.Config[0] = 'X'
	}
	spoil(window, secrets)
	spoil(created, secrets)
	read, _ := store.Get(ctx, window.Key)
	kept, _ := store.Secrets(ctx, window.Key)
	spoil(read, kept)
	listed, _ := store.List(ctx, httpsboot.WindowSelector{})
	spoil(listed[0], kept)

	read, _ = store.Get(ctx, window.Key)
	kept, _ = store.Secrets(ctx, window.Key)
	if read.MACs[0] != "aa:aa:aa:aa:aa:01" || read.BurnIn.State != httpsboot.BurnInRunning || read.BurnIn.Report.Result != httpsboot.BurnInPassed || !read.BurnIn.RunStartedAt.Equal(Now) || string(kept.Config) != "config-a" {
		t.Fatalf("a snapshot reached the store: %+v %+v %q", read, read.BurnIn, kept.Config)
	}
}

// same fails the test unless got is want in every field but the revision.
// Times are compared as instants.
func same(t *testing.T, what string, got, want httpsboot.Window) {
	t.Helper()
	got.Revision, want.Revision = "", ""
	instants := func(w *httpsboot.Window) {
		for _, at := range []*time.Time{&w.Opened, &w.FetchExpires, &w.ReportExpires, &w.ClosedAt} {
			*at = at.UTC()
		}
		if w.Report != nil {
			w.Report.ReceivedAt = w.Report.ReceivedAt.UTC()
		}
		if w.BurnIn != nil {
			for _, at := range []**time.Time{&w.BurnIn.RunStartedAt, &w.BurnIn.LastStatusAt, &w.BurnIn.ReportReceivedAt} {
				if *at != nil {
					*at = stamp((*at).UTC())
				}
			}
		}
		if w.Erase != nil {
			for _, at := range []**time.Time{&w.Erase.AuthorizedAt, &w.Erase.LastStatusAt} {
				if *at != nil {
					*at = stamp((*at).UTC())
				}
			}
		}
	}
	got, want = got.Clone(), want.Clone()
	instants(&got)
	instants(&want)
	a, b := describe(got), describe(want)
	if a != b {
		t.Fatalf("%s:\n got %s\nwant %s", what, a, b)
	}
}

func describe(w httpsboot.Window) string {
	text := strconv.Quote(w.Key) + " " + strconv.Quote(w.Device) + " " + strconv.Quote(w.Operation) + " " + strconv.FormatInt(w.Fence, 10) + " site=" + strconv.Quote(w.Site) + " " + w.Kind + " " + strconv.Quote(w.LoaderDigest) + " " + strconv.Quote(w.ImageDigest) + " " + w.RootSHA256 + " " + w.BootAddress.String()
	for _, mac := range w.MACs {
		text += " " + mac
	}
	text += " " + w.Opened.String() + " " + w.FetchExpires.String() + " " + w.ReportExpires.String() + " " + strconv.Quote(string(w.Request[:])) + " " + w.BootSHA256 + " " + w.CapabilitySHA256 + " " + w.TokenSHA256
	text += " source=" + w.Source.String() + " taken=" + strconv.FormatBool(w.ConfigTaken) + " closed=" + strconv.FormatBool(w.Closed) + "@" + w.ClosedAt.String() + " phase=" + w.ReportPhase
	text += " served=" + strconv.Quote(string(mustJSON(w.Served))) + " installer=" + string(mustJSON(w.Installer)) + " report=" + string(mustJSON(w.Report))
	text += " duplicates=" + strconv.Itoa(w.Duplicates) + " rejected=" + strconv.Itoa(w.Rejected) + " burnIn=" + string(mustJSON(w.BurnIn)) + " erase=" + string(mustJSON(w.Erase)) + " bootEntries=" + string(mustJSON(w.BootEntries)) + " unplannedDisk=" + string(mustJSON(w.UnplannedDisk))
	return text
}

// A window comes back as it was written, through a create and through every
// state an update can record.
func windowsKeepEveryField(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	update := func(w httpsboot.Window) httpsboot.Window {
		t.Helper()
		stored, err := store.Update(ctx, w)
		if err != nil {
			t.Fatal(err)
		}
		same(t, "the stored snapshot", stored, w)
		read, err := store.Get(ctx, w.Key)
		if err != nil {
			t.Fatal(err)
		}
		same(t, "the window read back", read, w)
		if read.Revision != stored.Revision {
			t.Fatalf("the window read back has revision %q, the stored snapshot %q", read.Revision, stored.Revision)
		}
		return stored
	}

	install := Window("a", "default/one", "aa:aa:aa:aa:aa:01", "aa:aa:aa:aa:aa:02")
	install.Request = [32]byte{1, 2, 3}
	install.Site = "site-a"
	install.ReportPhase = httpsboot.ReportPhasePending
	created, err := store.Create(ctx, install, Secrets("a"), httpsboot.Admission{Now: Now})
	if err != nil {
		t.Fatal(err)
	}
	same(t, "the created snapshot", created, install)
	read, err := store.Get(ctx, install.Key)
	if err != nil {
		t.Fatal(err)
	}
	same(t, "the created window read back", read, install)
	w := created
	// The loader a boot was served is recorded with its digest, and a later
	// delivery records another.
	w.Source, w.Served.Loader, w.Served.LoaderDigest = netip.MustParseAddr("192.0.2.10"), true, w.LoaderDigest
	w = update(w)
	w.Served = httpsboot.Served{Loader: true, LoaderDigest: "sha256:" + httpsboot.SecretSHA256("another loader"), Script: true, Vmlinuz: true, Initrd: true}
	w = update(w)
	w.ConfigTaken = true
	w = update(w)
	w.Served.Config = true
	w = update(w)
	w.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
	w = update(w)
	w.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Bootstrap: "sha256:" + httpsboot.SecretSHA256("bootstrap"), Overwritten: []httpsboot.OverwrittenMember{
		{Device: "nvme0n1p3", Type: "LVM2_member", UUID: "Aa1Bb2-Cc3D-d4Ee-5Ff6-Gg7H-h8Ii-9Jj0Kk", Volume: "vg0"},
		{Device: "nvme0n1p4", Type: "linux_raid_member", UUID: "6b1e2f3a-1111-4222-8333-944455556666", PartnerAbsent: true}}}
	w = update(w)
	w.Rejected = httpsboot.MaxRejectedReports
	w = update(w)
	w.ReportPhase = httpsboot.ReportPhaseDiskBoot
	w = update(w)
	w.Report = &httpsboot.ReceivedReport{SystemUUID: exampleUUID, RootDiskSerial: "SERIAL-EXAMPLE-1", ImageDigest: "sha256:" + httpsboot.SecretSHA256("os"), BootMode: httpsboot.BootModeUEFI,
		BootID: exampleBootID, ReceivedAt: Now.Add(20 * time.Minute), From: "192.0.2.10"}
	w = update(w)
	w.Duplicates = 40
	w = update(w)
	w.Closed, w.ClosedAt = true, Now.Add(21*time.Minute)
	update(w)

	failed := Window("b", "default/two", "aa:aa:aa:aa:aa:03")
	if w, err = store.Create(ctx, failed, Secrets("b"), httpsboot.Admission{Now: Now}); err != nil {
		t.Fatal(err)
	}
	same(t, "a window that requires no disk boot", w, failed)
	w.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: "target-disk-member", Conflict: httpsboot.DiskConflict{
		Target: "nvme0n1p2", Device: "mapper/" + strings.Repeat("v", 56), Serial: "SERIAL EXAMPLE-2/" + strings.Repeat("s", 47), UUID: strings.Repeat("0123456789ABCDEF-", 3) + "0123456789abc", Type: "btrfs"}}
	update(w)

	for index, conflict := range []httpsboot.DiskConflict{
		{Target: "nvme0n1p3", Device: "nvme0n1p3", Serial: "SERIAL-EXAMPLE-4", UUID: "Ab3dEf-gH12-iJ34-kL56-mN78-oP90-qR12st", Type: "LVM2_member"},
		{Target: "nvme0n1p2", Device: "nvme0n1p2", Type: "linux_raid_member"},
		{Target: "nvme0n1p2", Device: "vda", Reason: httpsboot.ConflictNoCapacity},
	} {
		member := Window(fmt.Sprintf("m%d", index), fmt.Sprintf("default/member-%d", index), fmt.Sprintf("aa:aa:aa:aa:aa:%02x", 0x20+index))
		if w, err = store.Create(ctx, member, Secrets(fmt.Sprintf("m%d", index)), httpsboot.Admission{Now: Now}); err != nil {
			t.Fatal(err)
		}
		w.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: "target-disk-member", Conflict: conflict}
		update(w)
	}

	wipe := Window("w", "default/wiped", "aa:aa:aa:aa:aa:0b")
	wipe.Kind = httpsboot.WindowKindWipe
	if w, err = store.Create(ctx, wipe, Secrets("w"), httpsboot.Admission{Now: Now}); err != nil {
		t.Fatal(err)
	}
	same(t, "a wipe window", w, wipe)
	w.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
	w = update(w)
	w.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Wiped: []httpsboot.WipedDisk{
		{Serial: "SERIAL-EXAMPLE-2", SizeBytes: 1 << 40, Device: "259:4", Found: []string{"gpt", "PMBR", "btrfs"}, Removed: []string{"gpt", "PMBR", "btrfs"}, BootEntry: "0003",
			FoundDropped: ptr.To[int32](4), RemovedDropped: ptr.To[int32](0)},
		{Serial: "SERIAL-EXAMPLE-3", SizeBytes: 1 << 40, Device: "259:8"}}}
	update(w)

	erase := Window("e", "default/erased", "aa:aa:aa:aa:aa:0c")
	erase.Kind, erase.Erase = httpsboot.WindowKindErase, &httpsboot.EraseStatus{}
	if w, err = store.Create(ctx, erase, Secrets("e"), httpsboot.Admission{Now: Now}); err != nil {
		t.Fatal(err)
	}
	same(t, "an erase window", w, erase)
	planned := []httpsboot.ErasedDisk{{Serial: "SERIAL-EXAMPLE-2", SizeBytes: 1 << 42}, {Serial: "SERIAL-EXAMPLE-3", SizeBytes: 1 << 42, Method: httpsboot.EraseBlockErase},
		{Serial: "SERIAL-EXAMPLE-4", SizeBytes: 1<<42 + 4096, Method: httpsboot.EraseBlockErase, Verify: httpsboot.EraseVerifyCanary, Samples: 64}}
	*w.Erase = httpsboot.EraseStatus{Run: "0011223344556677", State: httpsboot.EraseReady, Disks: slices.Clone(planned), LastStatusAt: stamp(Now.Add(time.Minute))}
	w = update(w)
	w.Erase.AuthorizedAt = stamp(Now.Add(2 * time.Minute))
	w = update(w)
	planned[0].WrittenBytes = 1 << 41
	w.Erase.State, w.Erase.Disks, w.Erase.LastStatusAt = httpsboot.EraseRunning, slices.Clone(planned), stamp(Now.Add(3*time.Minute))
	w = update(w)
	for index := range planned {
		planned[index].WrittenBytes, planned[index].VerifiedBytes = planned[index].SizeBytes, planned[index].VerifyBytes()
	}
	w.Erase.State, w.Erase.Disks, w.Erase.LastStatusAt = httpsboot.EraseDone, slices.Clone(planned), stamp(Now.Add(90*time.Hour))
	w.BootEntries = &httpsboot.BootEntries{Outcome: httpsboot.BootEntriesIncomplete, Deleted: []httpsboot.BootEntry{{Number: "0004", Label: "Fleet Debian 12"}},
		Left: []httpsboot.BootEntry{{Number: "000A", Label: "Fleet Talos"}}, BootNext: httpsboot.BootNextCleared}
	for n := range httpsboot.MaxBootEntries - 1 {
		w.BootEntries.Deleted = append(w.BootEntries.Deleted, httpsboot.BootEntry{Number: fmt.Sprintf("01%02X", n), Label: "Fleet Talos"})
		w.BootEntries.Left = append(w.BootEntries.Left, httpsboot.BootEntry{Number: fmt.Sprintf("02%02X", n), Label: "Fleet Talos"})
	}
	w.BootEntries.DeletedMore, w.BootEntries.LeftMore = 3, 2
	update(w)

	failedErase := Window("f", "default/erase-failed", "aa:aa:aa:aa:aa:0d")
	failedErase.Kind, failedErase.Erase = httpsboot.WindowKindErase, &httpsboot.EraseStatus{}
	if w, err = store.Create(ctx, failedErase, Secrets("f"), httpsboot.Admission{Now: Now}); err != nil {
		t.Fatal(err)
	}
	*w.Erase = httpsboot.EraseStatus{Run: "0011223344556677", State: httpsboot.InstallerFailed, Code: "erase-disk-unplanned", LastStatusAt: stamp(Now.Add(time.Minute))}
	w.UnplannedDisk = &httpsboot.UnplannedDisk{Device: "sda", SizeBytes: 240057409536, Serial: "SYNTH0001", Model: "Example SSD (rev 2)", Vendor: "ATA", Transport: httpsboot.TransportSATA}
	update(w)

	burnIn := Window("c", "default/three", "aa:aa:aa:aa:aa:04")
	burnIn.Kind, burnIn.BurnIn = httpsboot.WindowKindBurnIn, &httpsboot.BurnInStatus{}
	if w, err = store.Create(ctx, burnIn, Secrets("c"), httpsboot.Admission{Now: Now}); err != nil {
		t.Fatal(err)
	}
	same(t, "a burn-in window", w, burnIn)
	w.Source = netip.MustParseAddr("192.0.2.11")
	w = update(w)
	w.BurnIn.State, w.BurnIn.LastStatusAt = httpsboot.InstallerStarted, stamp(Now.Add(time.Minute))
	w = update(w)
	w.BurnIn.State, w.BurnIn.RunStartedAt, w.BurnIn.LastStatusAt = httpsboot.BurnInRunning, stamp(Now.Add(2*time.Minute)), stamp(Now.Add(2*time.Minute))
	w = update(w)
	w.BurnIn.LastStatusAt = stamp(Now.Add(3 * time.Minute))
	w = update(w)
	w.BurnIn.Report = &httpsboot.BurnInVerdict{Result: httpsboot.BurnInPassed, SystemUUID: exampleUUID, CPUs: 8, TestedBytes: 1 << 30, Passes: 2}
	w.BurnIn.ReportReceivedAt, w.BurnIn.From = stamp(Now.Add(30*time.Minute)), "192.0.2.11"
	w = update(w)
	w.Duplicates++
	update(w)

	failedBurnIn := Window("d", "default/four", "aa:aa:aa:aa:aa:05")
	failedBurnIn.Kind, failedBurnIn.BurnIn = httpsboot.WindowKindBurnIn, &httpsboot.BurnInStatus{}
	if w, err = store.Create(ctx, failedBurnIn, Secrets("d"), httpsboot.Admission{Now: Now}); err != nil {
		t.Fatal(err)
	}
	w.BurnIn.State, w.BurnIn.Code, w.BurnIn.LastStatusAt = httpsboot.InstallerFailed, "memory-failed", stamp(Now.Add(time.Minute))
	w = update(w)
	w.BurnIn.Report = &httpsboot.BurnInVerdict{Result: httpsboot.BurnInFailed, Code: "memory-failed", SystemUUID: exampleUUID, CPUs: 8}
	w.BurnIn.ReportReceivedAt, w.BurnIn.From = stamp(Now.Add(2*time.Minute)), "192.0.2.12"
	update(w)
}

// A window is found by its key and by each selector field, and a window
// keeps the hashes of its secrets after their plaintext is dropped.
func findsWindowsAndDropsSecrets(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	a := mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01", "aa:aa:aa:aa:aa:02")
	b := mustCreate(t, store, "b", "default/two", "aa:aa:aa:aa:aa:03")
	for name, test := range map[string]struct {
		selector httpsboot.WindowSelector
		want     []string
	}{
		"every window":       {httpsboot.WindowSelector{}, []string{a.Key, b.Key}},
		"a boot secret":      {httpsboot.WindowSelector{BootSHA256: httpsboot.SecretSHA256("boot-b")}, []string{b.Key}},
		"a capability":       {httpsboot.WindowSelector{CapabilitySHA256: httpsboot.SecretSHA256("capability-a")}, []string{a.Key}},
		"a Device":           {httpsboot.WindowSelector{Device: "default/two"}, []string{b.Key}},
		"a MAC":              {httpsboot.WindowSelector{MAC: "aa:aa:aa:aa:aa:02"}, []string{a.Key}},
		"every field":        {httpsboot.WindowSelector{Device: "default/one", MAC: "aa:aa:aa:aa:aa:01", BootSHA256: httpsboot.SecretSHA256("boot-a")}, []string{a.Key}},
		"fields that differ": {httpsboot.WindowSelector{Device: "default/one", MAC: "aa:aa:aa:aa:aa:03"}, nil},
		"an unknown secret":  {httpsboot.WindowSelector{BootSHA256: httpsboot.SecretSHA256("boot-c")}, nil},
	} {
		windows, err := store.List(ctx, test.selector)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, w := range windows {
			found[w.Key] = true
		}
		if len(found) != len(test.want) {
			t.Errorf("%s: found %v, want %v", name, found, test.want)
		}
		for _, key := range test.want {
			if !found[key] {
				t.Errorf("%s: found %v, want %v", name, found, test.want)
			}
		}
	}
	missing := Key("c")
	if _, err := store.Get(ctx, missing); !errors.Is(err, httpsboot.ErrStoreNotFound) {
		t.Fatalf("an unknown key: %v", err)
	}
	if _, err := store.Secrets(ctx, missing); !errors.Is(err, httpsboot.ErrStoreNotFound) {
		t.Fatalf("an unknown key's secrets: %v", err)
	}
	if kept, err := store.Secrets(ctx, a.Key); err != nil || kept.Boot != "boot-a" || kept.Capability != "capability-a" || string(kept.Config) != "config-a" {
		t.Fatalf("a window's secrets: %+v %v", kept, err)
	}

	for range 2 {
		if err := store.DropSecrets(ctx, a.Key, a.BootSHA256, httpsboot.SecretBoot|httpsboot.SecretConfig); err != nil {
			t.Fatal(err)
		}
	}
	if kept, _ := store.Secrets(ctx, a.Key); kept.Boot != "" || kept.Config != nil || kept.Capability != "capability-a" {
		t.Fatalf("after the boot secret and the config were dropped: %+v", kept)
	}
	after, _ := store.Get(ctx, a.Key)
	if after.BootSHA256 != a.BootSHA256 || after.Revision != a.Revision {
		t.Fatal("dropping plaintext changed the window")
	}
	if windows, _ := store.List(ctx, httpsboot.WindowSelector{BootSHA256: a.BootSHA256}); len(windows) != 1 {
		t.Fatal("a window lost its boot secret's hash with the secret")
	}
	if kept, _ := store.Secrets(ctx, b.Key); kept.Boot != "boot-b" || string(kept.Config) != "config-b" {
		t.Fatalf("another window lost its secrets: %+v", kept)
	}
	for range 2 {
		if err := store.DropSecrets(ctx, a.Key, a.BootSHA256, httpsboot.SecretAll); err != nil {
			t.Fatal(err)
		}
	}
	if kept, err := store.Secrets(ctx, a.Key); err != nil || kept.Boot != "" || kept.Capability != "" || kept.Config != nil {
		t.Fatalf("after every secret was dropped: %+v %v", kept, err)
	}
	if err := store.DropSecrets(ctx, missing, httpsboot.SecretSHA256("boot-c"), httpsboot.SecretAll); err != nil {
		t.Fatalf("dropping a missing window's secrets: %v", err)
	}
	if err := store.Delete(ctx, missing, httpsboot.SecretSHA256("boot-c")); err != nil {
		t.Fatalf("deleting a missing window: %v", err)
	}
	for range 2 {
		if err := store.Delete(ctx, b.Key, b.BootSHA256); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Get(ctx, b.Key); !errors.Is(err, httpsboot.ErrStoreNotFound) {
		t.Fatalf("a deleted window is kept: %v", err)
	}
	if _, err := store.Secrets(ctx, b.Key); !errors.Is(err, httpsboot.ErrStoreNotFound) {
		t.Fatalf("a deleted window kept its secrets: %v", err)
	}
}

// A drop or a delete meant for a window that is gone does nothing to the
// window opened after it under the same key.
func lateCallsLeaveTheNextWindowAlone(t *testing.T, store httpsboot.WindowStore) {
	ctx := t.Context()
	old := mustCreate(t, store, "a", "default/one", "aa:aa:aa:aa:aa:01")
	if err := store.Delete(ctx, old.Key, old.BootSHA256); err != nil {
		t.Fatal(err)
	}
	next := Window("a", "default/one", "aa:aa:aa:aa:aa:01")
	next.BootSHA256 = httpsboot.SecretSHA256("another boot secret")
	secrets := httpsboot.WindowSecrets{Boot: "another boot secret", Capability: "another capability", Config: []byte("another config")}
	if _, err := store.Create(ctx, next, secrets, httpsboot.Admission{Now: Now}); err != nil {
		t.Fatal(err)
	}
	if err := store.DropSecrets(ctx, old.Key, old.BootSHA256, httpsboot.SecretAll); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, old.Key, old.BootSHA256); err != nil {
		t.Fatal(err)
	}
	kept, err := store.Secrets(ctx, next.Key)
	if err != nil || kept.Boot != secrets.Boot || kept.Capability != secrets.Capability || string(kept.Config) != string(secrets.Config) {
		t.Fatalf("a late call for the old window reached the next one: %+v %v", kept, err)
	}
	if read, err := store.Get(ctx, next.Key); err != nil || read.BootSHA256 != next.BootSHA256 {
		t.Fatalf("a late delete of the old window deleted the next one: %v", err)
	}
}

// Unsynced fails the test unless every call of a store that has not loaded
// its state answers ErrStoreNotSynced.
func Unsynced(t *testing.T, store httpsboot.WindowStore) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	window := Window("a", "default/one", "aa:aa:aa:aa:aa:01")
	_, get := store.Get(ctx, window.Key)
	_, list := store.List(ctx, httpsboot.WindowSelector{})
	_, secrets := store.Secrets(ctx, window.Key)
	_, create := store.Create(ctx, window, Secrets("a"), httpsboot.Admission{Now: Now})
	_, update := store.Update(ctx, window)
	for name, err := range map[string]error{"Get": get, "List": list, "Secrets": secrets, "Create": create, "Update": update,
		"DropSecrets": store.DropSecrets(ctx, window.Key, window.BootSHA256, httpsboot.SecretAll), "Delete": store.Delete(ctx, window.Key, window.BootSHA256)} {
		if !errors.Is(err, httpsboot.ErrStoreNotSynced) {
			t.Errorf("%s before the store loaded its state: %v", name, err)
		}
	}
}
