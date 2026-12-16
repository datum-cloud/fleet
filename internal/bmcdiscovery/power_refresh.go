package bmcdiscovery

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

const custodyReadTimeout = 10 * time.Second

func unprovenPower(state *ops.DeviceCustody) *ops.OperationResult {
	last := state.Spec.LastResult
	if last == nil || last.Kind != "DevicePowerOperation" || last.Phase == ops.PhaseSucceeded {
		return nil
	}
	return last
}

func (r *Reconciler) powerRefresh(ctx context.Context, device *inventory.Device, now time.Time) (due bool, recheck time.Duration) {
	if r.Custody == nil {
		return false, 0
	}
	ctx, cancel := context.WithTimeout(ctx, custodyReadTimeout)
	defer cancel()
	state := &ops.DeviceCustody{}
	err := client.IgnoreNotFound(r.Custody.Get(ctx, client.ObjectKeyFromObject(device), state))
	r.reportCustody(ctx, err)
	switch {
	case apierrors.IsForbidden(err), meta.IsNoMatchError(err):
		return false, 0
	case err != nil:
		return false, r.RetryBase
	}
	last := unprovenPower(state)
	if last == nil || state.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return false, 0
	}
	finished := last.FinishedAt.Time
	if r.lastAttempt(device).After(finished) {
		return false, 0
	}
	if !now.Truncate(time.Second).After(finished) {
		return false, finished.Truncate(time.Second).Add(time.Second).Sub(now)
	}
	return true, 0
}

func (r *Reconciler) lastAttempt(device *inventory.Device) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	var last time.Time
	if discovery := device.Status.Discovery; discovery != nil && discovery.LastAttemptAt != nil {
		last = discovery.LastAttemptAt.Time
	}
	if t := r.targets[client.ObjectKeyFromObject(device)]; t != nil && t.attempted.After(last) {
		last = t.attempted
	}
	return last
}

func (r *Reconciler) reportCustody(ctx context.Context, err error) {
	r.mu.Lock()
	changed := r.custodyUnread != (err != nil)
	r.custodyUnread = err != nil
	r.mu.Unlock()
	switch {
	case !changed:
	case err != nil:
		log.FromContext(ctx).Error(err, "refreshAfterPowerOperations is set and DeviceCustody cannot be read, so a failed power operation gets no BMC read; scheduled reads continue. Bind the role fleet.datumapis.com-discovery-power-refresh-reader to discovery's identity")
	default:
		log.FromContext(ctx).Info("DeviceCustody is readable again; a failed power operation gets a BMC read")
	}
}
