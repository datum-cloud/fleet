package custody

import (
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
)

// TestStaffOperationsAreRefusedOnAdoptedCapacityUntilItsReleaseWiped marks a
// free Device's capacity adopted. Before any Machine binds it custody has no
// holder, yet a staff operation is refused and nothing is admitted. Once a
// Released allocation adopted the Device incarnation, its release wiped the
// server and staff operations are admitted again.
func TestStaffOperationsAreRefusedOnAdoptedCapacityUntilItsReleaseWiped(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-001", uid(1), fmt.Sprintf("%064x", 1))
	fence := e.custody(device.Name).Spec.Fence

	// An unadopted free Device admits staff operations.
	plain := e.staffOp(device, "before")
	e.settle(device.Name)
	e.requirePhase(plain, ops.PhaseAdmitted, "")
	if err := e.result(device.Name, ops.PhaseSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	e.settle(device.Name)
	fence = e.custody(device.Name).Spec.Fence

	adopted := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-adopted", Namespace: "default"}, Spec: metal.MachineCapacitySpec{
		DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain",
		Adoption: &metal.MachineAdoption{Hardware: metal.Hardware{CPU: metal.HardwareCPU{Architecture: "amd64", Cores: 2}, Memory: metal.HardwareMemory{Capacity: "2Gi"}}}}}
	e.create(adopted)

	refused := e.staffOp(device, "after the marker")
	e.settle(device.Name)
	status := e.requirePhase(refused, ops.PhaseFailed, ReasonAdoptedDevice)
	if status.Admission != nil {
		t.Fatalf("the refused operation was admitted: %+v", status)
	}
	e.requireUntouched(device.Name, fence)

	// A bind that never completed leaves no wiped record: still refused.
	e.allocation(device, "pending-adoption", "", adoptedSpec(adopted))
	pending := e.staffOp(device, "before the claim")
	e.settle(device.Name)
	e.requirePhase(pending, ops.PhaseFailed, ReasonAdoptedDevice)
	e.requireUntouched(device.Name, fence)

	e.allocation(device, "released-adoption", metal.AllocationReleased, adoptedSpec(adopted))
	wiped := e.staffOp(device, "after the release")
	e.settle(device.Name)
	e.requirePhase(wiped, ops.PhaseAdmitted, "")
}

// adoptedSpec makes an allocation fixture the adopted kind: the
// capacity's declaration, the Machine generation it was bound at, and no
// install target.
func adoptedSpec(capacity *metal.MachineCapacity) func(*metal.MachineAllocationSpec) {
	return func(spec *metal.MachineAllocationSpec) {
		spec.Adoption, spec.MachineGeneration, spec.TargetDisks = capacity.Spec.Adoption, 1, nil
	}
}
