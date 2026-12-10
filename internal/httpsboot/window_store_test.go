package httpsboot

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var storeNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// storeWindow is a window that is live for an hour from storeNow.
func storeWindow(key, device string, macs ...string) Window {
	return Window{Key: key, Device: device, Kind: WindowKindInstall, MACs: macs, Opened: storeNow,
		FetchExpires: storeNow.Add(15 * time.Minute), ReportExpires: storeNow.Add(time.Hour),
		BootSHA256: SecretSHA256("boot-" + key), CapabilitySHA256: SecretSHA256("capability-" + key)}
}

func storeSecrets(key string) WindowSecrets {
	return WindowSecrets{Boot: "boot-" + key, Capability: "capability-" + key, Config: []byte("config-" + key)}
}

func mustCreate(t *testing.T, store WindowStore, window Window) Window {
	t.Helper()
	created, err := store.Create(t.Context(), window, storeSecrets(window.Key), Admission{Now: storeNow})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

// A create that loses says what it lost to, in the order the endpoint
// answers: the key first, then the Device or a MAC, then room.
func TestStoreCreateReportsWhatItLostTo(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryWindowStore()
	mustCreate(t, store, storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01", "aa:aa:aa:aa:aa:02"))
	for name, test := range map[string]struct {
		window Window
		max    int
		want   error
	}{
		"the key":            {storeWindow("a", "default/two", "aa:aa:aa:aa:aa:09"), 0, ErrStoreExists},
		"the key before all": {storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01"), 1, ErrStoreExists},
		"the Device":         {storeWindow("b", "default/one", "aa:aa:aa:aa:aa:09"), 0, ErrStoreHeld},
		"one MAC":            {storeWindow("b", "default/two", "aa:aa:aa:aa:aa:09", "aa:aa:aa:aa:aa:02"), 0, ErrStoreHeld},
		"held before room":   {storeWindow("b", "default/one", "aa:aa:aa:aa:aa:09"), 1, ErrStoreHeld},
		"room":               {storeWindow("b", "default/two", "aa:aa:aa:aa:aa:09"), 1, ErrStoreFull},
	} {
		if _, err := store.Create(ctx, test.window, storeSecrets(test.window.Key), Admission{Now: storeNow, MaxLive: test.max}); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}
	if windows, _ := store.List(ctx, WindowSelector{}); len(windows) != 1 {
		t.Fatalf("a refused create kept a window: %d", len(windows))
	}
	if kept, _ := store.Secrets(ctx, "a"); kept.Boot != "boot-a" {
		t.Fatal("a refused create replaced the kept window's secrets")
	}
}

// Only live windows hold a Device, a MAC and a slot. The key stays taken
// until the window is deleted.
func TestStoreCreateAdmitsPastEndedWindows(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryWindowStore()
	expired := mustCreate(t, store, storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01"))
	closed := mustCreate(t, store, storeWindow("b", "default/two", "aa:aa:aa:aa:aa:02"))
	closed.Closed = true
	if _, err := store.Update(ctx, closed); err != nil {
		t.Fatal(err)
	}
	admission := Admission{Now: storeNow, MaxLive: 2}
	if _, err := store.Create(ctx, storeWindow("c", "default/two", "aa:aa:aa:aa:aa:02"), storeSecrets("c"), admission); err != nil {
		t.Fatalf("a closed window held its Device: %v", err)
	}
	if _, err := store.Create(ctx, storeWindow("d", "default/one", "aa:aa:aa:aa:aa:01"), storeSecrets("d"), admission); !errors.Is(err, ErrStoreHeld) {
		t.Fatalf("a live window did not hold its Device: %v", err)
	}
	admission.Now = expired.ReportExpires
	if _, err := store.Create(ctx, storeWindow("d", "default/one", "aa:aa:aa:aa:aa:01"), storeSecrets("d"), admission); err != nil {
		t.Fatalf("an expired window held its Device: %v", err)
	}
	if _, err := store.Create(ctx, storeWindow("a", "default/nine", "aa:aa:aa:aa:aa:09"), storeSecrets("a"), admission); !errors.Is(err, ErrStoreExists) {
		t.Fatalf("an ended window's key was free: %v", err)
	}
	if err := store.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(ctx, storeWindow("a", "default/nine", "aa:aa:aa:aa:aa:09"), storeSecrets("a"), admission); err != nil {
		t.Fatalf("a deleted window's key was taken: %v", err)
	}
}

// An update from a stale snapshot changes nothing and says so.
func TestStoreUpdateRefusesAStaleSnapshot(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryWindowStore()
	first := mustCreate(t, store, storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01"))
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
	if _, err := store.Update(ctx, second); !errors.Is(err, ErrStoreConflict) {
		t.Fatalf("a stale update: %v", err)
	}
	if _, err := store.Update(ctx, first); !errors.Is(err, ErrStoreConflict) {
		t.Fatalf("a repeat of a written update: %v", err)
	}
	if kept, _ := store.Get(ctx, "a"); kept.Source != first.Source || kept.Revision != stored.Revision {
		t.Fatalf("a refused update changed the window: %+v", kept)
	}
	stored.Served.Loader = true
	if _, err := store.Update(ctx, stored); err != nil {
		t.Fatalf("an update from the newest snapshot: %v", err)
	}
	if err := store.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(ctx, stored); !errors.Is(err, ErrStoreNotFound) {
		t.Fatalf("an update of a deleted window: %v", err)
	}
	// A window opened again under the key is another window: a snapshot of
	// the old one never writes to it.
	mustCreate(t, store, storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01"))
	if _, err := store.Update(ctx, stored); !errors.Is(err, ErrStoreConflict) {
		t.Fatalf("an old window's snapshot wrote to the next window: %v", err)
	}
}

// Of many writers holding the same snapshot exactly one wins, and of many
// creates of one key, one Device or one MAC exactly one wins.
func TestStoreRacesHaveOneWinner(t *testing.T) {
	ctx := t.Context()
	const racers = 32
	race := func(attempt func(n int) error, lost error) {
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
		if won.Load() != 1 || refused.Load() != racers-1 {
			t.Fatalf("%d won and %d lost with %v", won.Load(), refused.Load(), lost)
		}
	}
	for range 20 {
		store := NewMemoryWindowStore()
		snapshot := mustCreate(t, store, storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01"))
		race(func(n int) error {
			pin := snapshot.Clone()
			pin.Source = netip.AddrFrom4([4]byte{192, 0, 2, byte(n + 1)})
			_, err := store.Update(ctx, pin)
			return err
		}, ErrStoreConflict)
		race(func(n int) error {
			_, err := store.Create(ctx, storeWindow("b", "default/"+string(rune('a'+n)), macOf(n)), storeSecrets("b"), Admission{Now: storeNow})
			return err
		}, ErrStoreExists)
		race(func(n int) error {
			key := "c" + string(rune('a'+n))
			_, err := store.Create(ctx, storeWindow(key, "default/shared", macOf(100+n)), storeSecrets(key), Admission{Now: storeNow})
			return err
		}, ErrStoreHeld)
		race(func(n int) error {
			key := "d" + string(rune('a'+n))
			_, err := store.Create(ctx, storeWindow(key, "default/d"+string(rune('a'+n)), "aa:aa:aa:aa:ff:ff"), storeSecrets(key), Admission{Now: storeNow})
			return err
		}, ErrStoreHeld)
	}
}

func macOf(n int) string {
	const hex = "0123456789abcdef"
	return "aa:aa:aa:aa:" + string([]byte{hex[n>>12&15], hex[n>>8&15], ':', hex[n>>4&15], hex[n&15]})
}

// A snapshot is the holder's own: changing it, or what was handed to the
// store, changes nothing the store keeps.
func TestStoreSnapshotsShareNothing(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryWindowStore()
	window := storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01")
	window.Kind, window.BurnIn = WindowKindBurnIn, &BurnInStatus{State: BurnInRunning, RunStartedAt: stamp(storeNow), Report: &BurnInVerdict{Result: "pass"}}
	window.Report = &ReceivedReport{BootID: "first"}
	secrets := storeSecrets("a")
	created, err := store.Create(ctx, window, secrets, Admission{Now: storeNow})
	if err != nil {
		t.Fatal(err)
	}
	spoil := func(w Window, s WindowSecrets) {
		w.MACs[0], w.Report.BootID, w.BurnIn.State, w.BurnIn.Report.Result = "spoiled", "spoiled", "spoiled", "spoiled"
		*w.BurnIn.RunStartedAt = time.Time{}
		s.Config[0] = 'X'
	}
	spoil(window, secrets)
	spoil(created, secrets)
	read, _ := store.Get(ctx, "a")
	kept, _ := store.Secrets(ctx, "a")
	spoil(read, kept)
	listed, _ := store.List(ctx, WindowSelector{})
	spoil(listed[0], kept)

	read, _ = store.Get(ctx, "a")
	kept, _ = store.Secrets(ctx, "a")
	if read.MACs[0] != "aa:aa:aa:aa:aa:01" || read.Report.BootID != "first" || read.BurnIn.State != BurnInRunning || read.BurnIn.Report.Result != "pass" || !read.BurnIn.RunStartedAt.Equal(storeNow) || string(kept.Config) != "config-a" {
		t.Fatalf("a snapshot reached the store: %+v %+v %q", read, read.BurnIn, kept.Config)
	}
}

// A window is found by its key and by each selector field, and a window
// keeps the hashes of its secrets after their plaintext is dropped.
func TestStoreFindsWindowsAndDropsSecrets(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryWindowStore()
	mustCreate(t, store, storeWindow("a", "default/one", "aa:aa:aa:aa:aa:01", "aa:aa:aa:aa:aa:02"))
	mustCreate(t, store, storeWindow("b", "default/two", "aa:aa:aa:aa:aa:03"))
	for name, test := range map[string]struct {
		selector WindowSelector
		want     []string
	}{
		"every window":       {WindowSelector{}, []string{"a", "b"}},
		"a boot secret":      {WindowSelector{BootSHA256: SecretSHA256("boot-b")}, []string{"b"}},
		"a capability":       {WindowSelector{CapabilitySHA256: SecretSHA256("capability-a")}, []string{"a"}},
		"a Device":           {WindowSelector{Device: "default/two"}, []string{"b"}},
		"a MAC":              {WindowSelector{MAC: "aa:aa:aa:aa:aa:02"}, []string{"a"}},
		"every field":        {WindowSelector{Device: "default/one", MAC: "aa:aa:aa:aa:aa:01", BootSHA256: SecretSHA256("boot-a")}, []string{"a"}},
		"fields that differ": {WindowSelector{Device: "default/one", MAC: "aa:aa:aa:aa:aa:03"}, nil},
		"an unknown secret":  {WindowSelector{BootSHA256: SecretSHA256("boot-c")}, nil},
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
	if _, err := store.Get(ctx, "c"); !errors.Is(err, ErrStoreNotFound) {
		t.Fatalf("an unknown key: %v", err)
	}
	if _, err := store.Secrets(ctx, "c"); !errors.Is(err, ErrStoreNotFound) {
		t.Fatalf("an unknown key's secrets: %v", err)
	}

	before, _ := store.Get(ctx, "a")
	for range 2 {
		if err := store.DropSecrets(ctx, "a", SecretBoot|SecretConfig); err != nil {
			t.Fatal(err)
		}
	}
	if kept, _ := store.Secrets(ctx, "a"); kept.Boot != "" || kept.Config != nil || kept.Capability != "capability-a" {
		t.Fatalf("after the boot secret and the config were dropped: %+v", kept)
	}
	after, _ := store.Get(ctx, "a")
	if after.BootSHA256 != before.BootSHA256 || after.Revision != before.Revision {
		t.Fatal("dropping plaintext changed the window")
	}
	if windows, _ := store.List(ctx, WindowSelector{BootSHA256: before.BootSHA256}); len(windows) != 1 {
		t.Fatal("a window lost its boot secret's hash with the secret")
	}
	if kept, _ := store.Secrets(ctx, "b"); kept.Boot != "boot-b" || string(kept.Config) != "config-b" {
		t.Fatalf("another window lost its secrets: %+v", kept)
	}
	if err := store.DropSecrets(ctx, "c", SecretAll); err != nil {
		t.Fatalf("dropping a missing window's secrets: %v", err)
	}
	if err := store.Delete(ctx, "c"); err != nil {
		t.Fatalf("deleting a missing window: %v", err)
	}
	if err := store.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Secrets(ctx, "a"); !errors.Is(err, ErrStoreNotFound) {
		t.Fatalf("a deleted window kept its secrets: %v", err)
	}
}

// contendedStore makes the first updates lose, as they would to another
// endpoint process that wrote the window first.
type contendedStore struct {
	WindowStore
	losses  atomic.Int32
	between func()
}

func (c *contendedStore) Update(ctx context.Context, window Window) (Window, error) {
	if c.losses.Add(-1) >= 0 {
		if c.between != nil {
			c.between()
		}
		return Window{}, ErrStoreConflict
	}
	return c.WindowStore.Update(ctx, window)
}

// A handler whose write loses reads the window again and decides again from
// what it then finds, so a lost race never writes over the winner.
func TestHandlersDecideAgainAfterALostWrite(t *testing.T) {
	store := &contendedStore{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)

	// The pin loses to another source: this one is an unknown path.
	store.losses.Store(1)
	store.between = func() {
		pinned, err := store.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		pinned.Source = otherSource
		if _, err := store.WindowStore.Update(t.Context(), pinned); err != nil {
			t.Fatal(err)
		}
	}
	if got := call(f.boot, http.MethodGet, BootSecretPath(f.secret(request)), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("the source that lost the pin was answered %d", got.code)
	}
	if status, _ := f.status(key); status.Source != otherSource.String() || status.Served.Loader {
		t.Fatalf("the lost pin changed the window: %+v", status)
	}
	store.between = nil

	// Writes that lose to an unrelated change are made again.
	store.losses.Store(3)
	if got := call(f.boot, http.MethodGet, BootSecretPath(f.secret(request)), otherSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("the pinned source's loader: %d", got.code)
	}
	if status, _ := f.status(key); !status.Served.Loader {
		t.Fatal("a served loader was not recorded after a lost write")
	}
	cap := f.capability(otherSource, installMACs[0])

	// The config's take loses to another take: this one finds it gone.
	store.losses.Store(1)
	store.between = func() {
		taken, _ := store.Get(t.Context(), key)
		taken.ConfigTaken = true
		if _, err := store.WindowStore.Update(t.Context(), taken); err != nil {
			t.Fatal(err)
		}
	}
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), otherSource, nil, false); got.code != http.StatusGone || got.body != "" {
		t.Fatalf("the take that lost was answered %d %q", got.code, got.body)
	}
	store.between = nil

	store.losses.Store(2)
	if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), otherSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("status after lost writes: %d", got.code)
	}
	store.losses.Store(2)
	if got := f.report(key, otherSource, installReport(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("report after lost writes: %d %s", got.code, got.body)
	}
	store.losses.Store(2)
	if code := f.close(key); code != http.StatusNoContent {
		t.Fatalf("close after lost writes: %d", code)
	}
	status, _ := f.status(key)
	if !status.Closed || status.Installer.State != InstallerWritten || status.Report == nil || status.Duplicates != 0 || status.Rejected != 0 {
		t.Fatalf("after lost writes: %+v", status)
	}
	if kept := f.kept(key); kept.Boot != "" || kept.Capability != "" || kept.Config != nil {
		t.Fatal("a closed window kept its secrets")
	}
}

// An open that loses the key to an identical open is answered from the
// winner's window, as a repeat is.
func TestOpenThatLosesTheKeyAnswersAsARepeat(t *testing.T) {
	store := &createRace{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	first := f.open(request)
	if first.code != http.StatusOK {
		t.Fatalf("open: %d %s", first.code, first.body)
	}
	key := WindowKey(request.Operation)
	winner, _ := store.Secrets(t.Context(), key)
	// The next Get misses the window, so the open goes on to create it and
	// loses to the window already there.
	store.miss.Store(1)
	again := f.open(request)
	if again.code != http.StatusOK || again.body != first.body {
		t.Fatalf("the open that lost the key: %d %s", again.code, again.body)
	}
	if kept, _ := store.Secrets(t.Context(), key); kept.Boot != winner.Boot || kept.Capability != winner.Capability {
		t.Fatal("the open that lost the key replaced the winner's secrets")
	}
}

type createRace struct {
	WindowStore
	miss atomic.Int32
}

func (c *createRace) Get(ctx context.Context, key string) (Window, error) {
	if c.miss.Add(-1) >= 0 {
		return Window{}, ErrStoreNotFound
	}
	return c.WindowStore.Get(ctx, key)
}

// A store that cannot answer is not a missing window: every window route
// answers 503, never the 404 or the 409 of a window that is gone.
func TestAStoreThatCannotAnswerIsNotAMissingWindow(t *testing.T) {
	store := &failingStore{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	f.pin(request, installSource)
	cap := f.capability(installSource, installMACs[0])
	store.failing.Store(true)
	for name, got := range map[string]int{
		"open":   f.open(request).code,
		"status": windowStatusCode(f, key),
		"close":  f.close(key),
		"loader": call(f.boot, http.MethodGet, BootSecretPath(f.secret(request)), installSource, nil, false).code,
		"next":   call(f.boot, http.MethodGet, NextPath(installMACs[0]), installSource, nil, false).code,
		"kernel": call(f.boot, http.MethodGet, WindowPath(cap, WindowKernel), installSource, nil, false).code,
		"config": call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false).code,
		"posted": call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(`{"state":"started"}`), false).code,
		"report": f.report(key, installSource, installReport(request.Operation)).code,
	} {
		if got != http.StatusServiceUnavailable {
			t.Errorf("%s with a failing store: %d", name, got)
		}
	}
	if live, done := f.server.drained(0); live != 0 || done {
		t.Fatalf("a failing store read as drained: %d live, done %v", live, done)
	}
	store.failing.Store(false)
	if status, code := f.status(key); code != http.StatusOK || status.Closed || status.Served.Config || status.Report != nil {
		t.Fatalf("a failing store changed the window: %d %+v", code, status)
	}
}

func windowStatusCode(f *installFixture, key string) int {
	_, code := f.status(key)
	return code
}

type failingStore struct {
	WindowStore
	failing atomic.Bool
}

var errStoreDown = errors.New("the store is down")

func (s *failingStore) Get(ctx context.Context, key string) (Window, error) {
	if s.failing.Load() {
		return Window{}, errStoreDown
	}
	return s.WindowStore.Get(ctx, key)
}

func (s *failingStore) List(ctx context.Context, selector WindowSelector) ([]Window, error) {
	if s.failing.Load() {
		return nil, errStoreDown
	}
	return s.WindowStore.List(ctx, selector)
}
