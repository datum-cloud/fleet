package custody

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
)

// ReasonAdoptedDevice refuses a staff operation on a Device whose capacity
// adopts a server that runs a workload Fleet did not install.
const ReasonAdoptedDevice = "AdoptedDevice"

// adoptionFence refuses a staff operation, which only a free Device admits,
// while the Device's capacity carries an adoption that no release has wiped
// yet. Between the marker and the bind custody has no holder, so without
// this fence staff could commission, power, wipe or install the server and
// destroy the workload the adoption exists to protect. Once a Released
// allocation adopted this Device incarnation, its release wiped the
// server, and staff operations are admitted again. A read that fails
// decides nothing: the operation waits.
func (c *Coordinator) adoptionFence(ctx context.Context, device *inventory.Device) *decision {
	var capacities metal.MachineCapacityList
	if err := c.Client.List(ctx, &capacities, client.InNamespace(device.Namespace)); err != nil {
		return &decision{phase: ops.PhasePending, reason: ReasonAdoptedDevice, message: "waiting: the capacity that may adopt the Device could not be read", retry: true}
	}
	adopted := false
	for index := range capacities.Items {
		if spec := capacities.Items[index].Spec; spec.Adoption != nil && spec.HasDevice() && spec.DeviceName() == device.Name {
			adopted = true
			break
		}
	}
	if !adopted {
		return nil
	}
	var allocations metal.MachineAllocationList
	if err := c.Client.List(ctx, &allocations, client.InNamespace(device.Namespace)); err != nil {
		return &decision{phase: ops.PhasePending, reason: ReasonAdoptedDevice, message: "waiting: the allocations that may have adopted the Device could not be read", retry: true}
	}
	for index := range allocations.Items {
		allocation := &allocations.Items[index]
		if allocation.Spec.Adopted() && allocation.Spec.DeviceRef.Name == device.Name && allocation.Labels[metal.LabelDeviceUID] == string(device.UID) && allocation.Status.Phase == metal.AllocationReleased {
			return nil
		}
	}
	d := fail(ReasonAdoptedDevice, "the Device's capacity adopts a server that may run a workload; clear the adoption on the capacity first")
	return &d
}
