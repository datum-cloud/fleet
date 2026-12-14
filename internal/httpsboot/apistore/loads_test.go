package apistore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
)

type stubAPI struct {
	mu       sync.Mutex
	asked    map[string]int
	answer   func(kind, request string, n int, w http.ResponseWriter, r *http.Request)
	finished chan struct{}
}

func (a *stubAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind, request := "Secret", "list"
	if strings.HasSuffix(r.URL.Path, "/bootwindows") {
		kind = "BootWindow"
	}
	if r.URL.Query().Get("watch") == "true" {
		request = "watch"
		if r.URL.Query().Get("sendInitialEvents") == "true" {
			request = "load"
		}
	}
	a.mu.Lock()
	a.asked[kind+" "+request]++
	n := a.asked[kind+" "+request]
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	a.answer(kind, request, n, w, r)
}

func (a *stubAPI) count(what string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asked[what]
}

func (a *stubAPI) hang(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-a.finished:
	}
}

func stubObject(kind string, n int) string {
	version := "v1"
	if kind == "BootWindow" {
		version = "boot.fleet.datumapis.com/v1alpha1"
	}
	return fmt.Sprintf(`{"kind":%q,"apiVersion":%q,"metadata":{"name":"w%d","namespace":"boot-windows","uid":"u%d","resourceVersion":"%d","creationTimestamp":%q}}`, kind, version, n, n, n, time.Now().UTC().Format(time.RFC3339))
}

func stubList(w http.ResponseWriter, kind string) {
	version := "v1"
	if kind == "BootWindow" {
		version = "boot.fleet.datumapis.com/v1alpha1"
	}
	fmt.Fprintf(w, `{"kind":"%sList","apiVersion":%q,"metadata":{"resourceVersion":"9"},"items":[%s,%s]}`, kind, version, stubObject(kind, 1), stubObject(kind, 2))
}

func stubEvent(w http.ResponseWriter, event, object string) {
	fmt.Fprintf(w, `{"type":%q,"object":%s}`+"\n", event, object)
	w.(http.Flusher).Flush()
}

func (a *stubAPI) load(kind string, w http.ResponseWriter, r *http.Request) {
	stubEvent(w, "ADDED", stubObject(kind, 1))
	stubEvent(w, "ADDED", stubObject(kind, 2))
	stubEvent(w, "BOOKMARK", strings.Replace(stubObject(kind, 9), `"metadata":{`, `"metadata":{"annotations":{"k8s.io/initial-events-end":"true"},`, 1))
	a.hang(r)
}

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

func (l *logLines) with(parts ...string) (found []map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
next:
	for _, line := range l.lines {
		for _, part := range parts {
			if !strings.Contains(line, part) {
				continue next
			}
		}
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) == nil {
			found = append(found, fields)
		}
	}
	return found
}

func stubStore(t *testing.T, limit, longest time.Duration, answer func(a *stubAPI) func(kind, request string, n int, w http.ResponseWriter, r *http.Request)) (*Store, *stubAPI, *logLines) {
	t.Helper()
	api := &stubAPI{asked: map[string]int{}, finished: make(chan struct{})}
	api.answer = answer(api)
	server := httptest.NewServer(api)
	lines := &logLines{}
	store, err := New(&rest.Config{Host: server.URL}, Options{Namespace: "boot-windows", LoadTimeout: limit, MaxLoadTimeout: longest, Log: funcr.NewJSON(lines.add, funcr.Options{})})
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- store.Start(t.Context()) }()
	t.Cleanup(func() {
		if err := <-stopped; err != nil {
			t.Error(err)
		}
		close(api.finished)
		server.Close()
	})
	return store, api, lines
}

func wantBoth(t *testing.T, store *Store) {
	t.Helper()
	windows, _ := store.windows.all()
	secrets, _ := store.secrets.all()
	if len(windows) != 2 || len(secrets) != 2 {
		t.Fatalf("the store reads as loaded with %d of 2 windows and %d of 2 Secrets", len(windows), len(secrets))
	}
}

func TestALoadTheAPIServerNeverFinishesIsMadeAgain(t *testing.T) {
	const limit = 300 * time.Millisecond
	store, api, lines := stubStore(t, limit, limit*3/2, func(a *stubAPI) func(string, string, int, http.ResponseWriter, *http.Request) {
		return func(kind, request string, n int, w http.ResponseWriter, r *http.Request) {
			switch {
			case request == "load" && kind == "BootWindow":
				stubEvent(w, "ADDED", stubObject(kind, 1))
				a.hang(r)
			case request == "load":
				a.load(kind, w, r)
			case request == "list" && n == 1:
				a.hang(r)
			case request == "list":
				stubList(w, kind)
			default:
				w.(http.Flusher).Flush()
				a.hang(r)
			}
		}
	})
	eventually(t, "the first load to be under way", func() bool { return api.count("BootWindow load") == 1 && store.secrets.synced() })
	for api.count("BootWindow list") < 2 {
		if store.Synced() {
			t.Fatal("the store reads as loaded with a load that never finished")
		}
		time.Sleep(5 * time.Millisecond)
		if len(lines.with("not send every object in time")) > 3 {
			t.Fatal("the load was not made again")
		}
	}
	eventually(t, "the store to load its state", store.Synced)
	wantBoth(t, store)
	failed := lines.with("BootWindow", "did not send every object in time", "asked for again")
	if len(failed) < 2 || failed[0]["attempt"] != 1.0 || failed[0]["limit"] != "300ms" || failed[1]["attempt"] != 2.0 || failed[1]["limit"] != "450ms" {
		t.Fatalf("the log of the slow loads: %v", failed)
	}
	if done := lines.with("BootWindow", "after failed attempts"); len(done) != 1 || done[0]["failedAttempts"] != float64(len(failed)) {
		t.Fatalf("the log of the load that finished: %v", done)
	}
}

func TestALoadThatFailsSaysWhy(t *testing.T) {
	store, _, lines := stubStore(t, time.Minute, time.Minute, func(a *stubAPI) func(string, string, int, http.ResponseWriter, *http.Request) {
		return func(kind, request string, n int, w http.ResponseWriter, r *http.Request) {
			switch {
			case request == "load" && kind == "BootWindow":
				stubEvent(w, "ADDED", stubObject(kind, 1))
			case request == "load":
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"synthetic refusal","reason":"Forbidden","code":403}`)
			case request == "list":
				stubList(w, kind)
			default:
				w.(http.Flusher).Flush()
				a.hang(r)
			}
		}
	})
	eventually(t, "the store to load its state", store.Synced)
	wantBoth(t, store)
	if len(lines.with("Secret", "synthetic refusal", "asked for again")) != 1 || len(lines.with("BootWindow", "ended the answer before it had sent every object")) != 1 {
		t.Fatalf("the log of the loads that failed: %v", lines.with("asked for again"))
	}
}

func TestAWatchThatLoadedIsNotCutAtTheLoadLimit(t *testing.T) {
	const limit = 200 * time.Millisecond
	store, api, lines := stubStore(t, limit, limit*3/2, func(a *stubAPI) func(string, string, int, http.ResponseWriter, *http.Request) {
		return func(kind, request string, n int, w http.ResponseWriter, r *http.Request) { a.load(kind, w, r) }
	})
	eventually(t, "the store to load its state", store.Synced)
	wantBoth(t, store)
	time.Sleep(3 * limit)
	if n := api.count("BootWindow load"); n != 1 || len(lines.with("asked for again")) != 0 {
		t.Fatalf("the windows were loaded %d times: %v", n, lines.with("asked for again"))
	}
}

func TestTheLoadLimitGrowsToItsCapAndStartsAgain(t *testing.T) {
	lines := &logLines{}
	var hung atomic.Bool
	source := &toolscache.ListWatch{ListWithContextFunc: func(ctx context.Context, _ metav1.ListOptions) (runtime.Object, error) {
		if hung.Load() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &corev1.SecretList{}, nil
	}}
	l := &loads{kind: "Secret", source: source, first: 10 * time.Millisecond, longest: 30 * time.Millisecond, log: funcr.NewJSON(lines.add, funcr.Options{})}
	load := func(slow bool, times int) {
		t.Helper()
		hung.Store(slow)
		for range times {
			if _, err := l.list(t.Context(), metav1.ListOptions{}); (err != nil) != slow || (slow && !errors.Is(err, errLoadSlow)) {
				t.Fatalf("a load that hangs %t ended with %v", slow, err)
			}
		}
	}
	load(true, 4)
	load(false, 1)
	load(true, 2)
	var limits []any
	for _, line := range lines.with("asked for again") {
		limits = append(limits, line["limit"])
	}
	if want := []any{"10ms", "20ms", "30ms", "30ms", "10ms", "20ms"}; !slices.Equal(limits, want) {
		t.Fatalf("the limits were %v, want %v", limits, want)
	}
}
