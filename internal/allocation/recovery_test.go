package allocation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
)

// staffCreator is the staff member who asks for each recovery.
var staffCreator = ops.Creator{Username: "operator@example.com", UID: uid(805)}

// newRecovery is a staff recovery of the Device for the allocation, expecting
// custody as it reads now.
func (e *env) newRecovery(name string, device *inventory.Device, allocation string) *ops.DeviceReleaseRecovery {
	e.t.Helper()
	state := e.custody(device.Name)
	return &ops.DeviceReleaseRecovery{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceReleaseRecoverySpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: staffCreator, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic recovery of a stranded server"}}},
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID,
			AllocationRef:      ops.LocalReference{Name: allocation},
			ExpectedHolder:     state.Spec.Holder.Type,
			ExpectedFence:      state.Spec.Fence,
		},
	}
}

func (e *env) readRecovery(name string) *ops.DeviceReleaseRecovery {
	e.t.Helper()
	recovery := &ops.DeviceReleaseRecovery{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, recovery); err != nil {
		e.t.Fatal(err)
	}
	return recovery
}

// recoverUntil runs recovery passes and coordinator passes until the recovery
// reaches the phase, and fails when it ends in another one.
func (e *env) recoverUntil(allocator *Allocator, name string, departed Departure, want ops.RecoveryPhase) *ops.DeviceReleaseRecovery {
	e.t.Helper()
	var recovery *ops.DeviceReleaseRecovery
	e.until("recovery "+name+" is "+string(want), func() bool {
		if _, err := allocator.Recover(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, departed); err != nil && !apierrors.IsConflict(err) {
			e.t.Logf("recover: %v", err)
		}
		recovery = e.readRecovery(name)
		if phase := recovery.Status.Phase; phase != want && phase.Ended() {
			e.t.Fatalf("recovery %s ended %s: %s: %s", name, phase, recovery.Status.Reason, recovery.Status.Message)
		}
		return recovery.Status.Phase == want
	})
	return recovery
}

// requireRefused runs one decision and requires the recovery to fail for
// reason, with custody unchanged.
func (e *env) requireRefused(recovery *ops.DeviceReleaseRecovery, departed Departure, reason string) {
	e.t.Helper()
	before := e.custody(recovery.Spec.DeviceRef.Name)
	e.create(recovery)
	if _, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(recovery), departed); err != nil {
		e.t.Fatal(err)
	}
	got := e.readRecovery(recovery.Name)
	if got.Status.Phase != ops.RecoveryFailed || got.Status.Reason != reason || got.Status.Acceptance != nil || slices.Contains(got.Finalizers, ops.RecoveryFinalizer) {
		e.t.Fatalf("recovery %s = %+v, want Failed %s", recovery.Name, got.Status, reason)
	}
	if after := e.custody(recovery.Spec.DeviceRef.Name); after.ResourceVersion != before.ResourceVersion {
		e.t.Fatalf("a refused recovery changed custody: %+v", after.Spec)
	}
}

// requireRecoveryWipes checks the recovery's wipes are its own: named for
// it, naming it, and for the allocation.
func (e *env) requireRecoveryWipes(recovery *ops.DeviceReleaseRecovery) {
	e.t.Helper()
	if len(recovery.Status.Wipes) == 0 {
		e.t.Fatal("the recovery made no wipe")
	}
	for _, recorded := range recovery.Status.Wipes {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: recorded.Name}, wipe); err != nil {
			e.t.Fatal(err)
		}
		if recorded.Name != custody.WipeName(recovery.Name, recorded.Step) || wipe.Spec.Recovery == nil || wipe.Spec.Recovery.Name != recovery.Name ||
			wipe.Spec.Authority.AllocationRef == nil || wipe.Spec.Authority.AllocationRef.Name != recovery.Spec.AllocationRef.Name {
			e.t.Fatalf("wipe %s = %+v", recorded.Name, wipe.Spec)
		}
	}
}

// failingRelease allocates the first server and releases it until every wipe
// fails: discovery reports a second drive the site does not enroll.
func failingRelease(t *testing.T) (*env, *inventory.Device, *fleetv1.MachineAllocation) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	e.addDrive(device.Name, "disk-1")
	e.releaseUntilWipeFails(held, machine(1), "the release freed a server whose wipe cannot succeed")
	e.requireStopped(held, custody.ReasonWipeFailed, custody.ReasonTargetDisks)
	return e, e.device(device.Name), held
}

// enrollDrive lets the site wipe the drive discovery reports.
func (e *env) enrollDrive(device, disk string) {
	target := e.enrollment[namespace+"/"+device]
	target.Disks = append(slices.Clone(target.Disks), disk)
	e.enrollment[namespace+"/"+device] = target
}

// TestARecoveryWipesAServerWhoseReleaseStopped recovers a server whose every
// wipe failed: once the site can wipe it, the recovery's own wipes clean it,
// the release finishes, and the next customer gets the server.
func TestARecoveryWipesAServerWhoseReleaseStopped(t *testing.T) {
	e, device, held := failingRelease(t)
	q := &quota{}
	e.allocator.Quota = q
	e.enrollDrive(device.Name, "disk-1")
	recovery := e.newRecovery("recovery-wipe-failed", device, held.Name)
	e.create(recovery)
	// The Machine's handler goes on releasing beside the recovery.
	handler := func() {
		if _, err := e.allocator.Release(e.ctx, e.read(held), machine(1)); err != nil && !errors.Is(err, ErrWipeFailed) && !apierrors.IsConflict(err) {
			t.Logf("release: %v", err)
		}
	}
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryWiping)
	state := e.custody(device.Name)
	if holder := state.Spec.Holder; holder.Type != ops.HolderRelease || holder.Recovery == nil || holder.Recovery.Name != recovery.Name || !slices.Contains(holder.OpenGates, ops.GateCleaning) {
		t.Fatalf("holder = %+v", holder)
	}
	// Only the recovery's proven wipe closes the gate.
	if err := e.allocator.Custody.CloseGate(e.ctx, device.Name, held.Name, ops.GateCleaning); !errors.Is(err, custody.ErrUnavailable) {
		t.Fatalf("close the Cleaning gate under a recovery = %v", err)
	}
	if !Recovered(e.read(held)) {
		t.Fatal("the allocation does not say a recovery took its server")
	}
	handler()
	done := e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoverySucceeded)
	e.requireRecoveryWipes(done)
	accepted := done.Status.Acceptance
	if accepted == nil || !slices.Equal(accepted.States, []ops.RecoveryState{ops.RecoveryWipeFailed}) || accepted.Fence != recovery.Spec.ExpectedFence {
		t.Fatalf("acceptance = %+v", accepted)
	}
	if phase := e.read(held).Status.Phase; phase != fleetv1.AllocationReleased {
		t.Fatalf("allocation = %s", phase)
	}
	e.until("the server is free", func() bool { return Free(e.custody(device.Name), e.device(device.Name)) })
	if result, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(recovery), nil); err != nil || !result.Done || slices.Contains(e.readRecovery(recovery.Name).Finalizers, ops.RecoveryFinalizer) {
		t.Fatalf("end = %+v, %v", result, err)
	}
	if _, err := e.allocator.Allocate(e.ctx, e.request(2)); err != nil {
		t.Fatalf("the recovered server is not given to the next customer: %v", err)
	}
}

// TestARecoveryWhoseWipesFailLetsAnotherTakeOver gives a recovery three wipes
// that fail. It fails and keeps the server held; a second recovery takes it
// over and succeeds once the site can wipe it.
func TestARecoveryWhoseWipesFailLetsAnotherTakeOver(t *testing.T) {
	e, device, held := failingRelease(t)
	first := e.newRecovery("recovery-first", device, held.Name)
	e.create(first)
	failed := e.recoverUntil(e.allocator, first.Name, nil, ops.RecoveryWiping)
	e.until("the first recovery fails", func() bool {
		if _, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(first), nil); err != nil && !apierrors.IsConflict(err) {
			t.Logf("recover: %v", err)
		}
		failed = e.readRecovery(first.Name)
		return failed.Status.Phase == ops.RecoveryFailed
	})
	if failed.Status.Reason != custody.ReasonWipeFailed || len(failed.Status.Wipes) != maxWipeSteps {
		t.Fatalf("first = %+v", failed.Status)
	}
	e.requireRecoveryWipes(failed)
	if holder := e.custody(device.Name).Spec.Holder; holder.Recovery == nil || holder.Recovery.Name != first.Name || !slices.Contains(holder.OpenGates, ops.GateCleaning) {
		t.Fatalf("a failed recovery freed the server: %+v", holder)
	}
	if released, err := e.allocator.Release(e.ctx, e.read(held), machine(1)); released {
		t.Fatalf("the handler released a server a failed recovery holds: %v, %v", released, err)
	}
	e.enrollDrive(device.Name, "disk-1")
	second := e.newRecovery("recovery-second", device, held.Name)
	e.create(second)
	done := e.recoverUntil(e.allocator, second.Name, nil, ops.RecoverySucceeded)
	if !slices.Equal(done.Status.Acceptance.States, []ops.RecoveryState{ops.RecoveryTakeover}) {
		t.Fatalf("states = %v", done.Status.Acceptance.States)
	}
	e.until("the server is free", func() bool { return Free(e.custody(device.Name), e.device(device.Name)) })
}

// TestARecoveryRefusesWhatItCannotShow refuses each recovery whose inputs do
// not match the server, or that would take a server a customer uses. Custody
// is never changed.
func TestARecoveryRefusesWhatItCannotShow(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	next := func(change func(*ops.DeviceReleaseRecovery)) *ops.DeviceReleaseRecovery {
		n++
		recovery := e.newRecovery("recovery-refused-"+string(rune('a'+n)), device, held.Name)
		change(recovery)
		return recovery
	}
	// The project is still a customer.
	stays := Departure(func(context.Context, *fleetv1.MachineAllocation) (bool, bool, time.Duration, error) {
		return false, true, 0, nil
	})
	e.requireRefused(next(func(*ops.DeviceReleaseRecovery) {}), stays, RecoveryHeldByCustomer)
	e.requireRefused(next(func(*ops.DeviceReleaseRecovery) {}), nil, RecoveryHeldByCustomer)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Spec.ExpectedFence++ }), nil, RecoveryHolderChanged)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Spec.ExpectedHolder = ops.HolderRelease }), nil, RecoveryHolderChanged)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Spec.AllocationRef.Name = "another-allocation" }), nil, RecoveryHolderChanged)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Spec.ExpectedSystemUUID = uid(999) }), nil, RecoverySystemUUIDMismatch)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Labels[ops.LabelDeviceUID] = uid(998) }), nil, custody.ReasonDeviceIdentityMismatch)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Labels[ops.LabelAllocationUID] = uid(997) }), nil, RecoveryAllocationMismatch)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Spec.Creator = e.allocator.ReleaseCreator }), nil, custody.ReasonCreatorNotPermitted)
	e.requireRefused(next(func(r *ops.DeviceReleaseRecovery) { r.Spec.Creator = e.allocator.ProviderCreator }), nil, custody.ReasonCreatorNotPermitted)

	// A live Machine whose custody was lost asked for no release.
	state := e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	e.requireRefused(next(func(*ops.DeviceReleaseRecovery) {}), stays, RecoveryReleaseNotRequested)

	// Staff recorded that the server runs a workload Fleet did not install.
	e.markWorkload(device.Name, inventory.ExternalWorkloadRunning)
	e.requireRefused(next(func(*ops.DeviceReleaseRecovery) {}), stays, custody.ReasonExternalWorkload)
	e.markWorkload(device.Name, inventory.ExternalWorkloadEnded)

	// A recovery not accepted within the staff expiry is cancelled.
	late := next(func(*ops.DeviceReleaseRecovery) {})
	e.create(late)
	clock := e.allocator.Now
	e.allocator.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if _, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(late), nil); err != nil {
		t.Fatal(err)
	}
	e.allocator.Now = clock
	if got := e.readRecovery(late.Name); got.Status.Phase != ops.RecoveryCancelled || got.Status.Reason != custody.ReasonExpired {
		t.Fatalf("late = %+v", got.Status)
	}
}

// TestARecoveryWaitsForASecondReadOfTheCustomers waits while one read says the
// project is no customer, then recovers a live Machine's server whose custody
// was lost: the release goes on without the project, and its quota returns.
func TestARecoveryWaitsForASecondReadOfTheCustomers(t *testing.T) {
	e := startEnv(t)
	q := &quota{}
	e.allocator.Quota = q
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	state := e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	reads := 0
	departed := func(context.Context, *fleetv1.MachineAllocation) (bool, bool, time.Duration, error) {
		reads++
		return reads > 1, reads > 1, time.Millisecond, nil
	}
	recovery := e.newRecovery("recovery-departed", device, held.Name)
	e.create(recovery)
	result, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(recovery), departed)
	if err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("first read = %+v, %v", result, err)
	}
	if got := e.readRecovery(recovery.Name); got.Status.Phase != ops.RecoveryPending || got.Status.Reason != RecoveryUndecided {
		t.Fatalf("after one read = %+v", got.Status)
	}
	done := e.recoverUntil(e.allocator, recovery.Name, departed, ops.RecoverySucceeded)
	if accepted := done.Status.Acceptance; !accepted.Departed || !slices.Equal(accepted.States, []ops.RecoveryState{ops.RecoveryCustodyLost, ops.RecoveryNotACustomer}) {
		t.Fatalf("acceptance = %+v", accepted)
	}
	e.requireRecoveryWipes(done)
	if phase := e.read(held).Status.Phase; phase != fleetv1.AllocationReleased || q.holds(machine(1)) {
		t.Fatalf("allocation %s, quota held %v", phase, q.holds(machine(1)))
	}
	e.until("the server is free", func() bool { return Free(e.custody(device.Name), e.device(device.Name)) })
}

// TestARecoveryOfLostCustodyReadsTheMachine strands a server whose custody
// was lost after its release reported CustodyLost. That condition says only
// that a release ran once: while a live read shows the Machine, the recovery
// is refused, while the read cannot tell it waits, and once the Machine is
// being deleted it wipes and releases the server.
func TestARecoveryOfLostCustodyReadsTheMachine(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	state := e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	if released, err := e.allocator.Release(e.ctx, e.read(held), machine(1)); released || !errors.Is(err, ErrCustodyLost) {
		t.Fatalf("release = %v, %v, want %v", released, err, ErrCustodyLost)
	}
	e.requireStopped(held, custody.ReasonCustodyLost, "custody no longer names the allocation")
	stays := Departure(func(context.Context, *fleetv1.MachineAllocation) (bool, bool, time.Duration, error) {
		return false, true, 0, nil
	})
	var read Machine
	deleting, unread := false, error(nil)
	e.allocator.Machines = func(_ context.Context, owner Machine) (bool, error) {
		read = owner
		return deleting, unread
	}

	e.requireRefused(e.newRecovery("recovery-machine-live", device, held.Name), stays, RecoveryReleaseNotRequested)
	if read != machine(1) {
		t.Fatalf("the recovery read Machine %+v, want %+v", read, machine(1))
	}
	// With no reader, only a departed project is recovered.
	e.allocator.Machines = nil
	e.requireRefused(e.newRecovery("recovery-machine-unknown", device, held.Name), stays, RecoveryReleaseNotRequested)
	e.allocator.Machines = func(context.Context, Machine) (bool, error) { return deleting, unread }

	unread = errors.New("synthetic unreachable project")
	waiting := e.newRecovery("recovery-machine-unread", device, held.Name)
	e.create(waiting)
	if _, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(waiting), stays); err != nil {
		t.Fatal(err)
	}
	if got := e.readRecovery(waiting.Name); got.Status.Phase != ops.RecoveryPending || got.Status.Reason != RecoveryUndecided {
		t.Fatalf("with the Machine unread = %+v", got.Status)
	}
	if err := e.admin.Delete(e.ctx, waiting); err != nil {
		t.Fatal(err)
	}

	deleting, unread = true, nil
	recovery := e.newRecovery("recovery-machine-deleting", device, held.Name)
	e.create(recovery)
	done := e.recoverUntil(e.allocator, recovery.Name, stays, ops.RecoverySucceeded)
	if accepted := done.Status.Acceptance; accepted.Departed || !slices.Equal(accepted.States, []ops.RecoveryState{ops.RecoveryCustodyLost}) {
		t.Fatalf("acceptance = %+v", accepted)
	}
	e.requireRecoveryWipes(done)
	if phase := e.read(held).Status.Phase; phase != fleetv1.AllocationReleased {
		t.Fatalf("allocation = %s", phase)
	}
}

// TestARecoveryFreesAServerHeldForAnEndedAllocation strands a server the way a
// late claim did before claims recorded their fence: custody holds it for a
// Released allocation, and the fence moved since. Nothing undoes that, and a
// recovery wipes and frees it without touching the allocation.
func TestARecoveryFreesAServerHeldForAnEndedAllocation(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	state := e.custody(device.Name)
	state.Spec.Fence++
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	ended := e.read(held)
	ended.Status.Phase = fleetv1.AllocationReleased
	if err := e.admin.Status().Update(e.ctx, ended); err != nil {
		t.Fatal(err)
	}
	if err := e.allocator.Custody.Unclaim(e.ctx, device.Name, held.Name); !errors.Is(err, custody.ErrUnavailable) {
		t.Fatalf("undo after the fence moved = %v", err)
	}
	recovery := e.newRecovery("recovery-holder-ended", device, held.Name)
	e.create(recovery)
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryWiping)
	if holder := e.custody(device.Name).Spec.Holder; !slices.Equal(holder.OpenGates, []ops.ReleaseGate{ops.GateCleaning}) {
		t.Fatalf("holder = %+v, want only the Cleaning gate open", holder)
	}
	done := e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoverySucceeded)
	if !slices.Equal(done.Status.Acceptance.States, []ops.RecoveryState{ops.RecoveryHolderEnded}) {
		t.Fatalf("states = %v", done.Status.Acceptance.States)
	}
	e.requireRecoveryWipes(done)
	if Recovered(e.read(held)) {
		t.Fatal("a recovery of an ended allocation changed it")
	}
	e.until("the server is free", func() bool { return Free(e.custody(device.Name), e.device(device.Name)) })
}

// TestARecoveryWhoseFenceMovedTakesNothing moves the fence after a recovery
// was accepted and before it takes the server. Custody refuses the take, so
// the recovery fails and the holder stays as it was.
func TestARecoveryWhoseFenceMovedTakesNothing(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	ended := e.read(held)
	ended.Status.Phase = fleetv1.AllocationReleased
	if err := e.admin.Status().Update(e.ctx, ended); err != nil {
		t.Fatal(err)
	}
	recovery := e.newRecovery("recovery-fence-moved", device, held.Name)
	e.create(recovery)
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryAccepted)
	state := e.custody(device.Name)
	state.Spec.Fence++
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	before := e.custody(device.Name)
	if _, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(recovery), nil); err != nil {
		t.Fatal(err)
	}
	if got := e.readRecovery(recovery.Name); got.Status.Phase != ops.RecoveryFailed || got.Status.Reason != RecoveryHolderChanged {
		t.Fatalf("recovery = %+v, want Failed %s", got.Status, RecoveryHolderChanged)
	}
	if after := e.custody(device.Name); after.ResourceVersion != before.ResourceVersion || after.Spec.Holder.Recovery != nil || after.Spec.Holder.Type != ops.HolderAllocation {
		t.Fatalf("a recovery whose fence moved changed custody: %+v", after.Spec)
	}
}

// TestTwoRecoveriesOfOneServer accepts both, and only the first takes the
// server: the second fails without changing custody.
func TestTwoRecoveriesOfOneServer(t *testing.T) {
	e, device, held := failingRelease(t)
	first, second := e.newRecovery("recovery-one", device, held.Name), e.newRecovery("recovery-two", device, held.Name)
	e.create(first)
	e.create(second)
	e.recoverUntil(e.allocator, first.Name, nil, ops.RecoveryAccepted)
	e.recoverUntil(e.allocator, second.Name, nil, ops.RecoveryAccepted)
	e.recoverUntil(e.allocator, first.Name, nil, ops.RecoveryWiping)
	before := e.custody(device.Name)
	if _, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(second), nil); err != nil {
		t.Fatal(err)
	}
	if got := e.readRecovery(second.Name); got.Status.Phase != ops.RecoveryFailed || got.Status.Reason != RecoveryInProgress {
		t.Fatalf("second = %+v", got.Status)
	}
	if after := e.custody(device.Name); after.Spec.Holder.Recovery == nil || after.Spec.Holder.Recovery.Name != first.Name || after.Spec.Fence != before.Spec.Fence {
		t.Fatalf("custody = %+v", after.Spec)
	}
	// A third that read custody before the first took it is refused.
	third := first.DeepCopy()
	third.ObjectMeta = metav1.ObjectMeta{Name: "recovery-three", Namespace: namespace, Labels: first.Labels}
	e.requireRefused(third, nil, RecoveryInProgress)
}

// TestARecoveryWipeIsAdmittedOnlyForItsRecovery creates wipes that name a
// recovery the coordinator cannot match: one that does not hold the server,
// and one whose plan is not the recovery's acceptance. Each fails at
// admission, and custody stays with the recovery.
func TestARecoveryWipeIsAdmittedOnlyForItsRecovery(t *testing.T) {
	e, device, held := failingRelease(t)
	recovery := e.newRecovery("recovery-admission", device, held.Name)
	e.create(recovery)
	accepted := e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryAccepted)
	pin := accepted.Status.Acceptance.Pin
	wipe := func(name, by string, step int32, assurance ops.Assurance) *ops.DeviceWipe {
		drives, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(e.device(device.Name)), nil)
		if err != nil {
			t.Fatal(err)
		}
		return &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}, Spec: ops.DeviceWipeSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: e.allocator.ReleaseCreator, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: held.Name}}},
			Step:              step, Policy: pin.CleaningPolicy.CleaningPolicyReference, Assurance: assurance, Drives: drives, BootInterface: pin.BootInterface,
			Recovery: &ops.LocalReference{Name: by},
		}}
	}
	refused := func(object *ops.DeviceWipe, reason string) {
		t.Helper()
		e.create(object)
		e.until("wipe "+object.Name+" ends", func() bool {
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(object), object); err != nil {
				t.Fatal(err)
			}
			return object.Status.Phase.Ended()
		})
		if object.Status.Phase != ops.PhaseFailed || object.Status.Reason != reason {
			t.Fatalf("wipe %s = %+v, want Failed %s", object.Name, object.Status, reason)
		}
	}
	// Before the recovery holds the server, its own name is refused too.
	refused(wipe(custody.WipeName(recovery.Name, 1), recovery.Name, 1, pin.CleaningPolicy.Spec.Assurance), custody.ReasonRecoveryMismatch)
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryWiping)
	refused(wipe(custody.WipeName("recovery-other", 1), "recovery-other", 1, pin.CleaningPolicy.Spec.Assurance), custody.ReasonRecoveryMismatch)
	refused(wipe("wipe-misnamed-1", recovery.Name, 1, pin.CleaningPolicy.Spec.Assurance), custody.ReasonNameMismatch)
	refused(wipe(custody.WipeName(recovery.Name, 9), recovery.Name, 9, ops.AssurancePurge), custody.ReasonPlanMismatch)
	if holder := e.custody(device.Name).Spec.Holder; holder.Recovery == nil || holder.Recovery.Name != recovery.Name || !slices.Contains(holder.OpenGates, ops.GateCleaning) {
		t.Fatalf("holder = %+v", holder)
	}
	condition := apiMeta.FindStatusCondition(e.read(held).Status.Conditions, ConditionRecovered)
	if condition == nil || !strings.Contains(condition.Message, recovery.Name) {
		t.Fatalf("recovered = %+v", condition)
	}
}

// TestARecoveryAcceptedBeforeAnExternalWorkloadWipesNothingAfterIt accepts a
// recovery, then records a running workload before its first wipe is
// admitted: every wipe is refused and the recovery fails.
func TestARecoveryAcceptedBeforeAnExternalWorkloadWipesNothingAfterIt(t *testing.T) {
	e, device, held := failingRelease(t)
	e.enrollDrive(device.Name, "disk-1")
	recovery := e.newRecovery("recovery-before-mark", device, held.Name)
	e.create(recovery)
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryWiping)
	e.markWorkload(device.Name, inventory.ExternalWorkloadRunning)
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryFailed)
	var wipes ops.DeviceWipeList
	if err := e.admin.List(e.ctx, &wipes, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, wipe := range wipes.Items {
		if wipe.Spec.Recovery == nil || wipe.Spec.Recovery.Name != recovery.Name {
			continue
		}
		seen++
		if wipe.Status.Reason != custody.ReasonExternalWorkload || wipe.Status.Admission != nil {
			t.Fatalf("wipe %s = %+v, want refused with %s", wipe.Name, wipe.Status, custody.ReasonExternalWorkload)
		}
	}
	if seen == 0 {
		t.Fatal("the recovery made no wipe")
	}
}
