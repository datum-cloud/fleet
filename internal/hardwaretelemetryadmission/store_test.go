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

var testBinding = Binding{ScopeID: "11111111-1111-1111-1111-111111111111", PhysicalUUID: "11111111-1111-1111-1111-111111111111"}

func testStore(t *testing.T, state State) (*Store, string) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(directory, "test", []Enrollment{{Binding: testBinding, State: state}}); err != nil {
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
			store, directory := testStore(t, state)
			store.Close()
			store, err := Open(directory, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := perform(store, testBinding, http.DefaultClient, "http://unused.invalid"); err == nil {
				t.Fatal("blocked request admitted")
			}
		})
	}
}

func TestDenialAndUncertainBodyBlockRestart(t *testing.T) {
	for _, status := range []int{401, 403, 200} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				if status == 200 {
					writer.Header().Set("Content-Length", "100")
				}
				writer.WriteHeader(status)
			}))
			defer server.Close()
			store, directory := testStore(t, Allowed)
			_ = perform(store, testBinding, server.Client(), server.URL)
			store.Close()
			store, err := Open(directory, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if perform(store, testBinding, server.Client(), server.URL) == nil || calls.Load() != 1 {
				t.Fatal("blocked state retried")
			}
		})
	}
}

func TestPersistenceBeforeEffectsAndUnknownCompletion(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(string(rune('0'+failAt)), func(t *testing.T) {
			store, directory := testStore(t, Allowed)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				if store.state.Records[testBinding.ScopeID].State != InFlight {
					t.Error("effect before admission")
				}
				writer.Write([]byte("{}"))
			}))
			defer server.Close()
			persist := store.persist
			writes := 0
			store.persist = func(body []byte) error {
				writes++
				if writes == failAt {
					return errors.New("synthetic disk failure")
				}
				return persist(body)
			}
			if perform(store, testBinding, server.Client(), server.URL) == nil {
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
				if perform(reopened, testBinding, server.Client(), server.URL) == nil || requests.Load() != 1 {
					t.Fatal("in-flight replayed after restart")
				}
			}
		})
	}
}

func TestPerDeviceConcurrency(t *testing.T) {
	store, _ := testStore(t, Allowed)
	second := Binding{ScopeID: "22222222-2222-2222-2222-222222222222", PhysicalUUID: "22222222-2222-2222-2222-222222222222"}
	store.state.Records[second.ScopeID] = record{Binding: second, State: Allowed, Revision: 1}
	if err := store.save(); err != nil {
		t.Fatal(err)
	}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/slow" {
			close(started)
			<-release
		}
		writer.Write([]byte("{}"))
	}))
	defer server.Close()
	go func() { finished <- perform(store, testBinding, server.Client(), server.URL+"/slow") }()
	<-started
	sameErr := perform(store, testBinding, server.Client(), server.URL)
	otherErr := perform(store, second, server.Client(), server.URL)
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
	store, directory := testStore(t, Allowed)
	second := Binding{ScopeID: "22222222-2222-2222-2222-222222222222", PhysicalUUID: "22222222-2222-2222-2222-222222222222"}
	store.state.Records[second.ScopeID] = record{Binding: second, State: Allowed, Revision: 1}
	if err := store.save(); err != nil {
		t.Fatal(err)
	}
	var secondRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/second" {
			secondRequests.Add(1)
		}
		writer.Write([]byte("{}"))
	}))
	defer server.Close()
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
	go func() { firstDone <- perform(store, testBinding, server.Client(), server.URL) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := &observedContext{Context: ctx, checked: make(chan struct{})}
	request, err := http.NewRequestWithContext(observed, http.MethodGet, server.URL+"/second", nil)
	if err != nil {
		close(release)
		<-firstDone
		t.Fatal(err)
	}
	go func() {
		response, err := store.Do(second, strings.Repeat("a", 64), server.Client(), request)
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
	if err := perform(reopened, second, server.Client(), server.URL+"/second"); err != nil || secondRequests.Load() != 1 {
		t.Fatal("cancelled request blocked device after restart", err, secondRequests.Load())
	}
}

func TestMissingStateAndWrongBindingAreNotPermission(t *testing.T) {
	store, directory := testStore(t, Allowed)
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
