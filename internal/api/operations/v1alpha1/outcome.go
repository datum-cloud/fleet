package v1alpha1

// Outcome is how an operation ended, in one answer: the result, the cause and
// whose side it is on, what it did to the disk, whether trying again is safe,
// and the request to make next. The custody coordinator decides it once, when
// it records the operation's end in custody, and copies it to the
// operation's status in the write that ends the operation. It never changes
// after. Only DeviceInstallation, DeviceWipe, DeviceDiskWipe,
// DeviceCommissioning and DeviceBMCReset carry one.
type Outcome struct {
	Result OutcomeResult `json:"result"`
	// StoppedAt is the last declared step the run reached, as the site
	// reported it. It chooses words and which proof to look for, and is
	// never the proof. It is unset on Refused and Cancelled, and when no
	// step was taken.
	StoppedAt string `json:"stoppedAt,omitempty"`
	// Cause is unset only on Succeeded.
	Cause *OutcomeCause `json:"cause,omitempty"`
	// DiskEffect and DiskProof are set only on installs and wipes.
	DiskEffect DiskEffect `json:"diskEffect,omitempty"`
	DiskProof  DiskProof  `json:"diskProof,omitempty"`
	// Retry is unset only on Succeeded.
	Retry *OutcomeRetry `json:"retry,omitempty"`
	Next  NextRequest   `json:"next"`
	// NextMessage is the staff sentence for what to do next, fixed per
	// cause. It is unset on Succeeded.
	NextMessage string `json:"nextMessage,omitempty"`
}

// OutcomeResult classifies how an operation ended. It is not a phase, and no
// result holds the server.
type OutcomeResult string

const (
	ResultSucceeded   OutcomeResult = "Succeeded"
	ResultFailed      OutcomeResult = "Failed"
	ResultRefused     OutcomeResult = "Refused"
	ResultInterrupted OutcomeResult = "Interrupted"
	ResultUnknown     OutcomeResult = "Unknown"
	ResultStopped     OutcomeResult = "Stopped"
	ResultCancelled   OutcomeResult = "Cancelled"
)

// OutcomeCause is why an operation did not succeed: one cause from a closed
// set, the side it is on, and the cause's fixed staff sentence.
type OutcomeCause struct {
	Reason CauseReason `json:"reason"`
	// Side is unset on a stop whose requester is the side, such as a
	// customer cancelling their own waiting install.
	Side    CauseSide `json:"side,omitempty"`
	Message string    `json:"message"`
}

// CauseSide is whose side a cause is on.
type CauseSide string

const (
	SideCustomer CauseSide = "Customer"
	SideDatum    CauseSide = "Datum"
	SideSite     CauseSide = "Site"
	SideServer   CauseSide = "Server"
)

// CauseReason is one cause from a closed set. A cause names no site,
// server, BMC or controller, so it is safe to show a customer.
type CauseReason string

// Causes every kind with an outcome shares.
const (
	CauseServerNotSetUp      CauseReason = "ServerNotSetUp"
	CauseBootNetworkNotReady CauseReason = "BootNetworkNotReady"
	CauseBMCNotTrusted       CauseReason = "BMCNotTrusted"
	CauseServerBusy          CauseReason = "ServerBusy"
	CauseSiteUnavailable     CauseReason = "SiteUnavailable"
	CauseNotStartedInTime    CauseReason = "NotStartedInTime"
	CauseServerUnreachable   CauseReason = "ServerUnreachable"
	CauseWrongServer         CauseReason = "WrongServer"
	CauseInterrupted         CauseReason = "Interrupted"
	CauseTimedOut            CauseReason = "TimedOut"
	CauseStopped             CauseReason = "Stopped"
	CauseUnknown             CauseReason = "Unknown"
)

// Install causes.
const (
	CauseImageUnavailable        CauseReason = "ImageUnavailable"
	CauseImageIncompatible       CauseReason = "ImageIncompatible"
	CauseImageTooLarge           CauseReason = "ImageTooLarge"
	CauseNotEnoughMemory         CauseReason = "NotEnoughMemory"
	CauseImageDefective          CauseReason = "ImageDefective"
	CauseDownloadFailed          CauseReason = "DownloadFailed"
	CauseKeysInvalid             CauseReason = "KeysInvalid"
	CauseKeysNotSupported        CauseReason = "KeysNotSupported"
	CauseKeysNotApplied          CauseReason = "KeysNotApplied"
	CauseMachineGone             CauseReason = "MachineGone"
	CauseServerTakenBack         CauseReason = "ServerTakenBack"
	CauseOvertakenByInstall      CauseReason = "OvertakenByInstall"
	CauseNameTaken               CauseReason = "NameTaken"
	CauseWorkloadNotAcknowledged CauseReason = "WorkloadNotAcknowledged"
	CauseDiskNotReady            CauseReason = "DiskNotReady"
	CauseFirmwareNotReady        CauseReason = "FirmwareNotReady"
	CauseInstallerNotStarted     CauseReason = "InstallerNotStarted"
	CauseConnectionLost          CauseReason = "ConnectionLost"
	CauseServerPoweredOff        CauseReason = "ServerPoweredOff"
	CauseDiskWriteFailed         CauseReason = "DiskWriteFailed"
	CauseFirstBootNotConfirmed   CauseReason = "FirstBootNotConfirmed"
)

// Wipe, burn-in and BMC reset causes. Customers never see them.
const (
	CauseEraserNotStarted   CauseReason = "EraserNotStarted"
	CauseDriveNotErasable   CauseReason = "DriveNotErasable"
	CauseEraseFailed        CauseReason = "EraseFailed"
	CauseEraseNotProven     CauseReason = "EraseNotProven"
	CauseHardwareFailedTest CauseReason = "HardwareFailedTest"
	CauseBurnInNotStarted   CauseReason = "BurnInNotStarted"
	CauseResetNotNeeded     CauseReason = "ResetNotNeeded"
	CauseResetNotSent       CauseReason = "ResetNotSent"
	CauseResetNotProven     CauseReason = "ResetNotProven"
)

// DiskEffect is what an operation did to the server's disks.
type DiskEffect string

const (
	DiskNothingSent    DiskEffect = "NothingSent"
	DiskUnchanged      DiskEffect = "Unchanged"
	DiskMayHaveChanged DiskEffect = "MayHaveChanged"
	DiskWritten        DiskEffect = "Written"
)

// DiskProof is the evidence a disk effect rests on.
type DiskProof string

const (
	ProofNotAdmitted               DiskProof = "NotAdmitted"
	ProofNotDelivered              DiskProof = "NotDelivered"
	ProofBootWindowNeverOpened     DiskProof = "BootWindowNeverOpened"
	ProofInstallerConfigNeverTaken DiskProof = "InstallerConfigNeverTaken"
	ProofInstallerBeforeWrite      DiskProof = "InstallerBeforeWrite"
	ProofInstallerWritten          DiskProof = "InstallerWritten"
	ProofErased                    DiskProof = "Erased"
	ProofNone                      DiskProof = "None"
)

// OutcomeRetry says whether the same request again is safe and can help.
// Reason, in staff words, is set whenever Safety is not Safe.
type OutcomeRetry struct {
	Safety RetrySafety `json:"safety"`
	Reason string      `json:"reason,omitempty"`
}

// RetrySafety is whether the same request again is safe and can help.
type RetrySafety string

const (
	// RetrySafe means the same request again is safe and can help.
	RetrySafe RetrySafety = "Safe"
	// RetryAfterFix means it helps only after something changes, such as
	// the image, the keys or the server.
	RetryAfterFix RetrySafety = "AfterFix"
	// RetryUnsafe means the disk may have been written, so only a request
	// that replaces it helps.
	RetryUnsafe RetrySafety = "Unsafe"
)

// NextRequest is the coarse request to make next.
type NextRequest string

const (
	NextRetry       NextRequest = "Retry"
	NextResetBMC    NextRequest = "ResetBMC"
	NextReinstall   NextRequest = "Reinstall"
	NextWipe        NextRequest = "Wipe"
	NextFixServer   NextRequest = "FixServer"
	NextChooseImage NextRequest = "ChooseImage"
	NextNone        NextRequest = "None"
)

// InstallerStatusEvidence is the installer's last status as the boot
// endpoint holds it: its state, and its code when it failed. Both are empty
// when the installer posted nothing.
type InstallerStatusEvidence struct {
	State string `json:"state,omitempty"`
	Code  string `json:"code,omitempty"`
}

// BootWindowEvidence is the fate of the operation's boot window, as the site
// last read it. A site that could not read it sends none.
type BootWindowEvidence struct {
	// Opened is set once the site journaled the step that opens the boot
	// window or mounts the media. Unset means the site's journal shows that
	// step was never sent.
	Opened bool `json:"opened"`
	// Closed means the boot endpoint closed the window, and ConfigHandedOut
	// that it handed out the installer's configuration first. The endpoint
	// takes the configuration and closes the window in one write, and a
	// closed window hands out nothing.
	Closed          bool `json:"closed,omitempty"`
	ConfigHandedOut bool `json:"configHandedOut,omitempty"`
}
