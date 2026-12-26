package site

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// steppingKind names a step for each journaled step, reports its own steps
// and the server's reports, and records each report the site stores.
type steppingKind struct {
	run func(ctx context.Context, work *Work) error
}

func (steppingKind) ReportedStep(journaled string) (string, bool) {
	switch journaled {
	case "power-off":
		return ops.WipeStepPoweringOff, true
	case "undo-close":
		return ops.WipeStepCheckingEvidence, true
	}
	return "", false
}

func (steppingKind) Check(context.Context, *Work) *custody.Refusal { return nil }

func (k steppingKind) Run(ctx context.Context, work *Work) (any, error) {
	if err := k.run(ctx, work); err != nil {
		return nil, err
	}
	return ops.InstallationEvidence{Steps: []ops.StepEvidence{{Name: "done"}}}, nil
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestAWorkerReportsEachStepAndTheServersReports checks what the site
// stores for a running worker: each step once, in order, with the step's
// deadline, the server's last report written again at most once a minute,
// a journaled step that names none leaving the step as it was, and Undoing
// that no later journaled step replaces. Each step change is logged at
// info, and the final result forgets the report.
func TestAWorkerReportsEachStepAndTheServersReports(t *testing.T) {
	f := newFixture(t, testUUID)
	clock := &testClock{now: time.Now().UTC().Truncate(time.Second)}
	f.runner.Now = clock.Now
	var logs bytes.Buffer
	f.runner.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	assignment := f.assignment(4, "op-steps")
	assignment.Deadline = clock.Now().Add(time.Hour)
	var mu sync.Mutex
	var stored []Activity
	f.runner.Progressed = func(a Assignment) {
		if a.Key() != assignment.Key() {
			t.Errorf("woke %s", a.Key())
		}
		activity, ok := f.runner.Results.Activity(a.Device, a.Operation, a.Fence)
		if !ok {
			t.Error("woke with no report stored")
		}
		mu.Lock()
		stored = append(stored, activity)
		mu.Unlock()
	}
	deadline := clock.Now().Add(20 * time.Minute)
	kind := steppingKind{run: func(ctx context.Context, work *Work) error {
		// Heard before any step: kept, not written.
		work.Heard(clock.Now())
		if err := work.Step(ctx, Step{Name: "power-off", Send: func(context.Context) error { return nil }}); err != nil {
			return err
		}
		clock.Advance(time.Second)
		work.Report(ops.WipeStepAwaitingInstaller, &deadline)
		work.Report(ops.WipeStepAwaitingInstaller, &deadline)
		// A step that names none leaves the step as it was.
		if err := work.Step(ctx, Step{Name: "record", Send: func(context.Context) error { return nil }}); err != nil {
			return err
		}
		clock.Advance(10 * time.Second)
		work.Heard(clock.Now())
		clock.Advance(time.Minute)
		work.Heard(clock.Now())
		work.Heard(clock.Now().Add(-time.Hour))
		clock.Advance(time.Second)
		work.Undoing(ops.WipeStepUndoing)
		if err := work.Step(ctx, Step{Name: "undo-close", Send: func(context.Context) error { return nil }}); err != nil {
			return err
		}
		return nil
	}}
	f.runner.Kinds = map[string]Kind{"DeviceInstallation": kind}
	if result, err := f.runner.Run(context.Background(), assignment); err != nil || result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result = %+v, %v", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	var steps []string
	for _, activity := range stored {
		steps = append(steps, activity.Step)
	}
	if got, want := strings.Join(steps, ","), "PoweringOff,AwaitingInstaller,AwaitingInstaller,Undoing"; got != want {
		t.Fatalf("stored reports = %s, want %s", got, want)
	}
	waiting := stored[1]
	if waiting.StepDeadline == nil || !waiting.StepDeadline.Equal(deadline) || waiting.LastReportAt == nil || !waiting.StepStartedAt.Equal(clock.now.Add(-time.Minute-11*time.Second)) {
		t.Fatalf("awaiting report = %+v", waiting)
	}
	heard := stored[2]
	if !heard.StepStartedAt.Equal(waiting.StepStartedAt) || heard.LastReportAt == nil || !heard.LastReportAt.Equal(heard.ReportedAt) || !heard.ReportedAt.After(waiting.ReportedAt) {
		t.Fatalf("heard report = %+v, want the same step with the server's later report", heard)
	}
	if stored[3].LastReportAt == nil || !stored[3].LastReportAt.Equal(*heard.LastReportAt) {
		t.Fatalf("undoing report = %+v, want the last report kept", stored[3])
	}
	for _, step := range []string{"step=PoweringOff", "step=AwaitingInstaller previous=PoweringOff", "step=Undoing previous=AwaitingInstaller", "stepDeadline=" + deadline.Format(time.RFC3339)} {
		if !strings.Contains(logs.String(), step) {
			t.Fatalf("logs lack %q:\n%s", step, logs.String())
		}
	}
	if strings.Count(logs.String(), "site operation step") != 3 {
		t.Fatalf("logs = %s, want one line per step change", logs.String())
	}
	// The final result is stored; the coordinator's answer forgets both.
	result, found, err := f.runner.Results.Get(assignment.Device, assignment.Operation, assignment.Fence)
	if err != nil || !found {
		t.Fatal("no result stored")
	}
	if err := f.runner.Results.Forget(assignment.Device, result); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.runner.Results.Activity(assignment.Device, assignment.Operation, assignment.Fence); ok {
		t.Fatal("the report outlived the answered result")
	}
}

// TestANewerFenceStopsAWorkersReports checks that a worker whose fence was
// passed stores no report.
func TestANewerFenceStopsAWorkersReports(t *testing.T) {
	f := newFixture(t, testUUID)
	assignment := f.assignment(2, "op-passed")
	kind := steppingKind{run: func(ctx context.Context, work *Work) error {
		if err := f.runner.Store.Raise(assignment.Device, 3); err != nil {
			return err
		}
		work.Report(ops.WipeStepErasing, nil)
		return nil
	}}
	f.runner.Kinds = map[string]Kind{"DeviceInstallation": kind}
	_, _ = f.runner.Run(context.Background(), assignment)
	if activity, ok := f.runner.Results.Activity(assignment.Device, assignment.Operation, assignment.Fence); ok {
		t.Fatalf("stored %+v for a passed fence", activity)
	}
}

func TestAHeldBackReportTimeIsWrittenAfterTheMinute(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var stored []Activity
	work := &Work{clock: func() time.Time { return now }, activity: &activity{report: func(report Activity) { stored = append(stored, report) }}}
	work.Report(ops.WipeStepErasing, nil)
	now = now.Add(20 * time.Second)
	post := now
	// Inside the minute: kept, not written.
	work.Heard(post)
	if len(stored) != 1 {
		t.Fatalf("stored %d reports inside the minute, want 1", len(stored))
	}
	// The installer posts nothing new; the next read after the minute writes the held time.
	now = now.Add(time.Minute)
	work.Heard(post)
	if len(stored) != 2 || stored[1].LastReportAt == nil || !stored[1].LastReportAt.Equal(post) {
		t.Fatalf("stored = %+v, want the held post written", stored)
	}
	// Nothing new after that: no further writes.
	now = now.Add(2 * time.Minute)
	work.Heard(post)
	if len(stored) != 2 {
		t.Fatalf("stored %d reports with nothing new, want 2", len(stored))
	}
}

func TestANewerFenceReplacesTheHeldReport(t *testing.T) {
	results := &Results{}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	operation := ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-1"}
	results.PutActivity("device-a", operation, 1, Activity{Step: ops.WipeStepErasing, StepStartedAt: at, ReportedAt: at})
	results.PutActivity("device-a", operation, 2, Activity{Step: ops.WipeStepPoweringOff, StepStartedAt: at, ReportedAt: at})
	if _, ok := results.Activity("device-a", operation, 1); ok {
		t.Fatal("kept the superseded fence's report")
	}
	// A late write from the older fence's worker does not replace it.
	results.PutActivity("device-a", operation, 1, Activity{Step: ops.WipeStepErasing, StepStartedAt: at, ReportedAt: at})
	if held, ok := results.Activity("device-a", operation, 2); !ok || held.Step != ops.WipeStepPoweringOff {
		t.Fatalf("after a late older write, held = %+v, %v", held, ok)
	}
	// Forgetting the old fence leaves the newer report alone.
	results.forgetActivity("device-a", operation, 1)
	if held, ok := results.Activity("device-a", operation, 2); !ok || held.Step != ops.WipeStepPoweringOff {
		t.Fatalf("held = %+v, %v", held, ok)
	}
	results.forgetActivity("device-a", operation, 2)
	if len(results.activity.by) != 0 {
		t.Fatalf("held %d reports after forgetting, want none", len(results.activity.by))
	}
}
