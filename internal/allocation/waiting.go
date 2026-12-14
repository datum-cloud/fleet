package allocation

import (
	"context"
	"errors"
	"fmt"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AwaitingDelivery reports whether an accepted Machine that found no capacity
// waits for a server its project has reserved: capacity in the offering's
// pool and the Machine's Location, reserved for the Machine's consumer,
// expected to provide the requested profile, and not yet on sale.
//
// Capacity is not yet on sale when no Device is attached or its allocation
// policy is not Enabled. It provides the profile when its
// expectedMachineProfileRef names it, or, for attached capacity that declares
// none, when the hardware its commissioning inspected matches the profile, as
// for a candidate.
//
// It is explanation only. It reads the capacity spec and live evidence, never
// a status condition, and it makes nothing a candidate. It is not counted per
// Machine: every waiting Machine of the project gets the same answer.
func (a *Allocator) AwaitingDelivery(ctx context.Context, request Request) (bool, error) {
	if !request.accepted() || request.Machine.Consumer.Name == "" {
		return false, nil
	}
	pool := request.Offering.Spec.Capacity.MachineCapacities
	selector, err := metav1.LabelSelectorAsSelector(&pool.Selector)
	if err != nil {
		return false, fmt.Errorf("invalid MachineOffering selector: %w", err)
	}
	var capacities fleetv1.MachineCapacityList
	if err := a.Provider.List(ctx, &capacities, client.InNamespace(a.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return false, err
	}
	for index := range capacities.Items {
		capacity := &capacities.Items[index]
		reserved := capacity.Spec.ReservedFor
		if !capacity.Spec.HasSlot() || capacity.Spec.Adoption != nil || reserved == nil || *reserved != request.Machine.Consumer || !capacity.DeletionTimestamp.IsZero() || !selector.Matches(labels.Set(capacity.Labels)) || !inLocation(capacity, request.Location) {
			continue
		}
		if capacity.Spec.HasDevice() && capacity.Spec.AllocationPolicy == "Enabled" {
			// On sale: the candidate search already considered it.
			continue
		}
		if expected := capacity.Spec.ExpectedMachineProfileRef; expected != nil {
			if expected.Name == request.Profile.Name {
				return true, nil
			}
			continue
		}
		if !capacity.Spec.HasDevice() || a.Capacity == nil {
			continue
		}
		_, hardware, err := a.Capacity.Offer(ctx, capacity)
		if errors.Is(err, ErrCleaningUncovered) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("capacity %s: %w", capacity.Name, err)
		}
		if matches(request.Profile.Spec, hardware) {
			return true, nil
		}
	}
	return false, nil
}
