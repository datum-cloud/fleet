package custody

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestAnOperationKeepsItsStepsAndSaysWhyItWaits admits a release wipe and
// follows its kept step record and waiting reason through step reports,
// a final step list and each way the run ends.
func TestAnOperationKeepsItsStepsAndSaysWhyItWaits(t *testing.T) {
	e := startEnv(t)
	admit := func(t *testing.T, n int, allocation string) (*env, *ops.DeviceWipe, *ops.DeviceCustody) {
		t.Helper()
		e := e.sub(t)
		device := e.verified(fmt.Sprintf("server-record-%d", n), uid(n), fmt.Sprintf("%064x", n))
		e.allocation(device, allocation, "Releasing")
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.BeginRelease(e.ctx, device.Name, allocation); err != nil {
			t.Fatal(err)
		}
		wipe := e.wipe(device, allocation, 1)
		e.settle(device.Name)
		state := e.custody(device.Name)
		if active := state.Spec.ActiveOperation; active == nil || active.Name != wipe.Name {
			t.Fatalf("active = %+v, want the wipe admitted", active)
		}
		return e, wipe, state
	}
	series := time.Date(2026, 12, 28, 15, 0, 30, 0, time.UTC)
	report := func(e *env, state *ops.DeviceCustody, step string, sequence int64, steps ...SiteStep) SiteActivity {
		active := state.Spec.ActiveOperation
		now := e.clock.Now()
		if len(steps) == 0 {
			steps = []SiteStep{{Step: step, StartedAt: now}}
		}
		return SiteActivity{Device: state.Name, Operation: active.OperationReference, Fence: active.CurrentFence(), Step: step,
			StepStartedAt: steps[len(steps)-1].StartedAt, ReportedAt: now, Series: series, Sequence: sequence, Steps: steps}
	}
	site := func(state *ops.DeviceCustody) string { return state.Spec.ActiveOperation.Site }
	states := func(status ops.OperationStatus) string {
		out := ""
		for _, step := range status.Steps {
			out += step.Step + ":" + string(step.State) + " "
		}
		return out
	}

	t.Run("an admitted run waits for its site until its first step, which clears the wait", func(t *testing.T) {
		e, wipe, state := admit(t, 901, "alloc-record-wait")
		status := e.status(wipe)
		if status.Waiting == nil || status.Waiting.Reason != ops.WaitingForSite || !status.Waiting.Since.Time.Equal(state.Spec.ActiveOperation.AdmittedAt.Time.Truncate(time.Second)) {
			t.Fatalf("waiting = %+v, want WaitingForSite since the admission", status.Waiting)
		}
		// The courier's reason replaces it, once; the same reason again
		// writes nothing.
		since := e.clock.Now()
		if err := e.coord.SetWaiting(e.ctx, state.Name, state.Spec.ActiveOperation.OperationReference, state.Spec.ActiveOperation.Fence, ops.WaitingSiteUnavailable, since); err != nil {
			t.Fatal(err)
		}
		version := e.object(wipe).GetResourceVersion()
		if err := e.coord.SetWaiting(e.ctx, state.Name, state.Spec.ActiveOperation.OperationReference, state.Spec.ActiveOperation.Fence, ops.WaitingSiteUnavailable, since.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		e.settle(state.Name)
		if status := e.status(wipe); status.Waiting == nil || status.Waiting.Reason != ops.WaitingSiteUnavailable || e.object(wipe).GetResourceVersion() != version {
			t.Fatalf("waiting = %+v at %s, want SiteUnavailable kept at %s", status.Waiting, e.object(wipe).GetResourceVersion(), version)
		}
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, state, ops.StepPoweringOff, 1)); err != nil {
			t.Fatal(err)
		}
		e.settle(state.Name)
		status = e.status(wipe)
		if status.Waiting != nil || len(status.Steps) != 1 || status.Steps[0].State != ops.StepRunning {
			t.Fatalf("status after the first step: waiting %+v, steps %s", status.Waiting, states(status))
		}
		// A step without reports is not expected to stall, and is overdue
		// with the site's sentence.
		if progress := status.Progress; progress.ReportExpected || progress.StalledMessage != "" || progress.OverdueMessage != ops.OverdueCheckSite {
			t.Fatalf("progress = %+v", progress)
		}
		if err := e.coord.SetWaiting(e.ctx, state.Name, state.Spec.ActiveOperation.OperationReference, state.Spec.ActiveOperation.Fence, ops.WaitingSiteUnavailable, since); err != nil {
			t.Fatal(err)
		}
		if status := e.status(wipe); status.Waiting != nil {
			t.Fatalf("a run that took a step waits again: %+v", status.Waiting)
		}
	})

	t.Run("a step that began and ended between two reads stays in the record, and a success closes it Done", func(t *testing.T) {
		e, wipe, state := admit(t, 902, "alloc-record-steps")
		first := e.clock.Now()
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, state, ops.StepPoweringOff, 1)); err != nil {
			t.Fatal(err)
		}
		e.clock.Advance(time.Minute)
		armed := e.clock.Now()
		e.clock.Advance(time.Minute)
		erasing := report(e, state, ops.StepErasing, 2, SiteStep{ops.StepPoweringOff, first}, SiteStep{ops.StepArmingBoot, armed}, SiteStep{ops.StepErasing, e.clock.Now()})
		if err := e.coord.AcceptActivity(e.ctx, site(state), erasing); err != nil {
			t.Fatal(err)
		}
		status := e.status(wipe)
		if got := states(status); got != "PoweringOff:Done ArmingBoot:Done Erasing:Running " {
			t.Fatalf("record = %s", got)
		}
		if progress := status.Progress; !progress.ReportExpected || progress.StalledMessage != ops.StalledCheckConsole {
			t.Fatalf("erasing progress = %+v, want reports expected", progress)
		}
		// The same report read again, as after a coordinator restart,
		// writes nothing.
		version := e.object(wipe).GetResourceVersion()
		if err := e.coord.AcceptActivity(e.ctx, site(state), erasing); err != nil {
			t.Fatal(err)
		}
		if e.object(wipe).GetResourceVersion() != version {
			t.Fatal("a repeated report wrote the status")
		}
		// The final list arrives with the result: merged first, closed by it.
		e.clock.Advance(time.Minute)
		final := SiteSteps{Device: state.Name, Operation: state.Spec.ActiveOperation.OperationReference, Fence: state.Spec.ActiveOperation.CurrentFence(),
			Steps: append(erasing.Steps, SiteStep{ops.StepCheckingEvidence, e.clock.Now()})}
		if err := e.coord.AcceptSteps(e.ctx, site(state), final); err != nil {
			t.Fatal(err)
		}
		e.failWipe(t, state, wipe)
		status = e.status(wipe)
		if got := states(status); status.Phase != ops.PhaseFailed || got != "PoweringOff:Done ArmingBoot:Done Erasing:Done CheckingEvidence:Failed " {
			t.Fatalf("ended %s with record %s", status.Phase, got)
		}
		if status.Progress != nil || status.Waiting != nil {
			t.Fatalf("an ended status keeps progress %+v or waiting %+v", status.Progress, status.Waiting)
		}
		// An ended status is final: a later list is dropped.
		if err := e.coord.AcceptSteps(e.ctx, site(state), final); !errors.Is(err, ErrActivityRefused) {
			t.Fatalf("a list after the end = %v, want refused", err)
		}
	})

	t.Run("a run that reaches its deadline leaves its open step Unknown", func(t *testing.T) {
		e, wipe, state := admit(t, 903, "alloc-record-deadline")
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, state, ops.StepAwaitingInstaller, 1)); err != nil {
			t.Fatal(err)
		}
		e.clock.Advance(state.Spec.ActiveOperation.Deadline.Sub(e.clock.Now()) + DefaultSkewMargin + time.Second)
		e.settle(state.Name)
		status := e.status(wipe)
		if got := states(status); status.Phase != ops.PhaseFailed || got != "AwaitingInstaller:Unknown " {
			t.Fatalf("ended %s with record %s", status.Phase, got)
		}
	})

	t.Run("drive entries keep the plan's drives and never go back", func(t *testing.T) {
		e, wipe, state := admit(t, 904, "alloc-record-drives")
		planned := wipe.Spec.Drives[0].Name
		started := e.clock.Now()
		first := report(e, state, ops.StepErasing, 1)
		first.Drives = []SiteDrive{{Name: planned, State: ops.DriveErasing, Method: ops.MethodOverwrite, ErasedPercent: 140, StartedAt: &started}, {Name: "disk-unplanned", State: ops.DriveErasing}}
		if err := e.coord.AcceptActivity(e.ctx, site(state), first); err != nil {
			t.Fatal(err)
		}
		drives := e.status(wipe).Progress.Drives
		if len(drives) != 1 || drives[0].Name != planned || drives[0].ErasedPercent != 100 || drives[0].StartedAt == nil {
			t.Fatalf("drives = %+v, want the planned drive only, its percent bounded", drives)
		}
		e.clock.Advance(time.Minute)
		later := e.clock.Now()
		back := report(e, state, ops.StepErasing, 2, first.Steps...)
		back.Drives = []SiteDrive{{Name: planned, State: ops.DriveWaiting, StartedAt: &later}}
		if err := e.coord.AcceptActivity(e.ctx, site(state), back); err != nil {
			t.Fatal(err)
		}
		if drives := e.status(wipe).Progress.Drives; len(drives) != 1 || drives[0].State != ops.DriveErasing || !drives[0].StartedAt.Time.Equal(started.Truncate(time.Second)) {
			t.Fatalf("drives = %+v, want the held entry kept", drives)
		}
		e.clock.Advance(time.Minute)
		done := report(e, state, ops.StepVerifying, 3)
		completed := e.clock.Now()
		done.Drives = []SiteDrive{{Name: planned, State: ops.DriveComplete, ErasedPercent: 100, VerifiedPercent: 100, StartedAt: &later, CompletedAt: &completed}}
		if err := e.coord.AcceptActivity(e.ctx, site(state), done); err != nil {
			t.Fatal(err)
		}
		drive := e.status(wipe).Progress.Drives[0]
		if drive.State != ops.DriveComplete || !drive.StartedAt.Time.Equal(started.Truncate(time.Second)) || drive.CompletedAt == nil {
			t.Fatalf("drive = %+v, want Complete with its first start kept", drive)
		}
		// A report that leaves the drive out, as a process that took the run
		// over sends, keeps the held entry.
		e.clock.Advance(time.Minute)
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, state, ops.StepResuming, 4)); err != nil {
			t.Fatal(err)
		}
		if drives := e.status(wipe).Progress.Drives; len(drives) != 1 || drives[0].State != ops.DriveComplete {
			t.Fatalf("drives = %+v, want the held entry kept", drives)
		}
		// Complete is progress, never proof: custody holds no gate change.
		if gates := e.custody(state.Name).Spec.Holder.OpenGates; len(gates) == 0 {
			t.Fatal("a drive's Complete closed the Cleaning gate")
		}
	})

	t.Run("a step list naming an undeclared step is dropped whole", func(t *testing.T) {
		e, wipe, state := admit(t, 905, "alloc-record-undeclared")
		bad := report(e, state, ops.StepErasing, 1, SiteStep{ops.StepWritingImage, e.clock.Now()}, SiteStep{ops.StepErasing, e.clock.Now()})
		if err := e.coord.AcceptActivity(e.ctx, site(state), bad); !errors.Is(err, ErrActivityRefused) {
			t.Fatalf("an install step on a wipe = %v, want refused", err)
		}
		if status := e.status(wipe); len(status.Steps) != 0 || status.Progress != nil {
			t.Fatalf("status = %+v", status)
		}
	})
}

// object reads the operation as the API server holds it.
func (e *env) object(wipe *ops.DeviceWipe) *ops.DeviceWipe {
	e.t.Helper()
	read := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(wipe), read); err != nil {
		e.t.Fatal(err)
	}
	return read
}

// failWipe has the site report the running wipe failed, and settles.
func (e *env) failWipe(t *testing.T, state *ops.DeviceCustody, wipe *ops.DeviceWipe) {
	t.Helper()
	active := state.Spec.ActiveOperation
	if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: active.Site, Device: state.Name, Operation: active.OperationReference, Fence: active.CurrentFence(), Phase: ops.PhaseFailed,
		Reason: ReasonStepFailed, Message: "the installer stopped"}); err != nil {
		t.Fatal(err)
	}
	e.settle(state.Name)
}
