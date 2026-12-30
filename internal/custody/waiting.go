package custody

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// waitingReasons maps the reasons a pending operation waits with to the
// closed set both portals name a wait by. Any other reason is Delayed.
var waitingReasons = map[string]ops.WaitingReason{
	ReasonOperationInProgress: ops.WaitingServerBusy,
	ReasonBMCBusy:             ops.WaitingServerBusy,
	ReasonDiscoveryNotCurrent: ops.WaitingServerCheck,
	ReasonSharedPublicKey:     ops.WaitingServerCheck,
	ReasonExternalWorkload:    ops.WaitingServerCheck,
	ReasonAdoptedDevice:       ops.WaitingServerCheck,
	ReasonDeviceUnplaced:      ops.WaitingSiteUnavailable,
	ReasonDeliveryNotOffered:  ops.WaitingSiteUnavailable,
	ReasonBootAddress:         ops.WaitingAddressUnavailable,
}

// WaitingFor is the waiting reason for a pending operation's reason.
func WaitingFor(reason string) ops.WaitingReason {
	if waiting, ok := waitingReasons[reason]; ok {
		return waiting
	}
	return ops.WaitingDelayed
}

// pendingWaiting is the waiting reason a pending decision records. It keeps
// the time the operation began waiting for the same reason.
func pendingWaiting(current *ops.OperationStatus, reason string, now time.Time) *ops.OperationWaiting {
	waiting := WaitingFor(reason)
	if current.Waiting != nil && current.Waiting.Reason == waiting {
		held := *current.Waiting
		return &held
	}
	return &ops.OperationWaiting{Reason: waiting, Since: metav1.NewTime(now.UTC().Truncate(time.Second))}
}

// admittedWaiting is the waiting reason an admitted operation of a kind that
// declares steps records until its fence's first step report: the one the
// courier set at this fence, or WaitingForSite since the admission. A stop
// waits for nothing a customer starts.
func admittedWaiting(current *ops.OperationStatus, active ops.ActiveOperation, progress *ops.OperationProgress) *ops.OperationWaiting {
	if progress != nil || active.Stop != nil {
		return nil
	}
	if copiedAtFence(current, active) && current.Phase.Running() && current.Waiting != nil {
		held := *current.Waiting
		return &held
	}
	return &ops.OperationWaiting{Reason: ops.WaitingForSite, Since: metav1.NewTime(active.AdmittedAt.UTC().Truncate(time.Second))}
}

// SetWaiting records why the courier has not handed an admitted operation's
// fence to its site yet: one of WaitingForSite, SiteUnavailable or
// ServerCheck. It writes only while the operation runs at fence, has no step
// report at that fence and is not stopping, and only when the reason
// changes, so a reason the courier decides again on every pass writes once.
// It changes no phase and never writes custody.
func (c *Coordinator) SetWaiting(ctx context.Context, device string, reference ops.OperationReference, fence int64, reason ops.WaitingReason, since time.Time) error {
	state := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: device}, state); err != nil {
		return client.IgnoreNotFound(err)
	}
	active := state.Spec.ActiveOperation
	if active == nil || active.OperationReference != reference || active.Fence != fence || active.Stop != nil {
		return nil
	}
	operation, kind, err := c.get(ctx, active.OperationReference, active.Fence)
	if err != nil || operation == nil || len(kind.Steps) == 0 {
		return err
	}
	status := operation.OperationStatus()
	if !status.Phase.Running() || !copiedAtFence(status, *active) || status.Progress != nil || status.Waiting == nil || status.Waiting.Reason == reason {
		return nil
	}
	want := *status
	at := since
	if reason == ops.WaitingForSite && at.Before(active.AdmittedAt.Time) {
		at = active.AdmittedAt.Time
	}
	want.Waiting = &ops.OperationWaiting{Reason: reason, Since: metav1.NewTime(at.UTC().Truncate(time.Second))}
	log.FromContext(ctx).Info("the operation's waiting reason changed", "kind", active.Kind, "operation", active.Name, "fence", fence,
		"from", string(status.Waiting.Reason), "to", string(reason))
	if _, err := c.writeStatus(ctx, operation, want); err != nil {
		return fmt.Errorf("record waiting reason %s: %w", reason, err)
	}
	return nil
}
