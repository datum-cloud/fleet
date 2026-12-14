package site

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const sessionKind = "DeviceManagementSession"

// servingKind stands in for a session gateway: it serves until its deadline
// or until it is stopped, and journals each command it receives as a step.
type servingKind struct {
	commands chan command
	runs     atomic.Int32
	sends    atomic.Int32
	observed atomic.Int32
	// observe decides a stopped run's open step; nil proves it.
	observe func(step string) (bool, error)
}

// command is one command the gateway receives. hold keeps its send from
// finishing until the worker stops, so the step stays journaled and not
// done.
type command struct {
	name string
	hold bool
}

func newServingKind() *servingKind { return &servingKind{commands: make(chan command)} }

func (k *servingKind) Check(context.Context, *Work) *custody.Refusal { return nil }

func (k *servingKind) Run(ctx context.Context, work *Work) (any, error) {
	k.runs.Add(1)
	var sent []ops.SessionCommandEvidence
	for {
		select {
		case <-ctx.Done():
			// A session that reaches its deadline ends with what it sent.
			if DeadlinePassed(ctx) {
				return ops.SessionEvidence{Commands: sent}, nil
			}
			return nil, context.Cause(ctx)
		case received := <-k.commands:
			at := metav1.Now()
			err := work.Step(ctx, Step{Name: received.name, Payload: map[string]string{"command": "On"}, Send: func(ctx context.Context) error {
				k.sends.Add(1)
				if received.hold {
					<-ctx.Done()
					return context.Cause(ctx)
				}
				return nil
			}})
			if err != nil {
				return nil, err
			}
			sent = append(sent, ops.SessionCommandEvidence{Command: ops.SessionPowerOn, SentAt: at, Proven: true})
		}
	}
}

func (k *servingKind) ObserveStep(_ context.Context, work *Work, step string, payload json.RawMessage) (bool, error) {
	k.observed.Add(1)
	if work.Connection == nil || !strings.Contains(string(payload), `"command"`) {
		return false, errors.New("the observation had no connection or no payload")
	}
	if k.observe != nil {
		return k.observe(step)
	}
	return true, nil
}

func (k *servingKind) Stopped(_ *Work, steps []SettledStep) (any, error) {
	evidence := ops.SessionEvidence{}
	for _, step := range steps {
		evidence.Commands = append(evidence.Commands, ops.SessionCommandEvidence{Command: ops.SessionPowerOn, SentAt: metav1.NewTime(step.At), Proven: step.Proven})
	}
	return evidence, nil
}

func sessionFixture(t *testing.T) (*fixture, *servingKind) {
	t.Helper()
	f := newFixture(t, testUUID)
	kind := newServingKind()
	f.runner.Kinds[sessionKind] = kind
	return f, kind
}

func (f *fixture) session(fence int64, name string) Assignment {
	assignment := f.assignment(fence, name)
	assignment.Operation = ops.OperationReference{Kind: sessionKind, Name: "alloc-example-session-" + name}
	return assignment
}

func stopOf(run Assignment, fence int64) Assignment {
	stop := run
	stop.Fence = fence
	stop.Stop = &StopAssignment{RunFence: run.Fence}
	return stop
}

func evidenceCommands(t *testing.T, result custody.SiteResult) []ops.SessionCommandEvidence {
	t.Helper()
	var evidence ops.SessionEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
		t.Fatalf("evidence %s: %v", result.Evidence, err)
	}
	return evidence.Commands
}

// TestAStopAssignmentStopsTheRunAndSettlesItsJournal runs a serving worker
// that sent one command and is sending a second, then delivers a stop. The
// stop raises the fence, the worker sees it and stops, and the stop observes
// the step left journaled and not done, without running the kind again,
// then stores the result at the stop's fence.
func TestAStopAssignmentStopsTheRunAndSettlesItsJournal(t *testing.T) {
	f, kind := sessionFixture(t)
	run := f.session(1, "stop")
	done := make(chan custody.SiteResult, 1)
	go func() {
		result, err := f.runner.Run(context.Background(), run)
		if err != nil {
			t.Error(err)
		}
		done <- result
	}()
	kind.commands <- command{name: "command-1"}
	kind.commands <- command{name: "command-2", hold: true}
	waitFor(t, func() bool { return kind.sends.Load() == 2 })

	result, err := f.runner.Run(context.Background(), stopOf(run, 2))
	if err != nil {
		t.Fatal(err)
	}
	stopped := <-done
	// The run saw the higher fence and stopped. Its own result is at the
	// old fence, which custody refuses as stale.
	if stopped.Phase != ops.PhaseFailed || stopped.Reason != ReasonSuperseded || stopped.Fence != 1 {
		t.Fatalf("run result = %+v", stopped)
	}
	if result.Phase != ops.PhaseSucceeded || result.Reason != custody.ReasonStopped || result.Fence != 2 {
		t.Fatalf("stop result = %+v", result)
	}
	commands := evidenceCommands(t, result)
	if len(commands) != 2 || !commands[0].Proven || !commands[1].Proven {
		t.Fatalf("commands = %+v", commands)
	}
	if kind.runs.Load() != 1 || kind.sends.Load() != 2 || kind.observed.Load() != 1 {
		t.Fatalf("runs %d, sends %d, observations %d", kind.runs.Load(), kind.sends.Load(), kind.observed.Load())
	}
	if fence, _ := f.runner.Store.Current(testDevice); fence != 2 {
		t.Fatalf("fence %d", fence)
	}
	// The journal refuses anything more from the stopped run.
	if _, _, err := f.runner.Store.IntendWithPayload(testDevice, 1, run.Key(), "command-3", nil); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("a step at the stopped run's fence: %v", err)
	}
	// A redelivered stop returns the stored result.
	again, err := f.runner.Run(context.Background(), stopOf(run, 2))
	if err != nil || again.Phase != result.Phase || kind.observed.Load() != 1 {
		t.Fatalf("redelivered stop = %+v, %v", again, err)
	}
}

// TestAStopWhoseStepIsNotProvenFails stores Failed, with the evidence, when
// the observation cannot show a journaled step took effect.
func TestAStopWhoseStepIsNotProvenFails(t *testing.T) {
	f, kind := sessionFixture(t)
	kind.observe = func(string) (bool, error) { return false, nil }
	run := f.session(1, "unproven")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.runner.Run(context.Background(), run)
	}()
	kind.commands <- command{name: "command-1", hold: true}
	waitFor(t, func() bool { return kind.sends.Load() == 1 })
	result, err := f.runner.Run(context.Background(), stopOf(run, 2))
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonStep || result.Fence != 2 {
		t.Fatalf("stop result = %+v", result)
	}
	if commands := evidenceCommands(t, result); len(commands) != 1 || commands[0].Proven {
		t.Fatalf("commands = %+v", commands)
	}
}

// TestAStopOfARunNoSiteProcessBeganProvesNothingWasSent: with no journal
// and no begun record, nothing ran, so the stop succeeds with no commands
// and never reaches the BMC.
func TestAStopOfARunNoSiteProcessBeganProvesNothingWasSent(t *testing.T) {
	f, kind := sessionFixture(t)
	result, err := f.runner.Run(context.Background(), stopOf(f.session(1, "never"), 2))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || result.Reason != custody.ReasonStopped || len(evidenceCommands(t, result)) != 0 {
		t.Fatalf("stop result = %+v", result)
	}
	if kind.runs.Load() != 0 || f.bmc.count(any_) != 0 {
		t.Fatalf("runs %d, BMC requests %d", kind.runs.Load(), f.bmc.count(any_))
	}
}

// TestAStopOfARunAnEarlierProcessBeganFails: a begun record and no journal
// mean an earlier site process sent what this one cannot know.
func TestAStopOfARunAnEarlierProcessBeganFails(t *testing.T) {
	f, kind := sessionFixture(t)
	run := f.session(1, "earlier")
	if err := f.runner.Begun.Begin(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	result, err := f.runner.Run(context.Background(), stopOf(run, 2))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonStep || !strings.Contains(result.Message, "unknown") {
		t.Fatalf("stop result = %+v", result)
	}
	if kind.runs.Load() != 0 || f.bmc.count(any_) != 0 {
		t.Fatalf("runs %d, BMC requests %d", kind.runs.Load(), f.bmc.count(any_))
	}
}

// TestALostRunOfAStoppableKindIsNeverRunAgain: an earlier process began the
// run and its journal is lost. A stoppable kind's evidence must cover all
// the run sent, so the run is not started again: it ends Failed with the
// outcome unknown and nothing sent. A stop of it fails the same way.
func TestALostRunOfAStoppableKindIsNeverRunAgain(t *testing.T) {
	f, kind := sessionFixture(t)
	run := f.session(1, "again")
	if err := f.runner.Begun.Begin(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	result, err := f.runner.Run(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonStep || !strings.Contains(result.Message, "unknown") {
		t.Fatalf("run result = %+v", result)
	}
	stop, err := f.runner.Run(context.Background(), stopOf(run, 2))
	if err != nil {
		t.Fatal(err)
	}
	if stop.Phase != ops.PhaseFailed || stop.Reason != ReasonStep || !strings.Contains(stop.Message, "unknown") {
		t.Fatalf("stop result = %+v", stop)
	}
	if kind.runs.Load() != 0 || kind.observed.Load() != 0 || f.bmc.count(any_) != 0 {
		t.Fatalf("runs %d, observed %d, BMC requests %d", kind.runs.Load(), kind.observed.Load(), f.bmc.count(any_))
	}
}

// TestAStopOfARunThisProcessBeganWithNoStepsSucceeds: a run this process
// began that sent nothing is proven to have sent nothing.
func TestAStopOfARunThisProcessBeganWithNoStepsSucceeds(t *testing.T) {
	f, kind := sessionFixture(t)
	run := f.session(1, "idle")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.runner.Run(context.Background(), run)
	}()
	waitFor(t, func() bool { return kind.runs.Load() == 1 })
	result, err := f.runner.Run(context.Background(), stopOf(run, 2))
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if result.Phase != ops.PhaseSucceeded || result.Reason != custody.ReasonStopped || len(evidenceCommands(t, result)) != 0 {
		t.Fatalf("stop result = %+v", result)
	}
}

// TestAStopForAKindThatCannotStopFails refuses a stop for a worker that does
// not implement Stopper.
func TestAStopForAKindThatCannotStopFails(t *testing.T) {
	f := newFixture(t, testUUID)
	result, err := f.runner.Run(context.Background(), stopOf(f.assignment(1, "op-unstoppable"), 2))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedKind || f.kind.runs.Load() != 0 {
		t.Fatalf("stop result = %+v", result)
	}
}

// TestAServingWorkerRunsUntilItsDeadline keeps a worker that serves
// traffic running across many fence polls, until its deadline, and stores
// its success.
func TestAServingWorkerRunsUntilItsDeadline(t *testing.T) {
	f, kind := sessionFixture(t)
	run := f.session(1, "serving")
	run.Deadline = time.Now().Add(500 * time.Millisecond)
	done := make(chan custody.SiteResult, 1)
	go func() {
		result, err := f.runner.Run(context.Background(), run)
		if err != nil {
			t.Error(err)
		}
		done <- result
	}()
	time.Sleep(200 * time.Millisecond)
	kind.commands <- command{name: "command-1"}
	result := <-done
	if time.Now().Before(run.Deadline) {
		t.Fatal("the worker stopped before its deadline")
	}
	if result.Phase != ops.PhaseSucceeded || result.Fence != 1 {
		t.Fatalf("result = %+v", result)
	}
	if commands := evidenceCommands(t, result); len(commands) != 1 || kind.sends.Load() != 1 {
		t.Fatalf("commands = %+v", commands)
	}
}

func TestStopAssignmentValidation(t *testing.T) {
	f := newFixture(t, testUUID)
	run := f.session(3, "valid")
	for _, fence := range []int64{0, 3} {
		stop := stopOf(run, 3)
		stop.Stop.RunFence = fence
		if stop.Validate() == nil {
			t.Fatalf("a stop of run fence %d at fence 3 was accepted", fence)
		}
	}
	stop := stopOf(run, 4)
	if err := stop.Validate(); err != nil {
		t.Fatal(err)
	}
	if back := stop.Run(); back.Fence != 3 || back.Stop != nil || back.Key() != run.Key() {
		t.Fatalf("run = %+v", back)
	}
}
