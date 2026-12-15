package hardwaretelemetryadmission

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var testBinding = Binding{ScopeID: "11111111-1111-1111-1111-111111111111", PhysicalUUID: "11111111-1111-1111-1111-111111111111", BMCOrigin: "https://unused.invalid", SPKISHA256: strings.Repeat("a", 64)}

func testStore(t *testing.T, state State, binding Binding) (*Store, string) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(directory, "test", []Enrollment{{Binding: binding, State: state}}); err != nil {
		t.Fatal(err)
	}
	store, err := Open(directory, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store, directory
}

func perform(store *Store, binding Binding, client *http.Client, endpoint string) error {
	request, _ := http.NewRequest(http.MethodGet, endpoint, nil)
	response, err := store.Do(binding, strings.Repeat("a", 64), client, request)
	if response != nil {
		response.Body.Close()
	}
	return err
}

func TestBlockedStatesSurviveRestart(t *testing.T) {
	for _, state := range []State{Denied, Unknown} {
		t.Run(string(state), func(t *testing.T) {
			store, directory := testStore(t, state, testBinding)
			store.Close()
			store, err := Open(directory, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := perform(store, testBinding, http.DefaultClient, testBinding.BMCOrigin); err == nil {
				t.Fatal("blocked request admitted")
			}
		})
	}
}

func TestDenialAndUncertainBodyBlockRestart(t *testing.T) {
	for _, status := range []int{401, 403, 200} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				if status == 200 {
					writer.Header().Set("Content-Length", "100")
				}
				writer.WriteHeader(status)
			}))
			defer server.Close()
			binding := testBinding
			binding.BMCOrigin = server.URL
			store, directory := testStore(t, Allowed, binding)
			_ = perform(store, binding, server.Client(), server.URL)
			store.Close()
			store, err := Open(directory, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if perform(store, binding, server.Client(), server.URL) == nil || calls.Load() != 1 {
				t.Fatal("blocked state retried")
			}
		})
	}
}

func TestPersistenceBeforeEffectsAndUnknownCompletion(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(string(rune('0'+failAt)), func(t *testing.T) {
			var store *Store
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				if store.state.Records[testBinding.ScopeID].State != InFlight {
					t.Error("effect before admission")
				}
				writer.Write([]byte("{}"))
			}))
			defer server.Close()
			binding := testBinding
			binding.BMCOrigin = server.URL
			store, directory := testStore(t, Allowed, binding)
			persist := store.persist
			writes := 0
			store.persist = func(body []byte) error {
				writes++
				if writes == failAt {
					return errors.New("synthetic disk failure")
				}
				return persist(body)
			}
			if perform(store, binding, server.Client(), server.URL) == nil {
				t.Fatal("persistence failure accepted")
			}
			if requests.Load() != int32(failAt-1) {
				t.Fatal("unexpected effect count")
			}
			if failAt == 2 {
				store.Close()
				reopened, err := Open(directory, "test")
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				if perform(reopened, binding, server.Client(), server.URL) == nil || requests.Load() != 1 {
					t.Fatal("in-flight replayed after restart")
				}
			}
		})
	}
}

func TestPerDeviceConcurrency(t *testing.T) {
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/slow" {
			close(started)
			<-release
		}
		writer.Write([]byte("{}"))
	}))
	defer server.Close()
	other := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Write([]byte("{}"))
	}))
	defer other.Close()
	binding := testBinding
	binding.BMCOrigin = server.URL
	store, _ := testStore(t, Allowed, binding)
	second := Binding{ScopeID: "22222222-2222-2222-2222-222222222222", PhysicalUUID: "22222222-2222-2222-2222-222222222222", BMCOrigin: other.URL, SPKISHA256: strings.Repeat("b", 64)}
	store.state.Records[second.ScopeID] = record{Binding: second, State: Allowed, Revision: 1}
	if err := store.save(); err != nil {
		t.Fatal(err)
	}
	go func() { finished <- perform(store, binding, server.Client(), server.URL+"/slow") }()
	<-started
	sameErr := perform(store, binding, server.Client(), server.URL)
	otherErr := perform(store, second, other.Client(), other.URL)
	close(release)
	if err := <-finished; err != nil || sameErr == nil || otherErr != nil {
		t.Fatal("per-device serialization failed", err, sameErr, otherErr)
	}
}

type observedContext struct {
	context.Context
	checked chan struct{}
	once    sync.Once
}

func (observed *observedContext) Err() error {
	err := observed.Context.Err()
	observed.once.Do(func() { close(observed.checked) })
	return err
}

func TestCancellationWhileWaitingForAdmissionPreservesAllowed(t *testing.T) {
	var secondRequests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Write([]byte("{}"))
	}))
	defer server.Close()
	other := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		secondRequests.Add(1)
		writer.Write([]byte("{}"))
	}))
	defer other.Close()
	binding := testBinding
	binding.BMCOrigin = server.URL
	store, directory := testStore(t, Allowed, binding)
	second := Binding{ScopeID: "22222222-2222-2222-2222-222222222222", PhysicalUUID: "22222222-2222-2222-2222-222222222222", BMCOrigin: other.URL, SPKISHA256: strings.Repeat("b", 64)}
	store.state.Records[second.ScopeID] = record{Binding: second, State: Allowed, Revision: 1}
	if err := store.save(); err != nil {
		t.Fatal(err)
	}
	persist := store.persist
	started, release := make(chan struct{}), make(chan struct{})
	var firstWrite sync.Once
	store.persist = func(body []byte) error {
		firstWrite.Do(func() {
			close(started)
			<-release
		})
		return persist(body)
	}
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- perform(store, binding, server.Client(), server.URL) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := &observedContext{Context: ctx, checked: make(chan struct{})}
	request, err := http.NewRequestWithContext(observed, http.MethodGet, other.URL+"/second", nil)
	if err != nil {
		close(release)
		<-firstDone
		t.Fatal(err)
	}
	go func() {
		response, err := store.Do(second, strings.Repeat("a", 64), other.Client(), request)
		if response != nil {
			response.Body.Close()
		}
		secondDone <- err
	}()
	<-observed.checked
	cancel()
	close(release)
	firstErr, secondErr := <-firstDone, <-secondDone
	if firstErr != nil || secondErr == nil || secondRequests.Load() != 0 {
		t.Fatal("unexpected request results", firstErr, secondErr, secondRequests.Load())
	}
	if entry := store.state.Records[second.ScopeID]; entry.State != Allowed || entry.Revision != 1 {
		t.Fatalf("cancelled request changed admission: %+v", entry)
	}
	store.Close()
	reopened, err := Open(directory, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := perform(reopened, second, other.Client(), other.URL+"/second"); err != nil || secondRequests.Load() != 1 {
		t.Fatal("cancelled request blocked device after restart", err, secondRequests.Load())
	}
}

func TestMissingStateAndWrongBindingAreNotPermission(t *testing.T) {
	store, directory := testStore(t, Allowed, testBinding)
	if _, err := Open(directory, "test"); err == nil {
		t.Fatal("second executor obtained lock")
	}
	if perform(store, Binding{ScopeID: "missing", PhysicalUUID: testBinding.PhysicalUUID}, http.DefaultClient, "http://unused.invalid") == nil {
		t.Fatal("unknown binding admitted")
	}
	store.Close()
	if err := os.Remove(filepath.Join(directory, "state.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(directory, "test"); err == nil {
		t.Fatal("missing state admitted")
	}
}

func TestOriginAndPinMismatchPreservesAdmissionAcrossRestart(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writer.Write([]byte("{}"))
	}))
	defer server.Close()
	binding := testBinding
	binding.BMCOrigin = server.URL
	store, directory := testStore(t, Allowed, binding)
	before := store.state.Records[binding.ScopeID]
	for _, mutate := range []func(*Binding, *http.Request){
		func(selected *Binding, request *http.Request) { selected.BMCOrigin = "https://other.invalid" },
		func(selected *Binding, request *http.Request) { selected.SPKISHA256 = strings.Repeat("b", 64) },
		func(selected *Binding, request *http.Request) { selected.SPKISHA256 = "" },
		func(selected *Binding, request *http.Request) { request.URL.Host = "other.invalid" },
		func(selected *Binding, request *http.Request) { request.Host = "other.invalid" },
		func(selected *Binding, request *http.Request) { request.URL.Scheme = "http" },
	} {
		selected := binding
		request, _ := http.NewRequest(http.MethodGet, server.URL, nil)
		mutate(&selected, request)
		if response, err := store.Do(selected, strings.Repeat("a", 64), server.Client(), request); err == nil {
			response.Body.Close()
			t.Fatal("mismatched binding accepted")
		}
		if calls.Load() != 0 || store.state.Records[binding.ScopeID] != before {
			t.Fatal("rejection had effects")
		}
	}
	store.Close()
	reopened, err := Open(directory, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.state.Records[binding.ScopeID] != before || perform(reopened, binding, server.Client(), server.URL) != nil || calls.Load() != 1 {
		t.Fatal("binding or allowed state not preserved across restart")
	}
}

func TestEnrollmentRequiresUniqueOriginAndPin(t *testing.T) {
	for _, mutate := range []func(*Binding){
		func(binding *Binding) { binding.BMCOrigin = "" },
		func(binding *Binding) { binding.BMCOrigin = "http://bmc.invalid" },
		func(binding *Binding) { binding.BMCOrigin = "https://user:secret@bmc.invalid" },
		func(binding *Binding) { binding.BMCOrigin = "https://bmc.invalid/redfish/v1" },
		func(binding *Binding) { binding.BMCOrigin = "https://bmc.invalid?" },
		func(binding *Binding) { binding.SPKISHA256 = "" },
		func(binding *Binding) { binding.SPKISHA256 = "invalid" },
	} {
		binding := testBinding
		mutate(&binding)
		directory := t.TempDir()
		if err := os.Chmod(directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := Initialize(directory, "test", []Enrollment{{Binding: binding, State: Allowed}}); err == nil {
			t.Fatal("unbound enrollment accepted", binding)
		}
	}
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	second := testBinding
	second.ScopeID, second.PhysicalUUID = "22222222-2222-2222-2222-222222222222", "22222222-2222-2222-2222-222222222222"
	second.SPKISHA256 = strings.Repeat("b", 64)
	if err := Initialize(directory, "test", []Enrollment{{Binding: testBinding, State: Denied}, {Binding: second, State: Allowed}}); err == nil {
		t.Fatal("same origin enrolled under another UUID")
	}
	second.BMCOrigin, second.SPKISHA256 = "https://alias.invalid", testBinding.SPKISHA256
	if err := Initialize(directory, "test", []Enrollment{{Binding: testBinding, State: Denied}, {Binding: second, State: Allowed}}); err == nil {
		t.Fatal("denied BMC pin enrolled under an allowed alias UUID")
	}
	second.SPKISHA256 = strings.Repeat("b", 64)
	if err := Initialize(directory, "test", []Enrollment{{Binding: testBinding, State: Denied}, {Binding: second, State: Allowed}}); err != nil {
		t.Fatal("independent BMC enrollment rejected", err)
	}
}

func TestDuplicatePinsInSnapshotFailClosed(t *testing.T) {
	store, directory := testStore(t, Denied, testBinding)
	alias := testBinding
	alias.ScopeID, alias.PhysicalUUID = "22222222-2222-2222-2222-222222222222", "22222222-2222-2222-2222-222222222222"
	alias.BMCOrigin = "https://alias.invalid"
	store.state.Records[alias.ScopeID] = record{Binding: alias, State: Allowed, Revision: 1}
	if err := store.save(); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if reopened, err := Open(directory, "test"); err == nil {
		reopened.Close()
		t.Fatal("snapshot admitted duplicate pin under allowed alias UUID")
	}
}

func TestLegacyAndUnboundSnapshotsFailClosed(t *testing.T) {
	for _, mutate := range []func(*Store){
		func(store *Store) { store.state.Version = 1 },
		func(store *Store) {
			entry := store.state.Records[testBinding.ScopeID]
			entry.BMCOrigin = ""
			store.state.Records[testBinding.ScopeID] = entry
		},
		func(store *Store) {
			entry := store.state.Records[testBinding.ScopeID]
			entry.SPKISHA256 = ""
			store.state.Records[testBinding.ScopeID] = entry
		},
	} {
		store, directory := testStore(t, Denied, testBinding)
		mutate(store)
		if err := store.save(); err != nil {
			t.Fatal(err)
		}
		store.Close()
		if reopened, err := Open(directory, "test"); err == nil {
			reopened.Close()
			t.Fatal("legacy or unbound state accepted")
		}
		if err := Initialize(directory, "test", []Enrollment{{Binding: testBinding, State: Allowed}}); err == nil {
			t.Fatal("rejected state replaced by initialization")
		}
	}
}
