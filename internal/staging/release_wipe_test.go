package staging

import (
	"context"
	"testing"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// unwiping is a site that does not report that it runs release wipes.
type unwiping struct{ custody.Sites }

func (unwiping) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return custody.WipeCapability{}, nil
}

// A Machine whose only matching server is at a site that does not wipe
// released servers stays Pending and says so. Once the site reports that it
// wipes, the next event binds the server.
func TestAMachineIsNotBoundWhereItsServerCannotBeWiped(t *testing.T) {
	s := startStack(t)
	s.server(1)
	handler := s.handler()
	wipes := s.allocator.Sites
	s.allocator.Sites = unwiping{wipes}
	claim := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "unwiped"}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profileName}, LocationRef: fleetv1.LocalReference{Name: locationName}}}
	s.createIn(s.public, claim)

	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertPhase(t, got, "Pending")
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	want := `No matching server is currently available in Location "` + locationName + `": the matching servers are at a site that cannot yet wipe a server when it is released.`
	if bound := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound"); bound.Message != want {
		t.Fatalf("Bound message = %q, want %q", bound.Message, want)
	}

	s.allocator.Sites = wipes
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
}

// A Machine whose matching servers were skipped for a cleaning policy that
// does not resolve as well is not told that the wipe is the cause.
func TestTheWipeIsNotBlamedWhereACleaningPolicyIsMissing(t *testing.T) {
	s := startStack(t)
	s.server(1)
	uncovered := s.server(2)
	capacity := s.capacity(uncovered.Name)
	capacity.Spec.CleaningPolicyRef.Name = "missing"
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	handler := s.handler()
	s.allocator.Sites = unwiping{s.allocator.Sites}
	claim := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "both"}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profileName}, LocationRef: fleetv1.LocalReference{Name: locationName}}}
	s.createIn(s.public, claim)

	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	want := `No matching server is currently available in Location "` + locationName + `".`
	if bound := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound"); bound.Message != want {
		t.Fatalf("Bound message = %q, want %q", bound.Message, want)
	}
}
