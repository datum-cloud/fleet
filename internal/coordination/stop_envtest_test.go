package coordination

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// serving sends one command and then serves until it is stopped, as a
// management session's gateway does. A stop observes the command.
type serving struct {
	held
	sent     chan struct{}
	observed atomic.Int32
}

func (k *serving) Run(ctx context.Context, work *site.Work) (any, error) {
	k.starts.Add(1)
	err := work.Step(ctx, site.Step{Name: "command-1", Payload: map[string]string{"command": "On"}, Send: func(ctx context.Context) error {
		close(k.sent)
		<-ctx.Done()
		return context.Cause(ctx)
	}})
	k.stops.Add(1)
	return nil, err
}

func (k *serving) ObserveStep(context.Context, *site.Work, string, json.RawMessage) (bool, error) {
	k.observed.Add(1)
	return true, nil
}

func (*serving) Stopped(_ *site.Work, steps []site.SettledStep) (any, error) {
	evidence := ops.SessionEvidence{}
	for _, step := range steps {
		evidence.Commands = append(evidence.Commands, ops.SessionCommandEvidence{Command: ops.SessionPowerOn, Proven: step.Proven})
	}
	return evidence, nil
}

// TestAStopHandoffStopsTheRunningWorker delivers a stop over the handoff
// transport as the Courier does. The site cancels the run, never starts the
// kind for the stop, settles the run's journaled step through observation,
// and reports the stop's result at the stop's fence.
func TestAStopHandoffStopsTheRunningWorker(t *testing.T) {
	kind := &serving{sent: make(chan struct{})}
	s := startSite(t, kind, nil)
	run := s.wipe(3, "00000000-0000-4000-8000-000000000301")
	running := s.deliverAssignment(run)
	eventually(t, "the run sends its command", func() bool {
		select {
		case <-kind.sent:
			return true
		default:
			return false
		}
	})
	stop := run
	stop.Fence = 4
	stop.Stop = &site.StopAssignment{RunFence: run.Fence}
	stopping := s.deliverAssignment(stop)
	if result := s.result(running); result.Phase != ops.PhaseFailed || result.Reason != site.ReasonSuperseded || result.Fence != 3 {
		t.Fatalf("the run's result = %+v", result)
	}
	result := s.result(stopping)
	if result.Phase != ops.PhaseSucceeded || result.Reason != custody.ReasonStopped || result.Fence != 4 {
		t.Fatalf("the stop's result = %+v", result)
	}
	if kind.starts.Load() != 1 || kind.stops.Load() != 1 || kind.observed.Load() != 1 {
		t.Fatalf("starts %d, stops %d, observed %d", kind.starts.Load(), kind.stops.Load(), kind.observed.Load())
	}
	var evidence ops.SessionEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || len(evidence.Commands) != 1 || !evidence.Commands[0].Proven {
		t.Fatalf("evidence = %s, %v", result.Evidence, err)
	}
	if fence, _ := s.store.Peek(device); fence != 4 {
		t.Fatalf("fence = %d", fence)
	}
}

// TestAStopOfARunAnEarlierSiteBeganFails stops a run an earlier site
// process began and left with its begun record and no result. The next
// process holds no journal of what that process sent, so it never runs the
// run again, and nothing proves what the run sent: the stop ends Failed and
// observes nothing.
func TestAStopOfARunAnEarlierSiteBeganFails(t *testing.T) {
	firstKind := &serving{sent: make(chan struct{})}
	first := startSite(t, firstKind, nil)
	run := first.wipe(3, "00000000-0000-4000-8000-000000000302")
	run.Deadline = run.AdmittedAt.Add(time.Hour)
	running := first.deliverAssignment(run)
	eventually(t, "the first site's worker sends its command", func() bool { return firstKind.observed.Load() == 0 && firstKind.starts.Load() == 1 })
	<-firstKind.sent
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	if observation := first.handoff(running).Status.Observation; observation.Began == nil || observation.Result != nil {
		t.Fatalf("the stopped site left %+v", observation)
	}
	stop := run
	stop.Fence = 4
	stop.Stop = &site.StopAssignment{RunFence: run.Fence}
	stopping := first.deliverAssignment(stop)

	secondKind := &serving{sent: make(chan struct{})}
	second := startSite(t, secondKind, nil)
	result := second.result(stopping)
	if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep || result.Fence != 4 {
		t.Fatalf("the stop's result = %+v", result)
	}
	if !custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, Admission: &ops.OperationAdmission{Fence: result.Fence}}) {
		t.Fatalf("custody takes %q as proof that nothing ran", result.Reason)
	}
	if secondKind.starts.Load() != 0 || secondKind.observed.Load() != 0 {
		t.Fatalf("the next site started %d workers and observed %d steps", secondKind.starts.Load(), secondKind.observed.Load())
	}
}

// TestADrainStillStartsAStop: a draining site starts no new run, but starts
// a stop, which ends a worker that would otherwise serve past the drain's
// limit. The drain then ends.
func TestADrainStillStartsAStop(t *testing.T) {
	kind := &serving{sent: make(chan struct{})}
	s := startSite(t, kind, nil)
	run := s.wipe(3, "00000000-0000-4000-8000-000000000303")
	run.Deadline = run.AdmittedAt.Add(time.Hour)
	running := s.deliverAssignment(run)
	eventually(t, "the run sends its command", func() bool { return kind.starts.Load() == 1 })
	<-kind.sent
	drained := make(chan error, 1)
	go func() { drained <- s.reconciler.Drain(s.ctx) }()
	eventually(t, "the site drains", func() bool {
		s.reconciler.mu.Lock()
		defer s.reconciler.mu.Unlock()
		return s.reconciler.draining
	})
	later := s.wipe(4, "00000000-0000-4000-8000-000000000304")
	waiting := s.deliverAssignment(later)
	stop := run
	stop.Fence = 5
	stop.Stop = &site.StopAssignment{RunFence: run.Fence}
	stopping := s.deliverAssignment(stop)
	if result := s.result(stopping); result.Phase != ops.PhaseSucceeded || result.Reason != custody.ReasonStopped || result.Fence != 5 {
		t.Fatalf("the stop's result = %+v", result)
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the drain did not end after the stop")
	}
	if result := s.result(running); result.Fence != 3 || result.Phase != ops.PhaseFailed {
		t.Fatalf("the run's result = %+v", result)
	}
	if observation := s.handoff(waiting).Status.Observation; observation != nil && (observation.Began != nil || observation.Result != nil) || kind.starts.Load() != 1 {
		t.Fatalf("a run started during the drain: %+v, %d starts", observation, kind.starts.Load())
	}
}
