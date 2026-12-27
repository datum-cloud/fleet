package custody

import (
	"context"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ReasonPredecessorMismatch means another installation finished on the
	// server after this one was asked for, so running this one would erase
	// it.
	ReasonPredecessorMismatch = "PredecessorMismatch"
	// ReasonPredecessorUnknown means another installation ended after this
	// one was asked for, and Fleet cannot show that it changed nothing.
	ReasonPredecessorUnknown = "PredecessorUnknown"
)

// Messages of the two refusals, which the customer reads.
const (
	PredecessorMismatchMessage = "Another installation finished on this Machine after this one was asked for, or at about the same time, so this one did not run. Create a new Installation that names the Machine's current installation as its predecessor."
	PredecessorUnknownMessage  = "An earlier installation on this Machine ended without a result Fleet can rely on, so its operating system may be installed and running. This one was created before that one ended, or at about the same time, so it did not run. To overwrite the server, create a new Installation that names the Machine's current installation as its predecessor. If the Machine names none, its expectedPredecessor type is None, or ExistingWorkload if the server ran a workload before Fleet took it over."
)

// NoPredecessor is the AnnotationPredecessor value of an installation asked
// for when none under its allocation could have changed the server.
const NoPredecessor = "None"

// CurrentInstallation returns the installation that an allocation's server
// runs, or nil: of those that succeeded, the one admitted last. Custody runs
// one operation at a time and raises the fence at each admission, so the
// fence is the order the installations ran in, whatever order they were
// created or reported in.
func CurrentInstallation(installations []ops.DeviceInstallation, allocation string) *ops.DeviceInstallation {
	return lastAdmitted(installations, allocation, func(status ops.OperationStatus) bool { return status.Phase == ops.PhaseSucceeded })
}

// LastRun returns the last admitted of an allocation's ended installations
// that may have changed its server, or nil.
func LastRun(installations []ops.DeviceInstallation, allocation string) *ops.DeviceInstallation {
	return lastAdmitted(installations, allocation, func(status ops.OperationStatus) bool { return status.Phase.Ended() && MayHaveRun(status) })
}

func lastAdmitted(installations []ops.DeviceInstallation, allocation string, counts func(ops.OperationStatus) bool) *ops.DeviceInstallation {
	var last *ops.DeviceInstallation
	for index := range installations {
		installation := &installations[index]
		if allocationName(installation) != allocation || !counts(installation.Status) {
			continue
		}
		if last == nil || max(installation.Status.Fence, admissionFence(installation)) > max(last.Status.Fence, admissionFence(last)) {
			last = installation
		}
	}
	return last
}

// MayHaveRun reports whether an ended installation may have changed its
// server. Only three ends show that it did not: custody never admitted it,
// custody withdrew it before it was delivered, or no site process began it.
// Any other failure after admission can follow the write of the disk, such as
// a BMC that stops answering, whatever its reason says.
func MayHaveRun(status ops.OperationStatus) bool {
	if status.Phase == ops.PhaseSucceeded {
		return true
	}
	return (status.Admission != nil || status.AdmittedAt != nil) && status.Reason != ReasonWithdrawn && status.Reason != ReasonStale
}

// PredecessorOf is the AnnotationPredecessor value for an installation asked
// for when last was the last to run.
func PredecessorOf(last *ops.DeviceInstallation) string {
	if last == nil {
		return NoPredecessor
	}
	return last.Name
}

// FinishedBefore reports whether an operation finished before another
// object was created. The two times come from two clocks, the coordinator's
// and the API server's, so it must have finished more than margin before.
func FinishedBefore(status ops.OperationStatus, created time.Time, margin time.Duration) bool {
	return status.FinishedAt != nil && status.FinishedAt.Add(margin).Before(created)
}

const uncheckedPredecessor = "waiting: the Machine's other installations could not be read"

// checkPredecessor refuses an allocation's installation once another that may
// have changed the server ended after this one was asked for. Two requesters
// can each see no other installation and both create one. Admission runs one
// at a time, on custody it then writes conditionally, so the second is
// checked here after the first has ended: it runs only if the first changed
// nothing.
//
// An installation created before Fleet recorded a predecessor is checked by
// the times instead.
func checkPredecessor(ctx context.Context, admission *Admission) *Refusal {
	installation := admission.Operation.(*ops.DeviceInstallation)
	var list ops.DeviceInstallationList
	if err := admission.Reader.List(ctx, &list, client.InNamespace(installation.Namespace), client.MatchingLabels{ops.LabelDeviceUID: installation.Labels[ops.LabelDeviceUID]}); err != nil {
		return undecided(ReasonPredecessorMismatch, uncheckedPredecessor)
	}
	last := LastRun(list.Items, allocationName(installation))
	expected, recorded := installation.Annotations[ops.AnnotationPredecessor]
	if recorded && expected == PredecessorOf(last) {
		return nil
	}
	if !recorded && (last == nil || FinishedBefore(last.Status, installation.CreationTimestamp.Time, admission.SkewMargin)) {
		return nil
	}
	if last != nil && last.Status.Phase != ops.PhaseSucceeded {
		return refuse(ReasonPredecessorUnknown, "%s", PredecessorUnknownMessage)
	}
	return refuse(ReasonPredecessorMismatch, "%s", PredecessorMismatchMessage)
}
