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

// custodyHolderIndex indexes the provider's DeviceCustody by the allocation
// their holder names.
const custodyHolderIndex = "spec.holder.allocationRef.name"

// errReclaiming means a reclaim's release has not finished; the request is
// retried with backoff, and custody and allocation events wake it sooner.
var errReclaiming = errors.New("the reclaim's release is in progress")

// Reclaimer releases the allocations whose server the provider reclaimed by
// removing or moving a reservation under a Reclaim policy. It runs only on
// the provider's own objects: its MachineAllocations, MachineCapacities and
// DeviceCustody. Nothing a consumer writes is read, so a consumer can
// neither cause nor block a reclaim.
//
// It also undoes a claim that landed for an allocation after its release
// ended, when the allocation is Released or deleted and custody shows that
// nothing ran since the claim.
type Reclaimer struct {
	Allocator *allocation.Allocator
	// Custody lists custody from the provider cache by holder.
	Custody client.Reader
}

func (r Reclaimer) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	if r.Allocator == nil {
		return reconcile.Result{}, errors.New("the reclaimer has no allocator")
	}
	if request.Namespace != r.Allocator.Namespace {
		return reconcile.Result{}, nil
	}
	var held []string
	if r.Custody != nil {
		var custodies ops.DeviceCustodyList
		if err := r.Custody.List(ctx, &custodies, client.InNamespace(request.Namespace), client.MatchingFields{custodyHolderIndex: request.Name}); err != nil {
			return reconcile.Result{}, err
		}
		for index := range custodies.Items {
			held = append(held, custodies.Items[index].Name)
		}
	}
	done, err := r.Allocator.Reclaim(ctx, request.NamespacedName, held...)
	if allocation.ReleaseStopped(err) {
		// The allocation says why.
		return reconcile.Result{RequeueAfter: releaseRecheck}, nil
	}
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
// Device it holds, which is how the release's steps report progress. A
// claim custody writes for an allocation that is over, and an allocation
// that becomes Released or is deleted, wake it too, so a late claim is
// undone. Only a stopped release is also tried again every releaseRecheck. It
// runs under the manager's leader lease.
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
	if err := provider.GetFieldIndexer().IndexField(ctx, &ops.DeviceCustody{}, custodyHolderIndex, func(object client.Object) []string {
		state, ok := object.(*ops.DeviceCustody)
		if !ok || state.Spec.Holder.AllocationRef == nil || state.Spec.Holder.AllocationRef.Name == "" {
			return nil
		}
		return []string{state.Spec.Holder.AllocationRef.Name}
	}); err != nil {
		return err
	}
	reader := provider.GetClient()
	namespace := allocator.Namespace
	return ctrl.NewControllerManagedBy(mgr).
		Named("fleet-synthetic-reservation-reclaim").
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&fleetv1.MachineAllocation{}), allocationEvents(namespace))).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&fleetv1.MachineCapacity{}), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			return allocationsOn(ctx, reader, namespace, object)
		}), predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&ops.DeviceCustody{}), custodyHolders(namespace))).
		Complete(Reclaimer{Allocator: allocator, Custody: reader})
}

// allocationEvents maps an allocation's changes to itself when a reclaim may
// release it, or when it is over, so a late claim of it is undone: once it is
// Released, and once it is deleted.
func allocationEvents(namespace string) handler.TypedEventHandler[client.Object, reconcile.Request] {
	over := func(object client.Object, deleted bool) []reconcile.Request {
		held, ok := object.(*fleetv1.MachineAllocation)
		if !ok || held.Namespace != namespace {
			return nil
		}
		if deleted || held.Status.Phase == fleetv1.AllocationReleased {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: held.Namespace, Name: held.Name}}}
		}
		return reclaimableAllocation(namespace, object)
	}
	return handler.TypedFuncs[client.Object, reconcile.Request]{
		CreateFunc: func(_ context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			for _, request := range over(e.Object, false) {
				q.Add(request)
			}
		},
		UpdateFunc: func(_ context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			for _, request := range over(e.ObjectNew, false) {
				q.Add(request)
			}
		},
		DeleteFunc: func(_ context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			for _, request := range over(e.Object, true) {
				q.Add(request)
			}
		},
		GenericFunc: func(_ context.Context, e event.TypedGenericEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			for _, request := range over(e.Object, false) {
				q.Add(request)
			}
		},
	}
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
