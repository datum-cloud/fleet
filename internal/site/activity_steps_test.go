package site

import (
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestAWorkKeepsEveryStepItBegan checks the step list a report carries:
// each step once, in order with its start, a deadline change that keeps the
// step's start, a repeated step as a second entry, and the record's bound
// keeping the first entry and the latest.
func TestAWorkKeepsEveryStepItBegan(t *testing.T) {
	now := time.Date(2026, 12, 24, 14, 24, 20, 0, time.UTC)
	var stored []Activity
	work := &Work{clock: func() time.Time { return now }, activity: &activity{report: func(report Activity) { stored = append(stored, report) }}}
	work.Report(ops.StepPoweringOff, nil)
	now = now.Add(30 * time.Second)
	work.Report(ops.StepArmingBoot, nil)
	now = now.Add(time.Minute)
	deadline := now.Add(20 * time.Minute)
	work.Report(ops.StepAwaitingInstaller, nil)
	began := now
	now = now.Add(time.Minute)
	work.Report(ops.StepAwaitingInstaller, &deadline)
	last := stored[len(stored)-1]
	if !last.StepStartedAt.Equal(began) || last.StepDeadline == nil || !last.StepDeadline.Equal(deadline) {
		t.Fatalf("a deadline change = %+v, want the step's start kept", last)
	}
	if len(last.Steps) != 3 || last.Steps[0].Step != ops.StepPoweringOff || last.Steps[2].Step != ops.StepAwaitingInstaller || !last.Steps[2].StartedAt.Equal(began) {
		t.Fatalf("steps = %+v", last.Steps)
	}
	// A report hands out a copy: a later step does not change it.
	work.Report(ops.StepPoweringOff, nil)
	if len(last.Steps) != 3 || len(stored[len(stored)-1].Steps) != 4 {
		t.Fatalf("steps were shared between reports: %d and %d", len(last.Steps), len(stored[len(stored)-1].Steps))
	}
	for range 40 {
		now = now.Add(time.Second)
		work.Report(ops.StepPoweringOn, nil)
		now = now.Add(time.Second)
		work.Report(ops.StepPoweringOff, nil)
	}
	steps := stored[len(stored)-1].Steps
	if len(steps) != ops.MaxOperationSteps || steps[0].Step != ops.StepPoweringOff || !steps[0].StartedAt.Equal(time.Date(2026, 12, 24, 14, 24, 20, 0, time.UTC)) ||
		!steps[len(steps)-1].StartedAt.Equal(now) {
		t.Fatalf("bounded steps = %d entries from %+v to %+v", len(steps), steps[0], steps[len(steps)-1])
	}
}

// TestASilentStepSaysSo checks that a step the server reports nothing in
// says so, and that the next step does not inherit it.
func TestASilentStepSaysSo(t *testing.T) {
	now := time.Date(2026, 12, 24, 14, 24, 20, 0, time.UTC)
	var stored []Activity
	work := &Work{clock: func() time.Time { return now }, activity: &activity{report: func(report Activity) { stored = append(stored, report) }}}
	work.ReportSilent(ops.StepWritingImage, nil)
	now = now.Add(time.Minute)
	work.Report(ops.StepRestartingToDisk, nil)
	if len(stored) != 2 || !stored[0].ServerSilent || stored[1].ServerSilent {
		t.Fatalf("stored = %+v", stored)
	}
	if report := stored[0].SiteActivity(Assignment{Device: "default/server-a", Fence: 3}); !report.ServerSilent || len(report.Steps) != 1 {
		t.Fatalf("report = %+v", report)
	}
}

// TestDriveProgressIsWrittenOnAStateChange checks when a wipe's drive
// entries are written: at once when a drive changes state, and otherwise at
// most once a minute.
func TestDriveProgressIsWrittenOnAStateChange(t *testing.T) {
	now := time.Date(2026, 12, 28, 15, 2, 11, 0, time.UTC)
	var stored []Activity
	work := &Work{clock: func() time.Time { return now }, activity: &activity{report: func(report Activity) { stored = append(stored, report) }}}
	work.Report(ops.StepErasing, nil)
	drives := func(state ops.DriveEraseState, erased int32) []custody.SiteDrive {
		return []custody.SiteDrive{{Name: "disk-0", State: state, Method: ops.MethodOverwrite, ErasedPercent: erased}}
	}
	work.Drives(drives(ops.DriveErasing, 1))
	if len(stored) != 2 {
		t.Fatalf("a drive that left Waiting wrote %d reports, want 2", len(stored))
	}
	now = now.Add(10 * time.Second)
	work.Drives(drives(ops.DriveErasing, 5))
	if len(stored) != 2 {
		t.Fatalf("a percent inside the minute wrote %d reports, want 2", len(stored))
	}
	now = now.Add(time.Minute)
	work.Drives(drives(ops.DriveErasing, 5))
	if len(stored) != 3 || stored[2].Drives[0].ErasedPercent != 5 {
		t.Fatalf("the held percent after the minute = %+v", stored)
	}
	now = now.Add(time.Second)
	work.Drives(drives(ops.DriveVerifying, 100))
	if len(stored) != 4 || stored[3].Drives[0].State != ops.DriveVerifying {
		t.Fatalf("a state change = %+v, want it written at once", stored)
	}
	work.Drives(drives(ops.DriveVerifying, 100))
	if len(stored) != 4 {
		t.Fatalf("the same drives wrote again")
	}
}
