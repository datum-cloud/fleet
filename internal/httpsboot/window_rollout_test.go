package httpsboot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// laggingStore answers Get and List from a snapshot taken when it was last
// frozen, as the cache of an endpoint process that has not yet seen another
// process's writes does. Fresh, FreshList and every write reach the store.
type laggingStore struct {
	WindowStore
	mu     sync.Mutex
	frozen bool
	cache  []Window
}

// freeze stops the cache at what the store holds now.
func (s *laggingStore) freeze(t *testing.T) {
	t.Helper()
	windows, err := s.WindowStore.List(t.Context(), WindowSelector{})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.frozen, s.cache = true, windows
	s.mu.Unlock()
}

func (s *laggingStore) Get(ctx context.Context, key string) (Window, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.frozen {
		return s.WindowStore.Get(ctx, key)
	}
	for _, w := range s.cache {
		if w.Key == key {
			return w.Clone(), nil
		}
	}
	return Window{}, ErrStoreNotFound
}

func (s *laggingStore) List(ctx context.Context, selector WindowSelector) ([]Window, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.frozen {
		return s.WindowStore.List(ctx, selector)
	}
	var out []Window
	for _, w := range s.cache {
		if selector.Matches(w) {
			out = append(out, w.Clone())
		}
	}
	return out, nil
}

// twoProcesses is two endpoint processes over one store. The cache of
// behind lags: it holds what the store held when it was last frozen.
func twoProcesses(t *testing.T) (ahead, behind *installFixture, lag *laggingStore) {
	t.Helper()
	shared := NewMemoryWindowStore()
	lag = &laggingStore{WindowStore: shared}
	ahead = newInstallFixture(t, func(o *InstallOptions) { o.Store = shared })
	behind = newInstallFixture(t, func(o *InstallOptions) { o.Store, o.RootPEM = lag, []byte(ahead.root) })
	behind.secrets, behind.root = ahead.secrets, ahead.root
	return ahead, behind, lag
}

// A process whose cache has not seen a window another process opened still
// answers every request for it: a lookup that finds nothing is made again
// against a fresh read before anything is refused.
func TestAProcessThatHasNotSeenTheWindowAnswersForIt(t *testing.T) {
	ahead, behind, lag := twoProcesses(t)
	lag.freeze(t)
	request := ahead.defaultRequest()
	key := WindowKey(request.Operation)
	if got := ahead.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d %s", got.code, got.body)
	}
	secret := ahead.secret(request)

	if _, code := behind.status(key); code != http.StatusOK {
		t.Fatalf("the worker's read of a window this process has not seen: %d", code)
	}
	if got := behind.open(request); got.code != http.StatusOK || behind.secret(request) != secret {
		t.Fatalf("the repeat of the open at a process that has not seen the window: %d %s", got.code, got.body)
	}
	behind.pin(request, installSource)
	capability := behind.capability(installSource, installMACs[0])
	if got := call(behind.boot, http.MethodGet, WindowPath(capability, WindowKernel), installSource, nil, false); got.code != http.StatusOK || got.body != string(kernelBytes) {
		t.Fatalf("the kernel: %d", got.code)
	}
	if got := call(behind.boot, http.MethodGet, WindowPath(capability, WindowInitrd), installSource, nil, false); got.code != http.StatusOK || got.body != string(initrdBytes) {
		t.Fatalf("the initrd: %d", got.code)
	}
	if got := call(behind.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("the config: %d", got.code)
	}
	if got := call(behind.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's status: %d", got.code)
	}
	if got := behind.report(key, installSource, installReport(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("the report: %d %s", got.code, got.body)
	}
	if code := behind.close(key); code != http.StatusNoContent {
		t.Fatalf("the close: %d", code)
	}
	status, _ := ahead.status(key)
	if !status.Closed || status.Source != installSource.String() || status.Report == nil || status.Installer.State != InstallerWritten ||
		!status.Served.Loader || !status.Served.Script || !status.Served.Vmlinuz || !status.Served.Initrd || !status.Served.Config {
		t.Fatalf("the window after a process that never saw it served it: %+v", status)
	}
}

// A process whose cache holds an older state of a window decides nothing
// from it that it would refuse or that the store would not accept: each
// request is decided again from a fresh read.
func TestAProcessWithAnOlderWindowDecidesFromAFreshRead(t *testing.T) {
	ahead, behind, lag := twoProcesses(t)
	request := ahead.defaultRequest()
	request.RequireDiskBoot = true
	key := WindowKey(request.Operation)
	ahead.open(request)
	// The cache stops before the server boots.
	lag.freeze(t)
	ahead.pin(request, installSource)

	// The cache shows a window nobody is pinned to: the loader would pin it
	// again and the script would be refused.
	if got := behind.fetchLoader(request, otherSource); got.code != http.StatusNotFound {
		t.Fatalf("a second source was answered %d by a process that had not seen the pin", got.code)
	}
	capability := behind.capability(installSource, installMACs[0])
	if got := call(behind.boot, http.MethodGet, WindowPath(capability, WindowKernel), installSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("the kernel from a process that had not seen the pin: %d", got.code)
	}

	// The config was taken and the installer began at the other process.
	// The cache shows a config nobody took.
	if got := call(ahead.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("the config: %d", got.code)
	}
	if got := call(ahead.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"started"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's first status: %d", got.code)
	}
	if got := call(behind.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); got.code != http.StatusGone || got.body != "" {
		t.Fatalf("a spent config was answered %d by a process that had not seen its take", got.code)
	}

	// The installer's last status is written over a snapshot the store no
	// longer holds.
	if got := call(behind.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's status at a process with an older window: %d", got.code)
	}
	// The cache shows an installer that has not written, which a
	// confirmation is refused for, and a report that is too early.
	opened, _ := ahead.status(key)
	confirmation, _ := json.Marshal(DiskBootConfirmation{Operation: opened.Operation, Fence: opened.Fence, BootSecretSHA256: opened.BootSecretSHA256})
	confirm := EvidenceWindowPath(key) + EvidenceDiskBootSuffix
	if got := call(behind.evidence, http.MethodPost, confirm, workerSource, confirmation, true); got.code != http.StatusNoContent {
		t.Fatalf("the disk boot confirmation at a process with an older window: %d %s", got.code, got.body)
	}
	if got := behind.report(key, installSource, installReport(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("the report at a process with an older window: %d %s", got.code, got.body)
	}
	if got := call(behind.evidence, http.MethodPost, EvidenceWindowPath(key)+closeOwnedSuffix, workerSource, confirmation, true); got.code != http.StatusNoContent {
		t.Fatalf("the owner's close at a process with an older window: %d %s", got.code, got.body)
	}
	status, _ := ahead.status(key)
	if !status.Closed || status.ReportPhase != ReportPhaseDiskBoot || status.Report == nil || status.Installer.State != InstallerWritten || status.Rejected != 0 {
		t.Fatalf("the window after a process with an older copy served it: %+v", status)
	}
}

// The worker sends a call again when its answer was lost. The endpoint
// answers the repeat as it answered the first, and applies the call once.
func TestTheWorkersCallsAreAppliedOnce(t *testing.T) {
	updates := &countedStore{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = updates })
	closed := func() int { return strings.Count(f.events.String(), `"event":"window-closed"`) }

	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	for range 3 {
		if code := f.close(key); code != http.StatusNoContent {
			t.Fatalf("a close: %d", code)
		}
	}
	if closed() != 1 {
		t.Fatalf("three closes of one window emitted %d close events:\n%s", closed(), f.events)
	}

	owned := f.request("deviceinstallation.second-example.1", "default/server-two", "02:00:00:00:00:21")
	owned.RequireDiskBoot = true
	ownedKey := WindowKey(owned.Operation)
	f.open(owned)
	f.pin(owned, otherSource)
	capability := f.capability(otherSource, owned.MACs[0])
	if got := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), otherSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's status: %d", got.code)
	}
	opened, _ := f.status(ownedKey)
	confirmation, _ := json.Marshal(DiskBootConfirmation{Operation: opened.Operation, Fence: opened.Fence, BootSecretSHA256: opened.BootSecretSHA256})
	before := updates.updates.Load()
	for range 3 {
		if got := call(f.evidence, http.MethodPost, EvidenceWindowPath(ownedKey)+EvidenceDiskBootSuffix, workerSource, confirmation, true); got.code != http.StatusNoContent {
			t.Fatalf("a disk boot confirmation: %d %s", got.code, got.body)
		}
	}
	if wrote := updates.updates.Load() - before; wrote != 1 {
		t.Fatalf("three confirmations wrote the window %d times", wrote)
	}
	for range 3 {
		if got := call(f.evidence, http.MethodPost, EvidenceWindowPath(ownedKey)+closeOwnedSuffix, workerSource, confirmation, true); got.code != http.StatusNoContent {
			t.Fatalf("an owner's close: %d %s", got.code, got.body)
		}
	}
	if closed() != 2 {
		t.Fatalf("three owner's closes of one window emitted %d close events in all:\n%s", closed()-1, f.events)
	}
}

// countedStore counts the updates that reach the store.
type countedStore struct {
	WindowStore
	updates atomic.Int32
}

func (c *countedStore) Update(ctx context.Context, window Window) (Window, error) {
	c.updates.Add(1)
	return c.WindowStore.Update(ctx, window)
}

// lostAnswers applies the next updates and answers them with an error, as
// an API server whose answer did not arrive does.
type lostAnswers struct {
	WindowStore
	lose atomic.Int32
}

var errAnswerLost = errors.New("the store's answer was lost")

func (l *lostAnswers) Update(ctx context.Context, window Window) (Window, error) {
	stored, err := l.WindowStore.Update(ctx, window)
	if err == nil && l.lose.Add(-1) >= 0 {
		return Window{}, errAnswerLost
	}
	return stored, err
}

// The config's take is a write. When the write lands and its answer is
// lost, the handler cannot tell whether the config is taken, so it reads
// the window again and serves the config to the capability's holder: a lost
// answer never costs the install its config. Nobody else is served it, and
// once the installer has begun the config is gone.
func TestAConfigWhoseTakeLostItsAnswerIsStillServed(t *testing.T) {
	store := &lostAnswers{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	f.pin(request, installSource)
	capability := f.capability(installSource, installMACs[0])
	config := WindowPath(capability, WindowConfig)

	store.lose.Store(1)
	first := call(f.boot, http.MethodGet, config, installSource, nil, false)
	if first.code != http.StatusOK || !strings.Contains(first.body, reportToken(request.Operation)) {
		t.Fatalf("a config whose take lost its answer was answered %d", first.code)
	}
	if store.lose.Load() >= 0 {
		t.Fatal("the take did not reach the store")
	}
	if status, _ := f.status(key); !status.Served.Config {
		t.Fatalf("the take is not in the window: %+v", status)
	}

	// The answer to the installer is lost too, and it asks again.
	if got := call(f.boot, http.MethodGet, config, installSource, nil, false); got.code != http.StatusOK || got.body != first.body {
		t.Fatalf("the config asked for again before the installer began: %d", got.code)
	}
	// Only the pinned source holds the capability.
	if got := call(f.boot, http.MethodGet, config, otherSource, nil, false); got.code != http.StatusNotFound || got.body == first.body {
		t.Fatalf("another source was answered %d for the config", got.code)
	}
	if got := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"started"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's first status: %d", got.code)
	}
	if got := call(f.boot, http.MethodGet, config, installSource, nil, false); got.code != http.StatusGone || got.body != "" {
		t.Fatalf("the config after the installer began: %d %q", got.code, got.body)
	}
	if kept := f.kept(key); kept.Config != nil {
		t.Fatal("the config's plaintext outlived the installer's first status")
	}
}
