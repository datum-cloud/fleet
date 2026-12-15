package httpsboot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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

	// The config's take loses to another take, which the installer then
	// began with: this one finds it gone.
	store.losses.Store(1)
	store.between = func() {
		taken, _ := store.Get(t.Context(), key)
		taken.ConfigTaken, taken.Installer.State = true, InstallerStarted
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

func (c *createRace) Fresh(ctx context.Context, key string, since time.Time) (Window, error) {
	if c.miss.Add(-1) >= 0 {
		return Window{}, ErrStoreNotFound
	}
	return c.WindowStore.Fresh(ctx, key, since)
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

// A store that has not loaded its state is the store that cannot answer.
var errStoreDown = fmt.Errorf("the store is down: %w", ErrStoreNotSynced)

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

// A change that keeps losing is given up after a bounded number of writes
// and answered 503: the handler never spins on a store that always
// conflicts.
func TestAChangeThatKeepsLosingIsGivenUp(t *testing.T) {
	store := &contendedStore{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)

	var updates atomic.Int32
	store.between = func() { updates.Add(1) }
	store.losses.Store(1 << 20)
	if got := f.fetchLoader(request, installSource); got.code != http.StatusServiceUnavailable {
		t.Fatalf("a pin that always loses was answered %d", got.code)
	}
	// It is decided from the store's cache and then from a fresh read.
	if got := updates.Load(); got != 2*changeAttempts {
		t.Fatalf("a change that always loses wrote %d times, want %d", got, 2*changeAttempts)
	}
	if code := f.close(key); code != http.StatusServiceUnavailable {
		t.Fatalf("a close that always loses was answered %d", code)
	}
	store.losses.Store(0)
	if status, _ := f.status(key); status.Source != "" || status.Closed {
		t.Fatalf("a change that was given up changed the window: %+v", status)
	}

	// A request whose context has ended writes nothing more.
	updates.Store(0)
	store.losses.Store(1 << 20)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.server.installs.change(ctx, key, func(w *Window) bool { w.Closed = true; return true }); !errors.Is(err, context.Canceled) {
		t.Fatalf("a change under an ended context: %v", err)
	}
	if updates.Load() != 0 {
		t.Fatal("a change under an ended context wrote")
	}
	if _, err := f.server.installs.change(t.Context(), key, func(w *Window) bool { w.Closed = true; return true }); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("a change that always loses: %v", err)
	}
}

// An open whose key is taken by a window it can never read is given up too.
func TestAnOpenThatNeverSeesTheWinnerIsGivenUp(t *testing.T) {
	store := &createRace{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	if got := f.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d %s", got.code, got.body)
	}
	store.miss.Store(1 << 20)
	if got := f.open(request); got.code != http.StatusServiceUnavailable {
		t.Fatalf("an open that never reads the window holding its key was answered %d", got.code)
	}
}

// dropFailing fails the drop of a window's plaintext, and counts the drops
// that reach the store.
type dropFailing struct {
	WindowStore
	failing atomic.Bool
	drops   atomic.Int32
}

func (s *dropFailing) DropSecrets(ctx context.Context, key, bootSHA256 string, parts SecretParts) error {
	if s.failing.Load() {
		return errStoreDown
	}
	s.drops.Add(1)
	return s.WindowStore.DropSecrets(ctx, key, bootSHA256, parts)
}

// A close records the close before it drops the plaintext. When the drop
// fails the close is answered 503 and the window is closed all the same; the
// repeat of the close finishes the drop.
func TestACloseWhoseDropFailsIsFinishedByItsRepeat(t *testing.T) {
	store := &dropFailing{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)

	store.failing.Store(true)
	if code := f.close(key); code != http.StatusServiceUnavailable {
		t.Fatalf("a close whose drop failed was answered %d", code)
	}
	closed, err := store.Get(t.Context(), key)
	if err != nil || !closed.Closed {
		t.Fatalf("a close whose drop failed did not record the close: %+v %v", closed, err)
	}
	if kept, _ := store.Secrets(t.Context(), key); kept.Boot == "" || kept.Capability == "" {
		t.Fatal("the failing drop dropped the plaintext, so the test proves nothing")
	}
	if strings.Count(f.events.String(), `"event":"window-closed"`) != 1 {
		t.Fatalf("the close was recorded and emitted %d times", strings.Count(f.events.String(), `"event":"window-closed"`))
	}
	store.failing.Store(false)
	if code := f.close(key); code != http.StatusNoContent {
		t.Fatalf("the repeat of the close was answered %d", code)
	}
	if kept, _ := store.Secrets(t.Context(), key); kept.Boot != "" || kept.Capability != "" || kept.Config != nil {
		t.Fatalf("the repeat of the close left plaintext: %+v", kept)
	}
	if again, _ := store.Get(t.Context(), key); again.Revision != closed.Revision || !again.ClosedAt.Equal(closed.ClosedAt) {
		t.Fatal("the repeat of the close wrote the window again")
	}
	if strings.Count(f.events.String(), `"event":"window-closed"`) != 1 {
		t.Fatal("the repeat of the close emitted the close again")
	}
}

// staleConfig answers the read before the config's take from an old
// snapshot, as a cache that lags another endpoint process does.
type staleConfig struct {
	WindowStore
	stale atomic.Pointer[[]Window]
}

func (s *staleConfig) List(ctx context.Context, selector WindowSelector) ([]Window, error) {
	if old := s.stale.Load(); old != nil && selector.CapabilitySHA256 != "" {
		return *old, nil
	}
	return s.WindowStore.List(ctx, selector)
}

// Whether a config is spent (410) is read from the snapshot its take was
// decided against. A stale read made before the take says the config is
// free; the answer is still 410, and a config whose installer has begun is
// not served again.
func TestConfigGoneIsDecidedByTheTake(t *testing.T) {
	store := &staleConfig{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	f.pin(request, installSource)
	cap := f.capability(installSource, installMACs[0])
	before, err := store.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("the first take: %d", got.code)
	}
	// The installer's first status drops the plaintext, and the read before
	// the take is stale: it shows a config nobody took.
	if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(`{"state":"started"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's first status: %d", got.code)
	}
	if kept := f.kept(key); kept.Config != nil {
		t.Fatal("a config the installer began with is still kept")
	}
	store.stale.Store(&[]Window{before})
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false); got.code != http.StatusGone || got.body != "" {
		t.Fatalf("a spent config read through a stale snapshot was answered %d %q", got.code, got.body)
	}
	store.stale.Store(nil)

	// A config nobody took that is no longer kept is an unknown path, and
	// asking for it does not spend it.
	second := f.request("deviceinstallation.second-example.1", "default/server-two", "02:00:00:00:00:21")
	secondKey := WindowKey(second.Operation)
	f.open(second)
	f.pin(second, otherSource)
	secondCap := f.capability(otherSource, "02:00:00:00:00:21")
	opened, _ := store.Get(t.Context(), secondKey)
	if err := store.DropSecrets(t.Context(), secondKey, opened.BootSHA256, SecretConfig); err != nil {
		t.Fatal(err)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(secondCap, WindowConfig), otherSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("a config that was dropped untaken was answered %d", got.code)
	}
	if after, _ := store.Get(t.Context(), secondKey); after.ConfigTaken {
		t.Fatal("a config that was not there to take was marked taken")
	}
}

// A window records the digest of the boot image it was opened for, and a
// process that serves another image refuses the window with 503 instead of
// serving it.
func TestAProcessWithAnotherImageRefusesTheWindow(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	f.open(request)
	found, err := f.server.installs.store.Get(t.Context(), WindowKey(request.Operation))
	if err != nil {
		t.Fatal(err)
	}
	if found.ImageDigest != f.digest {
		t.Fatalf("the window records image %q, the endpoint serves %q", found.ImageDigest, f.digest)
	}
	answer := func(w Window) (int, bool) {
		recorder := httptest.NewRecorder()
		_, refused := f.server.installs.refuseOtherImage(recorder, installSource, w)
		return recorder.Code, refused
	}
	if code, refused := answer(found); refused || code != http.StatusOK {
		t.Fatalf("the process that opened the window refused it: %d", code)
	}
	for name, change := range map[string]func(*Window){
		"another installer":            func(w *Window) { w.ImageDigest = contractDigest },
		"no recorded image":            func(w *Window) { w.ImageDigest = "" },
		"a burn-in image it lacks":     func(w *Window) { w.Kind = WindowKindBurnIn },
		"a kind the process knows not": func(w *Window) { w.Kind, w.ImageDigest = WindowKindBurnIn, "" },
	} {
		other := found.Clone()
		change(&other)
		if code, refused := answer(other); !refused || code != http.StatusServiceUnavailable {
			t.Errorf("%s: refused %v with %d, want 503", name, refused, code)
		}
	}
}
