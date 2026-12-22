package staging

import (
	"encoding/json"
	"net/netip"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/osinstall"
	"go.datum.net/fleet/internal/sealed"
)

// failure is what a customer reads of why an installation ended, and what
// the customer can do. The operation's own message can name internal objects
// and quote errors, so it stays on the operation, for staff.
type failure struct{ cause, next string }

const (
	tryAgain      = "Create a new Installation to try again. If that fails too, ask the provider to check the server."
	askProvider   = "Ask the provider to check the server, then create a new Installation."
	chooseImage   = "Create a new Installation with another image, or ask the provider to check this one."
	checkData     = "Check the SSH public keys you gave, then create a new Installation. If that fails too, ask the provider."
	nothingRan    = "Nothing was installed."
	notWritten    = "This installation did not write the install disk."
	mayHaveErased = "Fleet cannot rule out that the server's disks were changed."
)

// disks is what status.disk says beside each sentence about the disks, so the
// two never disagree.
var disks = map[string]string{
	nothingRan:    fleetv1.DiskUnchanged,
	notWritten:    fleetv1.DiskUnchanged,
	mayHaveErased: fleetv1.DiskMayHaveChanged,
}

var (
	failedUnknown    = failure{"The installation did not complete.", tryAgain}
	failedPrepared   = failure{"The inputs Fleet prepared for this installation did not pass a check.", askProvider}
	failedNetwork    = failure{"Fleet could not give this Machine's server the network setup an installation needs.", askProvider}
	failedTarget     = failure{"This Machine's server, or the site it is in, cannot run this installation now.", askProvider}
	failedConnection = failure{"Fleet could not make the trusted connection it needs to this Machine's server or site.", askProvider}
	failedController = failure{"Fleet could not reach the management controller of this Machine's server.", tryAgain}
	failedDelivery   = failure{"Fleet has no working way to send this installation to this Machine's server.", askProvider}
	failedData       = failure{"Fleet could not find or use the first-boot data for this installation, such as its SSH keys.", checkData}
	failedDataCheck  = failure{"Fleet could not read or confirm the first-boot data for this installation, such as its SSH keys.", "Ask the provider to check it, then create a new Installation."}
	failedDownload   = failure{"This Machine's server could not download the image.", "Create a new Installation to try again. If that fails too, choose another image or ask the provider."}
)

// failures has a sentence for every reason a DeviceInstallation may carry.
var failures = map[string]failure{
	custody.ReasonStepFailed:       {"Fleet could not finish the installation.", tryAgain},
	custody.ReasonDeadlineExceeded: {"The installation did not finish in the time allowed.", tryAgain},
	custody.ReasonInvalidEvidence:  {"Fleet could not confirm the result of the installation.", tryAgain},
	custody.ReasonUndeclared:       failedUnknown,

	custody.ReasonWithdrawn:     {"Fleet withdrew this installation before it was sent to the server.", tryAgain},
	custody.ReasonStale:         {"The time for this installation ran out, and Fleet has no record that a site started it.", tryAgain},
	custody.ReasonExpired:       {"The installation did not start in time.", tryAgain},
	custody.ReasonSuperseded:    {"Newer work on this Machine's server replaced this installation. It may be a newer Installation of yours.", "Check the Machine's other Installations before you create a new Installation."},
	custody.ReasonStopped:       {"The installation was stopped.", "Ask the provider why, then create a new Installation."},
	custody.ReasonWorkerRunning: {"Earlier work on this Machine's server did not stop in time.", tryAgain},

	custody.ReasonDeviceUnplaced:      {"No site was ready to run the installation on this Machine's server.", tryAgain},
	custody.ReasonOperationInProgress: {"Other work was running on this Machine's server.", tryAgain},
	custody.ReasonHolderMismatch:      {"Fleet could not confirm that this Machine holds its server.", "Check that the Machine is bound, then create a new Installation, or ask the provider."},
	custody.ReasonAdoptedDevice:       {"This Machine's server is protected because it may run an existing workload.", askProvider},
	custody.ReasonDeviceNotActive:     {"This Machine's server is not in service.", askProvider},

	custody.ReasonDeviceIdentityMismatch: {"Fleet could not confirm that this Machine's server is the one it expects.", askProvider},
	custody.ReasonTargetDisks:            {"Fleet could not confirm that the disks of this Machine's server are the expected ones and ready for an installation.", askProvider},
	custody.ReasonImageIncompatible:      {"The image and this Machine's server do not start in the same firmware mode.", chooseImage},
	custody.ReasonDownloadUnpinned:       {"A download of the image is not pinned to a checksum.", chooseImage},

	custody.ReasonTargetUnsupported: failedTarget,
	custody.ReasonUnsupportedKind:   failedTarget,

	custody.ReasonCredentialMissing: failedConnection,
	custody.ReasonPinNotApproved:    failedConnection,
	custody.ReasonPublicKeyMismatch: failedConnection,
	custody.ReasonSharedPublicKey:   failedConnection,
	custody.ReasonNotEnrolled:       failedConnection,

	custody.ReasonBMCUnavailable:      failedController,
	custody.ReasonBMCSystemUnanswered: failedController,

	custody.ReasonInputMismatch:        failedPrepared,
	custody.ReasonInputsUnreadable:     failedPrepared,
	custody.ReasonServiceInstallInputs: failedPrepared,
	custody.ReasonDeliveryInputs:       failedPrepared,
	custody.ReasonCreatorNotPermitted:  failedPrepared,
	custody.ReasonNameMismatch:         failedPrepared,
	custody.ReasonSnapshotInvalid:      failedPrepared,

	custody.ReasonBootInterfaceUnknown:   failedNetwork,
	custody.ReasonBootAddress:            failedNetwork,
	custody.ReasonBootAddressMismatch:    failedNetwork,
	custody.ReasonBootAddressUnsupported: failedNetwork,
	custody.ReasonBootNetworkRequired:    failedNetwork,
	custody.ReasonBootNetworkUnsupported: failedNetwork,
	custody.ReasonReportAddressRequired:  failedNetwork,

	custody.ReasonDeliveryNotOffered:  failedDelivery,
	custody.ReasonDeliveryUnqualified: failedDelivery,
	custody.ReasonDeliveryMismatch:    failedDelivery,
	custody.ReasonMediaTLSUnverified:  failedDelivery,
	custody.ReasonMediaWindowRefused:  failedDelivery,

	custody.ReasonBootstrapUnsupported:   {"Fleet cannot deliver first-boot data, such as SSH keys, to this Machine's server.", askProvider},
	custody.ReasonBootstrapUnavailable:   failedDataCheck,
	custody.ReasonBootstrapUnverified:    failedDataCheck,
	sealed.ReasonBootstrapNotFound:       failedData,
	sealed.ReasonBootstrapInvalid:        failedData,
	sealed.ReasonBootstrapDigestMismatch: failedData,
}

// complete has the reasons whose one message custody wrote for the customer
// in full. Custody raises them only at admission.
var complete = map[string]string{
	custody.ReasonPredecessorMismatch: custody.PredecessorMismatchMessage,
	custody.ReasonPredecessorUnknown:  custody.PredecessorUnknownMessage,
}

// uncleanServers has the refusals of a server that may hold another's data,
// by the fixed message custody writes for each.
var uncleanServers = map[string]failure{
	custody.UncleanServer: {"No wipe shows that this server is clean of earlier data, so it must be wiped first.", askProvider},
	custody.UncleanDrive:  {"A drive of this server was used elsewhere after its wipe, so the server must be wiped again first.", askProvider},
}

// installerFailures has the installer codes whose cause a customer can act on.
// Any other code reads as StepFailed.
var installerFailures = map[string]failure{
	"image-digest-mismatch": {"The downloaded image did not match its checksum.", chooseImage},
	"image-layout":          {"The image does not have a disk layout Fleet can install.", chooseImage},
	"image-too-large":       {"The image is too large to install on this Machine's server.", chooseImage},
	"insufficient-memory":   {"This Machine's server could not set aside the memory that this installation needs.", "Create a new Installation with a smaller image, or create a Machine with more memory. If neither helps, ask the provider."},

	"image-size-unknown":            failedDownload,
	"image-dns-no-resolver":         failedDownload,
	"image-dns-failed":              failedDownload,
	"image-connect-failed":          failedDownload,
	"image-tls-failed":              failedDownload,
	"image-redirect-refused":        failedDownload,
	"image-request-failed":          failedDownload,
	"image-http-status":             failedDownload,
	"image-source-changed":          failedDownload,
	"image-body-cut-first-quarter":  failedDownload,
	"image-body-cut-second-quarter": failedDownload,
	"image-body-cut-third-quarter":  failedDownload,
	"image-body-cut-fourth-quarter": failedDownload,
}

// failureMessage is what a customer reads of an installation that ended
// without success: what happened, what is known of the disks, and what to do.
// A reason or code this manager does not know, as from a newer site, gets a
// general sentence.
func failureMessage(status ops.OperationStatus) string {
	if message, ok := complete[status.Reason]; ok {
		return message
	}
	found, ok := failures[status.Reason]
	if !ok {
		found = failedUnknown
	}
	switch status.Reason {
	case custody.ReasonTargetDisks:
		if unclean, ok := uncleanServers[status.Message]; ok {
			found = unclean
		}
	case custody.ReasonStepFailed:
		if rest, ok := strings.CutPrefix(status.Message, custody.InstallerFailedPrefix); ok {
			code, _, _ := strings.Cut(rest, ";")
			if failed, ok := installerFailures[code]; ok {
				found = failed
			}
		}
	}
	return found.cause + " " + diskSentence(status) + " " + found.next
}

// neverRan reports whether an operation that ended is proven to have changed
// nothing. Stale rests on the site's begun record, which an older site may
// lack although it ran something.
func neverRan(status ops.OperationStatus) bool {
	return !custody.MayHaveRun(status) && status.Reason != custody.ReasonStale
}

// diskSentence is what is known of the disks after an installation that ended
// without success. Only proof that nothing was written says so.
func diskSentence(status ops.OperationStatus) string {
	if neverRan(status) {
		return nothingRan
	}
	if status.Reason == custody.ReasonStepFailed {
		if rest, ok := strings.CutPrefix(status.Message, custody.InstallerFailedPrefix); ok {
			if code, _, _ := strings.Cut(rest, ";"); !osinstall.MayHaveWritten(code) {
				return notWritten
			}
		}
	}
	return mayHaveErased
}

// diskAfter is status.disk for an installation that ended without success. It
// says what failureMessage says.
func diskAfter(status ops.OperationStatus) string {
	if _, ok := complete[status.Reason]; ok {
		// Each of these sentences says that the installation did not run.
		return fleetv1.DiskUnchanged
	}
	return disks[diskSentence(status)]
}

// Refusals whose message never says that the disk is unchanged once an operation
// existed.
const (
	reasonMachineConflict      = "MachineConflict"
	reasonMachineReplaced      = "MachineReplaced"
	reasonInstallationConflict = "InstallationConflict"
	reasonServerTakenBack      = "ServerTakenBack"
)

// recordLost is the message for an Installation that Fleet refuses after its
// operation existed and is gone.
const recordLost = "Fleet has no record left of what this installation did. " + mayHaveErased + " " + askProvider

// diskAfterRefusal is the message and status.disk of an Installation the
// manager refuses. A refusal comes before any operation exists, so it changed
// nothing, with two exceptions. An Installation with a resolved image had an
// operation, and what that did is not known; a message that says nothing ran
// is replaced. One refused InstallationConflict found an operation under its
// name that it did not make.
func diskAfterRefusal(installation *fleetv1.Installation, reason, message string) (string, string) {
	had := installation.Status.ResolvedImage != nil
	if !had && reason != reasonInstallationConflict {
		return message, fleetv1.DiskUnchanged
	}
	if had && reason != reasonMachineConflict && reason != reasonMachineReplaced && reason != reasonInstallationConflict && reason != reasonServerTakenBack {
		message = recordLost
	}
	return message, fleetv1.DiskMayHaveChanged
}

// login is how to log in to an OS that was installed with SSH keys, or nil.
// The user is the one recorded when the operation was created. The address is
// from the evidence custody verified.
func login(operation *ops.DeviceInstallation) *fleetv1.InstallationLogin {
	user := operation.Annotations[ops.AnnotationLoginUser]
	if operation.Spec.PublicUserData == "" || !catalog.ValidLoginUser(user) || operation.Status.Evidence == nil {
		return nil
	}
	var evidence ops.InstallationEvidence
	if err := json.Unmarshal(operation.Status.Evidence.Raw, &evidence); err != nil || evidence.FirstBoot == nil {
		return nil
	}
	address, err := netip.ParseAddr(evidence.FirstBoot.From)
	if err != nil {
		return nil
	}
	return &fleetv1.InstallationLogin{User: user, Address: address.Unmap().WithZone("").String()}
}
