package siteapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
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
// at the stop's fence.
func TestAStopIsDeliveredOverTheSiteAPI(t *testing.T) {
	store := site.NewStore(nil)
	kind := &serving{sent: make(chan struct{})}
	results := site.NewResults(store)
	runner := &site.Runner{Begun: &site.ProcessBeginnings{}, Site: "site-example-a", Store: store, Results: results, Access: connected{}, Kinds: map[string]site.Kind{"DeviceManagementSession": kind}, Poll: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dispatcher := &Dispatcher{Runner: runner, Context: ctx}
	server := httptest.NewServer(Handler(dispatcher, store, results, custody.NetworkBootOnly, func() (string, error) { return token, nil }))
	defer server.Close()
	remote, err := NewClient(server.URL, func() (string, error) { return token, nil }, server.Client())
	if err != nil {
		t.Fatal(err)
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
