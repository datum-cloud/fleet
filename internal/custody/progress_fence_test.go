package custody

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestAStepBelongsToTheFenceItWasReportedAt moves a running wipe to a new
// fence and checks that its status drops the earlier fence's step, that a
// late report cannot bring it back, and that the new fence's first report is
// taken whatever its place in the earlier fence's order.
func TestAStepBelongsToTheFenceItWasReportedAt(t *testing.T) {
	e := startEnv(t)
	running := func(t *testing.T, n int, name, allocation string) (*env, *ops.DeviceWipe, SiteActivity) {
		t.Helper()
		e := e.sub(t)
		device := e.verified(name, uid(n), fmt.Sprintf("%064x", n))
		e.allocation(device, allocation, "Releasing")
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.BeginRelease(e.ctx, device.Name, allocation); err != nil {
			t.Fatal(err)
		}
		wipe := e.wipe(device, allocation, 1)
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Name != wipe.Name {
			t.Fatalf("active = %+v, want the wipe admitted", active)
		}
		now := e.clock.Now()
		old := SiteActivity{Device: device.Name, Operation: active.OperationReference, Fence: active.CurrentFence(), Step: ops.WipeStepErasing,
			StepStartedAt: now, ReportedAt: now, Series: now, Sequence: 5}
		if err := e.coord.AcceptActivity(e.ctx, active.Site, old); err != nil {
			t.Fatal(err)
		}
		if progress := e.status(wipe).Progress; progress == nil || progress.Step != ops.WipeStepErasing {
			t.Fatalf("progress = %+v, want Erasing", progress)
		}
		e.clock.Advance(time.Minute)
		return e, wipe, old
	}
	// next is the new fence's first report. Its handoff was created within the
	// second the old one was, so by order alone it comes before the old report.
	next := func(old SiteActivity, active *ops.ActiveOperation) SiteActivity {
		old.Fence, old.Step, old.Sequence = active.CurrentFence(), ops.WipeStepPoweringOff, 1
		return old
	}
	dropsTheOldStep := func(t *testing.T, e *env, wipe *ops.DeviceWipe, old SiteActivity) {
		t.Helper()
		active := e.custody(old.Device).Spec.ActiveOperation
		if active == nil || active.CurrentFence() <= old.Fence {
			t.Fatalf("active = %+v, want a fence above %d", active, old.Fence)
		}
		if progress := e.status(wipe).Progress; progress != nil {
			t.Fatalf("progress = %+v at the new fence, want none", progress)
		}
		if err := e.coord.AcceptActivity(e.ctx, active.Site, old); !errors.Is(err, ErrActivityRefused) {
			t.Fatalf("a late report of the old fence = %v, want it dropped", err)
		}
		if progress := e.status(wipe).Progress; progress != nil {
			t.Fatalf("a late report brought back %+v", progress)
		}
		if err := e.coord.AcceptActivity(e.ctx, active.Site, next(old, active)); err != nil {
			t.Fatal(err)
		}
		e.settle(old.Device)
		if progress := e.status(wipe).Progress; progress == nil || progress.Step != ops.WipeStepPoweringOff {
			t.Fatalf("progress = %+v, want the new fence's step kept", progress)
		}
	}
	// readmit loses custody under the running wipe. Reconciles admit the wipe
	// again above every fence the site saw.
	readmit := func(e *env, old SiteActivity) {
		e.lose(old.Device)
		e.sites.report(old.Device, old.Fence)
	}
	// stop ends the wipe's authority. No wipe is stoppable today, but any kind
	// that reports steps can be.
	stop := func(e *env) {
		kind := e.coord.Registry.Kind("DeviceWipe")
		kind.Stoppable, e.coord.Registry.rules = true, nil
	}
	// until reconciles to the write that moved the fence, before the status
	// is copied from it.
	until := func(t *testing.T, e *env, old SiteActivity) *ops.ActiveOperation {
		t.Helper()
		for range 10 {
			if _, err := e.coord.Reconcile(e.ctx, old.Device); err != nil {
				t.Fatal(err)
			}
			if active := e.custody(old.Device).Spec.ActiveOperation; active != nil && active.CurrentFence() > old.Fence {
				return active
			}
		}
		t.Fatal("the wipe never moved to a new fence")
		return nil
	}

	t.Run("admitted again after custody was lost", func(t *testing.T) {
		e, wipe, old := running(t, 811, "server-example-811", "alloc-fence-readmit")
		readmit(e, old)
		e.settle(old.Device)
		dropsTheOldStep(t, e, wipe, old)
	})

	t.Run("stopped", func(t *testing.T) {
		e, wipe, old := running(t, 812, "server-example-812", "alloc-fence-stop")
		before := e.status(wipe)
		stop(e)
		e.settle(old.Device)
		dropsTheOldStep(t, e, wipe, old)
		// The stop is the same run: nothing says it was admitted again.
		after := e.requirePhase(wipe, before.Phase, ReasonStopping)
		if after.Fence != before.Fence || !after.AdmittedAt.Equal(before.AdmittedAt) || !after.Deadline.Equal(before.Deadline) || after.Admission.Fence != before.Admission.Fence {
			t.Fatalf("the stop changed the admission: %+v, was %+v", after, before)
		}
	})

	for name, move := range map[string]func(e *env, old SiteActivity){
		"readmit": readmit,
		"stop":    func(e *env, _ SiteActivity) { stop(e) },
	} {
		t.Run("a report before the status is copied: "+name, func(t *testing.T) {
			n := map[string]int{"readmit": 813, "stop": 814}[name]
			e, wipe, old := running(t, n, "server-example-fence-"+name, "alloc-fence-early-"+name)
			move(e, old)
			active := until(t, e, old)
			if err := e.coord.AcceptActivity(e.ctx, active.Site, next(old, active)); err != nil {
				t.Fatal(err)
			}
			first := e.status(wipe)
			if first.Progress == nil || first.Progress.Step != ops.WipeStepPoweringOff || first.Fence != active.Fence || !first.AdmittedAt.Equal(&active.AdmittedAt) || (first.Reason == ReasonStopping) != (active.Stop != nil) {
				t.Fatalf("status = %+v, want the new fence and its step in one write", first)
			}
			version := wipe.ResourceVersion
			e.settle(old.Device)
			if e.status(wipe); wipe.ResourceVersion != version {
				t.Fatal("the next reconcile wrote the status again")
			}
		})
	}

	t.Run("a report checked against custody read before the stop", func(t *testing.T) {
		e, wipe, old := running(t, 815, "server-example-815", "alloc-fence-stale-read")
		read := e.custody(old.Device)
		stop(e)
		e.settle(old.Device)
		late := old
		late.Step, late.Sequence = ops.WipeStepVerifying, old.Sequence+1
		behind := e.coordinator(staleCustody{Client: e.admin, read: read})
		if err := behind.AcceptActivity(e.ctx, read.Spec.ActiveOperation.Site, late); !errors.Is(err, ErrActivityRefused) {
			t.Fatalf("a report of the stopped run = %v, want it dropped", err)
		}
		if status := e.status(wipe); status.Progress != nil || status.Reason != ReasonStopping {
			t.Fatalf("status = %+v, want it stopping with no step", status)
		}
	})
}

// staleCustody answers a custody read with an earlier one, as a coordinator
// sees whose read came before another's write.
type staleCustody struct {
	client.Client
	read *ops.DeviceCustody
}

func (c staleCustody) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if state, ok := object.(*ops.DeviceCustody); ok {
		*state = *c.read.DeepCopy()
		return nil
	}
	return c.Client.Get(ctx, key, object, options...)
}
