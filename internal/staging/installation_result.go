package staging

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// customerRule is what a customer may do after an install cause: whether the
// same request again is safe, and the kind of request to make next. The
// cause's words and side come from custody, which owns them.
type customerRule struct {
	safety string
	next   string
	// advice follows the cause's words in retry.reason when the request is
	// not Safe.
	advice string
}

const (
	retrySafe     = "Safe"
	retryAfterFix = "AfterFix"
	retryUnsafe   = "Unsafe"

	adviceImage       = "Choose another image."
	adviceSupport     = "Contact support."
	adviceNewMachine  = "Create a new machine to install."
	diskChangedAdvice = "The disk may have changed. Reinstall to replace what's on it."
	reasonReplaced    = "Replaced"
	replacedMessage   = "A later installation replaced this one."
	reasonInstalling  = "Installing"
	installingMessage = "The server is installing the image."
	reasonAdmitted    = "OperationAdmitted"
	admittedMessage   = "The install was accepted."
	reasonFirstBoot   = "FirstBootVerified"
)

var (
	chooseImage    = customerRule{retryAfterFix, fleetv1.InstallNextChooseImage, adviceImage}
	contactSupport = customerRule{retryAfterFix, fleetv1.InstallNextContactSupport, adviceSupport}
	tryAgain       = customerRule{retrySafe, fleetv1.InstallNextTryAgain, ""}
)

// customerRules has every install cause. A cause outside it reads as Unknown.
var customerRules = map[ops.CauseReason]customerRule{
	ops.CauseImageUnavailable:        chooseImage,
	ops.CauseImageIncompatible:       chooseImage,
	ops.CauseImageTooLarge:           chooseImage,
	ops.CauseNotEnoughMemory:         chooseImage,
	ops.CauseImageDefective:          chooseImage,
	ops.CauseKeysInvalid:             {retryAfterFix, fleetv1.InstallNextFixKeys, "Fix the SSH keys, then install again."},
	ops.CauseKeysNotSupported:        {retryAfterFix, fleetv1.InstallNextInstallWithoutKeys, "Install without SSH keys."},
	ops.CauseKeysNotApplied:          tryAgain,
	ops.CauseMachineGone:             {retryUnsafe, fleetv1.InstallNextNewMachine, adviceNewMachine},
	ops.CauseServerTakenBack:         {retryUnsafe, fleetv1.InstallNextNewMachine, adviceNewMachine},
	ops.CauseOvertakenByInstall:      {retryAfterFix, fleetv1.InstallNextReinstall, "Reinstall to replace what the machine runs now."},
	ops.CauseNameTaken:               {retryAfterFix, fleetv1.InstallNextTryAgain, "Install again under a new name."},
	ops.CauseWorkloadNotAcknowledged: {retryAfterFix, fleetv1.InstallNextReplaceWorkload, "Install again and say to replace the workload."},
	ops.CauseServerNotSetUp:          contactSupport,
	ops.CauseBootNetworkNotReady:     contactSupport,
	ops.CauseBMCNotTrusted:           contactSupport,
	ops.CauseWrongServer:             contactSupport,
	ops.CauseDiskNotReady:            contactSupport,
	ops.CauseFirmwareNotReady:        contactSupport,
	ops.CauseServerBusy:              tryAgain,
	ops.CauseSiteUnavailable:         tryAgain,
	ops.CauseNotStartedInTime:        tryAgain,
	ops.CauseServerUnreachable:       tryAgain,
	ops.CauseDownloadFailed:          tryAgain,
	ops.CauseInstallerNotStarted:     tryAgain,
	ops.CauseConnectionLost:          tryAgain,
	ops.CauseServerPoweredOff:        tryAgain,
	ops.CauseDiskWriteFailed:         {retryUnsafe, fleetv1.InstallNextReinstall, ""},
	ops.CauseFirstBootNotConfirmed:   tryAgain,
	ops.CauseTimedOut:                tryAgain,
	ops.CauseInterrupted:             tryAgain,
	ops.CauseStopped:                 tryAgain,
	ops.CauseUnknown:                 tryAgain,
}

// customerSide is the side a customer reads: NeedsYou for a cause on the
// customer's side, ProviderSide for every other, and none where the
// operation names none.
func customerSide(side ops.CauseSide) string {
	switch side {
	case "":
		return ""
	case ops.SideCustomer:
		return fleetv1.InstallSideNeedsYou
	}
	return fleetv1.InstallSideProviderSide
}

// endedOutcome fills the cause, the retry answer and the next request of an
// install that did not succeed. A cause marked Safe reads Unsafe with
// Reinstall when the disk may have been written, because only a request that
// replaces what is on it helps.
func endedOutcome(result, stoppedAt string, cause ops.CauseReason, side ops.CauseSide, disk ops.DiskEffect, proof ops.DiskProof) *fleetv1.InstallationOutcome {
	rule, ok := customerRules[cause]
	if !ok {
		cause, rule = ops.CauseUnknown, customerRules[ops.CauseUnknown]
	}
	if side == "" && cause != ops.CauseStopped {
		if found, ok := custody.CauseRuleFor(cause); ok {
			side = found.Side
		}
	}
	words := custody.CustomerWords(cause)
	outcome := &fleetv1.InstallationOutcome{
		Result:     result,
		StoppedAt:  stoppedAt,
		Cause:      &fleetv1.InstallationCause{Reason: string(cause), Side: customerSide(side), Message: words},
		DiskEffect: string(disk),
		DiskProof:  string(proof),
		Retry:      fleetv1.InstallationRetry{Safety: rule.safety},
		Next:       rule.next,
	}
	written := disk == ops.DiskMayHaveChanged || disk == ops.DiskWritten
	switch {
	case written && (rule.safety == retrySafe || rule.next == fleetv1.InstallNextReinstall && rule.advice == ""):
		outcome.Retry = fleetv1.InstallationRetry{Safety: retryUnsafe, Reason: diskChangedAdvice}
		outcome.Next = fleetv1.InstallNextReinstall
	case rule.safety != retrySafe && rule.advice != "":
		outcome.Retry.Reason = words + " " + rule.advice
	case rule.safety != retrySafe:
		outcome.Retry.Reason = diskChangedAdvice
	}
	return outcome
}

// installedOutcome is the outcome of an install that succeeded.
func installedOutcome(proof ops.DiskProof) *fleetv1.InstallationOutcome {
	if proof == "" {
		proof = ops.ProofInstallerWritten
	}
	return &fleetv1.InstallationOutcome{Result: fleetv1.InstallResultInstalled, StoppedAt: fleetv1.InstallStepFirstBoot, DiskEffect: string(ops.DiskWritten),
		DiskProof: string(proof), Retry: fleetv1.InstallationRetry{Safety: retrySafe}, Next: fleetv1.InstallNextNone}
}

// unconfirmedOutcome is the outcome of an install whose operation existed and
// left no outcome to read: its record is gone, or it ended before outcomes
// were recorded.
func unconfirmedOutcome(stoppedAt string) *fleetv1.InstallationOutcome {
	return endedOutcome(fleetv1.InstallResultNotConfirmed, stoppedAt, ops.CauseUnknown, "", ops.DiskMayHaveChanged, ops.ProofNone)
}

// operationOutcome maps the install operation's outcome to the
// Installation's. The operation's custody coordinator decided it from the
// evidence it accepted; nothing here proves more than it did.
func operationOutcome(operation *ops.DeviceInstallation) *fleetv1.InstallationOutcome {
	found := operation.Status.Outcome
	stoppedAt := customerStoppedAt(operation)
	if found == nil {
		if operation.Status.Phase == ops.PhaseSucceeded {
			return installedOutcome("")
		}
		return unconfirmedOutcome(stoppedAt)
	}
	switch {
	case operation.Status.Phase == ops.PhaseSucceeded:
		// The phase is custody's checked result.
		return installedOutcome(found.DiskProof)
	case found.Result == ops.ResultSucceeded:
		// An outcome that disagrees with the phase proves nothing.
		return unconfirmedOutcome(stoppedAt)
	}
	cause, side := ops.CauseUnknown, ops.CauseSide("")
	if found.Cause != nil {
		cause, side = found.Cause.Reason, found.Cause.Side
	}
	result := fleetv1.InstallResultNotConfirmed
	switch found.Result {
	case ops.ResultFailed:
		result = fleetv1.InstallResultFailed
	case ops.ResultRefused:
		result = fleetv1.InstallResultNotAccepted
	case ops.ResultInterrupted:
		result = fleetv1.InstallResultInterrupted
	case ops.ResultStopped:
		// The requester of a customer's install is the customer.
		result = fleetv1.InstallResultInterrupted
		if side == ops.SideCustomer {
			result = fleetv1.InstallResultCancelled
		}
	case ops.ResultCancelled:
		result = fleetv1.InstallResultCancelled
	}
	disk, proof := found.DiskEffect, found.DiskProof
	switch {
	case disk != "":
	case found.Result == ops.ResultRefused:
		// Custody refuses only what it never admitted.
		disk, proof = ops.DiskNothingSent, ops.ProofNotAdmitted
	default:
		disk, proof = ops.DiskMayHaveChanged, ops.ProofNone
	}
	if result == fleetv1.InstallResultNotAccepted || result == fleetv1.InstallResultCancelled {
		stoppedAt = ""
	}
	return endedOutcome(result, stoppedAt, cause, side, disk, proof)
}

// Installation refusal reasons that keep their cause after the Installation
// had an operation. Any other refusal of one that had an operation reads
// cause Unknown, because what that operation did is not known.
const (
	reasonMachineConflict      = "MachineConflict"
	reasonMachineReplaced      = "MachineReplaced"
	reasonMachineNotFound      = "MachineNotFound"
	reasonInstallationConflict = "InstallationConflict"
	reasonServerTakenBack      = "ServerTakenBack"
	reasonMachineDeleting      = "MachineDeleting"
)

// refusalOutcome is the outcome of an Installation the controller ends
// itself, before any operation of its own exists. NotAccepted always means
// that nothing was sent. An Installation with a resolved image had an
// operation, which is gone, and one refused InstallationConflict found an
// operation under its name it did not make: neither can show that.
func refusalOutcome(installation *fleetv1.Installation, reason string) *fleetv1.InstallationOutcome {
	cause := custody.CauseForReason(custody.OutcomeInstall, reason)
	had := installation.Status.ResolvedImage != nil
	if !had && reason != reasonInstallationConflict {
		return endedOutcome(fleetv1.InstallResultNotAccepted, "", cause, "", ops.DiskNothingSent, ops.ProofNotAdmitted)
	}
	switch reason {
	case reasonMachineConflict, reasonMachineReplaced, reasonMachineNotFound, reasonInstallationConflict, reasonServerTakenBack:
	default:
		cause = ops.CauseUnknown
	}
	return endedOutcome(fleetv1.InstallResultNotConfirmed, "", cause, "", ops.DiskMayHaveChanged, ops.ProofNone)
}

// customerSteps maps each staff step of an install to its customer step.
// Resuming and Undoing stay in the customer step the run was in.
var customerSteps = map[string]int{
	ops.StepPoweringOff:       1,
	ops.StepArmingBoot:        1,
	ops.StepPoweringOn:        1,
	ops.StepAwaitingInstaller: 2,
	ops.StepInstallerRunning:  2,
	ops.StepWritingImage:      3,
	ops.StepWritingBootData:   3,
	ops.StepRestartingToDisk:  4,
	ops.StepAwaitingFirstBoot: 4,
	ops.StepCheckingEvidence:  4,
}

// stepIndexes is the customer step of each entry of the operation's kept
// step record.
func stepIndexes(steps []ops.OperationStep) []int {
	indexes := make([]int, len(steps))
	at := -1
	for index, step := range steps {
		if mapped, ok := customerSteps[step.Step]; ok {
			at = mapped
		} else if at < 0 {
			// Resuming, Undoing or a step this manager does not know,
			// before any copied step.
			at = 1
		}
		indexes[index] = at
	}
	return indexes
}

// admitted reports whether custody admitted the operation.
func admitted(status ops.OperationStatus) bool {
	switch status.Phase {
	case ops.PhaseAdmitted, ops.PhaseDispatched, ops.PhaseVerifying:
		return true
	}
	return status.AdmittedAt != nil || status.Admission != nil
}

// stoppedEntry is the entry of the kept step record the ended operation
// stopped in: the last of the step its outcome names, or else the last entry
// that is neither a takeover nor the undoing of a failure. It is -1 when
// there is none.
func stoppedEntry(operation *ops.DeviceInstallation) int {
	steps := operation.Status.Steps
	if outcome := operation.Status.Outcome; outcome != nil && outcome.StoppedAt != "" {
		for index := len(steps) - 1; index >= 0; index-- {
			if steps[index].Step == outcome.StoppedAt {
				return index
			}
		}
	}
	for index := len(steps) - 1; index >= 0; index-- {
		if step := steps[index].Step; step != ops.StepUndoing && step != ops.StepResuming {
			return index
		}
	}
	return -1
}

// customerStoppedAt is the customer step an ended install stopped in. A
// success stopped at its first boot, and one admitted that ended before any
// step stopped waiting for the site. One never admitted stopped nowhere.
func customerStoppedAt(operation *ops.DeviceInstallation) string {
	if operation.Status.Phase == ops.PhaseSucceeded {
		return fleetv1.InstallStepFirstBoot
	}
	if !admitted(operation.Status) {
		return ""
	}
	if entry := stoppedEntry(operation); entry >= 0 {
		return fleetv1.InstallSteps[stepIndexes(operation.Status.Steps)[entry]]
	}
	return fleetv1.InstallStepWaitingForSite
}

// endedStepState is the state of the customer step an ended install stopped
// in, from the entry it stopped in, or from the result when it took no step.
func endedStepState(operation *ops.DeviceInstallation, entry int) string {
	if operation.Status.Phase == ops.PhaseSucceeded {
		return fleetv1.InstallStepDone
	}
	state := ops.StepUnknown
	if entry >= 0 {
		state = operation.Status.Steps[entry].State
	} else if outcome := operation.Status.Outcome; outcome != nil {
		switch outcome.Result {
		case ops.ResultFailed, ops.ResultRefused:
			state = ops.StepFailed
		case ops.ResultCancelled, ops.ResultStopped:
			state = ops.StepCancelled
		}
	}
	switch state {
	case ops.StepDone, ops.StepFailed, ops.StepCancelled, ops.StepSkipped:
		return string(state)
	}
	return fleetv1.InstallStepUnknown
}

// wholeSecond is a time as a customer reads it.
func wholeSecond(at *metav1.Time) *metav1.Time {
	if at == nil {
		return nil
	}
	copied := metav1.NewTime(at.UTC().Truncate(time.Second))
	return &copied
}

// installProgress copies the install operation's kept steps to the five
// customer steps. It is a function of the operation's status alone, so two
// reconciles write the same block. A never-admitted operation has none, so a
// refused install never shows as started.
func installProgress(operation *ops.DeviceInstallation) *fleetv1.InstallationProgress {
	status := operation.Status
	if !admitted(status) {
		return nil
	}
	ended := status.Phase.Ended()
	records := status.Steps
	indexes := stepIndexes(records)
	steps := make([]fleetv1.InstallationStep, len(fleetv1.InstallSteps))
	entered := make([]bool, len(steps))
	for index, name := range fleetv1.InstallSteps {
		steps[index] = fleetv1.InstallationStep{Name: name, State: fleetv1.InstallStepPending}
	}
	steps[0].StartedAt, entered[0] = wholeSecond(status.AdmittedAt), true
	for index, record := range records {
		at := indexes[index]
		if !entered[at] {
			start := record.StartedAt
			steps[at].StartedAt, entered[at] = wholeSecond(&start), true
		}
	}
	at, entry := 0, -1
	if len(records) > 0 {
		at = indexes[len(records)-1]
	}
	switch {
	case status.Phase == ops.PhaseSucceeded:
		// A success passed every step, whatever its record kept.
		at = len(steps) - 1
	case ended:
		if entry = stoppedEntry(operation); entry >= 0 {
			at = indexes[entry]
		}
	}
	for index := range steps {
		switch {
		case index < at && entered[index]:
			steps[index].State = fleetv1.InstallStepDone
		case index < at && ended && status.Phase == ops.PhaseSucceeded && len(records) == 0:
			// A site that keeps no step record passed every step.
			steps[index].State = fleetv1.InstallStepDone
		case index < at:
			steps[index].State = fleetv1.InstallStepSkipped
		case index == at && ended:
			steps[index].State = endedStepState(operation, entry)
		case index == at && len(records) > 0 && records[len(records)-1].Step == ops.StepUndoing:
			steps[index].State = fleetv1.InstallStepStopping
		case index == at:
			steps[index].State = fleetv1.InstallStepRunning
		}
	}
	// A step ends where the next one it led to begins, and the last at the
	// end of the install.
	for index := 0; index <= at; index++ {
		if !entered[index] {
			continue
		}
		last := true
		for next := index + 1; next <= at; next++ {
			if entered[next] && steps[next].StartedAt != nil {
				steps[index].EndedAt, last = steps[next].StartedAt, false
				break
			}
		}
		if last && ended {
			steps[index].EndedAt = wholeSecond(status.FinishedAt)
		}
	}
	progress := &fleetv1.InstallationProgress{Steps: steps}
	if ended {
		return progress
	}
	progress.Deadline = wholeSecond(status.Deadline)
	if live := status.Progress; live != nil {
		progress.LastReportAt, progress.StepDeadline, progress.ReportExpected = wholeSecond(live.LastReportAt), wholeSecond(live.StepDeadline), live.ReportExpected
	}
	return progress
}

// waitingReason is why an install that has not started waits, from the
// shared set. While the operation waits, it is the operation's own; one
// admitted that has taken no step waits for the site.
func waitingReason(operation *ops.DeviceInstallation) ops.WaitingReason {
	if waiting := operation.Status.Waiting; waiting != nil && ops.WaitingMessages[waiting.Reason] != "" {
		return waiting.Reason
	}
	switch {
	case admitted(operation.Status):
		return ops.WaitingForSite
	case operation.Status.Reason == custody.ReasonOperationInProgress:
		return ops.WaitingServerBusy
	}
	return ops.WaitingDelayed
}
