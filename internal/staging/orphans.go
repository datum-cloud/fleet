package staging

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/tenancy"
)

// orphanRequest asks about one provider allocation, named by Allocation, or,
// once a consumer project engages, about all of that project's.
type orphanRequest struct {
	Project    multicluster.ClusterName
	Allocation string
}

func (r orphanRequest) Cluster() multicluster.ClusterName { return r.Project }

func (r orphanRequest) WithCluster(name multicluster.ClusterName) orphanRequest {
	r.Project = name
	return r
}

func (r orphanRequest) String() string {
	return fmt.Sprintf("orphan://%s/%s", r.Project, r.Allocation)
}

// orphans finds the allocations whose Machine is gone and hands each to that
// project's Machine handler, which releases it. A Machine's delete event
// reaches the handler directly; this finds what no such event will: a
// Machine that disappeared while the manager was not running or before its
// project engaged. The handler runs under the same per-Machine lock either
// way, so one release runs at a time.
type orphans struct {
	projects  *manager.Projects
	allocator *allocation.Allocator
}

// SetupOrphans wires the orphan check. It is woken by a consumer project's
// engagement, which replays its Namespaces, and by the provider project's
// allocations, which a starting manager lists once, and their custody, which
// is how a release reports progress. There is no periodic resync.
func SetupOrphans(mgr mcmanager.Manager, projects *manager.Projects, provider ctrlcluster.Cluster, allocator *allocation.Allocator) error {
	if mgr == nil || projects == nil || provider == nil || allocator == nil || allocator.Namespace == "" {
		return errors.New("the orphan check requires a manager, the projects, the provider project and an allocator")
	}
	engaged := func(name multicluster.ClusterName, _ ctrlcluster.Cluster) handler.TypedEventHandler[client.Object, orphanRequest] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(context.Context, client.Object) []orphanRequest {
			return []orphanRequest{{Project: name}}
		})
	}
	allocations := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []orphanRequest {
		held, ok := object.(*fleetv1.MachineAllocation)
		if !ok || held.Namespace != allocator.Namespace || held.Status.Phase == fleetv1.AllocationReleased {
			return nil
		}
		return []orphanRequest{{Allocation: held.Name}}
	})
	holders := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []orphanRequest {
		state, ok := object.(*ops.DeviceCustody)
		if !ok || state.Namespace != allocator.Namespace || state.Spec.Holder.AllocationRef == nil || state.Spec.Holder.AllocationRef.Name == "" {
			return nil
		}
		return []orphanRequest{{Allocation: state.Spec.Holder.AllocationRef.Name}}
	})
	return mcbuilder.TypedControllerManagedBy[orphanRequest](mgr).
		Named("fleet-orphaned-allocations").
		Watches(&corev1.Namespace{}, engaged, mcbuilder.WithEngageWithLocalCluster(false), mcbuilder.WithEngageWithProviderClusters(true), mcbuilder.WithPredicates(namespaceReplay)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineAllocation{}), allocations)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&ops.DeviceCustody{}), holders)).
		Complete(orphans{projects: projects, allocator: allocator})
}

func (r orphans) Reconcile(ctx context.Context, request orphanRequest) (reconcile.Result, error) {
	if request.Allocation == "" {
		var held fleetv1.MachineAllocationList
		if err := r.allocator.Provider.List(ctx, &held, client.InNamespace(r.allocator.Namespace)); err != nil {
			return reconcile.Result{}, err
		}
		var failed error
		var result reconcile.Result
		for index := range held.Items {
			if held.Items[index].Spec.ConsumerRef == tenancy.Project(string(request.Project)) {
				checked, err := r.check(ctx, &held.Items[index])
				failed = errors.Join(failed, err)
				result.Requeue = result.Requeue || checked.Requeue
			}
		}
		if failed != nil {
			return reconcile.Result{}, failed
		}
		return result, nil
	}
	held := &fleetv1.MachineAllocation{}
	if err := r.allocator.Provider.Get(ctx, client.ObjectKey{Namespace: r.allocator.Namespace, Name: request.Allocation}, held); apierrors.IsNotFound(err) {
		return reconcile.Result{}, nil
	} else if err != nil {
		return reconcile.Result{}, err
	}
	return r.check(ctx, held)
}

// check hands the allocation's Machine to its project's handler when the
// project's cache no longer shows it. The handler confirms that with a live
// read before it releases anything.
func (r orphans) check(ctx context.Context, held *fleetv1.MachineAllocation) (reconcile.Result, error) {
	if held.Status.Phase == fleetv1.AllocationReleased {
		return reconcile.Result{}, nil
	}
	owner := allocation.Owner(held)
	if !owner.Valid() || owner.Consumer != tenancy.Project(owner.Consumer.Name) {
		return reconcile.Result{}, nil
	}
	// A project that is not engaged cannot say whether the Machine exists,
	// so nothing is released; its engagement asks again. A project recreated
	// under the same name cannot speak for the one before it.
	runtime := r.projects.Get(multicluster.ClusterName(owner.Consumer.Name))
	if runtime == nil || runtime.Binding.Project.UID != owner.ConsumerUID {
		return reconcile.Result{}, nil
	}
	current := &fleetv1.Machine{}
	err := runtime.Reader.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name}, current)
	if err == nil && current.UID == owner.UID {
		return reconcile.Result{}, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}
	return manager.ClusterProjectReconciler{Projects: r.projects, Owner: func(runtime *manager.ProjectRuntime) *manager.LifecycleOwner { return runtime.Machine }}.
		Reconcile(ctx, manager.ProjectRequest{ClusterName: runtime.Binding.ClusterName, AuthorityID: runtime.Binding.Project.AuthorityID, ProjectUID: runtime.Binding.Project.UID, Namespace: owner.Namespace, Name: owner.Name, UID: owner.UID})
}
