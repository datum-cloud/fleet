package custody

import (
	"context"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReasonPredecessorMismatch means another installation finished on the server
// after this one was asked for, so running this one would erase it.
const ReasonPredecessorMismatch = "PredecessorMismatch"

// NoPredecessor is the AnnotationPredecessor value of an installation asked
// for while nothing was installed under its allocation.
const NoPredecessor = "None"

// CurrentInstallation returns the installation that an allocation's server
// runs, or nil: of those that succeeded, the one admitted last. Custody runs
// one operation at a time and raises the fence at each admission, so the
// fence is the order the installations ran in, whatever order they were
// created or reported in.
func CurrentInstallation(installations []ops.DeviceInstallation, allocation string) *ops.DeviceInstallation {
	var current *ops.DeviceInstallation
	for index := range installations {
		installation := &installations[index]
		if allocationName(installation) != allocation || installation.Status.Phase != ops.PhaseSucceeded {
			continue
		}
		if current == nil || installation.Status.Fence > current.Status.Fence {
			current = installation
		}
	}
	return current
}

// PredecessorOf is the AnnotationPredecessor value for an installation asked
// for while current is what the server runs.
func PredecessorOf(current *ops.DeviceInstallation) string {
	if current == nil {
		return NoPredecessor
	}
	return current.Name
}

// checkPredecessor refuses an allocation's installation unless the server
// still runs what it ran when the installation was asked for. Two requesters
// can each see no other installation and both create one. Admission runs one
// at a time, on custody it then writes conditionally, so the second is
// checked here after the first has a result: it runs if the first failed and
// is refused if the first succeeded.
//
// An installation created before Fleet recorded a predecessor is refused
// when another finished after it was created, or in the same second.
func checkPredecessor(ctx context.Context, admission *Admission) *Refusal {
	installation := admission.Operation.(*ops.DeviceInstallation)
	var list ops.DeviceInstallationList
	if err := admission.Reader.List(ctx, &list, client.InNamespace(installation.Namespace)); err != nil {
		return undecided(ReasonPredecessorMismatch, "waiting: the Machine's other installations could not be read")
	}
	current := CurrentInstallation(list.Items, allocationName(installation))
	expected, recorded := installation.Annotations[ops.AnnotationPredecessor]
	if recorded && expected == PredecessorOf(current) {
		return nil
	}
	if !recorded && (current == nil || (current.Status.FinishedAt != nil && current.Status.FinishedAt.Time.Before(installation.CreationTimestamp.Time))) {
		return nil
	}
	return refuse(ReasonPredecessorMismatch, "another installation finished on this Machine after this one was asked for, so this one did not run; create a new Installation that names the Machine's current installation as its predecessor")
}
