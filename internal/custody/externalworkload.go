package custody

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
)

// ReasonExternalWorkload refuses a staff operation on a Device that staff
// recorded as running a workload Fleet did not install.
const ReasonExternalWorkload = "ExternalWorkload"

// ExternalWorkloadMessage says why a server with a running external workload
// is refused, and what lifts the refusal.
func ExternalWorkloadMessage(record string) string {
	return fmt.Sprintf("Device %s records a running workload that Fleet did not install; set its spec.externalWorkload.state to Ended once the server has left it", record)
}

// ExternalWorkload returns the name of a Device record that says this
// Device's server runs a workload Fleet did not install, or "": the Device
// itself, or another record of the same server, retired or not.
func ExternalWorkload(ctx context.Context, reader client.Reader, device *inventory.Device) (string, error) {
	if inventory.RunsExternalWorkload(device) {
		return device.Name, nil
	}
	var devices inventory.DeviceList
	if err := reader.List(ctx, &devices); err != nil {
		return "", err
	}
	for index := range devices.Items {
		other := &devices.Items[index]
		if other.UID != device.UID && inventory.RunsExternalWorkload(other) && sameChassis(device, other) {
			return other.Name, nil
		}
	}
	return "", nil
}

// sameChassis reports whether two Devices record one server, by its system
// UUID or serial number. A placeholder that many servers share, such as "To Be
// Filled By O.E.M.", matches nothing. Neither does a drive, which moves
// between servers.
func sameChassis(a, b *inventory.Device) bool {
	left, right := serverOf(a), serverOf(b)
	left.DriveSerials, right.DriveSerials = nil, nil
	return sameServer(left, right)
}

// externalWorkloadFence refuses an operation staff asked for while a record
// says the server runs an external workload. Unlike the adoption fence it
// needs no capacity, so it protects a server from the moment it is imported.
// The admission is decided again if the Device changed since it was read.
func (c *Coordinator) externalWorkloadFence(ctx context.Context, device *inventory.Device) *decision {
	record, err := ExternalWorkload(ctx, c.Client, device)
	switch {
	case err != nil:
		return &decision{phase: ops.PhasePending, reason: ReasonExternalWorkload, message: "waiting: the Devices that may record a running workload could not be read", retry: true}
	case record == "":
		return nil
	}
	d := fail(ReasonExternalWorkload, "%s", ExternalWorkloadMessage(record))
	return &d
}

// claimsExternalWorkload refuses a claim of a server that runs an external
// workload, unless the allocation adopts it.
func (c *Coordinator) claimsExternalWorkload(ctx context.Context, device *inventory.Device, name string) error {
	record, err := ExternalWorkload(ctx, c.Client, device)
	if err != nil || record == "" {
		return err
	}
	allocation := &metal.MachineAllocation{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: name}, allocation); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if allocation.Spec.Adopted() {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrUnavailable, ExternalWorkloadMessage(record))
}
