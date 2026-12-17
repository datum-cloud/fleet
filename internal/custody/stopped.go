package custody

// ConditionCleaning is the MachineAllocation condition the release sets False
// while it cannot go on, with the reason. Only staff can read an allocation.
// The release removes it once its cause is gone.
const ConditionCleaning = "Cleaning"

// Reasons of the Cleaning condition, beside ReasonDriveMissing and
// ReasonDriveUncovered, which can clear by themselves.
const (
	// ReasonWipeFailed: the release made its last wipe, and it failed.
	ReasonWipeFailed = "WipeFailed"
	// ReasonNoWipeMethod: the site offers no network boot, so no wipe was made.
	ReasonNoWipeMethod = "NoWipeMethod"
	// ReasonNoDriveToWipe: the plan covers no drive of a server that had one.
	ReasonNoDriveToWipe = "NoDriveToWipe"
	// ReasonCustodyLost: custody no longer names the allocation, so nothing
	// shows that its server was cleaned.
	ReasonCustodyLost = "CustodyLost"
)
