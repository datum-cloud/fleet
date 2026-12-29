package redfishwork

import (
	"slices"
	"strings"
	"sync"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
)

// recordSteps records each step report the worker stores, once per change.
func (r *releaseTest) recordSteps() func() ([]string, []site.Activity) {
	return recordRunnerSteps(r.runner)
}

// recordRunnerSteps records each step report a runner's workers store, once
// per change.
func recordRunnerSteps(runner *site.Runner) func() ([]string, []site.Activity) {
	var mu sync.Mutex
	var steps []string
	var reports []site.Activity
	runner.Progressed = func(assignment site.Assignment) {
		activity, ok := runner.Results.Activity(assignment.Device, assignment.Operation, assignment.Fence)
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, activity)
		if len(steps) == 0 || steps[len(steps)-1] != activity.Step {
			steps = append(steps, activity.Step)
		}
	}
	return func() ([]string, []site.Activity) {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(steps), slices.Clone(reports)
	}
}

// declaredOnly fails the test when a reported step is not one the kind
// declares.
func declaredOnly(t *testing.T, got []string, declared []ops.DeclaredStep) {
	t.Helper()
	for _, step := range got {
		if !slices.Contains(ops.StepNames(declared), step) {
			t.Fatalf("steps = %v, with the undeclared %s", got, step)
		}
	}
}

// inOrder reports whether want appears in got in order, other steps between.
func inOrder(got, want []string) bool {
	next := 0
	for _, step := range got {
		if next < len(want) && step == want[next] {
			next++
		}
	}
	return next == len(want)
}

// TestAReleaseWipeReportsEachStepInOrder checks the steps a hardware wipe
// reports while it runs, and that none of them is a step its kind does not
// declare. The fetch step carries the fetch deadline, and the server's
// reports reach the last steps.
func TestAReleaseWipeReportsEachStepInOrder(t *testing.T) {
	r := newReleaseTest(t)
	steps := r.recordSteps()
	r.requireProven(t, r.finish(t))
	got, reports := steps()
	want := []string{ops.StepArmingBoot, ops.StepAwaitingInstaller, ops.StepInstallerRunning, ops.StepErasing, ops.StepPoweringOff, ops.StepCheckingEvidence}
	if !inOrder(got, want) {
		t.Fatalf("steps = %s, want %s in order", strings.Join(got, ","), strings.Join(want, ","))
	}
	for _, step := range got {
		if !slices.Contains(ops.StepNames(ops.WipeSteps), step) || step == ops.StepUndoing {
			t.Fatalf("steps = %v, with %s", got, step)
		}
	}
	for _, report := range reports {
		if report.Step == ops.StepAwaitingInstaller && (report.StepDeadline == nil || !report.StepDeadline.After(report.StepStartedAt)) {
			t.Fatalf("the fetch step = %+v, want the fetch deadline", report)
		}
	}
	if last := reports[len(reports)-1]; last.Step != ops.StepCheckingEvidence || last.LastReportAt == nil {
		t.Fatalf("the last report = %+v, want CheckingEvidence with the installer's last post", last)
	}
	// Each planned drive is named by the plan, matched by its serial, and
	// reads Complete once the installer read it back.
	var erased []site.Activity
	for _, report := range reports {
		if len(report.Drives) > 0 {
			erased = append(erased, report)
		}
	}
	if len(erased) == 0 {
		t.Fatal("no report carried the drives")
	}
	drives := erased[len(erased)-1].Drives
	if len(drives) != len(r.spec.Drives) {
		t.Fatalf("drives = %+v, want one for each of %d planned", drives, len(r.spec.Drives))
	}
	for _, drive := range drives {
		if !slices.ContainsFunc(r.spec.Drives, func(planned ops.PlannedDrive) bool { return planned.Name == drive.Name }) || drive.State != ops.DriveComplete || drive.StartedAt == nil || drive.CompletedAt == nil {
			t.Fatalf("drive = %+v, want a planned drive Complete", drive)
		}
	}
}

// TestAFailedReleaseWipeReportsUndoing checks that a wipe the installer
// refused reports Undoing last, whatever steps the undo journals.
func TestAFailedReleaseWipeReportsUndoing(t *testing.T) {
	r := newReleaseTest(t)
	r.eraser.failAt, r.eraser.code = -1, "disk-missing"
	steps := r.recordSteps()
	r.requireHeld(t, r.finish(t), "the installer refused the erase")
	got, _ := steps()
	if len(got) == 0 || got[len(got)-1] != ops.StepUndoing || slices.Contains(got, ops.StepErasing) {
		t.Fatalf("steps = %v, want Undoing last and no Erasing", got)
	}
}
