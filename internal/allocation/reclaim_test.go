package allocation

import (
	"errors"
	"testing"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// setReservation writes the capacity's reservation and its release policy in
// one update, as the provider does. An empty policy leaves it as it is.
func (e *env) setReservation(device string, consumer *fleetv1.TypedReference, policy string) {
	e.t.Helper()
	capacity := e.capacity(device)
	capacity.Spec.ReservedFor = consumer
	if policy != "" {
		capacity.Spec.ReservationReleasePolicy = policy
	}
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		e.t.Fatal(err)
	}
}

// reclaim runs Reclaim, as the reclaimer does on each event, while the
// coordinator runs, until nothing remains for it to do.
func (e *env) reclaim(allocator *Allocator, allocation *fleetv1.MachineAllocation) {
	e.t.Helper()
	e.until("the reclaim settles", func() bool {
		done, err := allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(allocation))
		if err != nil {
			e.t.Logf("reclaim: %v", err)
		}
		return done
	})
}

// read returns the allocation as stored now.
func (e *env) read(allocation *fleetv1.MachineAllocation) *fleetv1.MachineAllocation {
	e.t.Helper()
	current := &fleetv1.MachineAllocation{}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), current); err != nil {
		e.t.Fatal(err)
	}
	return current
}

// bindReserved binds the server through a reserved-only offering for
// consumer n.
func (e *env) bindReserved(device string, n int) (Request, *fleetv1.MachineAllocation) {
	e.t.Helper()
	owner := e.reservedOnly(n)
	e.reserve(device, &owner.Machine.Consumer)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		e.t.Fatal(err)
	}
	return owner, bound
}

// assertHeld fails unless the allocation is Active, unmarked and unchanged
// since version, and custody still names it.
func (e *env) assertHeld(what string, bound *fleetv1.MachineAllocation, device, version string) {
	e.t.Helper()
	current := e.read(bound)
	if current.Status.Phase != fleetv1.AllocationActive || current.ResourceVersion != version || apiMeta.FindStatusCondition(current.Status.Conditions, ConditionReclaimed) != nil {
		e.t.Fatalf("%s: allocation = %s at %s (was %s), conditions %+v", what, current.Status.Phase, current.ResourceVersion, version, current.Status.Conditions)
	}
	if holder := e.custody(device).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != bound.Name {
		e.t.Fatalf("%s: custody = %+v, want the bound allocation", what, holder)
	}
}

// assertReclaimed fails unless the allocation is Released by a reclaim and
// custody holds the server for nobody.
func (e *env) assertReclaimed(bound *fleetv1.MachineAllocation, device string) *fleetv1.MachineAllocation {
	e.t.Helper()
	current := e.read(bound)
	marked := apiMeta.FindStatusCondition(current.Status.Conditions, ConditionReclaimed)
	if current.Status.Phase != fleetv1.AllocationReleased || marked == nil || marked.Status != metav1.ConditionTrue || marked.Reason != ReasonReservationReleased || !Reclaimed(current) {
		e.t.Fatalf("allocation = %s, reclaimed condition %+v", current.Status.Phase, marked)
	}
	e.until("custody has no holder", func() bool { return e.custody(device).Spec.Holder.Type == ops.HolderNone })
	if !Free(e.custody(device), e.device(device)) {
		e.t.Fatalf("custody = %+v, want the server free", e.custody(device).Spec)
	}
	return current
}

// TestKeepRunningIsTheDefaultWhenAReservationIsRemoved binds a server through
// a reserved-only offering and leaves the release policy unset. Clearing the
// reservation, then moving it to another project, changes nothing: the
// allocation keeps the server, and repeated reclaims write nothing.
func TestKeepRunningIsTheDefaultWhenAReservationIsRemoved(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	_, bound := e.bindReserved(device.Name, 1)
	if policy := e.capacity(device.Name).Spec.ReservationReleasePolicy; policy != fleetv1.ReservationReleaseRetain {
		t.Fatalf("an unset release policy reads %q, want the Retain default", policy)
	}
	other := e.reservedOnly(2)
	version := e.read(bound).ResourceVersion
	for _, change := range []struct {
		name string
		to   *fleetv1.TypedReference
	}{{"cleared", nil}, {"moved", &other.Machine.Consumer}} {
		e.setReservation(device.Name, change.to, "")
		for range 3 {
			if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); !done || err != nil {
				t.Fatalf("%s: reclaim = %v, %v", change.name, done, err)
			}
		}
		e.assertHeld(change.name, bound, device.Name, version)
	}
	if _, err := e.allocator.Allocate(e.ctx, other); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("the project the reservation moved to: %v, want insufficient capacity while the server is held", err)
	}
}

// TestReclaimingInTheUpdateThatClearsTheReservationReleasesTheServer sets the
// Reclaim policy in the same update that clears the reservation. The
// allocation is released through the ordinary release, with its wipe, and
// stays Released; reclaiming it again writes nothing.
func TestReclaimingInTheUpdateThatClearsTheReservationReleasesTheServer(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner, bound := e.bindReserved(device.Name, 1)
	e.setReservation(device.Name, nil, fleetv1.ReservationReleaseReclaim)

	e.reclaim(e.allocator, bound)
	released := e.assertReclaimed(bound, device.Name)
	if released.Status.Wipe == nil {
		t.Fatal("the reclaim released the server without the wipe a deleted Machine's release runs")
	}
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: released.Status.Wipe.Name}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("wipe = %s, %v", wipe.Status.Phase, err)
	}
	for range 3 {
		if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); !done || err != nil {
			t.Fatalf("reclaim of a Released allocation = %v, %v", done, err)
		}
	}
	if again := e.read(bound); again.ResourceVersion != released.ResourceVersion {
		t.Fatal("reclaiming a Released allocation wrote it")
	}
	// The Machine's allocation is terminal: it is never resumed.
	if _, err := e.allocator.Allocate(e.ctx, Request{Machine: owner.Machine, Authority: owner.Authority}); !errors.Is(err, ErrReleased) {
		t.Fatalf("resume after the reclaim = %v, want %v", err, ErrReleased)
	}
}

// TestReclaimingOnAMoveGivesTheServerToTheNewProject moves the reservation to
// another project under the Reclaim policy. The first project's allocation is
// released, and the second project binds the server through the ordinary
// allocator.
func TestReclaimingOnAMoveGivesTheServerToTheNewProject(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	_, bound := e.bindReserved(device.Name, 1)
	other := e.reservedOnly(2)
	e.setReservation(device.Name, &other.Machine.Consumer, fleetv1.ReservationReleaseReclaim)

	e.reclaim(e.allocator, bound)
	e.assertReclaimed(bound, device.Name)
	var next *fleetv1.MachineAllocation
	e.until("the new project binds the server", func() bool {
		allocated, err := e.allocator.Allocate(e.ctx, other)
		if err != nil {
			t.Logf("allocate: %v", err)
			return false
		}
		next = allocated
		return true
	})
	if next.Spec.DeviceRef.Name != device.Name || next.Spec.ConsumerRef != other.Machine.Consumer || next.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("new allocation = %+v, %s", next.Spec, next.Status.Phase)
	}
	// The new holder's reservation names it, so it is not reclaimed.
	if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(next)); !done || err != nil {
		t.Fatalf("reclaim of the new allocation = %v, %v", done, err)
	}
	e.assertHeld("the new holder", next, device.Name, e.read(next).ResourceVersion)
}

// TestAnAllocationNotMadeThroughAReservedOnlyOfferingIsNotReclaimed binds a
// reserved server through an ordinary offering, then clears the reservation
// under the Reclaim policy. Nothing is released.
func TestAnAllocationNotMadeThroughAReservedOnlyOfferingIsNotReclaimed(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner := e.request(1)
	e.reserve(device.Name, &owner.Machine.Consumer)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil || bound.Spec.ReservedOnly {
		t.Fatalf("ordinary allocation = %+v, %v", bound, err)
	}
	version := bound.ResourceVersion
	e.setReservation(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	for range 3 {
		if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); !done || err != nil {
			t.Fatalf("reclaim = %v, %v", done, err)
		}
	}
	e.assertHeld("ordinary", bound, device.Name, version)
}

// TestAReservationPutBackBeforeTheReleaseStartsKeepsTheServer: the reclaim
// recorded its decision and stopped before the release started, as after a
// restart, and the provider then reserved the server for the project again.
// The next reclaim removes the decision and leaves the allocation holding
// the server. Changing the policy back to Retain does the same.
func TestAReservationPutBackBeforeTheReleaseStartsKeepsTheServer(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner, bound := e.bindReserved(device.Name, 1)
	for _, restore := range []struct {
		name   string
		to     *fleetv1.TypedReference
		policy string
	}{{"reservation put back", &owner.Machine.Consumer, fleetv1.ReservationReleaseReclaim}, {"policy set to Retain", nil, fleetv1.ReservationReleaseRetain}} {
		e.setReservation(device.Name, nil, fleetv1.ReservationReleaseReclaim)
		current := e.read(bound)
		if err := e.allocator.markReclaimed(e.ctx, current, metav1.ConditionTrue, ReasonReservationReleased, "decided before a restart"); err != nil {
			t.Fatal(err)
		}
		if err := e.allocator.stopped(e.ctx, current, custody.ReasonCustodyLost, "lost before a restart", ErrCustodyLost); !errors.Is(err, ErrCustodyLost) {
			t.Fatal(err)
		}
		e.requireStopped(current, custody.ReasonCustodyLost, "lost before a restart")
		e.setReservation(device.Name, restore.to, restore.policy)
		if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); !done || err != nil {
			t.Fatalf("%s: reclaim = %v, %v", restore.name, done, err)
		}
		e.requireStopped(current, "", "")
		version := e.read(bound).ResourceVersion
		if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); !done || err != nil {
			t.Fatalf("%s: second reclaim = %v, %v", restore.name, done, err)
		}
		e.assertHeld(restore.name, bound, device.Name, version)
		e.setReservation(device.Name, &owner.Machine.Consumer, "")
	}
}

// TestAReclaimThatStartedFinishesAfterTheReservationIsPutBack starts the
// reclaim's release, then reserves the server for the project again and
// continues with a new allocator, as after a controller restart. Release is
// one-way once started: it finishes, and the reservation stays for the
// project's next Machine.
func TestAReclaimThatStartedFinishesAfterTheReservationIsPutBack(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner, bound := e.bindReserved(device.Name, 1)
	e.setReservation(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); done || err != nil {
		t.Fatalf("first reclaim = %v, %v, want a release in progress", done, err)
	}
	if phase := e.read(bound).Status.Phase; phase != fleetv1.AllocationReleasing {
		t.Fatalf("phase after the first reclaim = %s, want Releasing", phase)
	}
	e.setReservation(device.Name, &owner.Machine.Consumer, "")

	restarted := *e.allocator
	e.reclaim(&restarted, bound)
	e.assertReclaimed(bound, device.Name)
	if reserved := e.capacity(device.Name).Spec.ReservedFor; reserved == nil || *reserved != owner.Machine.Consumer {
		t.Fatalf("the reclaim changed the reservation: %+v", reserved)
	}
	next := e.reservedOnly(1)
	next.Machine.UID, next.Machine.Name = "00000000-0000-4000-8000-000000000999", "replacement"
	e.until("the project's next Machine binds the server", func() bool {
		allocated, err := e.allocator.Allocate(e.ctx, next)
		return err == nil && allocated.Spec.DeviceRef.Name == device.Name
	})
}

// TestReclaimingAnAllocationOnlyServerWipesNothing reclaims a server bound
// allocation-only, as the synthetic staging manager binds every Device its
// site does not enroll. The release creates no wipe and returns the quota.
func TestReclaimingAnAllocationOnlyServerWipesNothing(t *testing.T) {
	e := startEnv(t)
	q := e.allocationOnly()
	device := e.server(1)
	owner, bound := e.bindReserved(device.Name, 1)
	if !bound.Spec.AllocationOnly || !q.holds(owner.Machine) {
		t.Fatalf("allocation = %+v", bound.Spec)
	}
	e.setReservation(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	e.reclaim(e.allocator, bound)
	released := e.assertReclaimed(bound, device.Name)
	var wipes ops.DeviceWipeList
	if err := e.admin.List(e.ctx, &wipes, client.InNamespace(namespace)); err != nil || len(wipes.Items) != 0 || released.Status.Wipe != nil {
		t.Fatalf("wipes = %d, %v; an allocation-only release creates none", len(wipes.Items), err)
	}
	if q.holds(owner.Machine) {
		t.Fatal("the reclaim did not release the Machine's quota")
	}
}

// TestARefusedReclaimLeavesTheServerHeldAndSaysWhy admits an operation under
// an allocation-only allocation, then clears its reservation under the
// Reclaim policy. The release is refused before anything changes; the
// allocation records why, repeated reclaims write nothing more, and putting
// the reservation back removes the record.
func TestARefusedReclaimLeavesTheServerHeldAndSaysWhy(t *testing.T) {
	e := startEnv(t)
	e.allocationOnly()
	device := e.server(1)
	owner, bound := e.bindReserved(device.Name, 1)
	power := &ops.DevicePowerOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "power-example", Namespace: namespace, Labels: operationLabels(bound)},
		Spec:       ops.DevicePowerOperationSpec{OperationEnvelope: e.allocator.envelope(bound, e.allocator.ProviderCreator), Action: ops.PowerOn, MachineGeneration: 1},
	}
	e.create(power)
	power.Status.Admission = &ops.OperationAdmission{Fence: e.custody(device.Name).Spec.Fence + 1}
	if err := e.admin.Status().Update(e.ctx, power); err != nil {
		t.Fatal(err)
	}
	e.setReservation(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); done || !errors.Is(err, ErrEffectsUnproven) {
		t.Fatalf("reclaim = %v, %v, want %v", done, err, ErrEffectsUnproven)
	}
	refused := e.read(bound)
	marked := apiMeta.FindStatusCondition(refused.Status.Conditions, ConditionReclaimed)
	if refused.Status.Phase != fleetv1.AllocationActive || marked == nil || marked.Status != metav1.ConditionFalse || marked.Reason != ReasonReclaimUnproven || Reclaimed(refused) {
		t.Fatalf("refused reclaim left %s, %+v", refused.Status.Phase, marked)
	}
	if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); done || !errors.Is(err, ErrEffectsUnproven) {
		t.Fatalf("second reclaim = %v, %v", done, err)
	}
	if again := e.read(bound); again.ResourceVersion != refused.ResourceVersion {
		t.Fatal("a repeated refused reclaim wrote the allocation again")
	}
	e.setReservation(device.Name, &owner.Machine.Consumer, "")
	if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); !done || err != nil {
		t.Fatalf("reclaim after the reservation was put back = %v, %v", done, err)
	}
	e.assertHeld("put back", bound, device.Name, e.read(bound).ResourceVersion)
}
