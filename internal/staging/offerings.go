package staging

import (
	"context"
	"errors"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/offering"
)

// Reasons the offering status gives for one reservation grant.
const (
	reasonPublished           = "Published"
	reasonPublicationPending  = "PublicationPending"
	reasonPublicationConflict = "PublicationConflict"
	reasonNotEngaged          = "NotEngaged"
	reasonDeliveryUnknown     = "DeliveryUnknown"
)

// maxReservationGrants is how many reservation grants the offering status
// lists, the CRD's bound. Projects past it, in name order, are not listed;
// their grants are unaffected.
const maxReservationGrants = 256

// OfferingRequest names one MachineOffering in the provider project. Fanout
// asks the reconciler to list the offerings itself and reconcile every
// reserved-only one; an event handler enqueues it when it cannot list them,
// so a list failure is retried through the workqueue.
type OfferingRequest struct {
	ClusterName multicluster.ClusterName
	Name        string
	Fanout      bool
}

func (r OfferingRequest) Cluster() multicluster.ClusterName { return r.ClusterName }

func (r OfferingRequest) WithCluster(name multicluster.ClusterName) OfferingRequest {
	r.ClusterName = name
	return r
}

func (r OfferingRequest) String() string {
	if r.Fanout {
		return "offerings://reserved-only"
	}
	return "offering://" + r.Name
}

// reservedOnlyRequests maps an event to every reserved-only offering, or to
// one Fanout request when the offerings cannot be listed.
func reservedOnlyRequests(ctx context.Context, reader client.Reader) []OfferingRequest {
	var offerings providerv1.MachineOfferingList
	if err := reader.List(ctx, &offerings); err != nil {
		return []OfferingRequest{{Fanout: true}}
	}
	var requests []OfferingRequest
	for index := range offerings.Items {
		if offerings.Items[index].Spec.Capacity.ReservedOnly {
			requests = append(requests, OfferingRequest{Name: offerings.Items[index].Name})
		}
	}
	return requests
}

// setupOfferingStatus wires the offering status reconciler, the only writer
// of MachineOffering status. It runs on events alone: the offering itself,
// reservation changes on provider MachineCapacities, MachineAllocations made
// through a reserved-only offering, provider profiles, and the consumer
// catalog objects and Namespaces whose delivery it reports.
func setupOfferingStatus(mgr mcmanager.Manager, projects *manager.Projects, provider ctrlcluster.Cluster, options PublisherOptions) error {
	providerProject := options.ProviderProject
	reader := provider.GetClient()
	consumerEvents := func(name multicluster.ClusterName, _ ctrlcluster.Cluster) handler.TypedEventHandler[client.Object, OfferingRequest] {
		return offeringEvents(func(ctx context.Context, _ client.Object) []OfferingRequest {
			if string(name) == providerProject.RouteName {
				return nil
			}
			return reservedOnlyRequests(ctx, reader)
		})
	}
	providerEvents := offeringEvents(func(ctx context.Context, object client.Object) []OfferingRequest {
		if offered, ok := object.(*providerv1.MachineOffering); ok {
			return []OfferingRequest{{Name: offered.Name}}
		}
		if held, ok := object.(*fleetv1.MachineAllocation); ok {
			return []OfferingRequest{{Name: held.Spec.Accepted.MachineOfferingRef.Name}}
		}
		return reservedOnlyRequests(ctx, reader)
	})
	engage := []mcbuilder.WatchesOption{mcbuilder.WithEngageWithLocalCluster(false), mcbuilder.WithEngageWithProviderClusters(true)}
	return mcbuilder.TypedControllerManagedBy[OfferingRequest](mgr).
		Named("fleet-synthetic-offering-status").
		Watches(&fleetv1.MachineClass{}, consumerEvents, engage...).
		Watches(&fleetv1.MachineProfile{}, consumerEvents, engage...).
		Watches(&corev1.Namespace{}, consumerEvents, append(engage, mcbuilder.WithPredicates(namespaceReplay))...).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&providerv1.MachineOffering{}), providerEvents)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineProfile{}), providerEvents)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineCapacity{}), providerEvents, reservationChange)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineAllocation{}), providerEvents, holdingChange)).
		Complete(verifiedPublication(options, OfferingStatus{Projects: projects, Provider: reader, ProviderProject: providerProject}))
}

func offeringEvents(fn func(context.Context, client.Object) []OfferingRequest) handler.TypedEventHandler[client.Object, OfferingRequest] {
	enqueue := func(ctx context.Context, object client.Object, queue workqueue.TypedRateLimitingInterface[OfferingRequest]) {
		for _, request := range fn(ctx, object) {
			queue.Add(request)
		}
	}
	return handler.TypedFuncs[client.Object, OfferingRequest]{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[OfferingRequest]) {
			enqueue(ctx, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[OfferingRequest]) {
			enqueue(ctx, e.ObjectNew, q)
		},
		DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[OfferingRequest]) {
			enqueue(ctx, e.Object, q)
		},
		GenericFunc: func(ctx context.Context, e event.TypedGenericEvent[client.Object], q workqueue.TypedRateLimitingInterface[OfferingRequest]) {
			enqueue(ctx, e.Object, q)
		},
	}
}

// OfferingStatus reports, for a reserved-only offering, the projects it is
// granted to through reservations and whether each one's catalog holds it.
// An ordinary offering reports none. It never changes what is granted.
type OfferingStatus struct {
	Projects        ProjectLookup
	Provider        client.Client
	ProviderProject controller.ProjectIdentity
}

func (r OfferingStatus) Reconcile(ctx context.Context, request OfferingRequest) (reconcile.Result, error) {
	if r.Projects == nil || r.Provider == nil || !r.ProviderProject.Valid() {
		return reconcile.Result{}, manager.ErrEventWiringUnavailable
	}
	if request.Fanout {
		var offerings providerv1.MachineOfferingList
		if err := r.Provider.List(ctx, &offerings); err != nil {
			return reconcile.Result{}, err
		}
		var failed error
		for index := range offerings.Items {
			if offerings.Items[index].Spec.Capacity.ReservedOnly {
				_, err := r.Reconcile(ctx, OfferingRequest{ClusterName: request.ClusterName, Name: offerings.Items[index].Name})
				failed = errors.Join(failed, err)
			}
		}
		return reconcile.Result{}, failed
	}
	offered := &providerv1.MachineOffering{}
	if err := r.Provider.Get(ctx, client.ObjectKey{Name: request.Name}, offered); apierrors.IsNotFound(err) {
		return reconcile.Result{}, nil
	} else if err != nil {
		return reconcile.Result{}, err
	}
	status, err := r.evaluate(ctx, offered)
	if status == nil {
		return reconcile.Result{}, err
	}
	if reflect.DeepEqual(offered.Status, *status) {
		return reconcile.Result{}, err
	}
	offered.Status = *status
	return reconcile.Result{}, errors.Join(err, r.Provider.Status().Update(ctx, offered))
}

// evaluate lists the offering's reservation grants. A project that is not
// engaged, or is the provider, cannot hold the offering's class. When the
// reservations themselves cannot be read nothing is written, and the
// request is retried.
func (r OfferingStatus) evaluate(ctx context.Context, offered *providerv1.MachineOffering) (*providerv1.MachineOfferingStatus, error) {
	status := providerv1.MachineOfferingStatus{ObservedGeneration: offered.Generation}
	projects, err := offering.Reservations(ctx, r.Provider, offered, func(project string) types.UID {
		if runtime := r.Projects.Get(multicluster.ClusterName(project)); runtime != nil {
			return runtime.Binding.Project.UID
		}
		return ""
	})
	if err != nil {
		return nil, err
	}
	implied := offering.Implied(offered)
	if len(projects) > maxReservationGrants {
		projects = projects[:maxReservationGrants]
	}
	var retry error
	for _, project := range projects {
		grant := providerv1.ReservationGrant{Project: project, Published: metav1.ConditionFalse, Reason: reasonNotEngaged}
		runtime := r.Projects.Get(multicluster.ClusterName(project))
		if runtime != nil && !isProvider(r.ProviderProject, runtime.Binding.ClusterName, runtime.Binding.Project) {
			result, err := delivered(ctx, r.Provider, r.ProviderProject, runtime, offered, implied)
			switch {
			case err != nil:
				retry = errors.Join(retry, err)
				grant.Published, grant.Reason = metav1.ConditionUnknown, reasonDeliveryUnknown
			case result == deliveryConflict:
				grant.Reason = reasonPublicationConflict
			case result == deliveryPending:
				grant.Reason = reasonPublicationPending
			default:
				grant.Published, grant.Reason = metav1.ConditionTrue, reasonPublished
			}
		}
		status.Reservations = append(status.Reservations, grant)
	}
	return &status, retry
}
