package allocation

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/simwork"
)

// quota records reservations by Machine.
type quota struct {
	mu   sync.Mutex
	held map[string]bool
}

func (q *quota) Acquire(_ context.Context, machine Machine) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held == nil {
		q.held = map[string]bool{}
	}
	q.held[string(machine.UID)] = true
	return "fleet-machine-" + string(machine.UID)[len(machine.UID)-3:], nil
}

func (q *quota) Release(_ context.Context, machine Machine) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.held, string(machine.UID))
	return nil
}

func (q *quota) holds(machine Machine) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.held[string(machine.UID)]
}

// TestAMachineDeletedWhileWaitingReleasesItsQuota covers the window between
// the quota claim and the allocation: a Machine that reserved quota but
// found no capacity still releases its claim when it is deleted.
func TestAMachineDeletedWhileWaitingReleasesItsQuota(t *testing.T) {
	e := startEnv(t)
	q := &quota{}
	e.allocator.Quota = q
	if _, err := e.allocator.Allocate(e.ctx, e.request(1)); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("allocate without capacity = %v", err)
	}
	if !q.holds(machine(1)) {
		t.Fatal("the quota claim was not reserved before the allocation")
	}
	released, err := e.allocator.ReleaseMachine(e.ctx, machine(1))
	if err != nil || !released || q.holds(machine(1)) {
		t.Fatalf("release = %v, %v; quota still held %v", released, err, q.holds(machine(1)))
	}
}

// TestAnAllocationThatNeverHeldItsDeviceIsDeleted releases an allocation a
// crash left before it claimed custody, without touching custody. Its record
// goes, so the server still counts as one nobody held.
func TestAnAllocationThatNeverHeldItsDeviceIsDeleted(t *testing.T) {
	e := startEnv(t)
	q := &quota{}
	e.allocator.Quota = q
	device := e.server(1)
	if _, err := q.Acquire(e.ctx, machine(1)); err != nil {
		t.Fatal(err)
	}
	orphan, err := e.allocator.newAllocation(context.Background(), e.request(1), e.capacity(device.Name), e.device(device.Name), fleetv1.Hardware{}, "fleet-machine-601")
	if err != nil {
		t.Fatal(err)
	}
	e.create(orphan)
	before := e.custody(device.Name)
	released, err := e.allocator.ReleaseMachine(e.ctx, machine(1))
	if err != nil || !released {
		t.Fatalf("release = %v, %v", released, err)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(orphan), orphan); !apierrors.IsNotFound(err) {
		t.Fatalf("allocation = %+v, %v", orphan.Status, err)
	}
	if earlier, err := custody.EarlierHolder(e.ctx, e.admin, e.device(device.Name), ""); err != nil || earlier != "" {
		t.Fatalf("earlier holder = %q, %v", earlier, err)
	}
	if after := e.custody(device.Name); after.ResourceVersion != before.ResourceVersion || q.holds(machine(1)) {
		t.Fatalf("custody changed (%s -> %s) or quota held %v", before.ResourceVersion, after.ResourceVersion, q.holds(machine(1)))
	}
}

// TestAReleaseGoesOnAfterCustodyWasLost loses the custody of an Active
// allocation. The coordinator creates it again held for that allocation, so
// the server is not offered, and the release begins as usual with every
// gate open.
func TestAReleaseGoesOnAfterCustodyWasLost(t *testing.T) {
	e := startEnv(t)
	q := &quota{}
	e.allocator.Quota = q
	device := e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	// Custody's finalizer keeps a held record, so losing it takes force.
	state := e.custody(device.Name)
	state.Finalizers = nil
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Delete(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	e.until("the coordinator creates custody again held for the allocation", func() bool {
		state := e.custody(device.Name)
		return state != nil && state.DeletionTimestamp.IsZero() && state.Spec.Holder.Type == ops.HolderAllocation &&
			state.Spec.Holder.AllocationRef != nil && state.Spec.Holder.AllocationRef.Name == allocation.Name
	})
	if released, err := e.allocator.Release(e.ctx, allocation, machine(1)); released || err != nil {
		t.Fatalf("release = %v, %v, want a release that began", released, err)
	}
	holder := e.custody(device.Name).Spec.Holder
	if holder.Type != ops.HolderRelease || !slices.Contains(holder.OpenGates, ops.GateCleaning) || !q.holds(machine(1)) {
		t.Fatalf("holder = %+v, quota held %v; the release must keep the cleaning gate and the quota", holder, q.holds(machine(1)))
	}
}

// TestAServerAnAllocationStillNamesIsNotOffered frees custody under an
// Active allocation, as a restored or hand-edited record would. Custody
// alone then reads free, but the allocation was never released and its
// disks were never wiped, so neither the allocator nor a custody claim
// gives the server to another Machine.
func TestAServerAnAllocationStillNamesIsNotOffered(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	state := e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	if !Free(e.custody(device.Name), device) {
		t.Fatal("the fixture's custody does not read free")
	}
	e.until("the capacity says an allocation still names the server", func() bool {
		available := apiMeta.FindStatusCondition(e.capacity(device.Name).Status.Conditions, custody.ConditionAvailable)
		return available != nil && available.Status == metav1.ConditionFalse && available.Reason == "StillAllocated"
	})
	if other, err := e.allocator.Allocate(e.ctx, e.request(2)); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("the server was offered again: %+v, %v", other, err)
	}
	if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, "another-allocation"); !errors.Is(err, custody.ErrUnavailable) {
		t.Fatalf("custody gave the server to another allocation: %v", err)
	}
	if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
		t.Fatalf("the allocation that names the server could not take it back: %v", err)
	}
	// With custody free again the release stops and says so, and it goes on
	// once custody names the allocation.
	state = e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if released, err := e.allocator.ReleaseMachine(e.ctx, machine(1)); released || !errors.Is(err, ErrCustodyLost) {
			t.Fatalf("release = %v, %v, want %v", released, err, ErrCustodyLost)
		}
		e.requireStopped(allocation, custody.ReasonCustodyLost, "custody no longer names the allocation")
	}
	if allocation.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("allocation is %s", allocation.Status.Phase)
	}
	if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
		t.Fatal(err)
	}
	if released, err := e.allocator.ReleaseMachine(e.ctx, machine(1)); released || err != nil {
		t.Fatalf("release = %v, %v", released, err)
	}
	e.requireStopped(allocation, "", "")
	e.release(allocation, machine(1))
}

// TestAFailingWipeGetsNewStepsThenStops gives a wipe that ends Failed, which
// sent nothing, a new step up to the bound, then stops the release with the
// Cleaning gate open and the Device still in Release.
func TestAFailingWipeGetsNewStepsThenStops(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	// Discovery now reports a second drive the site does not enroll. Every
	// wipe plans it, and the site refuses each one before anything is sent.
	e.addDrive(device.Name, "disk-1")
	e.releaseUntilWipeFails(held, machine(1), "the release freed a server whose wipe cannot succeed")
	e.requireEveryWipeStepFailed(held, custody.ReasonTargetDisks)
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(held.Name, maxWipeSteps+1)}, &ops.DeviceWipe{}); err == nil {
		t.Fatal("a wipe step past the bound was created")
	}
	e.requireReleaseStillOpen(device, held)
	e.requireStopped(held, custody.ReasonWipeFailed, custody.ReasonTargetDisks)
	before := held.ResourceVersion
	if _, err := e.allocator.ReleaseMachine(e.ctx, machine(1)); !errors.Is(err, ErrWipeFailed) {
		t.Fatalf("release = %v", err)
	}
	if e.requireStopped(held, custody.ReasonWipeFailed, custody.ReasonTargetDisks); held.ResourceVersion != before {
		t.Fatal("each retry writes the same condition again")
	}
}

// oneDriveWipe wipes every planned drive, as the simulator does, but its
// evidence names only the first one.
type oneDriveWipe struct{ simwork.Wipe }

func (k oneDriveWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	result, err := k.Wipe.Run(ctx, work)
	if err != nil {
		return nil, err
	}
	evidence := result.(ops.WipeEvidence)
	evidence.WipedDisks = evidence.WipedDisks[:1]
	return evidence, nil
}

// TestEvidenceForOneOfTwoDrivesDoesNotFreeTheServer gives a server two
// drives and a site whose wipe evidence names only one of them. That
// evidence does not show the other drive was wiped, so no wipe succeeds, the
// Cleaning gate stays open and the server is not freed for the next holder.
func TestEvidenceForOneOfTwoDrivesDoesNotFreeTheServer(t *testing.T) {
	e := startEnv(t)
	e.disks = []string{"disk-0", "disk-1"}
	e.runner.Kinds["DeviceWipe"] = oneDriveWipe{}
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(held.Spec.Drives) != 2 {
		t.Fatalf("manifest = %+v, want both drives", held.Spec.Drives)
	}
	e.releaseUntilWipeFails(held, machine(1), "the server was freed on wipe evidence for one of its two drives")
	e.requireEveryWipeStepFailed(held, custody.ReasonInvalidEvidence)
	e.requireReleaseStillOpen(device, held)
}

// TestAnAllocationThatMayHaveHeldItsDeviceKeepsItsRecord releases an
// allocation whose phase does not say that it held the server, while
// something else does or custody cannot tell.
func TestAnAllocationThatMayHaveHeldItsDeviceKeepsItsRecord(t *testing.T) {
	server := serverPerCase(t)
	for name, held := range map[string]func(*env, *inventory.Device, *fleetv1.MachineAllocation){
		"claimed, then freed by hand": func(e *env, device *inventory.Device, allocation *fleetv1.MachineAllocation) {
			if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
				e.t.Fatal(err)
			}
			state := e.custody(device.Name)
			state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
			if err := e.admin.Update(e.ctx, state); err != nil {
				e.t.Fatal(err)
			}
		},
		"custody is gone": func(e *env, device *inventory.Device, _ *fleetv1.MachineAllocation) {
			state := e.custody(device.Name)
			state.Finalizers = nil
			if err := e.admin.Update(e.ctx, state); err != nil {
				e.t.Fatal(err)
			}
			if err := e.admin.Delete(e.ctx, state); err != nil {
				e.t.Fatal(err)
			}
		},
		"custody is newer than the allocation": func(e *env, device *inventory.Device, _ *fleetv1.MachineAllocation) {
			state := e.custody(device.Name)
			state.Finalizers = nil
			if err := e.admin.Update(e.ctx, state); err != nil {
				e.t.Fatal(err)
			}
			if err := e.admin.Delete(e.ctx, state); err != nil {
				e.t.Fatal(err)
			}
			time.Sleep(1100 * time.Millisecond)
			e.create(&ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: state.Name, Namespace: state.Namespace, Labels: state.Labels, Finalizers: []string{ops.CustodyFinalizer}},
				Spec: ops.DeviceCustodySpec{DeviceRef: state.Spec.DeviceRef, Holder: ops.Holder{Type: ops.HolderNone}}})
		},
		"an operation ran under it": func(e *env, device *inventory.Device, allocation *fleetv1.MachineAllocation) {
			power := &ops.DevicePowerOperation{ObjectMeta: metav1.ObjectMeta{Name: "power-example", Namespace: namespace, Labels: operationLabels(allocation)},
				Spec: ops.DevicePowerOperationSpec{OperationEnvelope: e.allocator.envelope(allocation, e.allocator.ProviderCreator), Action: ops.PowerOn, MachineGeneration: 1}}
			e.create(power)
			power.Status.Admission = &ops.OperationAdmission{Fence: e.custody(device.Name).Spec.Fence}
			if err := e.admin.Status().Update(e.ctx, power); err != nil {
				e.t.Fatal(err)
			}
		},
		"custody is of another Device": func(e *env, device *inventory.Device, _ *fleetv1.MachineAllocation) {
			state := e.custody(device.Name)
			state.Labels[ops.LabelDeviceUID] = uid(999)
			if err := e.admin.Update(e.ctx, state); err != nil {
				e.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, device := server(t, false)
			q, n := &quota{}, customerOf(device)
			e.allocator.Quota = q
			claim, err := q.Acquire(e.ctx, machine(n))
			if err != nil {
				t.Fatal(err)
			}
			allocation, err := e.allocator.newAllocation(e.ctx, e.request(n), e.capacity(device.Name), e.device(device.Name), fleetv1.Hardware{}, claim)
			if err != nil {
				t.Fatal(err)
			}
			e.create(allocation)
			held(e, device, allocation)
			if released, err := e.allocator.ReleaseMachine(e.ctx, machine(n)); err != nil || !released {
				t.Fatalf("release = %v, %v", released, err)
			}
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil || allocation.Status.Phase != fleetv1.AllocationReleased {
				t.Fatalf("allocation = %+v, %v", allocation.Status, err)
			}
		})
	}
}

type dropsMarks struct{ client.Client }

func (c dropsMarks) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	state, ok := object.(*ops.DeviceCustody)
	if !ok {
		return c.Client.Update(ctx, object, options...)
	}
	held := state.Spec.Held
	state.Spec.Held = nil
	err := c.Client.Update(ctx, state, options...)
	state.Spec.Held = held
	return err
}

// TestACurrentCustomerIsServedWhileMarksAreDropped runs a customer's
// installation while the API server drops the mark, as one with an older
// DeviceCustody definition does. Each pass reports it and still delivers.
func TestACurrentCustomerIsServedWhileMarksAreDropped(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	e.loop.Coordinator.Client = dropsMarks{e.admin}
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.allocator.Install(e.ctx, allocation, Installation{Installation: e.installation(1, "install-example", ""), Image: image()}); err != nil {
		t.Fatal(err)
	}
	reported := false
	for range 200 {
		err := e.loop.Pass(e.ctx)
		reported = reported || errors.Is(err, custody.ErrHeldMarkDropped)
		if last := e.custody(device.Name).Spec.LastResult; reported && last != nil && last.Kind == "DeviceInstallation" && last.Phase == ops.PhaseSucceeded {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("dropped mark reported %v, custody %+v", reported, e.custody(device.Name).Spec)
}

type changedMeanwhile struct{ client.Client }

func (c changedMeanwhile) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	if allocation, ok := object.(*fleetv1.MachineAllocation); ok {
		current := &fleetv1.MachineAllocation{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(allocation), current); err != nil {
			return err
		}
		current.Status.Phase = fleetv1.AllocationActive
		if err := c.Client.Status().Update(ctx, current); err != nil {
			return err
		}
	}
	return c.Client.Delete(ctx, object, options...)
}

// TestAnAllocationThatChangedIsNotDeletedByItsRelease turns an allocation
// Active between the release's check and its delete.
func TestAnAllocationThatChangedIsNotDeletedByItsRelease(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	allocation, err := e.allocator.newAllocation(e.ctx, e.request(1), e.capacity(device.Name), e.device(device.Name), fleetv1.Hardware{}, "")
	if err != nil {
		t.Fatal(err)
	}
	e.create(allocation)
	e.allocator.Provider = changedMeanwhile{e.admin}
	if released, err := e.allocator.ReleaseMachine(e.ctx, machine(1)); err != nil || released {
		t.Fatalf("release = %v, %v", released, err)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil || allocation.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("allocation = %+v, %v", allocation.Status, err)
	}
}
