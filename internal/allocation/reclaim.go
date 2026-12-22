package allocation

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// ConditionReclaimed is the MachineAllocation condition the reclaim writes
// before it starts the release. It is how the Machine's handler tells a
// provider reclaim from any other release, and how the reclaim knows, after
// a restart, that a release in progress is its own to finish.
const ConditionReclaimed = "Reclaimed"

// Reasons of the Reclaimed condition.
const (
	// ReasonReservationReleased: the capacity's reservation no longer names
	// the allocation's consumer and its reservation release policy is
	// Reclaim, so Fleet releases the server.
	ReasonReservationReleased = "ReservationReleased"
	// ReasonReclaimUnproven: the release was refused before anything
	// changed, because Fleet cannot show that nothing ran on an
	// allocation-only server. The allocation stays Active and holds it.
	ReasonReclaimUnproven = "ReleaseUnproven"
)

// ReasonReclaimedByProvider is the Machine's Bound and Ready reason once its
// allocation is being, or has been, released by a provider reclaim.
const ReasonReclaimedByProvider = "ReclaimedByProvider"

// Reclaimed reports whether the allocation is releasing, or released, because
// the provider reclaimed its server. It reads the allocation alone.
func Reclaimed(allocation *fleetv1.MachineAllocation) bool {
	phase := allocation.Status.Phase
	return (phase == fleetv1.AllocationReleasing || phase == fleetv1.AllocationReleased) &&
		apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionReclaimed) != nil
}

// Owner is the Machine an allocation was made for, rebuilt from the
// allocation's spec and incarnation labels, as release needs it when the
// Machine is not read.
func Owner(allocation *fleetv1.MachineAllocation) Machine {
	return Machine{
		Consumer:    allocation.Spec.ConsumerRef,
		ConsumerUID: types.UID(allocation.Labels[fleetv1.LabelConsumerUID]),
		Namespace:   allocation.Spec.MachineRef.Namespace,
		Name:        allocation.Spec.MachineRef.Name,
		UID:         types.UID(allocation.Labels[fleetv1.LabelMachineUID]),
	}
}

// Reclaim advances the provider reclaim of one allocation by one step and
// reports whether nothing remains for it to do. It reads the allocation and
// its capacity through to the API server, so it decides on the provider's
// own current objects and never on the consumer's.
//
// An Active allocation made through a reserved-only offering is reclaimed
// when its capacity no longer is reserved for its consumer and the
// capacity's reservation release policy is Reclaim. Reclaim records the
// Reclaimed condition, then releases through Release, the same path a
// deleted Machine takes, so custody, the allocation phase and cleaning
// behave the same way.
//
// The decision is level-based while the allocation is Active: if the
// reservation names the consumer again, or the policy is Retain again,
// before the release starts, the condition is removed and nothing changes.
// Once Release has moved the allocation to Releasing, release is the
// custody protocol's one-way path, so Reclaim finishes it whatever the
// reservation says by then. A release that a Machine deletion started is
// not Reclaim's; it leaves it to the Machine's handler.
//
// held names the Devices whose custody names the allocation as holder. Once
// the allocation is Released or deleted, a claim that landed for it after its
// release ended is undone on each, when custody shows nothing ran since the
// claim. This is the retry of an undo that failed or never ran: every custody
// or allocation change asks again, and no timer does.
func (a *Allocator) Reclaim(ctx context.Context, key client.ObjectKey, held ...string) (bool, error) {
	allocation := &fleetv1.MachineAllocation{}
	if err := a.Provider.Get(ctx, key, allocation); apierrors.IsNotFound(err) {
		return true, a.undoClaims(ctx, key.Name, held)
	} else if err != nil {
		return false, err
	}
	marked := apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionReclaimed)
	switch allocation.Status.Phase {
	case fleetv1.AllocationReleasing:
		if marked == nil {
			return true, nil
		}
		return a.Release(ctx, allocation, Owner(allocation))
	case fleetv1.AllocationActive:
	case fleetv1.AllocationReleased:
		return true, a.undoClaims(ctx, key.Name, held)
	default:
		// An allocation that does not hold its Device yet is withdrawn by
		// its claim if the reservation is gone.
		return true, nil
	}
	if !allocation.Spec.ReservedOnly {
		return true, nil
	}
	due, err := a.reclaimDue(ctx, allocation)
	if err != nil {
		return false, err
	}
	if !due {
		// The reservation was put back, or the policy set to Retain, before
		// the release started.
		if marked != nil {
			apiMeta.RemoveStatusCondition(&allocation.Status.Conditions, ConditionReclaimed)
			apiMeta.RemoveStatusCondition(&allocation.Status.Conditions, ConditionCleaning)
			if err := a.Provider.Status().Update(ctx, allocation); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	// Release changes the allocation's conditions, so keep what the mark
	// said before it ran.
	refused := marked != nil && marked.Status != metav1.ConditionTrue
	if marked == nil {
		if err := a.markReclaimed(ctx, allocation, metav1.ConditionTrue, ReasonReservationReleased,
			"The capacity is no longer reserved for this consumer and its reservation release policy is Reclaim."); err != nil {
			return false, err
		}
	}
	released, err := a.Release(ctx, allocation, Owner(allocation))
	if errors.Is(err, ErrEffectsUnproven) {
		if markErr := a.markReclaimed(ctx, allocation, metav1.ConditionFalse, ReasonReclaimUnproven,
			"Fleet cannot show that nothing ran on this server while it was bound, so it stays allocated until staff resolve it."); markErr != nil {
			return false, errors.Join(err, markErr)
		}
		return false, err
	}
	if err != nil || !refused {
		return released, err
	}
	// A release refused earlier went ahead now.
	if err := a.markReclaimed(ctx, allocation, metav1.ConditionTrue, ReasonReservationReleased,
		"The capacity is no longer reserved for this consumer and its reservation release policy is Reclaim."); err != nil {
		return false, err
	}
	return released, nil
}

// undoClaims undoes, on each Device, a claim custody still holds for an
// allocation that is over. Unclaim reads the allocation again after custody,
// so an allocation of the same name created since is never left without its
// server. A claim custody cannot show to be safe to undo stays: the server is
// held until staff recover it with a DeviceReleaseRecovery.
func (a *Allocator) undoClaims(ctx context.Context, allocation string, devices []string) error {
	for _, device := range devices {
		if err := a.Custody.Unclaim(ctx, device, allocation); errors.Is(err, custody.ErrUnavailable) {
			log.FromContext(ctx).Info("a late claim stays until staff recover the server", "allocation", allocation, "device", device, "error", err.Error())
		} else if err != nil {
			return err
		}
	}
	return nil
}

// reclaimDue reports whether the allocation's capacity is no longer reserved
// for the allocation's consumer and its policy is Reclaim. Capacity that is
// gone has no policy to read, so nothing is reclaimed through it.
func (a *Allocator) reclaimDue(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	reference := allocation.Spec.MachineCapacityRef
	capacity := &fleetv1.MachineCapacity{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: reference.Namespace, Name: reference.Name}, capacity); apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("read capacity %s: %w", reference.Name, err)
	}
	return capacity.Spec.ReclaimsOnReservationRelease() && !reservedFor(capacity, allocation.Spec.ConsumerRef, true), nil
}

// markReclaimed writes the Reclaimed condition when it changes.
func (a *Allocator) markReclaimed(ctx context.Context, allocation *fleetv1.MachineAllocation, status metav1.ConditionStatus, reason, message string) error {
	condition := metav1.Condition{Type: ConditionReclaimed, Status: status, Reason: reason, Message: message, ObservedGeneration: allocation.Generation, LastTransitionTime: metav1.NewTime(a.now())}
	if !apiMeta.SetStatusCondition(&allocation.Status.Conditions, condition) {
		return nil
	}
	return a.Provider.Status().Update(ctx, allocation)
}
