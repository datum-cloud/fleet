package staging

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

const dedicatedClass = "dedicated-metal"

// dedicatedOffering is a reserved-only offering of the fixture profile over
// the fixture pool. No assignment names it.
func (s *stack) dedicatedOffering() {
	s.t.Helper()
	offered := exampleOffering()
	offered.Name = dedicatedClass
	offered.Spec.Capacity.ReservedOnly = true
	s.create(offered)
}

// unreserve clears the Device capacity's reservation, as the provider does.
func (s *stack) unreserve(device string) {
	s.t.Helper()
	capacity := s.capacity(device)
	capacity.Spec.ReservedFor = nil
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		s.t.Fatal(err)
	}
}

func dedicatedClaim(name string) *fleetv1.Machine {
	return &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: dedicatedClass}, MachineProfileRef: fleetv1.LocalReference{Name: profileName}, LocationRef: fleetv1.LocalReference{Name: locationName}}}
}

// TestAReservationAloneLetsItsProjectBindThroughAReservedOnlyOffering
// reserves a server for one project with no assignment of the reserved-only
// offering. The reservation publishes the class into that project, and its
// Machine is admitted and bound. A project whose stale class outlived its
// reservation is refused at admission. Releasing the reservation prunes the
// class, and the bound Machine keeps its server and is released as usual.
func TestAReservationAloneLetsItsProjectBindThroughAReservedOnlyOffering(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)

	// Reserved for the other project first: it is published the class.
	s.reserve(device.Name, otherConsumer.RouteName)
	other := s.consumer(otherConsumer)
	if _, listed := catalogOf(t, other).classes[dedicatedClass]; !listed {
		t.Fatal("the reservation did not publish the class into its project")
	}
	s.publish(s.public, consumerProject)
	if _, listed := catalogOf(t, s.public).classes[dedicatedClass]; listed {
		t.Fatal("a project without a reservation was published the reserved-only class")
	}

	// The reservation moves. The other project's class is stale until its
	// publisher runs, and admission refuses it from the current grant.
	s.reserve(device.Name, consumerProject.RouteName)
	stale := dedicatedClaim("stale")
	s.createIn(other, stale)
	drive(t, s.ctx, s.handlerFor(other, otherConsumer), otherConsumer, stale, 1)
	assertCondition(t, s.getIn(other, stale), "Accepted", metav1.ConditionFalse, "AccessNotGranted")
	s.publish(other, otherConsumer)
	if _, listed := catalogOf(t, other).classes[dedicatedClass]; listed {
		t.Fatal("moving the reservation did not prune the class from the project that lost it")
	}
	s.publish(s.public, consumerProject)
	if listed := catalogOf(t, s.public).classes[dedicatedClass]; len(listed) != 1 || listed[0] != profileName {
		t.Fatalf("published class lists %v", listed)
	}

	handler := s.handler()
	claim := dedicatedClaim("dedicated")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Accepted", metav1.ConditionTrue, admissionReason)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil || record.Spec.DeviceRef.Name != device.Name || !record.Spec.ReservedOnly || record.Spec.Accepted.MachineOfferingRef.Name != dedicatedClass {
		t.Fatalf("allocation = %+v, %v", record, err)
	}

	// Releasing the reservation prunes the class; the bound Machine keeps
	// its accepted contract.
	s.unreserve(device.Name)
	s.publish(s.public, consumerProject)
	if _, listed := catalogOf(t, s.public).classes[dedicatedClass]; listed {
		t.Fatal("releasing the last reservation did not prune the class")
	}
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")

	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	s.until("the Machine is released", func() bool {
		if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}))
	})
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(record), record); err != nil || record.Status.Phase != fleetv1.AllocationReleased {
		t.Fatalf("released allocation = %v, %v", record.Status.Phase, err)
	}
}

// TestAnAssignmentOfAReservedOnlyOfferingNeverWidensItsServers assigns the
// reserved-only offering to a project explicitly. The class shows before any
// reservation and the Machine is admitted, but it binds nothing until a
// server is reserved for that project.
func TestAnAssignmentOfAReservedOnlyOfferingNeverWidensItsServers(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	s.create(assigned("early", dedicatedClass, consumerProject.RouteName, nil))
	device := s.server(1)
	s.publish(s.public, consumerProject)

	handler := s.handler()
	claim := dedicatedClaim("early")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Accepted", metav1.ConditionTrue, admissionReason)
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")

	s.reserve(device.Name, consumerProject.RouteName)
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
}

// TestAMachineKeepsItsServerAndItsClassWhenTheServerGoesOffSale takes the
// only server reserved for a project off sale while its Machine runs on it.
// The Machine stays bound and ready with the same status, its class, which
// the customer portal reads for power control, stays published. Once the Machine is released the class is
// withdrawn.
func TestAMachineKeepsItsServerAndItsClassWhenTheServerGoesOffSale(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.reserve(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	handler := s.handler()
	claim := dedicatedClaim("dedicated")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	before := s.get(claim)
	assertCondition(t, before, "Ready", metav1.ConditionTrue, "PoweredOffHandoff")

	capacity := s.capacity(device.Name)
	capacity.Spec.AllocationPolicy = "Disabled"
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	s.publish(s.public, consumerProject)
	if _, listed := catalogOf(t, s.public).classes[dedicatedClass]; !listed {
		t.Fatal("the class of a running Machine was withdrawn")
	}
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	if after := s.get(claim); !sameStatus(before.Status, after.Status) {
		t.Fatalf("the Machine's status changed from %+v to %+v", before.Status, after.Status)
	}

	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	s.until("the Machine is released", func() bool {
		if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}))
	})
	s.publish(s.public, consumerProject)
	if _, listed := catalogOf(t, s.public).classes[dedicatedClass]; listed {
		t.Fatal("a server that is off sale still publishes the class")
	}
}

// TestAWaitingMachineKeepsWaitingWhileItsServerIsOffSale takes the only
// reserved server off sale while an accepted Machine waits for it. The
// Machine stays accepted and says its server is not available, with the same
// status before and after its class is withdrawn, while a new Machine is
// refused. Moving the reservation refuses the waiting Machine too, and so
// does clearing it once the server is back on sale with the class not yet
// published. The Machine binds once the class is.
func TestAWaitingMachineKeepsWaitingWhileItsServerIsOffSale(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.reserve(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	change := func(policy, location string) {
		t.Helper()
		capacity := s.capacity(device.Name)
		capacity.Spec.AllocationPolicy, capacity.Spec.LocationRef = policy, &fleetv1.LocalReference{Name: location}
		if err := s.admin.Update(s.ctx, capacity); err != nil {
			t.Fatal(err)
		}
	}
	change("Enabled", "us-east-1")
	handler := s.handler()
	claim := dedicatedClaim("waiting")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionFalse, "InsufficientCapacity")

	change("Disabled", locationName)
	waiting := func() string {
		t.Helper()
		drive(t, s.ctx, handler, consumerProject, claim, 1)
		got := s.get(claim)
		assertCondition(t, got, "Accepted", metav1.ConditionTrue, admissionReason)
		assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
		if bound := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound"); bound.Message != "The server reserved for this project is not available now." {
			t.Fatalf("Bound message = %q", bound.Message)
		}
		return got.ResourceVersion
	}
	refused := func(claim *fleetv1.Machine) {
		t.Helper()
		drive(t, s.ctx, handler, consumerProject, claim, 2)
		assertCondition(t, s.get(claim), "Accepted", metav1.ConditionFalse, "AccessNotGranted")
	}
	settled := waiting()
	late := dedicatedClaim("late")
	late.Finalizers = []string{allocation.MachineFinalizer}
	s.createIn(s.public, late)
	refused(late)
	s.publish(s.public, consumerProject)
	if _, listed := catalogOf(t, s.public).classes[dedicatedClass]; listed {
		t.Fatal("a server off sale still publishes the class")
	}
	if waiting() != settled || waiting() != settled {
		t.Fatal("the waiting Machine was written again while nothing changed for it")
	}
	if err := s.public.Delete(s.ctx, s.get(late)); err != nil {
		t.Fatal(err)
	}

	s.reserve(device.Name, otherConsumer.RouteName)
	refused(claim)
	s.reserve(device.Name, consumerProject.RouteName)
	waiting()

	// Back on sale, the class is not published again yet. Going off sale or
	// clearing the reservation in that window is still reported.
	unpublished := func() {
		t.Helper()
		change("Enabled", locationName)
		drive(t, s.ctx, handler, consumerProject, claim, 1)
		assertCondition(t, s.get(claim), "Bound", metav1.ConditionFalse, "MachineClassPending")
	}
	unpublished()
	change("Disabled", locationName)
	waiting()
	unpublished()
	s.unreserve(device.Name)
	refused(claim)
	s.reserve(device.Name, consumerProject.RouteName)
	unpublished()
	s.publish(s.public, consumerProject)
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
}
