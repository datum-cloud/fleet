package custody

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestANewDeviceGetsFreeCustody(t *testing.T) {
	e := startEnv(t)
	device := e.device("server-example-001", uid(1), testKeyA)
	e.settle(device.Name)
	custody := e.custody(device.Name)
	if custody.Spec.Holder.Type != ops.HolderNone || custody.Spec.Fence != 0 || custody.Spec.ActiveOperation != nil || custody.Labels[ops.LabelDeviceUID] != string(device.UID) {
		t.Fatalf("new custody = %+v", custody.Spec)
	}
	if len(custody.Finalizers) != 1 || custody.Finalizers[0] != ops.CustodyFinalizer {
		t.Fatalf("finalizers = %v", custody.Finalizers)
	}
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-example"); err != nil {
		t.Fatalf("new custody was not claimable: %v", err)
	}
}

// lose deletes a Device's custody as a forced delete or a restore would.
func (e *env) lose(name string) {
	e.t.Helper()
	custody := e.custody(name)
	custody.Finalizers = nil
	if err := e.admin.Update(e.ctx, custody); err != nil {
		e.t.Fatal(err)
	}
	if err := e.admin.Delete(e.ctx, custody); err != nil && !apierrors.IsNotFound(err) {
		e.t.Fatal(err)
	}
}

func TestCustodyLostUnderAnActiveAllocationStaysHeld(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-051", uid(51), testKeyA)
	allocation := e.allocation(device, "alloc-held", metal.AllocationActive)
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
		t.Fatal(err)
	}
	e.lose(device.Name)
	e.settle(device.Name)
	holder := e.custody(device.Name).Spec.Holder
	if holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != allocation.Name {
		t.Fatalf("recreated custody is held by %+v, not the active allocation", holder)
	}
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-next"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("another allocation claimed the server: %v", err)
	}
}

func TestCustodyLostUnderAReleasingAllocationKeepsTheCleaningGate(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-052", uid(52), testKeyA)
	allocation := e.allocation(device, "alloc-leaving", metal.AllocationReleasing)
	e.lose(device.Name)
	e.settle(device.Name)
	holder := e.custody(device.Name).Spec.Holder
	if holder.Type != ops.HolderRelease || holder.AllocationRef == nil || holder.AllocationRef.Name != allocation.Name || !slices.Contains(holder.OpenGates, ops.GateCleaning) {
		t.Fatalf("recreated custody is held by %+v, not the release with its cleaning gate", holder)
	}
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-next"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("another allocation claimed the unwiped server: %v", err)
	}
}

func TestCustodyLostAfterTheReleaseIsFree(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-053", uid(53), testKeyA)
	e.allocation(device, "alloc-gone", metal.AllocationReleased)
	e.lose(device.Name)
	e.settle(device.Name)
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("a Released allocation still holds the server: %+v", holder)
	}
}

// An operation whose custody was lost while it ran is decided again. A
// refusal then keeps the record that it was admitted, because it may have run.
func TestCustodyLostUnderARunningOperationKeepsItsAdmission(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-054", uid(54), testKeyA)
	operation := e.staffOp(device, "ok")
	e.settle(device.Name)
	before := e.requirePhase(operation, ops.PhaseAdmitted, "")
	e.allocation(device, "alloc-other", metal.AllocationActive)
	e.lose(device.Name)
	e.settle(device.Name)
	after := e.requirePhase(operation, ops.PhaseFailed, ReasonHolderMismatch)
	if after.Admission == nil || after.Admission.Fence != before.Admission.Fence || !after.AdmittedAt.Equal(before.AdmittedAt) {
		t.Fatalf("the refusal records admission %+v at %v, not %+v at %v", after.Admission, after.AdmittedAt, before.Admission, before.AdmittedAt)
	}
	if after.Fence != before.Fence || !after.Deadline.Equal(before.Deadline) || after.InputDigest != before.InputDigest || after.Snapshot == nil || after.Snapshot.SystemUUID != before.Snapshot.SystemUUID {
		t.Fatalf("the refusal records %+v, want what the admission recorded: %+v", after, before)
	}
}

// Custody is lost after an operation was admitted. Custody holds the server for it until its own deadline, whatever phase it had
// and also while no site serves its Device, and it then ends with its outcome
// unknown.
func TestAnOperationIsHeldToItsDeadlineAfterCustodyIsLost(t *testing.T) {
	e := startEnv(t)
	n := 5600
	fresh := func(e *env) *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%d", n), uid(n), fmt.Sprintf("%064x", n))
	}
	// requireHeld requires that custody holds the server for the run that
	// before describes, and that nothing delivers it.
	requireHeld := func(e *env, device *inventory.Device, operation ops.Operation, before ops.OperationStatus) {
		e.t.Helper()
		held := e.requirePhase(operation, before.Phase, ReasonCustodyLost)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Name != operation.GetName() || active.Fence <= before.Fence || !active.Deadline.Equal(before.Deadline) || active.InputDigest != before.InputDigest {
			e.t.Fatalf("active = %+v, want %s at a fence above %d with the deadline %v", active, operation.GetName(), before.Fence, before.Deadline)
		}
		// The courier delivers only at the fence the status shows.
		if held.Fence != before.Fence || !held.AdmittedAt.Equal(before.AdmittedAt) || held.Evidence != nil || held.Waiting != nil || len(held.Conditions) != 0 || !LostRun(&held, *active) {
			e.t.Fatalf("status = %+v, want the record of the run at fence %d and no progress", held, before.Fence)
		}
		version := operation.GetResourceVersion()
		e.settle(device.Name)
		if e.status(operation); operation.GetResourceVersion() != version {
			e.t.Fatal("a hold that did not change was written again")
		}
	}
	requireUnknownEnd := func(e *env, device *inventory.Device, operation ops.Operation, before ops.OperationStatus) {
		e.t.Helper()
		e.clock.Advance(before.Deadline.Add(DefaultSkewMargin).Sub(e.clock.Now()) - time.Second)
		e.settle(device.Name)
		e.requirePhase(operation, before.Phase, ReasonCustodyLost)
		e.clock.Advance(2 * time.Second)
		e.settle(device.Name)
		if after := e.requirePhase(operation, ops.PhaseFailed, ReasonDeadlineExceeded); !MayHaveRun(after) || !after.AdmittedAt.Equal(before.AdmittedAt) {
			e.t.Fatalf("the end does not show that it may have run: %+v", after)
		}
	}

	for _, phase := range []ops.Phase{ops.PhaseAdmitted, ops.PhaseDispatched, ops.PhaseVerifying} {
		for name, served := range map[string]bool{"a site serves the Device": true, "no site serves the Device": false} {
			t.Run(string(phase)+", "+name, func(t *testing.T) {
				e := e.sub(t)
				device := fresh(e)
				operation := e.staffOp(device, "ok")
				e.settle(device.Name)
				if phase != ops.PhaseAdmitted {
					if err := e.result(device.Name, phase, ""); err != nil {
						t.Fatal(err)
					}
					e.settle(device.Name)
				}
				before := e.requirePhase(operation, phase, "")
				if !served {
					e.sites.serve(device.Name, true)
				}
				e.lose(device.Name)
				// A staff operation expires while it waits to be admitted. This
				// one was admitted, so it does not.
				e.clock.Advance(DefaultStaffExpiry + time.Second)
				e.settle(device.Name)
				requireHeld(e, device, operation, before)
				if holder := e.custody(device.Name).Spec.Holder.Type; holder != ops.HolderService {
					t.Fatalf("the holder is %s, so an allocation could claim the server", holder)
				}
				// The lost run's own result proves nothing to the new admission.
				late := SiteResult{Site: testSite, Device: device.Name, Operation: reference("DeviceTestStaffOperation", operation), Fence: before.Fence, Phase: ops.PhaseSucceeded, Evidence: []byte(`{"before":"Off","after":"On"}`)}
				if err := e.coord.AcceptResult(e.ctx, late); !errors.Is(err, ErrStaleFence) {
					t.Fatalf("a result of the lost run = %v, want it stale", err)
				}
				requireUnknownEnd(e, device, operation, before)
				if spec := e.custody(device.Name).Spec; spec.ActiveOperation != nil || spec.Holder.Type != ops.HolderNone {
					t.Fatalf("custody = %+v, want it free after the deadline", spec)
				}
			})
		}
	}

	// Custody is created held for service in the write that creates it, so no
	// allocation claims the server before the operation is admitted to hold it.
	t.Run("an allocation claims at once", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		before := e.requirePhase(operation, ops.PhaseAdmitted, "")
		e.lose(device.Name)
		if _, err := e.coord.Reconcile(e.ctx, device.Name); err != nil {
			t.Fatal(err)
		}
		if spec := e.custody(device.Name).Spec; spec.Holder.Type != ops.HolderService || spec.ActiveOperation != nil {
			t.Fatalf("new custody = %+v, want it held for service with nothing active", spec)
		}
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-early"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("an allocation claimed the server: %v", err)
		}
		e.settle(device.Name)
		requireHeld(e, device, operation, before)
	})

	t.Run("the operation is deleted before it is held", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		e.lose(device.Name)
		if _, err := e.coord.Reconcile(e.ctx, device.Name); err != nil {
			t.Fatal(err)
		}
		if err := e.admin.Delete(e.ctx, operation); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if holder := e.custody(device.Name).Spec.Holder.Type; holder != ops.HolderNone {
			t.Fatalf("the holder is %s, want none once nothing is left to hold for", holder)
		}
	})

	t.Run("the Device is deleted before it is held", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		e.lose(device.Name)
		if _, err := e.coord.Reconcile(e.ctx, device.Name); err != nil {
			t.Fatal(err)
		}
		if spec := e.custody(device.Name).Spec; spec.Holder.Type != ops.HolderService || spec.ActiveOperation != nil {
			t.Fatalf("new custody = %+v, want it held for service with nothing active", spec)
		}
		if err := e.admin.Delete(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), &ops.DeviceCustody{}); !apierrors.IsNotFound(err) {
			t.Fatalf("custody of a deleted Device = %v, want it gone", err)
		}
	})

	t.Run("its allocation is being released", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		allocation := e.allocation(device, "alloc-lost-leaving", metal.AllocationActive)
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
			t.Fatal(err)
		}
		operation := e.providerOp(device, allocation.Name, "ok")
		e.settle(device.Name)
		before := e.requirePhase(operation, ops.PhaseAdmitted, "")
		allocation.Status.Phase = metal.AllocationReleasing
		if err := e.admin.Status().Update(e.ctx, allocation); err != nil {
			t.Fatal(err)
		}
		e.lose(device.Name)
		e.settle(device.Name)
		requireHeld(e, device, operation, before)
		if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderRelease || !slices.Contains(holder.OpenGates, ops.GateCleaning) {
			t.Fatalf("holder = %+v, want the release with its cleaning gate", holder)
		}
		requireUnknownEnd(e, device, operation, before)
	})

	t.Run("other operations wait for it", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		allocation := e.allocation(device, "alloc-lost-queue", metal.AllocationActive)
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
			t.Fatal(err)
		}
		operation := e.providerOp(device, allocation.Name, "ok")
		e.settle(device.Name)
		before := e.requirePhase(operation, ops.PhaseAdmitted, "")
		next := e.providerOp(device, allocation.Name, "next")
		e.settle(device.Name)
		e.lose(device.Name)
		e.settle(device.Name)
		requireHeld(e, device, operation, before)
		e.requirePhase(next, ops.PhasePending, ReasonOperationInProgress)
	})

	// Custody runs another operation, so nothing holds the server for this one
	// yet. A phase never moves back, so it waits in the phase it had.
	t.Run("another operation runs", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		allocation := e.allocation(device, "alloc-lost-behind", metal.AllocationActive)
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
			t.Fatal(err)
		}
		running := e.providerOp(device, allocation.Name, "ok")
		e.settle(device.Name)
		e.requirePhase(running, ops.PhaseAdmitted, "")
		at := metav1.NewTime(e.clock.Now())
		deadline := metav1.NewTime(e.clock.Now().Add(time.Hour))
		operation := e.providerOp(device, allocation.Name, "behind")
		operation.Status = ops.OperationStatus{Phase: ops.PhaseDispatched, Fence: 1, Admission: admitted(1), AdmittedAt: &at, Deadline: &deadline}
		if err := e.admin.Status().Update(e.ctx, operation); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		after := e.requirePhase(operation, ops.PhaseDispatched, ReasonOperationInProgress)
		waiting := meta.FindStatusCondition(after.Conditions, ops.ConditionWaiting)
		if waiting == nil || waiting.Message != after.Message || !MayHaveRun(after) || !after.AdmittedAt.Equal(&at) {
			t.Fatalf("status = %+v, want it to say what it waits for and keep its admission", after)
		}
	})
}

// The coordinator records an admission in the operation before custody names it,
// and delivers nothing before the status says Admitted. An operation that does
// not say so yet was handed to no site, so it is still sent.
func TestAnOperationThatNeverReadAdmittedIsStillSent(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-057", uid(57), testKeyA)
	operation := e.staffOp(device, "ok")
	for range 10 {
		if e.custody(device.Name).Spec.ActiveOperation != nil {
			break
		}
		if _, err := e.coord.Reconcile(e.ctx, device.Name); err != nil {
			t.Fatal(err)
		}
	}
	if status := e.status(operation); status.Admission == nil || status.AdmittedAt != nil || status.Phase.Running() {
		t.Fatalf("status = %+v, want only the record of the admission", status)
	}
	e.lose(device.Name)
	e.settle(device.Name)
	status := e.requirePhase(operation, ops.PhaseAdmitted, "")
	active := e.custody(device.Name).Spec.ActiveOperation
	if active == nil || status.Fence != active.Fence || LostRun(&status, *active) {
		t.Fatalf("status = %+v and active = %+v, want an admission that is delivered", status, active)
	}
	if err := e.result(device.Name, ops.PhaseSucceeded, `{"before":"Off","after":"On"}`); err != nil {
		t.Fatal(err)
	}
	e.settle(device.Name)
	e.requirePhase(operation, ops.PhaseSucceeded, "")
}

// The admission record is written before the custody update that admits. When
// that update never landed, nothing ran, and a refusal drops the record.
func TestRefusalDropsAnAdmissionCustodyNeverMade(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-055", uid(55), testKeyA)
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-other"); err != nil {
		t.Fatal(err)
	}
	operation := e.staffOp(device, "ok")
	e.markAdmitted(operation, 3)
	e.settle(device.Name)
	if status := e.requirePhase(operation, ops.PhaseFailed, ReasonHolderMismatch); status.Admission != nil || status.AdmittedAt != nil {
		t.Fatalf("a refusal that admitted nothing records admission %+v at %v", status.Admission, status.AdmittedAt)
	}
}

func TestLifecycle(t *testing.T) {
	e := startEnv(t)
	n := 100
	fresh := func() *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%03d", n), uid(n), fmt.Sprintf("%064x", n))
	}

	t.Run("holder transitions None Allocation Release None", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-a"); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-b"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("a second allocation claimed the server: %v", err)
		}
		if err := e.coord.BeginRelease(e.ctx, device.Name, "alloc-b"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("another allocation released the server: %v", err)
		}
		if err := e.coord.BeginRelease(e.ctx, device.Name, "alloc-a"); err != nil {
			t.Fatal(err)
		}
		custody := e.custody(device.Name)
		if custody.Spec.Holder.Type != ops.HolderRelease || !slices.Equal(custody.Spec.Holder.OpenGates, ops.ReleaseGates) {
			t.Fatalf("release holder = %+v", custody.Spec.Holder)
		}
		if err := e.coord.CloseGate(e.ctx, device.Name, "alloc-a", "Invented"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("an unknown gate closed: %v", err)
		}
		for index, gate := range ops.ReleaseGates {
			e.settle(device.Name)
			if holder := e.custody(device.Name).Spec.Holder.Type; holder != ops.HolderRelease {
				t.Fatalf("left Release with %d gates open: %s", len(ops.ReleaseGates)-index, holder)
			}
			if err := e.coord.CloseGate(e.ctx, device.Name, "alloc-a", gate); err != nil {
				t.Fatal(err)
			}
		}
		e.settle(device.Name)
		if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone || holder.AllocationRef != nil {
			t.Fatalf("holder after release = %+v", holder)
		}
	})

	t.Run("holder transitions None Service None and Service Retired", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		if holder := e.custody(device.Name).Spec.Holder.Type; holder != ops.HolderService {
			t.Fatalf("holder = %s", holder)
		}
		if err := e.result(device.Name, ops.PhaseSucceeded, `{"before":"Off","after":"On"}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		custody := e.custody(device.Name)
		status := e.requirePhase(operation, ops.PhaseSucceeded, "")
		if custody.Spec.Holder.Type != ops.HolderNone || custody.Spec.LastResult == nil || evidenceOf(t, custody.Spec.LastResult.Evidence.Raw) != (testEvidence{Before: "Off", After: "On"}) || status.Evidence == nil || evidenceOf(t, status.Evidence.Raw) != (testEvidence{Before: "Off", After: "On"}) {
			t.Fatalf("after success: custody %+v status %+v", custody.Spec, status)
		}
	})

	t.Run("inventory retirement of a free Device, finalizer removal and deletion", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		for _, lifecycle := range []inventory.DeviceLifecycle{inventory.DeviceDecommissioning, inventory.DeviceRetired} {
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
				t.Fatal(err)
			}
			device.Spec.Lifecycle = lifecycle
			if err := e.admin.Update(e.ctx, device); err != nil {
				t.Fatal(err)
			}
		}
		e.settle(device.Name)
		custody := e.custody(device.Name)
		if custody.Spec.Holder.Type != ops.HolderRetired {
			t.Fatalf("holder = %s", custody.Spec.Holder.Type)
		}
		// Retired is terminal.
		custody.Spec.Holder = ops.Holder{Type: ops.HolderNone}
		if err := e.admin.Update(e.ctx, custody); !apierrors.IsInvalid(err) {
			t.Fatalf("custody left Retired: %v", err)
		}
		if err := e.admin.Delete(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(custody), &ops.DeviceCustody{}); !apierrors.IsNotFound(err) {
			t.Fatalf("custody of a server nobody held survived its retired Device: %v", err)
		}
	})

	t.Run("custody being deleted keeps its finalizer until Retired", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		custody := e.custody(device.Name)
		if err := e.admin.Delete(e.ctx, custody); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if custody = e.custody(device.Name); custody.DeletionTimestamp.IsZero() || !slices.Contains(custody.Finalizers, ops.CustodyFinalizer) {
			t.Fatalf("finalizer removed from a live holder: %+v", custody.ObjectMeta)
		}
	})

	t.Run("pending operations are admitted oldest first", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-q"); err != nil {
			t.Fatal(err)
		}
		e.providerOp(device, "alloc-q", "first")
		e.settle(device.Name)
		// Creation times have one-second resolution.
		time.Sleep(1100 * time.Millisecond)
		second := e.installation(device, "alloc-q", "request-second")
		time.Sleep(1100 * time.Millisecond)
		third := e.installation(device, "alloc-q", "request-third")
		e.settle(device.Name)
		e.requirePhase(second, ops.PhasePending, ReasonOperationInProgress)
		e.requirePhase(third, ops.PhasePending, ReasonOperationInProgress)
		if err := e.result(device.Name, ops.PhaseSucceeded, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(second, ops.PhaseAdmitted, "")
		e.requirePhase(third, ops.PhasePending, ReasonOperationInProgress)
	})

	t.Run("a newer pending operation supersedes an older one for the same authority", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-s"); err != nil {
			t.Fatal(err)
		}
		running := e.installation(device, "alloc-s", "request-running")
		e.settle(device.Name)
		e.requirePhase(running, ops.PhaseAdmitted, "")
		older := e.providerOp(device, "alloc-s", "older")
		time.Sleep(1100 * time.Millisecond)
		newer := e.providerOp(device, "alloc-s", "newer")
		e.settle(device.Name)
		e.requirePhase(older, ops.PhaseCancelled, ReasonSuperseded)
		e.requirePhase(newer, ops.PhasePending, ReasonOperationInProgress)
	})

	t.Run("a holder change cancels pending operations that no longer match", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-c"); err != nil {
			t.Fatal(err)
		}
		running := e.installation(device, "alloc-c", "request-a")
		e.settle(device.Name)
		pending := e.installation(device, "alloc-c", "request-b")
		e.settle(device.Name)
		e.requirePhase(pending, ops.PhasePending, ReasonOperationInProgress)
		// The Machine is deleted while the installation runs.
		if err := e.coord.BeginRelease(e.ctx, device.Name, "alloc-c"); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(pending, ops.PhaseCancelled, ReasonHolderMismatch)
		// The running installation still reports under its fence.
		if err := e.result(device.Name, ops.PhaseSucceeded, `{"steps":[{"name":"Installer","completedAt":"2026-01-02T03:04:05Z"}]}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(running, ops.PhaseSucceeded, "")
		if holder := e.custody(device.Name).Spec.Holder.Type; holder != ops.HolderRelease {
			t.Fatalf("holder = %s", holder)
		}
	})

	t.Run("a result with a stale fence is rejected and changes nothing", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		e.staffOp(device, "ok")
		e.settle(device.Name)
		custody := e.custody(device.Name)
		active := custody.Spec.ActiveOperation
		stale := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence - 1, Phase: ops.PhaseSucceeded}
		if err := e.coord.AcceptResult(e.ctx, stale); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("stale result: %v", err)
		}
		other := stale
		other.Fence = active.Fence
		other.Operation.Name = "another-operation"
		if err := e.coord.AcceptResult(e.ctx, other); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("result for another operation: %v", err)
		}
		after := e.custody(device.Name)
		if after.ResourceVersion != custody.ResourceVersion {
			t.Fatalf("after stale results: %+v", after.Spec)
		}
	})

	t.Run("results move phases forward only and check evidence", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		fence := e.custody(device.Name).Spec.Fence
		for _, phase := range []ops.Phase{ops.PhaseDispatched, ops.PhaseVerifying, ops.PhaseDispatched} {
			if err := e.result(device.Name, phase, ""); err != nil {
				t.Fatal(err)
			}
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseVerifying, "")
		if err := e.result(device.Name, ops.PhaseSucceeded, `{"before":"On","password":"secret"}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		// Evidence outside the kind's schema proves nothing: the operation
		// fails, custody is freed and the fence rises.
		e.requirePhase(operation, ops.PhaseFailed, ReasonInvalidEvidence)
		if custody := e.custody(device.Name); custody.Spec.ActiveOperation != nil || custody.Spec.Holder.Type != ops.HolderNone || custody.Spec.Fence != fence+1 {
			t.Fatalf("after invalid evidence: %+v", custody.Spec)
		}
	})

	t.Run("a passed deadline fails the operation and frees custody", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		active := *e.custody(device.Name).Spec.ActiveOperation
		e.clock.Advance(testDeadline + DefaultSkewMargin - time.Second)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		e.clock.Advance(time.Second)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDeadlineExceeded)
		custody := e.custody(device.Name)
		if custody.Spec.ActiveOperation != nil || custody.Spec.Holder.Type != ops.HolderNone || custody.Spec.Fence != active.Fence+1 {
			t.Fatalf("after the deadline: %+v", custody.Spec)
		}
		// A late result for the ended operation changes nothing.
		late := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded}
		if err := e.coord.AcceptResult(e.ctx, late); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("late result: %v", err)
		}
		// The caller submits again and the new operation is admitted. Staff
		// operations expire by the API server's clock, so bring the
		// coordinator's clock back.
		e.clock.Advance(-(testDeadline + DefaultSkewMargin))
		e.discover(device, fmt.Sprintf("%064x", n), e.clock.Now())
		again := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(again, ops.PhaseAdmitted, "")
	})
}

func evidenceOf(t *testing.T, raw []byte) testEvidence {
	t.Helper()
	var evidence testEvidence
	if err := jsonUnmarshal(raw, &evidence); err != nil {
		t.Fatal(err)
	}
	return evidence
}
