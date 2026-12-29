package bmcdiscovery

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

const custodyReadTimeout = 10 * time.Second

// unprovenPower returns custody's last result when it proves no power state:
// every result except a succeeded power operation. An installation, a wipe or
// a management session may have changed the power whether it succeeded or not.
func unprovenPower(state *ops.DeviceCustody) *ops.OperationResult {
	last := state.Spec.LastResult
	if last == nil || (last.Kind == "DevicePowerOperation" && last.Phase == ops.PhaseSucceeded) {
		return nil
	}
	return last
}

func (r *Reconciler) unanswered(state *ops.DeviceCustody, device *inventory.Device) *ops.OperationResult {
	if state == nil || state.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return nil
	}
	last := unprovenPower(state)
	if last == nil || r.lastAttempt(device).After(last.FinishedAt.Time) {
		return nil
	}
	return last
}

func (r *Reconciler) powerRefresh(ctx context.Context, device *inventory.Device, now time.Time) (due bool, recheck time.Duration) {
	key := client.ObjectKeyFromObject(device)
	if r.Custody == nil || r.unanswered(r.watchedCustody(key), device) == nil {
		return false, 0
	}
	ctx, cancel := context.WithTimeout(ctx, custodyReadTimeout)
	defer cancel()
	state := &ops.DeviceCustody{}
	err := client.IgnoreNotFound(r.Custody.Get(ctx, key, state))
	r.reportCustody(ctx, &r.custodyGetFailed, err)
	switch {
	case apierrors.IsForbidden(err), meta.IsNoMatchError(err):
		return false, 0
	case err != nil:
		return false, r.RetryBase
	}
	last := r.unanswered(state, device)
	if last == nil {
		return false, 0
	}
	finished := last.FinishedAt.Time
	if !now.Truncate(time.Second).After(finished) {
		return false, finished.Truncate(time.Second).Add(time.Second).Sub(now)
	}
	return true, 0
}

func (r *Reconciler) watchedCustody(key types.NamespacedName) *ops.DeviceCustody {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.custodies[key]
}

func (r *Reconciler) custodyEvents() handler.TypedEventHandler[*ops.DeviceCustody, reconcile.Request] {
	seen := func(ctx context.Context, state *ops.DeviceCustody, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		r.reportCustody(ctx, &r.custodyWatchRefused, nil)
		key := client.ObjectKeyFromObject(state)
		unproven := unprovenPower(state) != nil
		allocated := state.Spec.Holder.Type == ops.HolderAllocation
		r.mu.Lock()
		if unproven {
			if r.custodies == nil {
				r.custodies = map[types.NamespacedName]*ops.DeviceCustody{}
			}
			r.custodies[key] = state
		} else {
			delete(r.custodies, key)
		}
		_, wasAllocated := r.allocated[key]
		if allocated {
			if r.allocated == nil {
				r.allocated = map[types.NamespacedName]string{}
			}
			r.allocated[key] = state.Labels[ops.LabelDeviceUID]
		} else {
			delete(r.allocated, key)
		}
		r.mu.Unlock()
		// A server that an allocation starts to hold gets its first power
		// read now; later ones follow the power read schedule.
		if unproven || allocated && !wasAllocated {
			queue.Add(reconcile.Request{NamespacedName: key})
		}
	}
	return handler.TypedFuncs[*ops.DeviceCustody, reconcile.Request]{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[*ops.DeviceCustody], queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			seen(ctx, e.Object, queue)
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[*ops.DeviceCustody], queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			seen(ctx, e.ObjectNew, queue)
		},
		DeleteFunc: func(_ context.Context, e event.TypedDeleteEvent[*ops.DeviceCustody], _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.custodies, client.ObjectKeyFromObject(e.Object))
			delete(r.allocated, client.ObjectKeyFromObject(e.Object))
		},
	}
}

func (r *Reconciler) custodyWatchFailed(ctx context.Context, reflector *toolscache.Reflector, err error) {
	toolscache.DefaultWatchErrorHandler(ctx, reflector, err)
	if apierrors.IsForbidden(err) {
		r.reportCustody(ctx, &r.custodyWatchRefused, err)
	}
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

func (r *Reconciler) reportCustody(ctx context.Context, failed *bool, err error) {
	r.mu.Lock()
	before := r.custodyWatchRefused || r.custodyGetFailed
	*failed = err != nil
	changed := before != (r.custodyWatchRefused || r.custodyGetFailed)
	r.mu.Unlock()
	switch {
	case !changed:
	case err != nil:
		log.FromContext(ctx).Error(err, "refreshAfterPowerOperations is set and DeviceCustody cannot be read, so an operation that leaves power unproven gets no BMC read; scheduled reads continue. Bind the role fleet.datumapis.com-discovery-power-refresh-reader to discovery's identity")
	default:
		log.FromContext(ctx).Info("DeviceCustody is readable again; an operation that leaves power unproven gets a BMC read")
	}
}
