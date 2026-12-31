package capacity

import (
	"context"
	"fmt"
	"slices"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SlotCandidates returns, sorted by name, the Devices recorded at the
// DeviceClaim that could be the slot's machine: identified, not Retired and
// not being deleted. An unidentified Device, such as a patch panel recorded
// without a serial, is never a candidate.
func SlotCandidates(claim string, devices []inventory.Device) []*inventory.Device {
	var out []*inventory.Device
	for index := range devices {
		device := &devices[index]
		if device.Spec.ClaimRef.Name != claim || !device.DeletionTimestamp.IsZero() || inventory.LifecycleOf(device) == inventory.DeviceRetired || inventory.CapacityBackingError(device) != nil {
			continue
		}
		out = append(out, device)
	}
	slices.SortFunc(out, func(left, right *inventory.Device) int { return strings.Compare(left.Name, right.Name) })
	return out
}

// MatchesClaim reports whether the Device is the equipment the claim expects:
// it names the same DeviceType. A Device that names no DeviceType does not
// match.
func MatchesClaim(claim *inventory.DeviceClaim, device *inventory.Device) bool {
	return claim.Spec.DeviceTypeRef.Name != "" && device.Spec.DeviceTypeRef != nil && device.Spec.DeviceTypeRef.Name == claim.Spec.DeviceTypeRef.Name
}

// ModelMismatch says how the Device differs from the model the claim
// expects, for a Device MatchesClaim refuses.
func ModelMismatch(claim *inventory.DeviceClaim, device *inventory.Device) string {
	if device.Spec.DeviceTypeRef == nil || device.Spec.DeviceTypeRef.Name == "" {
		return fmt.Sprintf("Device %s names no hardware model, but the slot expects %s", device.Name, claim.Spec.DeviceTypeRef.Name)
	}
	return fmt.Sprintf("Device %s is hardware model %s, but the slot expects %s", device.Name, device.Spec.DeviceTypeRef.Name, claim.Spec.DeviceTypeRef.Name)
}

// Delivery derives the capacity's Delivered condition from its spec, its
// DeviceClaim and the Devices recorded at that claim. A read that fails, or a
// claim that does not exist, gives Unknown, never Arrived or Attached; the read
// error is returned with it.
func (p *Projector) Delivery(ctx context.Context, capacity *metal.MachineCapacity) (metav1.Condition, error) {
	condition := func(status metav1.ConditionStatus, reason, message string) metav1.Condition {
		return metav1.Condition{Type: metal.ConditionDelivered, Status: status, Reason: reason, Message: message, ObservedGeneration: capacity.Generation}
	}
	if !capacity.Spec.HasSlot() {
		return condition(metav1.ConditionUnknown, metal.ReasonSlotMissing, "The capacity names no DeviceClaim; it predates the slot model and is never sold."), nil
	}
	if capacity.Spec.HasDevice() {
		// Attached capacity reports other Devices at its slot, but never
		// refuses them, and never reads as Attached when the Devices cannot be
		// read.
		var devices inventory.DeviceList
		if err := p.Reader.List(ctx, &devices, client.InNamespace(capacity.Namespace)); err != nil {
			return condition(metav1.ConditionUnknown, metal.ReasonInventoryUnreadable, "The Devices recorded at the slot could not be read."), err
		}
		var others []string
		for _, device := range SlotCandidates(capacity.Spec.DeviceClaimRef.Name, devices.Items) {
			if device.Name != capacity.Spec.DeviceName() {
				others = append(others, device.Name)
			}
		}
		if len(others) > 0 {
			return condition(metav1.ConditionTrue, metal.ReasonSlotContested, fmt.Sprintf("Device %s is attached, but %s also recorded at the slot.", capacity.Spec.DeviceName(), namesOf(others))), nil
		}
		return condition(metav1.ConditionTrue, metal.ReasonAttached, fmt.Sprintf("Device %s is attached.", capacity.Spec.DeviceName())), nil
	}
	name := capacity.Spec.DeviceClaimRef.Name
	claim := &inventory.DeviceClaim{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: capacity.Namespace, Name: name}, claim); apierrors.IsNotFound(err) {
		return condition(metav1.ConditionUnknown, metal.ReasonDeviceClaimMissing, fmt.Sprintf("DeviceClaim %s does not exist.", name)), nil
	} else if err != nil {
		return condition(metav1.ConditionUnknown, metal.ReasonInventoryUnreadable, fmt.Sprintf("DeviceClaim %s could not be read.", name)), err
	}
	var devices inventory.DeviceList
	if err := p.Reader.List(ctx, &devices, client.InNamespace(capacity.Namespace)); err != nil {
		return condition(metav1.ConditionUnknown, metal.ReasonInventoryUnreadable, "The Devices recorded at the slot could not be read."), err
	}
	candidates := SlotCandidates(name, devices.Items)
	switch {
	case len(candidates) == 0:
		return condition(metav1.ConditionFalse, metal.ReasonAwaitingDelivery, "No identified Device is recorded at the slot."), nil
	case len(candidates) > 1:
		names := make([]string, 0, len(candidates))
		for _, device := range candidates {
			names = append(names, device.Name)
		}
		return condition(metav1.ConditionFalse, metal.ReasonMismatch, fmt.Sprintf("More than one candidate Device is recorded at the slot: %s.", strings.Join(names, ", "))), nil
	case !MatchesClaim(claim, candidates[0]):
		return condition(metav1.ConditionFalse, metal.ReasonMismatch, ModelMismatch(claim, candidates[0])+"."), nil
	}
	if missing := inventory.MissingIdentity(candidates[0]); len(missing) > 0 {
		return condition(metav1.ConditionFalse, metal.ReasonIdentityIncomplete, fmt.Sprintf("Device %s is recorded at the slot, but cannot be attached until it records %s.", candidates[0].Name, strings.Join(missing, " and "))), nil
	}
	return condition(metav1.ConditionFalse, metal.ReasonArrived, fmt.Sprintf("Device %s is recorded at the slot and is the expected model; it is not attached.", candidates[0].Name)), nil
}

// maxNamed bounds the Device names a message spells out.
const maxNamed = 3

// namesOf names the sorted Devices, at most maxNamed of them, then a count.
func namesOf(names []string) string {
	if len(names) == 1 {
		return fmt.Sprintf("Device %s is", names[0])
	}
	shown := names
	if len(shown) > maxNamed {
		shown = shown[:maxNamed]
	}
	list := strings.Join(shown, ", ")
	if len(names) > maxNamed {
		list = fmt.Sprintf("%s and %d more", list, len(names)-maxNamed)
	}
	return fmt.Sprintf("Devices %s are", list)
}
