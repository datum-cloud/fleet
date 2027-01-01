package custody

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/osinstall"
)

// OutcomeFamily names the cause list and the disk rules a kind's outcome
// uses. The core reads the family, never a kind name. A kind with no family
// records no outcome.
type OutcomeFamily string

const (
	OutcomeInstall  OutcomeFamily = "Install"
	OutcomeWipe     OutcomeFamily = "Wipe"
	OutcomeBurnIn   OutcomeFamily = "BurnIn"
	OutcomeBMCReset OutcomeFamily = "BMCReset"
)

// setsDisk reports whether the family records a disk effect.
func (f OutcomeFamily) setsDisk() bool { return f == OutcomeInstall || f == OutcomeWipe }

// CauseRule is what one cause says: its side, its fixed words, its retry rule
// and its next request. The machine lifecycle reads CustomerWords for an
// install cause, and nothing else decides the words.
type CauseRule struct {
	Side ops.CauseSide
	// CustomerWords are what an Installation shows. Only install causes
	// have them; customers never see any other cause.
	CustomerWords string
	// StaffWords is the cause's fixed staff sentence, the outcome's
	// cause.message.
	StaffWords string
	// Retry is the cause's own retry rule, before the disk effect narrows
	// it, and RetryReason why when it is not Safe.
	Retry       ops.RetrySafety
	RetryReason string
	// Next is the request to make next while a retry is not narrowed.
	Next ops.NextRequest
	// NextWords is the staff sentence for what to do next; empty means the
	// staff sentence.
	NextWords string
}

const (
	retryProviderFirst = "the provider must act first"
	retryDiskChanged   = "the disk may have changed, so only a request that replaces what is on it helps"
	nextCheckBoot      = "Check boot settings"
	nextWipeServer     = "Wipe the server"
	nextChooseImage    = "Customer chooses another image"
	sharedSetUp        = "This server isn't set up for installs right now."
)

// causeRules is every cause, with its words and rules. Customer words never
// name a site, server, BMC or controller.
var causeRules = map[ops.CauseReason]CauseRule{
	ops.CauseImageUnavailable: {Side: ops.SideCustomer, CustomerWords: "This image isn't available any more.", StaffWords: "The image is withdrawn, missing, or not offered to this project.",
		Retry: ops.RetryAfterFix, RetryReason: "the same image fails again", Next: ops.NextChooseImage, NextWords: nextChooseImage},
	ops.CauseImageIncompatible: {Side: ops.SideCustomer, CustomerWords: "This image can't start on this server.", StaffWords: "The image and the server do not share a firmware mode.",
		Retry: ops.RetryAfterFix, RetryReason: "the same image fails again", Next: ops.NextChooseImage, NextWords: nextChooseImage},
	ops.CauseImageTooLarge: {Side: ops.SideCustomer, CustomerWords: "This image is too large for this server's disk.", StaffWords: "The image does not fit the target disk.",
		Retry: ops.RetryAfterFix, RetryReason: "the same image fails again", Next: ops.NextChooseImage, NextWords: nextChooseImage},
	ops.CauseNotEnoughMemory: {Side: ops.SideCustomer, CustomerWords: "This server doesn't have enough memory to install this image.", StaffWords: "The installer could not reserve the memory the image needs.",
		Retry: ops.RetryAfterFix, RetryReason: "the same image fails again", Next: ops.NextChooseImage, NextWords: nextChooseImage},
	ops.CauseImageDefective: {Side: ops.SideDatum, CustomerWords: "This image couldn't be installed.", StaffWords: "The image's download is not pinned, its digest did not match, its layout is not installable, or it has no cloud-init to read the first-boot data.",
		Retry: ops.RetryAfterFix, RetryReason: "the same image fails again", Next: ops.NextChooseImage, NextWords: nextChooseImage},
	ops.CauseDownloadFailed: {Side: ops.SideSite, CustomerWords: "The server couldn't download the image.", StaffWords: "The installer's image download failed.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseKeysInvalid: {Side: ops.SideCustomer, CustomerWords: "One of the SSH keys can't be used.", StaffWords: "The request's SSH keys or first-boot data are invalid or missing.",
		Retry: ops.RetryAfterFix, RetryReason: "the same keys fail again", Next: ops.NextRetry, NextWords: "Customer fixes the SSH keys"},
	ops.CauseKeysNotSupported: {Side: ops.SideDatum, CustomerWords: "SSH keys can't be delivered to this server yet.", StaffWords: "The delivery method or site does not carry first-boot data.",
		Retry: ops.RetryAfterFix, RetryReason: "the same request fails until the site carries first-boot data", Next: ops.NextFixServer},
	ops.CauseKeysNotApplied: {Side: ops.SideServer, CustomerWords: "The SSH keys couldn't be written or checked.", StaffWords: "The first-boot data could not be read, sealed, written or read back.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseMachineGone: {Side: ops.SideCustomer, CustomerWords: "The machine this install was for no longer exists.", StaffWords: "The Machine was deleted, is being deleted, or was recreated under its name.",
		Retry: ops.RetryUnsafe, RetryReason: "the machine no longer exists", Next: ops.NextNone},
	ops.CauseServerTakenBack: {Side: ops.SideDatum, CustomerWords: "Datum took the server back before the install started.", StaffWords: "The allocation ended before the install ran.",
		Retry: ops.RetryUnsafe, RetryReason: "the allocation has ended", Next: ops.NextNone},
	ops.CauseOvertakenByInstall: {Side: ops.SideCustomer, CustomerWords: "Another install on this machine came first.", StaffWords: "The expected predecessor is not the Machine's current installation.",
		Retry: ops.RetryAfterFix, RetryReason: "the Machine runs another install now", Next: ops.NextReinstall},
	ops.CauseNameTaken: {Side: ops.SideCustomer, CustomerWords: "Another install already uses this name.", StaffWords: "An operation exists under this Installation's name with other inputs.",
		Retry: ops.RetryAfterFix, RetryReason: "the name is taken", Next: ops.NextRetry},
	ops.CauseWorkloadNotAcknowledged: {Side: ops.SideCustomer, CustomerWords: "This server runs a workload, and the request didn't say to replace it.", StaffWords: "The adopted server needs an ExistingWorkload predecessor.",
		Retry: ops.RetryAfterFix, RetryReason: "the request must say to replace the workload", Next: ops.NextReinstall},
	ops.CauseServerNotSetUp: {Side: ops.SideDatum, CustomerWords: sharedSetUp, StaffWords: "Installs are not offered, the server is protected, adopted or out of service, or the prepared inputs or permissions are not in order.",
		Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer},
	ops.CauseBootNetworkNotReady: {Side: ops.SideSite, CustomerWords: sharedSetUp, StaffWords: "The site cannot give the server the boot interface, boot address or report address an install needs.",
		Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer, NextWords: "Free a boot address in the site's boot pool"},
	ops.CauseBMCNotTrusted: {Side: ops.SideDatum, CustomerWords: sharedSetUp, StaffWords: "Fleet holds no credential, approved pin or enrolment for the BMC, its key does not match or is shared, or its virtual media TLS is not verified.",
		Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer, NextWords: "Approve the BMC key"},
	ops.CauseServerBusy: {Side: ops.SideDatum, CustomerWords: "Other work on the server was still running.", StaffWords: "Another operation held the server, or an older worker at the site had not stopped.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseSiteUnavailable: {Side: ops.SideDatum, CustomerWords: "The server's site wasn't ready.", StaffWords: "No configured site served the server.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseNotStartedInTime: {Side: ops.SideDatum, CustomerWords: "The install didn't start in time.", StaffWords: "Admission did not come within the kind's limit.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseServerUnreachable: {Side: ops.SideServer, CustomerWords: "Datum couldn't reach the server.", StaffWords: "The BMC did not answer, or did not answer for the system.",
		Retry: ops.RetrySafe, Next: ops.NextResetBMC, NextWords: "Reset the BMC"},
	ops.CauseWrongServer: {Side: ops.SideDatum, CustomerWords: "Datum couldn't confirm this is the right server.", StaffWords: "The server's identity or trust root did not match the record.",
		Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer, NextWords: "Check the server's record and cabling"},
	ops.CauseDiskNotReady: {Side: ops.SideServer, CustomerWords: "The server's disk wasn't ready for an install.", StaffWords: "The target disk could not be found, read or confirmed, holds members of another volume, or is not shown clean.",
		Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer, NextWords: nextWipeServer},
	ops.CauseFirmwareNotReady: {Side: ops.SideServer, CustomerWords: "The server's firmware isn't set up for this install.", StaffWords: "The server is not in UEFI mode, or its EFI variables cannot be read.",
		Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer},
	ops.CauseInstallerNotStarted: {Side: ops.SideServer, CustomerWords: "The server didn't start the installer.", StaffWords: "The fetch window ended with no installer running: firmware did not take the boot override, did not reach the endpoint, or never used the fetched configuration.",
		Retry: ops.RetrySafe, Next: ops.NextRetry, NextWords: nextCheckBoot},
	ops.CauseConnectionLost: {Side: ops.SideSite, CustomerWords: "The server lost its connection during the install.", StaffWords: "The installer lost its address lease or could not reach the status endpoint.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseServerPoweredOff: {Side: ops.SideServer, CustomerWords: "The server turned off before the install finished.", StaffWords: "The server powered off before the installer reported the disk written.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseDiskWriteFailed: {Side: ops.SideServer, CustomerWords: "Writing the disk failed.", StaffWords: "A write, read-back, partition table, seed, boot entry or unmount step failed.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseFirstBootNotConfirmed: {Side: ops.SideServer, CustomerWords: "The installed system didn't report from its first boot.", StaffWords: "The first-boot report is missing, came early, or did not match.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseTimedOut: {Side: ops.SideDatum, CustomerWords: "The install didn't finish in the time allowed.", StaffWords: "The deadline passed with no result, or the install window closed before the installer finished.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseInterrupted: {Side: ops.SideSite, CustomerWords: "The install was interrupted on Datum's side.", StaffWords: "The site lost its journal, could not tell what an earlier process ran, could not observe a step, or the run was replaced or never recorded.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseStopped: {CustomerWords: "The install was stopped.", StaffWords: "Stopped on request, stopped because the holder changed, or withdrawn before delivery.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},
	ops.CauseUnknown: {Side: ops.SideDatum, CustomerWords: "The install didn't complete.", StaffWords: "The site sent a reason or code this coordinator does not know.",
		Retry: ops.RetrySafe, Next: ops.NextRetry},

	ops.CauseEraserNotStarted: {Side: ops.SideServer, StaffWords: "The server did not start the eraser.", Retry: ops.RetrySafe, Next: ops.NextRetry, NextWords: nextCheckBoot},
	ops.CauseDriveNotErasable: {Side: ops.SideServer, StaffWords: "A planned drive is missing, not covered, read-only, in use, or cannot be erased by the plan's method.",
		Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer},
	ops.CauseEraseFailed:    {Side: ops.SideServer, StaffWords: "An erase began and failed, or its read-back did not match.", Retry: ops.RetrySafe, Next: ops.NextWipe, NextWords: nextWipeServer},
	ops.CauseEraseNotProven: {Side: ops.SideDatum, StaffWords: "The wipe's evidence does not show every drive erased.", Retry: ops.RetrySafe, Next: ops.NextWipe, NextWords: nextWipeServer},
	ops.CauseHardwareFailedTest: {Side: ops.SideServer, StaffWords: "The burn-in image ran and reported a failed verdict.",
		Retry: ops.RetryAfterFix, RetryReason: "a person checks the hardware before the server is offered", Next: ops.NextFixServer, NextWords: "Check the hardware before offering it again"},
	ops.CauseBurnInNotStarted: {Side: ops.SideServer, StaffWords: "The server did not start the burn-in image.", Retry: ops.RetrySafe, Next: ops.NextRetry, NextWords: nextCheckBoot},
	ops.CauseResetNotNeeded: {Side: ops.SideServer, StaffWords: "The BMC answered, or is not hung, so no reset was sent.",
		Retry: ops.RetryAfterFix, RetryReason: "the BMC answers, so a reset is not needed", Next: ops.NextNone},
	ops.CauseResetNotSent:   {Side: ops.SideServer, StaffWords: "The reset could not be sent.", Retry: ops.RetryAfterFix, RetryReason: retryProviderFirst, Next: ops.NextFixServer},
	ops.CauseResetNotProven: {Side: ops.SideServer, StaffWords: "The reset was sent and no proof shows it took effect.", Retry: ops.RetrySafe, Next: ops.NextRetry},
}

// CauseRuleFor returns a cause's rule, and false for a cause outside the set.
func CauseRuleFor(cause ops.CauseReason) (CauseRule, bool) {
	rule, ok := causeRules[cause]
	return rule, ok
}

// CustomerWords is what an Installation shows for an install cause. A cause
// outside the install set reads as Unknown's words.
func CustomerWords(cause ops.CauseReason) string {
	if rule, ok := causeRules[cause]; ok && rule.CustomerWords != "" {
		return rule.CustomerWords
	}
	return causeRules[ops.CauseUnknown].CustomerWords
}

// sharedCauses apply to every kind with an outcome.
var sharedCauses = []ops.CauseReason{ops.CauseServerNotSetUp, ops.CauseBootNetworkNotReady, ops.CauseBMCNotTrusted, ops.CauseServerBusy, ops.CauseSiteUnavailable,
	ops.CauseNotStartedInTime, ops.CauseServerUnreachable, ops.CauseWrongServer, ops.CauseInterrupted, ops.CauseTimedOut, ops.CauseStopped, ops.CauseUnknown}

// familyCauses are each family's own causes.
var familyCauses = map[OutcomeFamily][]ops.CauseReason{
	OutcomeInstall: {ops.CauseImageUnavailable, ops.CauseImageIncompatible, ops.CauseImageTooLarge, ops.CauseNotEnoughMemory, ops.CauseImageDefective, ops.CauseDownloadFailed,
		ops.CauseKeysInvalid, ops.CauseKeysNotSupported, ops.CauseKeysNotApplied, ops.CauseMachineGone, ops.CauseServerTakenBack, ops.CauseOvertakenByInstall, ops.CauseNameTaken,
		ops.CauseWorkloadNotAcknowledged, ops.CauseDiskNotReady, ops.CauseFirmwareNotReady, ops.CauseInstallerNotStarted, ops.CauseConnectionLost, ops.CauseServerPoweredOff,
		ops.CauseDiskWriteFailed, ops.CauseFirstBootNotConfirmed},
	OutcomeWipe:     {ops.CauseEraserNotStarted, ops.CauseDriveNotErasable, ops.CauseEraseFailed, ops.CauseEraseNotProven},
	OutcomeBurnIn:   {ops.CauseHardwareFailedTest, ops.CauseBurnInNotStarted},
	OutcomeBMCReset: {ops.CauseResetNotNeeded, ops.CauseResetNotSent, ops.CauseResetNotProven},
}

// Causes returns every cause a kind of the family may carry, and its site
// may name: the shared ones and the family's own.
func (f OutcomeFamily) Causes() []ops.CauseReason {
	return append(slices.Clone(sharedCauses), familyCauses[f]...)
}

// sharedReasonCauses places the reasons every kind may carry.
var sharedReasonCauses = map[string]ops.CauseReason{
	ReasonUnsupportedKind:        ops.CauseServerNotSetUp,
	ReasonInputMismatch:          ops.CauseServerNotSetUp,
	ReasonCredentialMissing:      ops.CauseBMCNotTrusted,
	ReasonPinNotApproved:         ops.CauseBMCNotTrusted,
	ReasonPublicKeyMismatch:      ops.CauseBMCNotTrusted,
	ReasonNotEnrolled:            ops.CauseBMCNotTrusted,
	ReasonBMCUnavailable:         ops.CauseServerUnreachable,
	ReasonBMCSystemUnanswered:    ops.CauseServerUnreachable,
	ReasonWorkerRunning:          ops.CauseServerBusy,
	ReasonStale:                  ops.CauseInterrupted,
	ReasonStepFailed:             ops.CauseUnknown,
	ReasonCreatorNotPermitted:    ops.CauseServerNotSetUp,
	ReasonHolderMismatch:         ops.CauseServerNotSetUp,
	ReasonOperationInProgress:    ops.CauseServerBusy,
	ReasonDeviceIdentityMismatch: ops.CauseWrongServer,
	ReasonSharedPublicKey:        ops.CauseBMCNotTrusted,
	ReasonDeviceUnplaced:         ops.CauseSiteUnavailable,
	ReasonNameMismatch:           ops.CauseServerNotSetUp,
	ReasonExpired:                ops.CauseNotStartedInTime,
	ReasonSuperseded:             ops.CauseStopped,
	ReasonWithdrawn:              ops.CauseStopped,
	ReasonDeadlineExceeded:       ops.CauseTimedOut,
	ReasonInvalidEvidence:        ops.CauseUnknown,
	ReasonUndeclared:             ops.CauseUnknown,
	ReasonSnapshotInvalid:        ops.CauseServerNotSetUp,
	ReasonStopped:                ops.CauseStopped,
	ReasonAdoptedDevice:          ops.CauseServerNotSetUp,
	ReasonExternalWorkload:       ops.CauseServerNotSetUp,
	// Reasons more than one kind declares.
	"DeviceNotActive":             ops.CauseServerNotSetUp,
	"TargetUnsupported":           ops.CauseServerNotSetUp,
	"InputsUnreadable":            ops.CauseServerNotSetUp,
	"MediaWindowRefused":          ops.CauseServerNotSetUp,
	"DeliveryMethodNotOffered":    ops.CauseServerNotSetUp,
	"DeliveryMethodMismatch":      ops.CauseServerNotSetUp,
	"BootInterfaceUnknown":        ops.CauseBootNetworkNotReady,
	"BootAddressUnavailable":      ops.CauseBootNetworkNotReady,
	"BootAddressClaimMismatch":    ops.CauseBootNetworkNotReady,
	"UnsupportedBootAddressClaim": ops.CauseBootNetworkNotReady,
	"BootNetworkRequired":         ops.CauseBootNetworkNotReady,
	"BootNetworkUnsupported":      ops.CauseBootNetworkNotReady,
	"SystemUUIDNotRecorded":       ops.CauseWrongServer,
	"SystemUUIDMismatch":          ops.CauseWrongServer,
	"DiscoveryNotCurrent":         ops.CauseServerUnreachable,
	"PlanMismatch":                ops.CauseServerNotSetUp,
}

// familyReasonCauses places each family's own reasons. A family's entry wins
// over a shared one.
var familyReasonCauses = map[OutcomeFamily]map[string]ops.CauseReason{
	OutcomeInstall: {
		"ImageWithdrawn": ops.CauseImageUnavailable, "ImageNotFound": ops.CauseImageUnavailable, "ImageNotEntitled": ops.CauseImageUnavailable,
		"ImageIncompatible":       ops.CauseImageIncompatible,
		"InstallDownloadUnpinned": ops.CauseImageDefective,
		"SSHKeyInvalid":           ops.CauseKeysInvalid, "BootstrapNotFound": ops.CauseKeysInvalid, "BootstrapInvalid": ops.CauseKeysInvalid, "BootstrapDigestMismatch": ops.CauseKeysInvalid,
		"BootstrapUnsupported": ops.CauseKeysNotSupported, "SSHLoginUnavailable": ops.CauseKeysNotSupported,
		"BootstrapUnavailable": ops.CauseKeysNotApplied, "BootstrapUnverified": ops.CauseKeysNotApplied,
		"MachineNotFound": ops.CauseMachineGone, "MachineDeleting": ops.CauseMachineGone, "MachineReplaced": ops.CauseMachineGone, "MachineConflict": ops.CauseMachineGone,
		"ServerTakenBack":     ops.CauseServerTakenBack,
		"PredecessorMismatch": ops.CauseOvertakenByInstall, "PredecessorUnknown": ops.CauseOvertakenByInstall,
		"InstallationConflict":    ops.CauseNameTaken,
		"WorkloadNotAcknowledged": ops.CauseWorkloadNotAcknowledged, "CreatedBeforeAdoption": ops.CauseWorkloadNotAcknowledged,
		"AllocationOnly": ops.CauseServerNotSetUp, "UnsupportedInstallation": ops.CauseServerNotSetUp, "DeliveryMethodUnqualified": ops.CauseServerNotSetUp,
		"DeliveryInputsMismatch": ops.CauseServerNotSetUp, "ServiceInstallInputs": ops.CauseServerNotSetUp,
		"ReportAddressRequired":     ops.CauseBootNetworkNotReady,
		"VirtualMediaTLSUnverified": ops.CauseBMCNotTrusted,
		"TargetDisksUnknown":        ops.CauseDiskNotReady,
		ReasonInvalidEvidence:       ops.CauseFirstBootNotConfirmed,
	},
	OutcomeWipe: {
		"DriveMissing": ops.CauseDriveNotErasable, "DriveUncovered": ops.CauseDriveNotErasable, "DrivesNotErasable": ops.CauseDriveNotErasable, "WipeTooLong": ops.CauseDriveNotErasable,
		ReasonDiskWipeTargetMismatch: ops.CauseDriveNotErasable, ReasonDiskWipeDiskUnknown: ops.CauseDriveNotErasable,
		ReasonDiskWipeInputs: ops.CauseServerNotSetUp, "RecoveryMismatch": ops.CauseServerNotSetUp, "WipeRequestMismatch": ops.CauseServerNotSetUp,
		"TargetDisksUnknown":  ops.CauseDriveNotErasable,
		ReasonInvalidEvidence: ops.CauseEraseNotProven,
	},
	OutcomeBurnIn: {
		"PlanNotQualified": ops.CauseServerNotSetUp, "PlanNotCurrent": ops.CauseServerNotSetUp, "PreflightNotRecorded": ops.CauseServerNotSetUp,
		"BurnInMethodRemoved": ops.CauseServerNotSetUp, "BurnInDurationUnsupported": ops.CauseServerNotSetUp,
	},
	OutcomeBMCReset: {
		"BMCAnswered": ops.CauseResetNotNeeded, "BMCNotHung": ops.CauseResetNotNeeded,
		"IPMINotAllowed": ops.CauseResetNotSent, "IPMIResetNotSent": ops.CauseResetNotSent, "ResetTypeNotOffered": ops.CauseResetNotSent, "BMCBusy": ops.CauseResetNotSent,
		"BMCResetUnproven": ops.CauseResetNotProven, "BMCManagerUnproven": ops.CauseResetNotProven,
		ReasonInvalidEvidence: ops.CauseResetNotProven,
	},
}

// installerCodeCauses places the installer's failure codes on an install.
var installerCodeCauses = map[string]ops.CauseReason{
	osinstall.CodeImageTooLarge: ops.CauseImageTooLarge,
	osinstall.CodeMemory:        ops.CauseNotEnoughMemory,
	osinstall.CodeImageDigest:   ops.CauseImageDefective, osinstall.CodeImageLayout: ops.CauseImageDefective, osinstall.CodeBootstrapNoCloudInit: ops.CauseImageDefective,
	osinstall.CodeImageSize: ops.CauseDownloadFailed, osinstall.CodeImageNoResolver: ops.CauseDownloadFailed, osinstall.CodeImageDNS: ops.CauseDownloadFailed,
	osinstall.CodeImageConnect: ops.CauseDownloadFailed, osinstall.CodeImageTLS: ops.CauseDownloadFailed, osinstall.CodeImageRedirect: ops.CauseDownloadFailed,
	osinstall.CodeImageRequest: ops.CauseDownloadFailed, osinstall.CodeImageHTTPStatus: ops.CauseDownloadFailed, osinstall.CodeImageChanged: ops.CauseDownloadFailed,
	osinstall.CodeImageStage:  ops.CauseDownloadFailed,
	osinstall.CodeImageCut[0]: ops.CauseDownloadFailed, osinstall.CodeImageCut[1]: ops.CauseDownloadFailed, osinstall.CodeImageCut[2]: ops.CauseDownloadFailed, osinstall.CodeImageCut[3]: ops.CauseDownloadFailed,
	osinstall.CodeBootstrapDigest: ops.CauseKeysNotApplied, osinstall.CodeBootstrapUndecodable: ops.CauseKeysNotApplied, osinstall.CodeBootstrapReadback: ops.CauseKeysNotApplied,
	osinstall.CodeWrongServer: ops.CauseWrongServer, osinstall.CodeSystemUUID: ops.CauseWrongServer, osinstall.CodeTrustMismatch: ops.CauseWrongServer,
	osinstall.CodeDiskAbsent: ops.CauseDiskNotReady, osinstall.CodeDiskAmbiguous: ops.CauseDiskNotReady, osinstall.CodeDiskReadOnly: ops.CauseDiskNotReady,
	osinstall.CodeDiskSectorSize: ops.CauseDiskNotReady, osinstall.CodeDiskInUse: ops.CauseDiskNotReady, osinstall.CodeDiskMember: ops.CauseDiskNotReady,
	osinstall.CodeSignatureAmbiguous: ops.CauseDiskNotReady, osinstall.CodeSignatureUnreadable: ops.CauseDiskNotReady, osinstall.CodeDiskTooSmall: ops.CauseDiskNotReady,
	osinstall.CodeDiskChanged: ops.CauseDiskNotReady, osinstall.CodeDiskProbe: ops.CauseDiskNotReady, osinstall.CodeFSUUIDCollision: ops.CauseDiskNotReady,
	osinstall.CodePartUUIDCollision: ops.CauseDiskNotReady,
	osinstall.CodeNotUEFI:           ops.CauseFirmwareNotReady, osinstall.CodeEFIVars: ops.CauseFirmwareNotReady,
	osinstall.CodeLeaseLost: ops.CauseConnectionLost, osinstall.CodeStatusUnreachable: ops.CauseConnectionLost,
	osinstall.CodeWrite: ops.CauseDiskWriteFailed, osinstall.CodeReadback: ops.CauseDiskWriteFailed, osinstall.CodePartitionTable: ops.CauseDiskWriteFailed,
	osinstall.CodeDiskChangedWritten: ops.CauseDiskWriteFailed, osinstall.CodeSeed: ops.CauseDiskWriteFailed, osinstall.CodeBootEntry: ops.CauseDiskWriteFailed,
	osinstall.CodeUnmount:            ops.CauseDiskWriteFailed,
	osinstall.CodeWrittenUnreachable: ops.CauseFirstBootNotConfirmed, osinstall.CodeWrittenConflict: ops.CauseFirstBootNotConfirmed,
	osinstall.CodeInternal: ops.CauseUnknown,
}

// eraserCodeCauses places the installer's failure codes on a wipe.
var eraserCodeCauses = map[string]ops.CauseReason{
	osinstall.CodeWipeInstallTarget: ops.CauseDriveNotErasable, osinstall.CodeWipeDiskAbsent: ops.CauseDriveNotErasable, osinstall.CodeWipeDiskAmbiguous: ops.CauseDriveNotErasable,
	osinstall.CodeWipeBootMedia: ops.CauseDriveNotErasable, osinstall.CodeWipeDiskInUse: ops.CauseDriveNotErasable, osinstall.CodeWipeDiskChanged: ops.CauseDriveNotErasable,
	osinstall.CodeWipeDiskReadOnly: ops.CauseDriveNotErasable, osinstall.CodeWipeDiskUnreadable: ops.CauseDriveNotErasable,
	osinstall.CodeEraseUnplanned: ops.CauseDriveNotErasable, osinstall.CodeEraseDiskSize: ops.CauseDriveNotErasable, osinstall.CodeEraseUnallocated: ops.CauseDriveNotErasable,
	osinstall.CodeEraseNamespaces: ops.CauseDriveNotErasable, osinstall.CodeEraseDriveUnread: ops.CauseDriveNotErasable,
	osinstall.CodeSanitizeUnsupported: ops.CauseDriveNotErasable, osinstall.CodeSanitizeUnverifiable: ops.CauseDriveNotErasable,
	osinstall.CodeEraseUnauthorized: ops.CauseServerNotSetUp,
	osinstall.CodeWipeFailed:        ops.CauseEraseFailed, osinstall.CodeWipeRemaining: ops.CauseEraseFailed, osinstall.CodeWipeRefusedAfterWipe: ops.CauseEraseFailed,
	osinstall.CodeEraseFailed: ops.CauseEraseFailed, osinstall.CodeEraseReadback: ops.CauseEraseFailed, osinstall.CodeSanitizeFailed: ops.CauseEraseFailed,
	osinstall.CodeEraseRevoked: ops.CauseEraseFailed, osinstall.CodeEraseSilent: ops.CauseEraseFailed, osinstall.CodeEraseLimit: ops.CauseEraseFailed,
	osinstall.CodeWrongServer: ops.CauseWrongServer, osinstall.CodeSystemUUID: ops.CauseWrongServer, osinstall.CodeTrustMismatch: ops.CauseWrongServer,
	osinstall.CodeInternal: ops.CauseUnknown,
}

// CauseForReason places a reason of a kind in the family, as the cause tables
// do for a result whose site named no cause. A reason the tables do not
// place reads Unknown.
func CauseForReason(family OutcomeFamily, reason string) ops.CauseReason {
	if cause, ok := familyReasonCauses[family][reason]; ok {
		return cause
	}
	if cause, ok := sharedReasonCauses[reason]; ok {
		return cause
	}
	return ops.CauseUnknown
}

// CauseForCode places an installer failure code on an install or a wipe. An
// unknown code reads Unknown.
func CauseForCode(family OutcomeFamily, code string) ops.CauseReason {
	table := installerCodeCauses
	if family == OutcomeWipe {
		table = eraserCodeCauses
	}
	if cause, ok := table[code]; ok {
		return cause
	}
	return ops.CauseUnknown
}

// outcomeEnd is everything an outcome is decided from. Every field comes
// from custody's record of the end, the kind's tables, or the operation's
// own spec, so a new coordinator decides the same outcome.
type outcomeEnd struct {
	family OutcomeFamily
	steps  []ops.DeclaredStep
	phase  ops.Phase
	reason string
	// admitted is set once custody admitted the operation; delivered is
	// unset only when custody withdrew it before delivery.
	admitted bool
	// lost is set for an operation that custody admitted and then lost the
	// record of, so it may have run.
	lost bool
	// site is the result custody accepted from the site, nil when the
	// coordinator ended the operation alone.
	site *SiteResult
	// evidence is the canonical evidence custody recorded.
	evidence []byte
	stop     *ops.OperationStop
	// customer is set while a customer holds the server: an Allocation or
	// Release holder.
	customer bool
	// staffRequest is set for an operation with a serviceRequest authority.
	staffRequest bool
	// networkBoot is set when the run used the boot endpoint's window, so
	// the installer's status and the window's fate can prove the effect.
	networkBoot bool
}

// weaker is a note that the coordinator recorded a weaker effect than the
// site claimed. The coordinator logs each at info.
type weaker struct {
	what, siteSaid, recorded string
}

// decideOutcome classifies how one operation ended, by the result, cause,
// disk, retry and next rules. Anything the rules do not place is Unknown, and
// nothing makes a result Succeeded without accepted evidence.
func decideOutcome(end outcomeEnd) (*ops.Outcome, []weaker) {
	if end.family == "" {
		return nil, nil
	}
	var notes []weaker
	installer, window := evidenceProofs(end.family, end.evidence)
	// Evidence the coordinator refused proves nothing about the disk.
	rejected := end.reason == ReasonInvalidEvidence
	if rejected {
		installer, window = nil, nil
	}
	if !end.networkBoot {
		// Virtual media has no installer status and no fetch window.
		installer = nil
		if window != nil {
			window = &ops.BootWindowEvidence{Opened: window.Opened}
		}
	}
	// A burn-in proves its verdict whether the server passed or failed.
	if end.phase == ops.PhaseSucceeded && end.stop == nil {
		if end.family == OutcomeBurnIn && burnInFailed(end.evidence) {
			return finishOutcome(end, &ops.Outcome{Result: ops.ResultFailed}, ops.CauseHardwareFailedTest, ""), notes
		}
		// A success stopped nowhere.
		outcome := &ops.Outcome{Result: ops.ResultSucceeded, Next: ops.NextNone}
		switch end.family {
		case OutcomeInstall:
			outcome.DiskEffect, outcome.DiskProof = ops.DiskWritten, ops.ProofInstallerWritten
		case OutcomeWipe:
			outcome.DiskEffect, outcome.DiskProof = ops.DiskWritten, ops.ProofErased
		}
		return outcome, notes
	}
	cause := CauseForReason(end.family, end.reason)
	// The proof causes read refused evidence for a success the site
	// claimed. Refused evidence on a failure says only that the report
	// could not be read, so the site's own cause, if any, places it.
	failureRejected := rejected && (end.site == nil || end.site.Phase != ops.PhaseSucceeded)
	if failureRejected {
		cause = ops.CauseUnknown
	}
	if end.reason == ReasonStepFailed && installer != nil && installer.State == httpsboot.InstallerFailed && (end.family == OutcomeInstall || end.family == OutcomeWipe) {
		cause = CauseForCode(end.family, installer.Code)
	}
	if end.site != nil && end.site.Cause != "" && (!end.coordinatorReason() || failureRejected) {
		if slices.Contains(end.family.Causes(), end.site.Cause) {
			cause = end.site.Cause
		} else {
			notes = append(notes, weaker{what: "cause", siteSaid: string(end.site.Cause), recorded: string(ops.CauseUnknown)})
			cause = ops.CauseUnknown
		}
	}
	outcome := &ops.Outcome{}
	side := ops.CauseSide("")
	switch {
	case end.phase == ops.PhaseCancelled && !end.admitted && (end.reason == ReasonStopped || end.reason == ReasonSuperseded):
		outcome.Result = ops.ResultCancelled
		if end.reason == ReasonSuperseded {
			side = ops.SideDatum
		}
	case end.reason == ReasonWithdrawn:
		outcome.Result, side = ops.ResultCancelled, ops.SideDatum
	case end.lost:
		outcome.Result, cause = ops.ResultInterrupted, ops.CauseInterrupted
	case !end.admitted:
		outcome.Result = ops.ResultRefused
	case end.stop != nil && end.site != nil:
		outcome.Result, cause, side = ops.ResultStopped, ops.CauseStopped, stopSide(end)
	case cause == ops.CauseInterrupted || end.reason == ReasonSuperseded:
		outcome.Result, cause = ops.ResultInterrupted, ops.CauseInterrupted
	case cause == ops.CauseUnknown, end.reason == ReasonDeadlineExceeded, end.reason == ReasonInvalidEvidence, end.reason == ReasonUndeclared:
		outcome.Result = ops.ResultUnknown
	default:
		outcome.Result = ops.ResultFailed
	}
	if cause == ops.CauseServerBusy && end.reason == ReasonWorkerRunning {
		side = ops.SideSite
	}
	if outcome.Result != ops.ResultRefused && outcome.Result != ops.ResultCancelled {
		outcome.StoppedAt = stoppedAt(end)
	}
	if end.family.setsDisk() {
		outcome.DiskEffect, outcome.DiskProof = diskEffect(end, outcome.Result, installer, window, rejected)
		if claimed := causeClaimsNoWrite(cause); claimed && outcome.DiskEffect == ops.DiskMayHaveChanged {
			notes = append(notes, weaker{what: "disk effect", siteSaid: string(cause), recorded: string(ops.DiskMayHaveChanged)})
		}
	}
	return finishOutcome(end, outcome, cause, side), notes
}

// coordinatorReason reports a reason the coordinator decided for itself, so
// whatever cause the site named does not place it.
func (end outcomeEnd) coordinatorReason() bool {
	return end.reason == ReasonInvalidEvidence || end.reason == ReasonDeadlineExceeded && end.site == nil || end.reason == ReasonUndeclared
}

// finishOutcome fills the cause, the retry rule and the next request.
func finishOutcome(end outcomeEnd, outcome *ops.Outcome, cause ops.CauseReason, side ops.CauseSide) *ops.Outcome {
	rule, ok := causeRules[cause]
	if !ok {
		cause, rule = ops.CauseUnknown, causeRules[ops.CauseUnknown]
	}
	if cause != ops.CauseStopped && side == "" {
		side = rule.Side
	}
	outcome.Cause = &ops.OutcomeCause{Reason: cause, Side: side, Message: rule.StaffWords}
	retry := ops.OutcomeRetry{Safety: rule.Retry, Reason: rule.RetryReason}
	outcome.Next = rule.Next
	next := rule.NextWords
	if next == "" {
		next = rule.StaffWords
	}
	// A failure that may have written the disk is fixed only by a request
	// that replaces what is on it. A wipe that may have changed the disk is
	// fixed by another wipe, which is the same request.
	written := outcome.DiskEffect == ops.DiskMayHaveChanged || outcome.DiskEffect == ops.DiskWritten
	if written && end.family == OutcomeInstall && outcome.Result != ops.ResultSucceeded {
		retry = ops.OutcomeRetry{Safety: ops.RetryUnsafe, Reason: retryDiskChanged}
		outcome.Next = ops.NextReinstall
	}
	if written && uncertain(cause) {
		next = nextWipeServer
		if end.customer {
			next = "Customer reinstalls, or the release wipes the server"
		}
	}
	outcome.Retry, outcome.NextMessage = &retry, next
	return outcome
}

// uncertain reports a cause whose next sentence depends on the disk effect.
func uncertain(cause ops.CauseReason) bool {
	return cause == ops.CauseInterrupted || cause == ops.CauseUnknown || cause == ops.CauseTimedOut || cause == ops.CauseStopped
}

// causeClaimsNoWrite reports a cause that says the installer or eraser never
// ran, which needs a proof to record the disk unchanged.
func causeClaimsNoWrite(cause ops.CauseReason) bool {
	return cause == ops.CauseInstallerNotStarted || cause == ops.CauseEraserNotStarted
}

// stopSide is whose side a stop is on: whoever asked for it.
func stopSide(end outcomeEnd) ops.CauseSide {
	if end.staffRequest {
		return ops.SideDatum
	}
	return ops.SideCustomer
}

func stoppedAt(end outcomeEnd) string {
	if end.site == nil || !slices.ContainsFunc(end.steps, func(step ops.DeclaredStep) bool { return step.Name == end.site.StoppedAt }) {
		return ""
	}
	return end.site.StoppedAt
}

// diskEffect is what the operation did to the disk, from the evidence
// custody accepted. Progress, messages and the cause never prove it.
func diskEffect(end outcomeEnd, result ops.OutcomeResult, installer *ops.InstallerStatusEvidence, window *ops.BootWindowEvidence, rejected bool) (ops.DiskEffect, ops.DiskProof) {
	// The site's unsent claim stands only when nothing it reported says the
	// window opened or an installer ran, and its report was accepted.
	unsent := end.site != nil && end.site.Unsent && !rejected &&
		(window == nil || !window.Opened && !window.Closed && !window.ConfigHandedOut) && (installer == nil || installer.State == "")
	switch {
	case result == ops.ResultRefused, result == ops.ResultCancelled && end.reason != ReasonWithdrawn:
		return ops.DiskNothingSent, ops.ProofNotAdmitted
	case end.reason == ReasonWithdrawn:
		return ops.DiskNothingSent, ops.ProofNotDelivered
	case end.family == OutcomeInstall && installer != nil && installer.State == httpsboot.InstallerWritten:
		return ops.DiskWritten, ops.ProofInstallerWritten
	case end.reason == ReasonStale:
		// An older site may lack the record that it began.
		return ops.DiskMayHaveChanged, ops.ProofNone
	case unsent, window != nil && !window.Opened:
		return ops.DiskUnchanged, ops.ProofBootWindowNeverOpened
	case window != nil && window.Closed && !window.ConfigHandedOut && (installer == nil || installer.State == ""):
		return ops.DiskUnchanged, ops.ProofInstallerConfigNeverTaken
	case installer != nil && installer.State == httpsboot.InstallerFailed && osinstall.KnownCode(installer.Code) && !osinstall.MayHaveWritten(installer.Code):
		return ops.DiskUnchanged, ops.ProofInstallerBeforeWrite
	}
	return ops.DiskMayHaveChanged, ops.ProofNone
}

// proofEvidence is the part of install and wipe evidence the disk proofs
// read.
type proofEvidence struct {
	Installer *ops.InstallerStatusEvidence `json:"installer,omitempty"`
	Window    *struct {
		Opened          *bool `json:"opened"`
		Closed          bool  `json:"closed"`
		ConfigHandedOut bool  `json:"configHandedOut"`
	} `json:"window,omitempty"`
}

func evidenceProofs(family OutcomeFamily, evidence []byte) (*ops.InstallerStatusEvidence, *ops.BootWindowEvidence) {
	if !family.setsDisk() || len(evidence) == 0 {
		return nil, nil
	}
	var proofs proofEvidence
	if json.Unmarshal(evidence, &proofs) != nil {
		return nil, nil
	}
	if proofs.Window == nil {
		return proofs.Installer, nil
	}
	// A window that does not say whether it opened may have.
	window := &ops.BootWindowEvidence{Opened: proofs.Window.Opened == nil || *proofs.Window.Opened, Closed: proofs.Window.Closed, ConfigHandedOut: proofs.Window.ConfigHandedOut}
	return proofs.Installer, window
}

func burnInFailed(evidence []byte) bool {
	var verdict struct {
		Result ops.CommissioningResult `json:"result"`
	}
	return json.Unmarshal(evidence, &verdict) == nil && verdict.Result == ops.CommissioningFailed
}

// unadmittedOutcome is the outcome of an operation the coordinator ends
// without custody: one never admitted, or, when lost is set, one whose
// custody was lost after it was admitted, so it may have run.
func unadmittedOutcome(kind *Kind, operation ops.Operation, phase ops.Phase, reason string, lost bool) *ops.Outcome {
	if kind == nil {
		return nil
	}
	outcome, _ := decideOutcome(outcomeEnd{family: kind.Outcome, steps: kind.Steps, phase: phase, reason: reason, admitted: lost, lost: lost,
		customer: operation.Envelope().Authority.AllocationRef != nil, staffRequest: operation.Envelope().Authority.ServiceRequest != nil})
	return outcome
}

// lostOutcome is the outcome of an operation whose custody was lost after it was
// admitted, and that the coordinator ends at now. Its site may go on until the
// operation's own deadline, so until then nothing is safe to ask for.
func lostOutcome(kind *Kind, operation ops.Operation, phase ops.Phase, reason string, now time.Time) *ops.Outcome {
	outcome := unadmittedOutcome(kind, operation, phase, reason, true)
	deadline := operation.OperationStatus().Deadline
	if outcome == nil || outcome.Retry == nil || deadline == nil || !now.Before(deadline.Time) {
		return outcome
	}
	until := deadline.UTC().Format(time.RFC3339)
	wait := "the site may still be working on the server until " + until
	if outcome.Retry.Safety == ops.RetrySafe {
		outcome.Retry = &ops.OutcomeRetry{Safety: ops.RetryAfterFix, Reason: wait}
	} else {
		outcome.Retry = &ops.OutcomeRetry{Safety: outcome.Retry.Safety, Reason: wait + "; " + outcome.Retry.Reason}
	}
	then := outcome.NextMessage
	outcome.NextMessage = "Wait until " + until
	// Without next words the message repeats the cause, which is no step.
	if then != "" && then != outcome.Cause.Message {
		outcome.NextMessage += ", then " + strings.ToLower(then[:1]) + then[1:]
	}
	return outcome
}

// endWords is the end Event's message: the result and the staff words.
func endWords(kind string, name string, outcome *ops.Outcome) string {
	words := []string{kind + " " + name + " " + strings.ToLower(string(outcome.Result))}
	if outcome.Cause != nil {
		words = append(words, outcome.Cause.Message)
	}
	if outcome.NextMessage != "" {
		words = append(words, "Next: "+outcome.NextMessage+".")
	}
	return strings.Join(words, ": ")
}
