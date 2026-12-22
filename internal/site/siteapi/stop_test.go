package siteapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// connected admits every assignment with a connection to the BMC.
type connected struct{}

func (connected) Prepare(context.Context, site.Assignment) (any, *custody.Refusal) {
	return "bmc", nil
}

// serving sends one command, then serves until it is stopped. A stop
// observes the command and proves it.
type serving struct {
	sent     chan struct{}
	stopped  atomic.Int32
	observed atomic.Int32
}

func (*serving) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (k *serving) Run(ctx context.Context, work *site.Work) (any, error) {
	err := work.Step(ctx, site.Step{Name: "command-1", Payload: map[string]string{"command": "On"}, Send: func(ctx context.Context) error {
		close(k.sent)
		<-ctx.Done()
		return context.Cause(ctx)
	}})
	k.stopped.Add(1)
	return nil, err
}

func (k *serving) ObserveStep(context.Context, *site.Work, string, json.RawMessage) (bool, error) {
	k.observed.Add(1)
	return true, nil
}

func (k *serving) Stopped(_ *site.Work, steps []site.SettledStep) (any, error) {
	evidence := ops.SessionEvidence{}
	for _, step := range steps {
		evidence.Commands = append(evidence.Commands, ops.SessionCommandEvidence{Command: ops.SessionPowerOn, Proven: step.Proven})
	}
	return evidence, nil
}

// TestAStopIsDeliveredOverTheSiteAPI delivers a running session's stop as
// the Courier does: the site cancels the run and stores the stop's result
// at the stop's fence. It also reports the site's relay endpoint.
func TestAStopIsDeliveredOverTheSiteAPI(t *testing.T) {
	store := site.NewStore(nil)
	kind := &serving{sent: make(chan struct{})}
	results := site.NewResults(store)
	runner := &site.Runner{Begun: &site.ProcessBeginnings{}, Site: "site-example-a", Store: store, Results: results, Access: connected{}, Kinds: map[string]site.Kind{"DeviceManagementSession": kind}, Poll: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dispatcher := &Dispatcher{Runner: runner, Context: ctx}
	server := httptest.NewServer(Handler(dispatcher, store, results, custody.NetworkBootOnly, "https://relay.site-example-a.example.com", func() (string, error) { return token, nil }))
	defer server.Close()
	remote, err := NewClient(server.URL, func() (string, error) { return token, nil }, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if response, err := server.Client().Get(server.URL + "/v1/relay-endpoint"); err != nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("an unauthenticated relay endpoint = %v, %v", response, err)
	}
	if endpoint, reported, err := remote.RelayEndpoint(ctx, device); err != nil || !reported || endpoint != "https://relay.site-example-a.example.com" {
		t.Fatalf("relay endpoint = %q, %v, %v", endpoint, reported, err)
	}

	run := assignment(t)
	run.Operation = ops.OperationReference{Kind: "DeviceManagementSession", Name: "alloc-example-session-1"}
	run.Deadline = run.AdmittedAt.Add(time.Hour)
	if err := remote.Deliver(ctx, run, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-kind.sent:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never sent its command")
	}
	stop := run
	stop.Fence = run.Fence + 1
	stop.Stop = &site.StopAssignment{RunFence: run.Fence}
	if err := remote.Deliver(ctx, stop, nil); err != nil {
		t.Fatal(err)
	}
	var stored *site.Stored
	deadline := time.Now().Add(10 * time.Second)
	for stored == nil {
		if time.Now().After(deadline) {
			t.Fatal("the stop stored no result")
		}
		time.Sleep(20 * time.Millisecond)
		held, err := remote.Results(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range held {
			if held[i].Result.Fence == stop.Fence {
				stored = &held[i]
			}
		}
	}
	dispatcher.Wait()
	if kind.stopped.Load() != 1 || kind.observed.Load() != 1 {
		t.Fatalf("stopped %d runs, observed %d steps", kind.stopped.Load(), kind.observed.Load())
	}
	if stored.Result.Phase != ops.PhaseSucceeded || stored.Result.Reason != custody.ReasonStopped {
		t.Fatalf("the stop's result = %+v", stored.Result)
	}
	if report, reported, err := remote.Fence(ctx, device); err != nil || !reported || report.Seen != stop.Fence {
		t.Fatalf("fence = %+v, %v, %v", report, reported, err)
	}
}

// TestASiteWithoutARelayReportsNone reports no endpoint, and the client
// refuses an endpoint that is not a plain HTTPS origin.
func TestASiteWithoutARelayReportsNone(t *testing.T) {
	for relay, want := range map[string]struct {
		reported bool
		fails    bool
	}{"": {}, "http://relay.example.com": {fails: true}, "https://relay.example.com/path": {fails: true}} {
		server := httptest.NewServer(Handler(&Dispatcher{}, site.NewStore(nil), nil, custody.NetworkBootOnly, relay, func() (string, error) { return token, nil }))
		remote, err := NewClient(server.URL, func() (string, error) { return token, nil }, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		endpoint, reported, err := remote.RelayEndpoint(context.Background(), device)
		if endpoint != "" || reported != want.reported || (err != nil) != want.fails {
			t.Errorf("%q: %q, %v, %v", relay, endpoint, reported, err)
		}
		server.Close()
	}
}

// erasing is a release wipe worker that says what it erases, and that it
// hands the drives to the installer.
type erasing struct{ serving }

func (*erasing) WipeCapability() custody.WipeCapability {
	erases := site.OverwriteWipe.Clone()
	erases.Installer = true
	erases.CanaryMethods = []ops.CleaningMethod{ops.MethodBlockErase}
	return erases
}

// TestASiteSaysWhatItsReleaseWipeErases reports what its runner's worker
// erases, and a site built before the report, which answers 404, erases
// nothing.
func TestASiteSaysWhatItsReleaseWipeErases(t *testing.T) {
	for name, test := range map[string]struct {
		kinds map[string]site.Kind
		want  bool
	}{
		"a site with a release wipe worker":         {map[string]site.Kind{site.KindReleaseWipe: &erasing{}}, true},
		"a worker that does not say what it erases": {map[string]site.Kind{site.KindReleaseWipe: &serving{}}, false},
		"a site with none":                          {map[string]site.Kind{"DeviceManagementSession": &serving{}}, false},
	} {
		dispatcher := &Dispatcher{Runner: &site.Runner{Kinds: test.kinds}}
		server := httptest.NewServer(Handler(dispatcher, site.NewStore(nil), nil, custody.NetworkBootOnly, "", func() (string, error) { return token, nil }))
		remote, err := NewClient(server.URL, func() (string, error) { return token, nil }, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		if erases, err := remote.ReleaseWipe(context.Background(), device); err != nil || erases.Wipes() != test.want || (test.want && (erases.MaxDrives != site.OverwriteWipe.MaxDrives || !erases.Installer ||
			!slices.Equal(erases.CanaryMethods, []ops.CleaningMethod{ops.MethodBlockErase}))) {
			t.Errorf("%s: %+v, %v", name, erases, err)
		}
		server.Close()
	}
	for status, wantErr := range map[int]bool{http.StatusNotFound: false, http.StatusInternalServerError: true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "refused", status) }))
		remote, err := NewClient(server.URL, func() (string, error) { return token, nil }, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		if erases, err := remote.ReleaseWipe(context.Background(), device); erases.Wipes() || (err != nil) != wantErr {
			t.Errorf("status %d: %+v, %v", status, erases, err)
		}
		server.Close()
	}
}

// TestASiteBuiltBeforeTheRelayEndpointReportsNone reads a site that answers
// 404 for the endpoint, as a site built before it existed does, and still
// treats another refusal as an error.
func TestASiteBuiltBeforeTheRelayEndpointReportsNone(t *testing.T) {
	for status, wantErr := range map[int]bool{http.StatusNotFound: false, http.StatusInternalServerError: true, http.StatusUnauthorized: true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "refused", status) }))
		remote, err := NewClient(server.URL, func() (string, error) { return token, nil }, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		endpoint, reported, err := remote.RelayEndpoint(context.Background(), device)
		if endpoint != "" || reported || (err != nil) != wantErr {
			t.Errorf("status %d: %q, %v, %v", status, endpoint, reported, err)
		}
		server.Close()
	}
}
