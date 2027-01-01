package custody

import (
	"slices"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
)

// ConditionCleaning is the MachineAllocation condition the release sets False
// while it cannot go on, with the reason. Only staff can read an allocation.
// The release removes it once its cause is gone.
const ConditionCleaning = "Cleaning"

// DefaultCleaningGrace is how long release waits for a drive it cannot clean
// to reappear before it creates a wipe that will fail. Until then
// ReasonDriveMissing and ReasonDriveUncovered mean that it waits.
const DefaultCleaningGrace = 10 * time.Minute

// RecoveryCannotResolve reports whether a staff recovery is refused for a release
// that stopped, or waits, for the reason: its wipe would not resolve the cause,
// or the release goes on by itself. The release controller refuses by it, and the
// server's status asks for no such recovery. A recovery that takes over from
// another is not refused for it.
func RecoveryCannotResolve(reason string) bool {
	switch reason {
	case ReasonNoWipeMethod, ReasonDriveMissing, ReasonDriveUncovered, ReasonNoDriveToWipe, ReasonDeviceRecreated:
		return true
	}
	return false
}

// Reasons of the Cleaning condition, beside ReasonDriveMissing and
// ReasonDriveUncovered.
const (
	// ReasonWipeFailed: the release made its last wipe, and it failed.
	ReasonWipeFailed = "WipeFailed"
	// ReasonWipeUnproven: a wipe succeeded, and its evidence does not show
	// every drive erased.
	ReasonWipeUnproven = "WipeUnproven"
	// ReasonNoWipeMethod: the site offers no network boot, so no wipe was made.
	ReasonNoWipeMethod = "NoWipeMethod"
	// ReasonNoDriveToWipe: the plan covers no drive of a server that had one.
	ReasonNoDriveToWipe = "NoDriveToWipe"
	// ReasonCustodyLost: custody no longer names the allocation, so nothing
	// shows that its server was cleaned.
	ReasonCustodyLost = "CustodyLost"
	// ReasonDeviceRecreated: the Device was deleted and recorded again, so it
	// is not shown to be the server the allocation held.
	ReasonDeviceRecreated = "DeviceRecreated"
	// ReasonReleaseUnproven: the release of an allocation-only server was
	// refused, because an operation may have run on it and no wipe cleans it.
	ReasonReleaseUnproven = "ReleaseUnproven"
)

// ReleaseStanding is whether an allocation's release has stopped.
type ReleaseStanding int

const (
	// ReleaseNotStopped: nothing says that the release has stopped.
	ReleaseNotStopped ReleaseStanding = iota
	// ReleaseWaitsForDrive: a drive cannot be cleaned, and the grace runs.
	ReleaseWaitsForDrive
	// ReleaseStopped: the allocation's Cleaning condition says why.
	ReleaseStopped
	// ReleaseHeldByRecovery: a staff recovery holds the server, and only its
	// outcome counts: RecoveryBlocks.
	ReleaseHeldByRecovery
)

// StandingOf says how the allocation's release stands. holder is custody's holder
// of the allocation's Device, or the zero Holder when there is no custody. Custody
// decides first, because the allocation can keep a stop that no longer holds: a
// staff recovery makes its own wipes and removes only some stops. No stop counts
// once the server is clean, or once custody has returned a Releasing allocation's
// server or is gone. A drive that cannot be cleaned stops the release only after
// the grace.
func StandingOf(holder ops.Holder, allocation *metal.MachineAllocation, grace time.Duration, now time.Time) ReleaseStanding {
	ours := (holder.Type == ops.HolderAllocation || holder.Type == ops.HolderRelease) && holder.AllocationRef != nil && holder.AllocationRef.Name == allocation.Name
	switch {
	case !ours && allocation.Status.Phase == metal.AllocationReleasing:
		// Custody returned the Device after every gate closed.
		return ReleaseNotStopped
	case ours && (holder.Type == ops.HolderRelease || holder.Recovery != nil) && !slices.Contains(holder.OpenGates, ops.GateCleaning):
		// The server is clean, whatever stopped the cleaning before.
		return ReleaseNotStopped
	case ours && holder.Recovery != nil:
		return ReleaseHeldByRecovery
	}
	current := apimeta.FindStatusCondition(allocation.Status.Conditions, ConditionCleaning)
	switch {
	case current == nil || current.Status != metav1.ConditionFalse:
		return ReleaseNotStopped
	case (current.Reason == ReasonDriveMissing || current.Reason == ReasonDriveUncovered) && now.Sub(current.LastTransitionTime.Time) < grace:
		return ReleaseWaitsForDrive
	}
	return ReleaseStopped
}

// RecoveryBlocks reports whether the recovery that holds a server, nil when it is
// gone, stops the release. Only a recovery closes the Cleaning gate of a release
// that one holds, so after one failed or was deleted the release waits until
// another takes over.
func RecoveryBlocks(recovery *ops.DeviceReleaseRecovery) bool {
	return recovery == nil || recovery.Status.Phase == ops.RecoveryFailed
}
