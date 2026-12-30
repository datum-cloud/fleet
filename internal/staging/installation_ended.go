package staging

import (
	"context"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
)

// ended handles an Installation whose result is final. It writes the outcome
// once on one that ended before outcomes were recorded, marks a Ready one
// Replaced once a later install succeeded, and removes what no longer stands
// of its login. Nothing else of a final result changes.
func (h InstallationHandler) ended(ctx context.Context, installation *fleetv1.Installation) manager.Outcome {
	if installation.Status.Outcome == nil {
		return h.recordOutcome(ctx, installation)
	}
	if installation.Status.Phase == InstallationReady {
		if done, outcome := h.replaced(ctx, installation); done {
			return outcome
		}
	}
	return h.recheckLogin(ctx, installation)
}

// allocationOf is the name of the allocation of the Machine the Installation
// recorded, or "" when it recorded none.
func (h InstallationHandler) allocationOf(installation *fleetv1.Installation) string {
	if installation.Status.MachineUID == "" {
		return ""
	}
	return allocation.Name(h.machine(&fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name, UID: types.UID(installation.Status.MachineUID)}}))
}

// recordOutcome writes the outcome of an Installation that ended before this
// manager recorded outcomes, from its operation where it still exists. Where
// it is gone, a Ready one reads Installed, one refused before it had an
// operation reads its refusal, and any other reads NotConfirmed. The removed
// disk field is never read.
func (h InstallationHandler) recordOutcome(ctx context.Context, installation *fleetv1.Installation) manager.Outcome {
	var operation *ops.DeviceInstallation
	if held := h.allocationOf(installation); held != "" {
		var err error
		if operation, err = h.operationFrom(ctx, h.Allocator.Provider, held, installation); err != nil {
			return manager.Outcome{RetryError: err}
		}
	}
	updated := installation.DeepCopyObject().(*fleetv1.Installation)
	status := &updated.Status
	ready := apiMeta.FindStatusCondition(status.Conditions, "Ready")
	accepted := apiMeta.FindStatusCondition(status.Conditions, "Accepted")
	switch {
	case operation != nil && operation.Status.Phase.Ended():
		status.Outcome, status.Progress = operationOutcome(operation), installProgress(operation)
	case status.Phase != InstallationFailed:
		status.Outcome = installedOutcome(ops.ProofNone)
	case status.ResolvedImage == nil && ready != nil && accepted != nil && accepted.Status == metav1.ConditionFalse && ready.Reason != reasonInstallationConflict:
		status.Outcome = refusalOutcome(installation, ready.Reason)
	default:
		status.Outcome = unconfirmedOutcome("")
	}
	if status.CompletedAt == nil && ready != nil {
		status.CompletedAt = wholeSecond(&ready.LastTransitionTime)
	}
	if cause := status.Outcome.Cause; cause != nil && status.Phase == InstallationFailed {
		for _, kind := range []string{"Accepted", "Ready"} {
			if found := apiMeta.FindStatusCondition(status.Conditions, kind); found != nil {
				found.Reason, found.Message = cause.Reason, cause.Message
			}
		}
	}
	if err := h.Public.Status().Update(ctx, updated); client.IgnoreNotFound(err) != nil {
		return manager.Outcome{RetryError: err}
	}
	return manager.Outcome{}
}

// fence is the fence custody admitted an operation at, which orders the
// installs of an allocation as they ran.
func fence(operation *ops.DeviceInstallation) int64 {
	fence := operation.Status.Fence
	if admission := operation.Status.Admission; admission != nil && admission.Fence > fence {
		fence = admission.Fence
	}
	return fence
}

// replaced marks a Ready Installation Replaced when its operation is no longer
// custody's current installation for the allocation, because a later-fenced
// one succeeded. Admission reads the same record, so the two cannot disagree.
// It marks on success, never at the start: until a new install writes the
// disk the old OS is intact. The same write removes the login, because the OS
// it logged in to is gone. It reports whether the event is settled.
func (h InstallationHandler) replaced(ctx context.Context, installation *fleetv1.Installation) (bool, manager.Outcome) {
	held := h.allocationOf(installation)
	if held == "" {
		return false, manager.Outcome{}
	}
	mine, err := h.operation(ctx, held, installation)
	if err != nil {
		return true, manager.Outcome{RetryError: err}
	}
	if mine == nil || mine.Status.Phase != ops.PhaseSucceeded {
		return false, manager.Outcome{}
	}
	allocated := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: held, Labels: map[string]string{fleetv1.LabelDeviceUID: mine.Labels[ops.LabelDeviceUID]}}}
	history, err := h.Allocator.History(ctx, allocated, "")
	if err != nil {
		return true, manager.Outcome{RetryError: err}
	}
	current := history.Current
	// replacedAt is when the replacing install finished, which custody
	// records with its success.
	if current == nil || current.Name == mine.Name || fence(current) <= fence(mine) || current.Status.FinishedAt == nil {
		return false, manager.Outcome{}
	}
	by, err := h.installationName(ctx, installation.Namespace, current)
	if err != nil {
		return true, manager.Outcome{RetryError: err}
	}
	if by == "" {
		// Made before names were recorded, and its Installation is gone.
		return false, manager.Outcome{}
	}
	updated := installation.DeepCopyObject().(*fleetv1.Installation)
	updated.Status.Phase = InstallationReplaced
	updated.Status.ReplacedBy = &fleetv1.LocalReference{Name: by}
	updated.Status.ReplacedAt = wholeSecond(current.Status.FinishedAt)
	updated.Status.Login = nil
	ready := condition("Ready", metav1.ConditionFalse, installation.Generation, reasonReplaced, replacedMessage)
	ready.LastTransitionTime = metav1.NewTime(h.now().UTC().Truncate(time.Second))
	apiMeta.SetStatusCondition(&updated.Status.Conditions, ready)
	if err := h.recordResult(ctx, manager.InstallReplacedResult(updated, &updated.Status)); err != nil {
		return true, manager.Outcome{RetryError: err}
	}
	if err := h.Public.Status().Update(ctx, updated); err != nil {
		return true, manager.Outcome{RetryError: client.IgnoreNotFound(err)}
	}
	h.forgetSiteAsk(installation.UID)
	log.FromContext(ctx).Info("installation replaced", "namespace", installation.Namespace, "installation", installation.Name, "replacedBy", by)
	return true, manager.Outcome{}
}

// installationName is the name of the Installation an operation was made for,
// or "" when none of that UID exists.
func (h InstallationHandler) installationName(ctx context.Context, namespace string, operation *ops.DeviceInstallation) (string, error) {
	if name := operation.Annotations[ops.AnnotationInstallationName]; name != "" {
		return name, nil
	}
	// Made before the name was recorded.
	var list fleetv1.InstallationList
	if err := h.Public.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return "", err
	}
	for index := range list.Items {
		if string(list.Items[index].UID) == operation.Labels[ops.LabelInstallationUID] {
			return list.Items[index].Name, nil
		}
	}
	return "", nil
}
