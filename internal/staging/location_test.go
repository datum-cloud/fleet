package staging

import (
	"testing"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// A Machine whose Location has no server stays Pending and says which
// Location has none. Once the provider puts a server in that Location, the
// next event binds it there.
func TestAMachineIsPlacedOnlyInItsLocation(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	handler := s.handler()
	const elsewhere = "us-east-1"
	claim := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "elsewhere"}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profileName}, LocationRef: fleetv1.LocalReference{Name: elsewhere}}}
	s.createIn(s.public, claim)

	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertPhase(t, got, "Pending")
	assertCondition(t, got, "Accepted", metav1.ConditionTrue, admissionReason)
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	want := `No matching server is currently available in Location "us-east-1".`
	if bound := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound"); bound.Message != want {
		t.Fatalf("Bound message = %q, want %q", bound.Message, want)
	}
	if got.Status.Placement == nil || got.Status.Placement.LocationRef.Name != elsewhere {
		t.Fatalf("placement = %+v, want %s", got.Status.Placement, elsewhere)
	}
	if allocation, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, got)); err != nil || allocation != nil {
		t.Fatalf("allocation = %v, %v; want none", allocation, err)
	}

	capacity := s.capacity(device.Name)
	capacity.Spec.LocationRef = &fleetv1.LocalReference{Name: elsewhere}
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got = s.get(claim)
	assertPhase(t, got, "Ready")
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	if got.Status.Placement == nil || got.Status.Placement.LocationRef.Name != elsewhere {
		t.Fatalf("placement = %+v, want %s", got.Status.Placement, elsewhere)
	}

	// Moving the server back does not move the bound Machine.
	capacity = s.capacity(device.Name)
	capacity.Spec.LocationRef = &fleetv1.LocalReference{Name: locationName}
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got = s.get(claim)
	assertPhase(t, got, "Ready")
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	if got.Status.Placement == nil || got.Status.Placement.LocationRef.Name != elsewhere {
		t.Fatalf("placement after the server moved = %+v, want %s", got.Status.Placement, elsewhere)
	}
}
