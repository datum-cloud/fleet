package staging

import (
	"context"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// heldWipe is a site whose wipe waits until released, then runs as the
// wrapped kind does.
type heldWipe struct {
	site.Kind
	release <-chan struct{}
}

func (h heldWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	select {
	case <-h.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return h.Kind.Run(ctx, work)
}

// runningWipe drives the release of a deleted Machine until custody runs its
// wipe, and returns the wipe.
func (s *stack) runningWipe(pass func()) *ops.DeviceWipe {
	s.t.Helper()
	var wipe *ops.DeviceWipe
	s.until("the release wipe runs", func() bool {
		pass()
		var wipes ops.DeviceWipeList
		if err := s.admin.List(s.ctx, &wipes, client.InNamespace(providerNamespace)); err != nil {
			return false
		}
		for index := range wipes.Items {
			candidate := &wipes.Items[index]
			state := s.custody(candidate.Spec.DeviceRef.Name)
			if active := state.Spec.ActiveOperation; active != nil && active.Name == candidate.Name && candidate.Status.Fence == active.Fence && candidate.Status.Phase.Running() {
				wipe = candidate
				return true
			}
		}
		return false
	})
	return wipe
}

// report is the site's progress report for the wipe at its fence. Its series
// is later than any the site itself writes, so the site's own reports, which
// say nothing of the drives, never replace it.
func (s *stack) report(wipe *ops.DeviceWipe, sequence int64, step string, drives ...custody.SiteDrive) {
	s.t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	activity := custody.SiteActivity{Device: wipe.Spec.DeviceRef.Name, Operation: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: wipe.Status.Fence,
		Step: step, StepStartedAt: now, ReportedAt: now, Series: now.Add(time.Hour), Sequence: sequence, Drives: drives}
	if err := s.loop.Coordinator.AcceptActivity(s.ctx, siteName, activity); err != nil {
		s.t.Fatal(err)
	}
}

func driveErase(machine *fleetv1.Machine, name string) *fleetv1.DriveErase {
	if machine.Status.Storage == nil {
		return nil
	}
	for _, drive := range machine.Status.Storage.Drives {
		if drive.Name == name {
			return drive.Erase
		}
	}
	return nil
}

func eraseStep(machine *fleetv1.Machine) string {
	if machine.Status.Release == nil || machine.Status.Release.Erase == nil {
		return ""
	}
	return machine.Status.Release.Erase.Step
}

// TestADeletedMachineShowsItsEraseProgress deletes a Machine and reports its
// release wipe's progress. The Machine shows the customer step and the drive's
// erase by its manifest name, is written only when either changes, and reads
// Erased for every drive only once custody closed the Cleaning gate on the
// wipe's evidence. Neither the finalizer nor the release's gates wait for it.
func TestADeletedMachineShowsItsEraseProgress(t *testing.T) {
	s := startStack(t)
	s.server(1)
	claim := s.claim("erasing")
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	release := make(chan struct{})
	s.kinds["DeviceWipe"] = heldWipe{s.kinds["DeviceWipe"], release}
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	writes := 0
	handler := s.handlerFor(countingStatus(s.public, &writes), consumerProject)
	pass := func() { handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)) }
	wipe := s.runningWipe(pass)
	pass()
	got := s.get(claim)
	if erase := driveErase(got, "disk-0"); erase == nil || erase.State != fleetv1.DriveErasePending || eraseStep(got) != "" {
		t.Fatalf("before the first report: step %q, erase %+v", eraseStep(got), erase)
	}

	s.report(wipe, 1, ops.StepErasing, custody.SiteDrive{Name: "disk-0", State: ops.DriveErasing, ErasedPercent: 42, StartedAt: ptrTime(time.Now())})
	pass()
	got = s.get(claim)
	erase := driveErase(got, "disk-0")
	if eraseStep(got) != fleetv1.EraseStepErasing || erase == nil || erase.State != fleetv1.DriveErasing || erase.Percent == nil || *erase.Percent != 42 || erase.StartedAt == nil {
		t.Fatalf("erasing: step %q, erase %+v", eraseStep(got), erase)
	}
	// A restarted reconciler with nothing changed writes nothing.
	before := writes
	pass()
	pass()
	if writes != before {
		t.Fatalf("status was written %d times with nothing changed", writes-before)
	}

	s.report(wipe, 2, ops.StepVerifying, custody.SiteDrive{Name: "disk-0", State: ops.DriveComplete, ErasedPercent: 100, VerifiedPercent: 100, StartedAt: ptrTime(time.Now()), CompletedAt: ptrTime(time.Now())})
	pass()
	got = s.get(claim)
	erase = driveErase(got, "disk-0")
	if eraseStep(got) != fleetv1.EraseStepVerifying || erase == nil || erase.State != fleetv1.DriveErased || erase.Percent != nil || erase.ErasedAt == nil {
		t.Fatalf("verifying: step %q, erase %+v", eraseStep(got), erase)
	}
	// Progress is not proof: the release still holds its Cleaning gate.
	state := s.custody(wipe.Spec.DeviceRef.Name)
	if state.Spec.Holder.Type != ops.HolderRelease || !containsGate(state.Spec.Holder.OpenGates, ops.GateCleaning) {
		t.Fatalf("holder = %+v, want the Cleaning gate open", state.Spec.Holder)
	}

	close(release)
	checked := false
	s.until("the release ends and the Machine goes", func() bool {
		pass()
		current := &fleetv1.Machine{}
		if err := s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), current); apierrors.IsNotFound(err) {
			return true
		} else if err != nil {
			return false
		}
		state := s.custody(wipe.Spec.DeviceRef.Name)
		gateClosed := state.Spec.Holder.Type == ops.HolderRelease && !containsGate(state.Spec.Holder.OpenGates, ops.GateCleaning)
		if erase := driveErase(current, "disk-0"); gateClosed && erase != nil && erase.State == fleetv1.DriveErased && eraseStep(current) == "" {
			checked = true
		}
		return false
	})
	if !checked {
		t.Fatal("the Machine never read its drives erased between the checked result and its removal")
	}
}

func containsGate(gates []ops.ReleaseGate, gate ops.ReleaseGate) bool {
	for _, open := range gates {
		if open == gate {
			return true
		}
	}
	return false
}

func ptrTime(at time.Time) *time.Time { return &at }

// TestAWipesProgressWakesItsDeletedMachine runs the manager over a deleted
// Machine whose wipe runs. A progress report changes only the wipe, and the
// release controller's watch of wipes wakes the Machine to show it, long
// before the release's own retry comes round again.
func TestAWipesProgressWakesItsDeletedMachine(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	s.server(1)
	project := s.project()
	claim, held := s.bindIn(project, "woken")
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.kinds["DeviceWipe"] = heldWipe{s.kinds["DeviceWipe"], release}
	if err := project.Client.Delete(s.ctx, s.getIn(project.Client, claim)); err != nil {
		t.Fatal(err)
	}
	passes := s.countPasses(held)
	s.startManager(project, consumerProject.UID)
	wipe := s.runningWipe(func() {})
	s.eventually("the Machine shows its drive Pending", func() bool {
		erase := driveErase(s.getIn(project.Client, claim), "disk-0")
		return erase != nil && erase.State == fleetv1.DriveErasePending
	})
	// The release retries with a wait that doubles each time. Once it has
	// waited 3s, the retry after the next one is at least 6s away.
	waited := s.quiet(passes, 3*time.Second)
	s.eventually("the release retries once more", func() bool { return passes.Load() > waited })
	s.quiet(passes, 500*time.Millisecond)
	s.report(wipe, 1, ops.StepErasing, custody.SiteDrive{Name: "disk-0", State: ops.DriveErasing, ErasedPercent: 7})
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := s.getIn(project.Client, claim)
		if erase := driveErase(got, "disk-0"); eraseStep(got) == fleetv1.EraseStepErasing && erase != nil && erase.Percent != nil && *erase.Percent == 7 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the wipe's report did not wake the Machine")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
