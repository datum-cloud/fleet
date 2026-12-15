package manager

import (
	"context"
	"time"

	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
)

type Handlers struct {
	Machine               Handler
	Installation          Handler
	MachineProjector      Handler
	InstallationProjector Handler
	// Session serves MachineManagementSessions. Nil leaves them inert.
	Session Handler
}

// SetupOptions configures the manager's controllers. Projects are not part of
// the options: they arrive through discovery, one ProjectRuntime each.
type SetupOptions struct {
	// HandlersFor builds each engaged project's handlers. Projects with no
	// production or synthetic integration get blocked lifecycle handlers and
	// the requested-hardware projector.
	HandlersFor HandlerFactory
	// ProviderProject, ProviderCluster, and ProviderVerifier configure the
	// synthetic cross-project staging provider. Provider events wake the
	// Machines of every engaged consumer project except the provider's own.
	ProviderProject  controller.ProjectIdentity
	ProviderCluster  ctrlcluster.Cluster
	ProviderVerifier ProjectVerifier
}

// ProjectCacheOptions returns the mandatory event-only routed-project cache
// configuration. A nil SyncPeriod would silently enable controller-runtime's
// ten-hour resync.
func ProjectCacheOptions() cache.Options {
	zero := time.Duration(0)
	return cache.Options{SyncPeriod: &zero}
}

// NewProjects returns the engaged-project registry. resolve turns a cluster
// name into its Milo project identity; verifierFor returns the per-project
// verifier run before every reconcile. Pass its Aware method to
// projectdiscovery.NewManager, then call Setup.
func NewProjects(resolve ProjectResolver, verifierFor func(controller.ProjectIdentity) ProjectVerifier) *Projects {
	return newProjects(resolve, verifierFor, func(ProjectBinding, client.Reader, ProjectVerifier) (*ProjectRuntime, error) {
		return nil, ErrEventWiringUnavailable
	})
}

// Aware binds the registry to the multicluster manager and returns it as the
// Aware that discovery engages through.
func (p *Projects) Aware(mgr mcmanager.Manager) multicluster.Aware {
	p.bindAware(mgr)
	return p
}

var providerClustersOnly = []mcbuilder.EngageOptions{mcbuilder.WithEngageWithLocalCluster(false), mcbuilder.WithEngageWithProviderClusters(true)}

// Setup wires every Fleet controller over the engaged projects. Each request
// carries its cluster name and is reconciled only through that project's
// runtime, with that project's identity, client, and verifier.
func Setup(ctx context.Context, mgr mcmanager.Manager, projects *Projects, options SetupOptions) error {
	if mgr == nil || projects == nil || projects.resolve == nil || projects.verifierFor == nil || options.HandlersFor == nil {
		return ErrEventWiringUnavailable
	}
	if err := RegisterProjectIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}
	local := mgr.GetLocalManager()
	if options.ProviderCluster != nil {
		// The provider may be engaged as an ordinary consumer; it is never
		// served as one.
		if !options.ProviderProject.Valid() || options.ProviderVerifier == nil {
			return ErrEventWiringUnavailable
		}
		if err := local.Add(options.ProviderCluster); err != nil {
			return err
		}
	}
	projects.mu.Lock()
	projects.build = func(binding ProjectBinding, reader client.Reader, verifier ProjectVerifier) (*ProjectRuntime, error) {
		if reader == nil || verifier == nil || binding.Client == nil {
			return nil, ErrEventWiringUnavailable
		}
		// A project may be both the synthetic provider and a metal consumer.
		// It engages like any other consumer, but HandlersFor gives it
		// blocked lifecycle handlers and the projector: the staging handler
		// serves every engaged consumer except the provider. Its engaged
		// runtime only maps its own Machines, and its blocked handlers never
		// write MachineCapacity status.
		handlers, err := options.HandlersFor(binding)
		if err != nil {
			return nil, err
		}
		if handlers.Machine == nil || handlers.Installation == nil || handlers.MachineProjector == nil || handlers.InstallationProjector == nil {
			return nil, ErrEventWiringUnavailable
		}
		session := handlers.Session
		if session == nil {
			session = BlockedHandler
		}
		return &ProjectRuntime{
			Binding:      binding,
			Reader:       reader,
			Verifier:     verifier,
			Mappers:      Mappers{Reader: reader, Project: binding.Project, ClusterName: binding.ClusterName},
			Machine:      NewLifecycleOwner(handlers.Machine, handlers.MachineProjector),
			Installation: NewLifecycleOwner(handlers.Installation, handlers.InstallationProjector),
			Session:      NewLifecycleOwner(session, BlockedHandler),
		}, nil
	}
	projects.mu.Unlock()

	machineOwner := func(r *ProjectRuntime) *LifecycleOwner { return r.Machine }
	installationOwner := func(r *ProjectRuntime) *LifecycleOwner { return r.Installation }
	sessionOwner := func(r *ProjectRuntime) *LifecycleOwner { return r.Session }

	claim := mcbuilder.TypedControllerManagedBy[ProjectRequest](mgr).
		Named("fleet-machine-events").
		Watches(&fleetv1.Machine{}, projectHandler(projects, func(m Mappers) func(context.Context, client.Object) []ProjectRequest { return m.RequestFor }), watchOptions(PrimaryPredicate())...)
	if err := claim.Complete(ClusterProjectReconciler{Projects: projects, Owner: machineOwner}); err != nil {
		return err
	}
	claimRoutes := mcbuilder.TypedControllerManagedBy[RouteRequest](mgr).
		Named("fleet-machine-routes").
		Watches(&fleetv1.MachineClass{}, routeHandler(projects, RouteClass), watchOptions(DependencyPredicate())...).
		Watches(&fleetv1.MachineProfile{}, routeHandler(projects, RouteProfile), watchOptions(DependencyPredicate())...).
		Watches(&fleetv1.Installation{}, routeHandler(projects, RouteInstallation), watchOptions(PrimaryPredicate())...).
		Watches(&networkingv1.Network{}, routeHandler(projects, RouteNetwork), watchOptions(DependencyPredicate())...).
		Watches(&networkingv1.NetworkInterfaceClaim{}, routeHandler(projects, RouteInterfaceClaim), watchOptions(DependencyPredicate())...).
		Watches(&quotav1alpha1.ResourceClaim{}, routeHandler(projects, RouteQuota), watchOptions(DependencyPredicate())...).
		Watches(&locationsv1alpha1.Location{}, routeHandler(projects, RouteLocation), watchOptions(DependencyPredicate())...).
		Watches(&servicesv1alpha1.ServiceAvailability{}, routeHandler(projects, RouteAvailability), watchOptions(DependencyPredicate())...)
	if err := claimRoutes.Complete(ClusterRouteReconciler{Projects: projects, Owner: machineOwner}); err != nil {
		return err
	}
	if options.ProviderCluster != nil {
		providerEvents := mcbuilder.TypedControllerManagedBy[ProviderEventRequest](mgr).
			Named("fleet-provider-machinecapacity-events").
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&fleetv1.MachineCapacity{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate())).
			// Custody, allocation and Device changes wake the consumer's
			// Machines, so the power projector reports a finished operation
			// or a discovered power change without a Machine event.
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&ops.DeviceCustody{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate())).
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&fleetv1.MachineAllocation{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate())).
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&inventory.Device{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate())).
			// An installation's phase and result wake the consumer's
			// Installation that asked for it.
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&ops.DeviceInstallation{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate())).
			// A management session's phase, connection and result wake the
			// customer's session that asked for it.
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&ops.DeviceManagementSession{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate())).
			// An offering or assignment change can grant or withdraw a
			// pending Machine's access.
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&providerv1.MachineOffering{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate())).
			WatchesRawSource(source.TypedKind(options.ProviderCluster.GetCache(), client.Object(&providerv1.MachineOfferingAssignment{}), typedProviderEventMap(options.ProviderProject), DependencyPredicate()))
		if err := providerEvents.Complete(ClusterProviderEventReconciler{Projects: projects, Provider: options.ProviderProject, ProviderVerifier: options.ProviderVerifier}); err != nil {
			return err
		}
	}
	installation := mcbuilder.TypedControllerManagedBy[ProjectRequest](mgr).
		Named("fleet-installation-events").
		Watches(&fleetv1.Installation{}, projectHandler(projects, func(m Mappers) func(context.Context, client.Object) []ProjectRequest { return m.RequestFor }), watchOptions(PrimaryPredicate())...)
	if err := installation.Complete(ClusterProjectReconciler{Projects: projects, Owner: installationOwner}); err != nil {
		return err
	}
	sessions := mcbuilder.TypedControllerManagedBy[ProjectRequest](mgr).
		Named("fleet-session-events").
		Watches(&fleetv1.MachineManagementSession{}, projectHandler(projects, func(m Mappers) func(context.Context, client.Object) []ProjectRequest { return m.RequestFor }), watchOptions(PrimaryPredicate())...)
	if err := sessions.Complete(ClusterProjectReconciler{Projects: projects, Owner: sessionOwner}); err != nil {
		return err
	}
	installationRoutes := mcbuilder.TypedControllerManagedBy[RouteRequest](mgr).
		Named("fleet-installation-routes").
		Watches(&fleetv1.Machine{}, routeHandler(projects, RouteMachine), watchOptions(PrimaryPredicate())...).
		Watches(&fleetv1.MachineImage{}, routeHandler(projects, RouteImage), watchOptions(DependencyPredicate())...).
		Watches(&fleetv1.Installation{}, routeHandler(projects, RoutePredecessor), watchOptions(DependencyPredicate())...)
	return installationRoutes.Complete(ClusterRouteReconciler{Projects: projects, Owner: installationOwner})
}

func watchOptions(predicates ...predicate.Predicate) []mcbuilder.WatchesOption {
	options := []mcbuilder.WatchesOption{mcbuilder.WithPredicates(predicates...)}
	for _, engage := range providerClustersOnly {
		options = append(options, engage)
	}
	return options
}

// projectHandler maps an object in one engaged project through that
// project's mappers. A project that is no longer engaged maps to nothing.
func projectHandler(projects *Projects, mapper func(Mappers) func(context.Context, client.Object) []ProjectRequest) mchandler.TypedEventHandlerFunc[client.Object, ProjectRequest] {
	return func(name multicluster.ClusterName, _ ctrlcluster.Cluster) handler.TypedEventHandler[client.Object, ProjectRequest] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []ProjectRequest {
			runtime := projects.Get(name)
			if runtime == nil {
				return nil
			}
			return mapper(runtime.Mappers)(ctx, object)
		})
	}
}

func routeHandler(projects *Projects, kind RouteKind) mchandler.TypedEventHandlerFunc[client.Object, RouteRequest] {
	return func(name multicluster.ClusterName, _ ctrlcluster.Cluster) handler.TypedEventHandler[client.Object, RouteRequest] {
		return typedRouteMap(func(ctx context.Context, object client.Object) []RouteRequest {
			runtime := projects.Get(name)
			if runtime == nil {
				return nil
			}
			return runtime.Mappers.Route(kind)(ctx, object)
		})
	}
}

func typedRouteMap(fn func(context.Context, client.Object) []RouteRequest) handler.TypedEventHandler[client.Object, RouteRequest] {
	mapObject := func(ctx context.Context, object client.Object, deleted bool) []RouteRequest {
		requests := fn(ctx, object)
		for index := range requests {
			requests[index].Deleted = deleted
		}
		return requests
	}
	enqueue := func(requests []RouteRequest, queue workqueue.TypedRateLimitingInterface[RouteRequest]) {
		for _, request := range requests {
			queue.Add(request)
		}
	}
	return handler.TypedFuncs[client.Object, RouteRequest]{
		CreateFunc: func(ctx context.Context, event event.TypedCreateEvent[client.Object], queue workqueue.TypedRateLimitingInterface[RouteRequest]) {
			enqueue(mapObject(ctx, event.Object, false), queue)
		},
		UpdateFunc: func(ctx context.Context, event event.TypedUpdateEvent[client.Object], queue workqueue.TypedRateLimitingInterface[RouteRequest]) {
			unique := make(map[RouteRequest]struct{})
			for _, request := range append(mapObject(ctx, event.ObjectOld, false), mapObject(ctx, event.ObjectNew, false)...) {
				unique[request] = struct{}{}
			}
			for request := range unique {
				queue.Add(request)
			}
		},
		DeleteFunc: func(ctx context.Context, event event.TypedDeleteEvent[client.Object], queue workqueue.TypedRateLimitingInterface[RouteRequest]) {
			enqueue(mapObject(ctx, event.Object, true), queue)
		},
		GenericFunc: func(ctx context.Context, event event.TypedGenericEvent[client.Object], queue workqueue.TypedRateLimitingInterface[RouteRequest]) {
			enqueue(mapObject(ctx, event.Object, false), queue)
		},
	}
}
