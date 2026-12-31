package custody

import "time"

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
