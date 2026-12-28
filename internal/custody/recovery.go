package custody

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
)

// ErrRecoveryHeld means another DeviceReleaseRecovery that has not failed
// holds the Device.
var ErrRecoveryHeld = fmt.Errorf("%w: another recovery holds the Device", ErrUnavailable)

// ErrRecoveryDropped means custody was written and the stored definition
// dropped holder.recovery, so nothing records which recovery holds the
// Device. The coordinator's CRD is older than this coordinator.
var ErrRecoveryDropped = errors.New("custody: the stored custody definition drops holder.recovery")

// RecoverRequest is what a DeviceReleaseRecovery accepted, as Recover checks it
// again on the custody it writes.
type RecoverRequest struct {
	// Recovery is the DeviceReleaseRecovery's name.
	Recovery string
	// Allocation is the allocation the recovery names.
	Allocation string
	// DeviceUID is the Device incarnation the recovery is for, from its
	// device-uid label.
	DeviceUID types.UID
	// Holder and Fence are custody's holder type and fence as the recovery
	// accepted them.
	Holder ops.HolderType
	Fence  int64
	// State is why the server is stranded.
	State ops.RecoveryState
}

// Recover moves custody to a release that the recovery holds, with one
// conditional update. It checks again everything the recovery accepted: the
// fence, the holder and its allocation, the Device incarnation, that no
// operation runs, and that no recovery that is still live holds the Device.
// A HolderEnded recovery also needs the allocation to be over, read after
// custody as Unclaim reads it, and a recovery of lost custody needs the
// allocation to still be the server's occupant. It is idempotent once the
// recovery holds the Device. Any refusal returns ErrUnavailable and changes
// nothing.
//
// A recovery of an allocation that is over opens only the Cleaning gate: its
// release already closed the others. Any other recovery keeps the release's
// open gates, or opens every gate where the allocation held the Device or
// custody lost it.
func (c *Coordinator) Recover(ctx context.Context, deviceName string, request RecoverRequest) error {
	if request.Recovery == "" || request.Allocation == "" || request.DeviceUID == "" {
		return fmt.Errorf("%w: a recovery, its allocation and its Device incarnation are required", ErrUnavailable)
	}
	err := ignoreNoChange(c.update(ctx, deviceName, func(custody *ops.DeviceCustody) error {
		spec := &custody.Spec
		holder := spec.Holder
		if holdsFor(holder, request.Allocation, request.Recovery) {
			return errNoChange
		}
		device, err := c.device(ctx, deviceName)
		if err != nil {
			return err
		}
		switch {
		case device == nil || device.UID != request.DeviceUID:
			return fmt.Errorf("%w: the Device is not the incarnation the recovery names", ErrUnavailable)
		case Ending(custody):
			return fmt.Errorf("%w: custody is being deleted", ErrUnavailable)
		case custody.Labels[ops.LabelDeviceUID] != string(request.DeviceUID):
			return fmt.Errorf("%w: custody is for another Device incarnation", ErrUnavailable)
		case spec.Fence != request.Fence || holder.Type != request.Holder:
			return fmt.Errorf("%w: the holder is %s at fence %d, and the recovery accepted %s at fence %d", ErrUnavailable, holder.Type, spec.Fence, request.Holder, request.Fence)
		case spec.ActiveOperation != nil:
			return fmt.Errorf("%w: an operation is running on the Device", ErrUnavailable)
		}
		if holder.Recovery != nil {
			live, err := c.recoveryLive(ctx, custody.Namespace, holder.Recovery.Name)
			if err != nil {
				return err
			}
			if live {
				return fmt.Errorf("%w: %s", ErrRecoveryHeld, holder.Recovery.Name)
			}
			if request.State != ops.RecoveryTakeover {
				return fmt.Errorf("%w: a failed recovery holds the Device, and this one did not accept taking over", ErrUnavailable)
			}
		}
		named := holder.AllocationRef != nil && holder.AllocationRef.Name == request.Allocation
		var gates []ops.ReleaseGate
		switch holder.Type {
		case ops.HolderRelease:
			if !named || !slices.Contains(holder.OpenGates, ops.GateCleaning) {
				return fmt.Errorf("%w: the release is not for allocation %s, or its Cleaning gate is closed", ErrUnavailable, request.Allocation)
			}
			gates = slices.Clone(holder.OpenGates)
		case ops.HolderAllocation:
			if !named {
				return fmt.Errorf("%w: the holder is not allocation %s", ErrUnavailable, request.Allocation)
			}
			over, err := c.allocationOver(ctx, custody, request.Allocation)
			if err != nil {
				return err
			}
			switch {
			case request.State == ops.RecoveryHolderEnded && !over:
				return fmt.Errorf("%w: allocation %s holds the Device again", ErrUnavailable, request.Allocation)
			case request.State == ops.RecoveryHolderEnded:
				gates = []ops.ReleaseGate{ops.GateCleaning}
			case over:
				return fmt.Errorf("%w: allocation %s is over", ErrUnavailable, request.Allocation)
			default:
				gates = slices.Clone(ops.ReleaseGates)
			}
		case ops.HolderNone, ops.HolderService:
			occupant, err := Occupant(ctx, c.Client, device)
			if err != nil {
				return err
			}
			if occupant != request.Allocation {
				return fmt.Errorf("%w: allocation %s is not the server's occupant", ErrUnavailable, request.Allocation)
			}
			gates = slices.Clone(ops.ReleaseGates)
		default:
			return fmt.Errorf("%w: the holder is %s", ErrUnavailable, holder.Type)
		}
		spec.Holder = ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: request.Allocation}, OpenGates: gates, Recovery: &ops.LocalReference{Name: request.Recovery}}
		return nil
	}))
	if err != nil {
		return err
	}
	// A definition that drops the field would leave a release no recovery
	// holds, whose Cleaning gate the release's own wipes could close.
	stored := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: deviceName}, stored); err != nil {
		return err
	}
	if holder := stored.Spec.Holder; holder.Type == ops.HolderRelease && holder.AllocationRef != nil && holder.AllocationRef.Name == request.Allocation && holder.Recovery == nil {
		return ErrRecoveryDropped
	}
	return nil
}

// holdsFor reports whether the holder is a release of the allocation that the
// recovery holds.
func holdsFor(holder ops.Holder, allocation, recovery string) bool {
	return holder.Type == ops.HolderRelease && holder.AllocationRef != nil && holder.AllocationRef.Name == allocation && holder.Recovery != nil && holder.Recovery.Name == recovery
}

// recoveryLive reports whether the named recovery exists and has not failed.
// A recovery that failed, or is gone, holds the Device for nobody, and another
// may take over.
func (c *Coordinator) recoveryLive(ctx context.Context, namespace, name string) (bool, error) {
	recovery := &ops.DeviceReleaseRecovery{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, recovery); apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return recovery.Status.Phase != ops.RecoveryFailed, nil
}

// CloseRecoveryGate closes the Cleaning gate of a release that the recovery
// holds, after one of the recovery's wipes proved the server clean. Nothing
// else closes that gate while a recovery holds the Device.
func (c *Coordinator) CloseRecoveryGate(ctx context.Context, deviceName, allocation, recovery string) error {
	return ignoreNoChange(c.update(ctx, deviceName, func(custody *ops.DeviceCustody) error {
		spec := &custody.Spec
		if !holdsFor(spec.Holder, allocation, recovery) {
			return fmt.Errorf("%w: recovery %s does not hold the Device", ErrUnavailable, recovery)
		}
		if !slices.Contains(spec.Holder.OpenGates, ops.GateCleaning) {
			return errNoChange
		}
		spec.Holder.OpenGates = slices.DeleteFunc(slices.Clone(spec.Holder.OpenGates), func(open ops.ReleaseGate) bool { return open == ops.GateCleaning })
		return nil
	}))
}

// ReplacementPolicy reads the cleaning policy the Device's capacity names now,
// and returns it when a recovery may wipe with it in place of the one the
// allocation pinned, by cleaning.Replaceable. An error that wraps
// cleaning.ErrNotReplaceable is final; any other means a record could not be
// read, and decides nothing. The release controller asks when it accepts a
// recovery, and admission asks again, from its own reads.
func ReplacementPolicy(ctx context.Context, reader client.Reader, device *inventory.Device, allocation *metal.MachineAllocation) (ops.PinnedCleaningPolicy, error) {
	none := ops.PinnedCleaningPolicy{}
	var capacities metal.MachineCapacityList
	if err := reader.List(ctx, &capacities, client.InNamespace(device.Namespace)); err != nil {
		return none, fmt.Errorf("the server's capacity could not be read: %w", err)
	}
	var names []string
	for _, capacity := range capacities.Items {
		if capacity.Spec.HasDevice() && capacity.Spec.DeviceName() == device.Name {
			names = append(names, capacity.Spec.CleaningPolicyRef.Name)
		}
	}
	if len(names) != 1 || names[0] == "" {
		return none, fmt.Errorf("%w: %d capacities name the Device, and exactly one must, with a cleaning policy", cleaning.ErrNotReplaceable, len(names))
	}
	policy := &ops.CleaningPolicy{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: device.Namespace, Name: names[0]}, policy); apierrors.IsNotFound(err) {
		return none, fmt.Errorf("%w: cleaning policy %s, which the capacity names, does not exist", cleaning.ErrNotReplaceable, names[0])
	} else if err != nil {
		return none, fmt.Errorf("cleaning policy %s, which the capacity names, could not be read: %w", names[0], err)
	}
	if err := cleaning.Validate(policy.Spec); err != nil {
		return none, fmt.Errorf("%w: cleaning policy %s, which the capacity names, is not valid: %v", cleaning.ErrNotReplaceable, policy.Name, err)
	}
	if err := cleaning.Replaceable(allocation.Spec.CleaningPolicy.Spec, policy.Spec, allocation.Spec.Drives, cleaning.StorageOf(device)); err != nil {
		return none, fmt.Errorf("cleaning policy %s, which the capacity names: %w", policy.Name, err)
	}
	digest, err := cleaning.Digest(policy.Spec)
	if err != nil {
		return none, err
	}
	return ops.PinnedCleaningPolicy{CleaningPolicyReference: ops.CleaningPolicyReference{Name: policy.Name, Generation: policy.Generation, Digest: digest}, Spec: policy.Spec}, nil
}

// checkRecoveryPolicy refuses a recovery's wipe when the recovery accepted
// another policy than its live allocation pinned, unless that policy is still
// the capacity's and may still replace the pinned one.
func checkRecoveryPolicy(ctx context.Context, admission *Admission, recovery *ops.DeviceReleaseRecovery) *Refusal {
	accepted, device := recovery.Status.Acceptance, admission.Device
	policy := accepted.Pin.CleaningPolicy
	allocation := &metal.MachineAllocation{}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: recovery.Namespace, Name: recovery.Spec.AllocationRef.Name}, allocation); apierrors.IsNotFound(err) {
		// Only a policy with a rule for drives behind a RAID controller can
		// have replaced the pin of an allocation that existed.
		covers := func(rule ops.CleaningRule) bool { return rule.Match.Attachment == ops.AttachmentRAIDController }
		if accepted.AllocationPhase != "" && slices.ContainsFunc(policy.Spec.Rules, covers) {
			return refuse(ReasonRecoveryMismatch, "the allocation was deleted since the recovery was accepted, so its pinned cleaning policy cannot be compared; create a new recovery")
		}
		return nil
	} else if err != nil {
		return undecided(ReasonRecoveryMismatch, "waiting: the recovery's allocation could not be read: %v", err)
	}
	// The recovery of an allocation that does not hold this server wipes with
	// the capacity's policy, and has no pin to compare.
	if allocation.Spec.DeviceRef.Name != device.Name || allocation.Labels[metal.LabelDeviceUID] != string(device.UID) || policy.CleaningPolicyReference == allocation.Spec.CleaningPolicy.CleaningPolicyReference {
		return nil
	}
	current, err := ReplacementPolicy(ctx, admission.Reader, device, allocation)
	switch {
	case errors.Is(err, cleaning.ErrNotReplaceable):
		return refuse(ReasonRecoveryMismatch, "the recovery's cleaning policy %s may no longer replace the allocation's: %v", policy.Name, err)
	case err != nil:
		return undecided(ReasonRecoveryMismatch, "waiting: whether the recovery's cleaning policy still applies could not be read: %v", err)
	case current.CleaningPolicyReference != policy.CleaningPolicyReference:
		return refuse(ReasonRecoveryMismatch, "the capacity's cleaning policy changed since the recovery accepted %s", policy.Name)
	}
	return nil
}
