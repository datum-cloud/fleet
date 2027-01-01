package staging

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// wipeRequestDeviceIndex indexes DeviceWipeRequests on the release
// controller's cache by the Device they name.
const wipeRequestDeviceIndex = "spec.deviceRef.name"

// WipeRequester consumes DeviceWipeRequests as the release controller. It
// runs only on the provider's own objects.
type WipeRequester struct {
	Allocator *allocation.Allocator
}

func (r WipeRequester) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	if r.Allocator == nil {
		return reconcile.Result{}, errors.New("the wipe requester has no allocator")
	}
	if request.Namespace != r.Allocator.Namespace {
		return reconcile.Result{}, nil
	}
	result, err := r.Allocator.WipeFreeServer(ctx, request.NamespacedName)
	switch {
	case err != nil:
		return reconcile.Result{}, err
	case result.Done:
		return reconcile.Result{}, nil
	}
	// A running wipe wakes the request when it changes.
	return reconcile.Result{RequeueAfter: result.RequeueAfter}, nil
}

// SetupWipeRequests wires the WipeRequester. Requests and wipes are watched
// on the release controller's cache, custody, allocations and Devices on the
// provider's. It is woken by a request's own changes, by changes of a
// request's wipes, and by custody and allocation changes of the Device a
// request names. The Device's own changes wake it too: custody kept for a
// server that was held does not change when its Device is deleted. There is
// no periodic resync: a decision that waits on a read or on the server's BMC
// sets its own requeue.
// release must be the cache SetupRecovery uses; the caller adds it to the
// manager once.
func SetupWipeRequests(ctx context.Context, mgr ctrl.Manager, provider, release ctrlcluster.Cluster, allocator *allocation.Allocator) error {
	if mgr == nil || provider == nil || release == nil || allocator == nil || allocator.Namespace == "" {
		return fmt.Errorf("the wipe requester requires a manager, the provider project, the release controller's cache and an allocator")
	}
	if err := release.GetFieldIndexer().IndexField(ctx, &ops.DeviceWipeRequest{}, wipeRequestDeviceIndex, func(object client.Object) []string {
		request, ok := object.(*ops.DeviceWipeRequest)
		if !ok || request.Spec.DeviceRef.Name == "" {
			return nil
		}
		return []string{request.Spec.DeviceRef.Name}
	}); err != nil {
		return err
	}
	namespace := allocator.Namespace
	reader := release.GetClient()
	byDevice := func(ctx context.Context, device string) []reconcile.Request {
		if device == "" {
			return nil
		}
		var requests ops.DeviceWipeRequestList
		if err := reader.List(ctx, &requests, client.InNamespace(namespace), client.MatchingFields{wipeRequestDeviceIndex: device}); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(requests.Items))
		for index := range requests.Items {
			if requests.Items[index].Status.Phase.Ended() {
				continue
			}
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: requests.Items[index].Name}})
		}
		return out
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("fleet-device-wipe-request").
		WatchesRawSource(source.Kind(release.GetCache(), client.Object(&ops.DeviceWipeRequest{}), handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			if object.GetNamespace() != namespace {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: object.GetName()}}}
		}))).
		WatchesRawSource(source.Kind(release.GetCache(), client.Object(&ops.DeviceWipe{}), handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			wipe, ok := object.(*ops.DeviceWipe)
			if !ok || wipe.Namespace != namespace || wipe.Spec.WipeRequest == nil {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: wipe.Spec.WipeRequest.Name}}}
		}))).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&ops.DeviceCustody{}), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			if object.GetNamespace() != namespace {
				return nil
			}
			return byDevice(ctx, object.GetName())
		}))).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&inventory.Device{}), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			if object.GetNamespace() != namespace {
				return nil
			}
			return byDevice(ctx, object.GetName())
		}))).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&fleetv1.MachineAllocation{}), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			allocation, ok := object.(*fleetv1.MachineAllocation)
			if !ok || allocation.Namespace != namespace {
				return nil
			}
			return byDevice(ctx, allocation.Spec.DeviceRef.Name)
		}))).
		Complete(WipeRequester{Allocator: allocator})
}
