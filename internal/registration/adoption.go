package registration

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/tenancy"
)

// evaluateAdoption admits the adoption rules of an update of attached
// capacity. While an adoption is set the capacity stays Disabled with the
// Retain reservation release policy. Setting, changing or clearing it, and
// changing the reservation of capacity that adopts a Machine, needs no
// allocation that is not Released naming the capacity: an adoption is
// immutable while bound, and a bound server stays with its Machine whatever
// the reservation says. Setting or changing it, or redirecting it with the
// reservation, needs a reservation for a Project, a complete hardware
// declaration, a resolving cleaning policy for the release wipe, the
// caller's update permission, the registered Device incarnation Active with
// complete identity, and no earlier allocation that adopted that Device
// incarnation.
func (handler *Handler) evaluateAdoption(ctx context.Context, name string, request admission.Request, previous, next metal.MachineCapacity) error {
	changed := !reflect.DeepEqual(previous.Spec.Adoption, next.Spec.Adoption)
	adoption := next.Spec.Adoption
	if adoption == nil && !changed {
		return nil
	}
	if adoption != nil {
		switch {
		case next.Spec.AllocationPolicy != "Disabled":
			return errors.New("adopted capacity stays Disabled; it is never offered to other Machines")
		case next.Spec.ReclaimsOnReservationRelease():
			return errors.New("adopted capacity keeps the Retain reservation release policy")
		}
	}
	redirected := adoption != nil && !reflect.DeepEqual(previous.Spec.ReservedFor, next.Spec.ReservedFor)
	if !changed && !redirected {
		return nil
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return errors.New("provider project lifetime is unavailable")
	}
	bound, err := heldBy(ctx, project, request.Namespace, next.Name)
	if err != nil {
		return err
	}
	switch {
	case bound != "" && changed:
		return fmt.Errorf("the adoption cannot change while allocation %s holds the capacity", bound)
	case bound != "":
		// The bound Machine keeps its server whatever the reservation
		// says.
		return nil
	case adoption == nil:
		return nil
	}
	reserved := next.Spec.ReservedFor
	if reserved == nil || *reserved != tenancy.Project(reserved.Name) {
		return errors.New("an adoption needs reservedFor to name the Project whose workload the server runs")
	}
	if err := declared(adoption.Hardware); err != nil {
		return err
	}
	if next.Spec.CleaningPolicyRef.Name == "" {
		return errors.New("an adoption needs a cleaning policy: the adopted server is wiped when its Machine is released")
	}
	resolve := handler.Cleaning
	if resolve == nil {
		resolve = capacity.Policies(project.Client, request.Namespace)
	}
	if _, err := resolve(ctx, next.Spec.CleaningPolicyRef.Name); errors.Is(err, capacity.ErrUnresolved) {
		return fmt.Errorf("an adoption needs a cleaning policy that resolves; %q does not", next.Spec.CleaningPolicyRef.Name)
	} else if err != nil {
		return errors.New("the cleaning policy owner is unavailable")
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("update", metal.GroupVersion, "machinecapacities", next.Name)); err != nil {
		return err
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("get", inventory.GroupVersion, "devices", next.Spec.DeviceName())); err != nil {
		return err
	}
	device := &inventory.Device{}
	if err := project.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: next.Spec.DeviceName()}, device); err != nil {
		return errors.New("an adoption needs its Device, which is unavailable")
	}
	switch {
	case string(device.UID) != next.Annotations[DeviceUIDAnnotation] || !device.DeletionTimestamp.IsZero():
		return errors.New("an adoption needs the Device incarnation the capacity was registered for")
	case inventory.LifecycleOf(device) != inventory.DeviceActive:
		return fmt.Errorf("an adoption needs an Active Device; it is %s", inventory.LifecycleOf(device))
	case !eligible(device):
		return errors.New("an adoption needs a Device with complete, non-placeholder identity")
	}
	var allocations metal.MachineAllocationList
	if err := project.Client.List(ctx, &allocations, client.InNamespace(request.Namespace)); err != nil {
		return errors.New("the allocations that may name the Device are unavailable")
	}
	for _, allocation := range allocations.Items {
		if allocation.Spec.Adopted() && allocation.Spec.DeviceRef.Name == device.Name && allocation.Labels[metal.LabelDeviceUID] == string(device.UID) {
			return fmt.Errorf("allocation %s adopted this Device before; it rejoins the pool only through commissioning", allocation.Name)
		}
	}
	return nil
}

// heldBy returns an allocation that is not Released and names the capacity,
// or "".
func heldBy(ctx context.Context, project Project, namespace, name string) (string, error) {
	var allocations metal.MachineAllocationList
	if err := project.Client.List(ctx, &allocations, client.InNamespace(namespace)); err != nil {
		return "", errors.New("the allocations that may name the capacity are unavailable")
	}
	for _, allocation := range allocations.Items {
		reference := allocation.Spec.MachineCapacityRef
		if reference.Name == name && (reference.Namespace == "" || reference.Namespace == namespace) && allocation.Status.Phase != metal.AllocationReleased {
			return allocation.Name, nil
		}
	}
	return "", nil
}

// declared checks the hardware staff declare for an adopted server: the
// CPU architecture and cores and the memory capacity, which every profile
// matches exactly.
func declared(hardware metal.Hardware) error {
	if hardware.CPU.Architecture == "" || hardware.CPU.Cores < 1 {
		return errors.New("an adoption declares the CPU architecture and cores")
	}
	memory, err := resource.ParseQuantity(hardware.Memory.Capacity)
	if err != nil || memory.Sign() <= 0 {
		return errors.New("an adoption declares the memory capacity as a positive quantity")
	}
	return nil
}
