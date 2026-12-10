package httpsboot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

// secretsStore answers the reads of a window's Secret as a store whose
// Secret is gone, cannot be read, or lost its capability does. Every other
// call goes to the store it wraps.
type secretsStore struct {
	WindowStore
	mode atomic.Int32
}

const (
	secretsKept int32 = iota
	secretsGone
	secretsUnreadable
	secretsWithoutCapability
)

var errSecretsUnreadable = errors.New("synthetic: the Secret could not be read")

func (s *secretsStore) Secrets(ctx context.Context, key string) (WindowSecrets, error) {
	switch s.mode.Load() {
	case secretsGone:
		return WindowSecrets{}, ErrStoreNotFound
	case secretsUnreadable:
		return WindowSecrets{}, errSecretsUnreadable
	}
	kept, err := s.WindowStore.Secrets(ctx, key)
	if s.mode.Load() == secretsWithoutCapability {
		kept.Capability = ""
	}
	return kept, err
}

// A boot route is decided from the window and from its Secret. The window
// alone never serves: with the Secret gone every boot route is an unknown
// path, and with the Secret unreadable every one is 503, which the loader,
// the script and the image ask again on. Neither changes the window, so it
// serves again once its Secret is read.
func TestABootRouteNeedsTheWindowsSecret(t *testing.T) {
	store := &secretsStore{WindowStore: NewMemoryWindowStore()}
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key, mac := WindowKey(request.Operation), request.MACs[0]
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	f.pin(request, installSource)
	capability := f.capability(installSource, mac)
	before, err := store.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	routes := []struct {
		name, method, path string
		body               []byte
	}{
		{"the loader", http.MethodGet, BootSecretPath(f.secret(request)), nil},
		{"the loader's size", http.MethodHead, BootSecretPath(f.secret(request)), nil},
		{"the script", http.MethodGet, NextPath(mac), nil},
		{"the kernel", http.MethodGet, WindowPath(capability, WindowKernel), nil},
		{"the initrd", http.MethodGet, WindowPath(capability, WindowInitrd), nil},
		{"the config", http.MethodGet, WindowPath(capability, WindowConfig), nil},
		{"the installer's status", http.MethodPost, WindowPath(capability, WindowStatusFile), []byte(`{"state":"started"}`)},
	}
	for _, c := range []struct {
		name string
		mode int32
		want int
	}{{"gone", secretsGone, http.StatusNotFound}, {"unreadable", secretsUnreadable, http.StatusServiceUnavailable}} {
		store.mode.Store(c.mode)
		for _, route := range routes {
			if got := call(f.boot, route.method, route.path, installSource, route.body, false); got.code != c.want {
				t.Fatalf("%s of a window whose Secret is %s was answered %d, want %d", route.name, c.name, got.code, c.want)
			}
		}
	}
	// A Secret that holds no capability has no script to render.
	store.mode.Store(secretsWithoutCapability)
	if got := call(f.boot, http.MethodGet, NextPath(mac), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("the script of a window whose Secret holds no capability was answered %d", got.code)
	}

	store.mode.Store(secretsKept)
	if after, err := store.Get(t.Context(), key); err != nil || after.Revision != before.Revision {
		t.Fatalf("a request that could not read the window's Secret wrote the window: %+v %v", after, err)
	}
	for _, route := range routes {
		want := http.StatusOK
		if route.method == http.MethodPost {
			want = http.StatusNoContent
		}
		if got := call(f.boot, route.method, route.path, installSource, route.body, false); got.code != want {
			t.Fatalf("%s was answered %d once the window's Secret was read again, want %d", route.name, got.code, want)
		}
	}
}

// The worker's window routes take only what they define. A close or a disk
// boot confirmation whose body does not decode, a key that is not a window
// key and an open whose report would end before its fetch are refused, and
// the window is left as it was.
func TestTheWorkersWindowRoutesRefuseWhatTheyDoNotDefine(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	before, err := f.server.installs.store.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := json.Marshal(DiskBootConfirmation{Operation: request.Operation, Fence: request.Fence, BootSecretSHA256: before.BootSHA256})
	unknownField := []byte(`{"operation":"` + request.Operation + `","fence":3,"bootSecretSHA256":"` + before.BootSHA256 + `","process":"example"}`)
	closeOwned := EvidenceWindowPath(key) + closeOwnedSuffix
	diskBoot := EvidenceWindowPath(key) + EvidenceDiskBootSuffix
	for name, c := range map[string]struct {
		method, path string
		body         []byte
		want         int
	}{
		"a close by its owner that is not JSON":                {http.MethodPost, closeOwned, []byte(`not JSON`), http.StatusBadRequest},
		"a close by its owner with a field nobody defined":     {http.MethodPost, closeOwned, unknownField, http.StatusBadRequest},
		"a close by its owner followed by more":                {http.MethodPost, closeOwned, append(append([]byte{}, owner...), owner...), http.StatusBadRequest},
		"a disk boot confirmation that is not JSON":            {http.MethodPost, diskBoot, []byte(`not JSON`), http.StatusBadRequest},
		"a disk boot confirmation with a field nobody defined": {http.MethodPost, diskBoot, unknownField, http.StatusBadRequest},
		"a read of a key that is not a window key":             {http.MethodGet, EvidenceWindowsPrefix + "Not-A-Key", nil, http.StatusNotFound},
		"a close of a key that is not a window key":            {http.MethodPost, EvidenceWindowsPrefix + "Not-A-Key" + EvidenceWindowCloseSuffix, nil, http.StatusNotFound},
		"a delete of the window":                               {http.MethodDelete, EvidenceWindowPath(key), nil, http.StatusNotFound},
	} {
		if got := call(f.evidence, c.method, c.path, workerSource, c.body, true); got.code != c.want {
			t.Fatalf("%s was answered %d %q, want %d", name, got.code, got.body, c.want)
		}
	}
	backwards := f.request("deviceinstallation.second-example.1", "default/server-two", "02:00:00:00:00:21")
	backwards.ReportExpires = backwards.FetchExpires.Add(-1)
	if got := f.open(backwards); got.code/100 != 4 {
		t.Fatalf("an open whose report ends before its fetch was answered %d %q", got.code, got.body)
	}
	// The request's own validation refuses that open before its lifetime is
	// looked at. The lifetime check refuses it as well, on its own.
	if err := lifetime(backwards, f.clock.Now()); err == nil || err.Error() != "the window's report ends before its fetch" {
		t.Fatalf("the lifetime of an open whose report ends before its fetch: %v", err)
	}
	if err := lifetime(request, f.clock.Now()); err != nil {
		t.Fatalf("the lifetime of the open that was accepted: %v", err)
	}
	if windows := f.windows(); len(windows) != 1 || windows[0].Revision != before.Revision || windows[0].Closed {
		t.Fatalf("a refused request changed the windows: %+v", windows)
	}
}
