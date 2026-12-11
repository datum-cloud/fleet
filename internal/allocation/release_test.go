package allocation

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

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

// TestAnAllocationThatNeverHeldItsDeviceIsReleased releases an allocation a
// crash left before it claimed custody, without touching custody.
func TestAnAllocationThatNeverHeldItsDeviceIsReleased(t *testing.T) {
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
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(orphan), orphan); err != nil || orphan.Status.Phase != fleetv1.AllocationReleased {
		t.Fatalf("allocation = %+v, %v", orphan.Status, err)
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
	if other, err := e.allocator.Allocate(e.ctx, e.request(2)); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("the server was offered again: %+v, %v", other, err)
	}
	if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, "another-allocation"); !errors.Is(err, custody.ErrUnavailable) {
		t.Fatalf("custody gave the server to another allocation: %v", err)
	}
	if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
		t.Fatalf("the allocation that names the server could not take it back: %v", err)
	}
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
	deadline := time.Now().Add(45 * time.Second)
	for {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(held), held); err != nil {
			t.Fatal(err)
		}
		_, err := e.allocator.Release(e.ctx, held, machine(1))
		if errors.Is(err, ErrWipeFailed) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the release did not stop at the last wipe step: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for step := int32(1); step <= maxWipeSteps; step++ {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(held.Name, step)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseFailed || wipe.Status.Reason != custody.ReasonTargetDisks {
			t.Fatalf("wipe step %d = %+v, %v", step, wipe.Status, err)
		}
	}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(held.Name, maxWipeSteps+1)}, &ops.DeviceWipe{}); err == nil {
		t.Fatal("a wipe step past the bound was created")
	}
	state := e.custody(device.Name)
	if state.Spec.Holder.Type != ops.HolderRelease || !containsGate(state.Spec.Holder.OpenGates, ops.GateCleaning) || held.Status.Phase != fleetv1.AllocationReleasing {
		t.Fatalf("holder = %+v, allocation %s", state.Spec.Holder, held.Status.Phase)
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
	releaseUntilWipeStops(t, e, held, "the server was freed on wipe evidence for one of its two drives")
	requireEveryWipeStepFailed(t, e, held, custody.ReasonInvalidEvidence)
	requireReleaseStillOpen(t, e, device, held)
}

// releaseUntilWipeStops drives the loop and the release until the release
// stops at the last wipe step. It fails the test if a release frees the
// server first, with freed as the message.
func releaseUntilWipeStops(t *testing.T, e *env, held *fleetv1.MachineAllocation, freed string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(held), held); err != nil {
			t.Fatal(err)
		}
		released, err := e.allocator.Release(e.ctx, held, machine(1))
		if released {
			t.Fatal(freed)
		}
		if errors.Is(err, ErrWipeFailed) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the release did not stop at the last wipe step: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// requireEveryWipeStepFailed checks that each wipe step up to the bound ended
// Failed for reason.
func requireEveryWipeStepFailed(t *testing.T, e *env, held *fleetv1.MachineAllocation, reason string) {
	t.Helper()
	for step := int32(1); step <= maxWipeSteps; step++ {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(held.Name, step)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseFailed || wipe.Status.Reason != reason {
			t.Fatalf("wipe step %d = %+v, %v", step, wipe.Status, err)
		}
	}
}

// requireReleaseStillOpen checks that the Device is in Release with the
// Cleaning gate open and the allocation Releasing.
func requireReleaseStillOpen(t *testing.T, e *env, device *inventory.Device, held *fleetv1.MachineAllocation) {
	t.Helper()
	state := e.custody(device.Name)
	if state.Spec.Holder.Type != ops.HolderRelease || !containsGate(state.Spec.Holder.OpenGates, ops.GateCleaning) || held.Status.Phase != fleetv1.AllocationReleasing {
		t.Fatalf("holder = %+v, allocation %s", state.Spec.Holder, held.Status.Phase)
	}
}

func containsGate(gates []ops.ReleaseGate, gate ops.ReleaseGate) bool {
	for _, g := range gates {
		if g == gate {
			return true
		}
	}
	return false
}
