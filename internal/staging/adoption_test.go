package staging

import (
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
)

// adopt marks the Device's capacity adopted for the project, as staff do
// for a server already running its workload: Disabled, reserved, and the
// declared hardware.
func (s *stack) adopt(device, project string) {
	s.t.Helper()
	capacity := s.capacity(device)
	reference := tenancy.Project(project)
	capacity.Spec.AllocationPolicy, capacity.Spec.ReservedFor = "Disabled", &reference
	capacity.Spec.Adoption = &fleetv1.MachineAdoption{Hardware: fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64", Cores: 24}, Memory: fleetv1.HardwareMemory{Capacity: "128Gi"}}}
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		s.t.Fatal(err)
	}
}

// TestAReservedMachineBindsAnAdoptedServerAndReportsAdopted adopts a server
// for a project, as the reserve flow then delivers a Machine of the
// reserved-only class. The Machine is Bound and not Ready, with reason
// Adopted, with the declared hardware; deleting the Machine wipes the
// server before it is free.
func TestAReservedMachineBindsAnAdoptedServerAndReportsAdopted(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)

	handler := s.handler()
	claim := dedicatedClaim("adopted")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	assertCondition(t, got, "Ready", metav1.ConditionFalse, ReasonAdopted)
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil || !record.Spec.Adopted() || record.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("allocation = %+v, %v", record, err)
	}
	if hardware := got.Status.AllocatedHardware; hardware == nil || hardware.Hardware.CPU.Cores != 24 || hardware.Hardware.Memory.Capacity != "128Gi" {
		t.Fatalf("allocated hardware = %+v", hardware)
	}

	if err := s.public.Delete(s.ctx, got); err != nil {
		t.Fatal(err)
	}
	s.until("the Machine is released", func() bool {
		if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}))
	})
	s.until("custody has no holder", func() bool { return s.custody(device.Name).Spec.Holder.Type == ops.HolderNone })
	var wipes ops.DeviceWipeList
	if err := s.admin.List(s.ctx, &wipes, client.InNamespace(providerNamespace)); err != nil || len(wipes.Items) == 0 || wipes.Items[0].Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("wipes = %+v, %v; the release wipes the adopted server", wipes.Items, err)
	}
}

// TestAMachineWaitsForItsAdoptedServerAndSaysWhy blocks the adopted server
// for now by holding its custody. The Machine stays pending with the
// reason in its condition message, and takes no other server.
func TestAMachineWaitsForItsAdoptedServerAndSaysWhy(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	other := s.server(2)
	s.adopt(device.Name, consumerProject.RouteName)
	reference := tenancy.Project(consumerProject.RouteName)
	reserved := s.capacity(other.Name)
	reserved.Spec.ReservedFor = &reference
	if err := s.admin.Update(s.ctx, reserved); err != nil {
		t.Fatal(err)
	}
	if err := s.allocator.Custody.Claim(s.ctx, device.Name, device.UID, "squatter"); err != nil {
		t.Fatal(err)
	}
	s.publish(s.public, consumerProject)

	handler := s.handler()
	claim := dedicatedClaim("waiting")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	if message := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound").Message; !strings.Contains(message, "adopted for this project") || !strings.Contains(message, "custody is not free") || strings.Contains(message, "capacity-") {
		t.Fatalf("message = %q", message)
	}
	if holder := s.custody(other.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the Machine bound the other server: %+v", holder)
	}
}
