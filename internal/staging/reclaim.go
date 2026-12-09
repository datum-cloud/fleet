package staging

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// allocationCapacityIndex indexes the provider's MachineAllocations by the
// name of the capacity they were made on.
const allocationCapacityIndex = "spec.machineCapacityRef.name"

// errReclaiming means a reclaim's release has not finished; the request is
// retried with backoff, and custody and allocation events wake it sooner.
var errReclaiming = errors.New("the reclaim's release is in progress")

// Reclaimer releases the allocations whose server the provider reclaimed by
// removing or moving a reservation under a Reclaim policy. It runs only on
// the provider's own objects: its MachineAllocations, MachineCapacities and
// DeviceCustody. Nothing a consumer writes is read, so a consumer can
// neither cause nor block a reclaim.
type Reclaimer struct {
	Allocator *allocation.Allocator
}

func (r Reclaimer) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	if r.Allocator == nil {
		return reconcile.Result{}, errors.New("the reclaimer has no allocator")
	}
	if request.Namespace != r.Allocator.Namespace {
		return reconcile.Result{}, nil
	}
	done, err := r.Allocator.Reclaim(ctx, request.NamespacedName)
	if err != nil {
		return reconcile.Result{}, err
	}
	if !done {
		return reconcile.Result{}, errReclaiming
	}
	return reconcile.Result{}, nil
}

// SetupReclaim wires the Reclaimer on the provider project's cache. It is
// woken by an allocation's own changes, by a spec change of its capacity
// (the reservation or its release policy), and by custody changes of the
// Device it holds, which is how the release's steps report progress. There
// is no periodic resync. It runs under the manager's leader lease.
func SetupReclaim(ctx context.Context, mgr ctrl.Manager, provider ctrlcluster.Cluster, allocator *allocation.Allocator) error {
	if mgr == nil || provider == nil || allocator == nil || allocator.Namespace == "" {
		return fmt.Errorf("the reclaimer requires a manager, the provider project and an allocator")
	}
	if err := provider.GetFieldIndexer().IndexField(ctx, &fleetv1.MachineAllocation{}, allocationCapacityIndex, func(object client.Object) []string {
		held, ok := object.(*fleetv1.MachineAllocation)
		if !ok || held.Spec.MachineCapacityRef.Name == "" {
			return nil
		}
		return []string{held.Spec.MachineCapacityRef.Name}
	}); err != nil {
		return err
	}
	reader := provider.GetClient()
	namespace := allocator.Namespace
	return ctrl.NewControllerManagedBy(mgr).
		Named("fleet-synthetic-reservation-reclaim").
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&fleetv1.MachineAllocation{}), handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			return reclaimableAllocation(namespace, object)
		}))).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&fleetv1.MachineCapacity{}), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			return allocationsOn(ctx, reader, namespace, object)
		}), predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&ops.DeviceCustody{}), custodyHolders(namespace))).
		Complete(Reclaimer{Allocator: allocator})
}

// reclaimableAllocation maps an allocation to itself when it was made
// through a reserved-only offering, the only kind a reclaim releases.
func reclaimableAllocation(namespace string, object client.Object) []reconcile.Request {
	held, ok := object.(*fleetv1.MachineAllocation)
	if !ok || held.Namespace != namespace || !held.Spec.ReservedOnly {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: held.Namespace, Name: held.Name}}}
}

// allocationsOn maps a capacity to the reserved-only allocations made on it.
func allocationsOn(ctx context.Context, reader client.Reader, namespace string, object client.Object) []reconcile.Request {
	if object.GetNamespace() != namespace {
		return nil
	}
	var allocations fleetv1.MachineAllocationList
	if err := reader.List(ctx, &allocations, client.InNamespace(namespace), client.MatchingFields{allocationCapacityIndex: object.GetName()}); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for index := range allocations.Items {
		requests = append(requests, reclaimableAllocation(namespace, &allocations.Items[index])...)
	}
	return requests
}

// custodyHolders maps a custody change to the allocation it names as holder,
// before and after the change, so the release step that returned the Device
// to None also wakes the allocation it left.
func custodyHolders(namespace string) handler.TypedEventHandler[client.Object, reconcile.Request] {
	holder := func(object client.Object) []reconcile.Request {
		state, ok := object.(*ops.DeviceCustody)
		if !ok || state.Namespace != namespace || state.Spec.Holder.AllocationRef == nil || state.Spec.Holder.AllocationRef.Name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: state.Spec.Holder.AllocationRef.Name}}}
	}
	enqueue := func(queue workqueue.TypedRateLimitingInterface[reconcile.Request], objects ...client.Object) {
		for _, object := range objects {
			for _, request := range holder(object) {
				queue.Add(request)
			}
		}
	}
	return handler.TypedFuncs[client.Object, reconcile.Request]{
		CreateFunc: func(_ context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, e.Object)
		},
		UpdateFunc: func(_ context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, e.ObjectOld, e.ObjectNew)
		},
		DeleteFunc: func(_ context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, e.Object)
		},
		GenericFunc: func(_ context.Context, e event.TypedGenericEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueue(q, e.Object)
		},
	}
}
