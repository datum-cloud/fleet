package hardwaretelemetryadmission

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// retryBMC answers with status, or drops the connection when it is 0, and
// counts what reaches it.
type retryBMC struct {
	status   atomic.Int32
	requests atomic.Int32
}

func newRetryBMC(t *testing.T, status int) (*retryBMC, *httptest.Server, Binding) {
	t.Helper()
	bmc := &retryBMC{}
	bmc.status.Store(int32(status))
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		bmc.requests.Add(1)
		if status := bmc.status.Load(); status != 0 {
			writer.WriteHeader(int(status))
			return
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(server.Close)
	binding := testBinding
	binding.BMCOrigin = server.URL
	return bmc, server, binding
}

func reopen(t *testing.T, store *Store, directory string) *Store {
	t.Helper()
	now := store.Now
	store.Close()
	opened, err := Open(directory, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	opened.Now = now
	return opened
}

func TestABlockedDeviceGetsOneTryPerWindow(t *testing.T) {
	for name, status := range map[string]int{"refused": http.StatusUnauthorized, "forbidden": http.StatusForbidden, "unanswered": 0} {
		for _, restart := range []bool{false, true} {
			t.Run(name+map[bool]string{true: " across restarts"}[restart], func(t *testing.T) {
				bmc, server, binding := newRetryBMC(t, status)
				store, directory := testStore(t, Allowed, binding)
				now := time.Unix(1000, 0)
				store.Now = func() time.Time { return now }
				try := func(step string, admitted bool) {
					t.Helper()
					if restart {
						store = reopen(t, store, directory)
					}
					before := bmc.requests.Load()
					_ = perform(store, binding, server.Client(), server.URL)
					if got := bmc.requests.Load() - before; got != map[bool]int32{true: 1}[admitted] {
						t.Fatalf("%s: %d requests reached the BMC", step, got)
					}
					want := Unknown
					if status != 0 {
						want = Denied
					}
					if got := store.state.Records[binding.ScopeID].State; got != want {
						t.Fatalf("%s: state %s, want %s", step, got, want)
					}
				}
				try("first", true)
				try("at once", false)
				now = now.Add(RetryAfter - time.Nanosecond)
				try("before the window ends", false)
				now = now.Add(time.Nanosecond)
				try("after it", true)
				try("again at once", false)
				now = now.Add(RetryAfter)
				bmc.status.Store(http.StatusOK)
				for range 3 {
					if err := perform(store, binding, server.Client(), server.URL); err != nil || store.state.Records[binding.ScopeID].State != Allowed {
						t.Fatal("an answer did not end the block", err)
					}
				}
			})
		}
	}
}

func TestAnOperatorsBlockNeverEndsByItself(t *testing.T) {
	for _, state := range []State{Denied, Unknown} {
		t.Run(string(state), func(t *testing.T) {
			bmc, server, binding := newRetryBMC(t, http.StatusOK)
			store, directory := testStore(t, state, binding)
			store.Now = func() time.Time { return time.Now().Add(1000 * RetryAfter) }
			for range 2 {
				if perform(store, binding, server.Client(), server.URL) == nil || bmc.requests.Load() != 0 {
					t.Fatal("an enrolled block was retried")
				}
				store = reopen(t, store, directory)
			}
		})
	}
}

// A process that dies after it sent a request leaves InFlight on disk.
func TestAnInterruptedRequestIsRetriedAfterTheWindow(t *testing.T) {
	bmc, server, binding := newRetryBMC(t, http.StatusOK)
	store, directory := testStore(t, Allowed, binding)
	now := time.Unix(1000, 0)
	store.Now = func() time.Time { return now }
	persist, writes := store.persist, 0
	store.persist = func(body []byte) error {
		if writes++; writes == 2 {
			return errors.New("synthetic crash")
		}
		return persist(body)
	}
	_ = perform(store, binding, server.Client(), server.URL)
	store = reopen(t, store, directory)
	if entry := store.state.Records[binding.ScopeID]; bmc.requests.Load() != 1 || entry.State != Unknown || entry.BlockedAt.IsZero() {
		t.Fatalf("setup: %d requests, %+v", bmc.requests.Load(), entry)
	}
	now = now.Add(RetryAfter - time.Nanosecond)
	if perform(store, binding, server.Client(), server.URL) == nil || bmc.requests.Load() != 1 {
		t.Fatal("an interrupted request was repeated inside the window")
	}
	now = now.Add(time.Nanosecond)
	if err := perform(store, binding, server.Client(), server.URL); err != nil || bmc.requests.Load() != 2 {
		t.Fatal("no retry after the window", err)
	}
}
