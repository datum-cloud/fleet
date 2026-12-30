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
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcsource "sigs.k8s.io/multicluster-runtime/pkg/source"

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
	// ReleaseCluster is the release controller's cache of the provider
	// project. Its DeviceWipes wake the consumer's Machines, so a deleted
	// Machine shows its release wipe's progress, which changes nothing
	// else. Nil watches no wipes.
	ReleaseCluster ctrlcluster.Cluster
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
	machineWakes, installationWakes := &wakes{}, &wakes{}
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
		installation := NewLifecycleOwner(handlers.Installation, handlers.InstallationProjector)
		installation.wake = installationWakes.after
		machine := NewLifecycleOwner(handlers.Machine, handlers.MachineProjector)
		machine.wake = machineWakes.after
		return &ProjectRuntime{
			Binding:      binding,
			Reader:       reader,
			Verifier:     verifier,
			Mappers:      Mappers{Reader: reader, Project: binding.Project, ClusterName: binding.ClusterName},
			Machine:      machine,
			Installation: installation,
			Session:      NewLifecycleOwner(session, BlockedHandler),
		}, nil
	}
	projects.mu.Unlock()

	machineOwner := func(r *ProjectRuntime) *LifecycleOwner { return r.Machine }
	installationOwner := func(r *ProjectRuntime) *LifecycleOwner { return r.Installation }
	sessionOwner := func(r *ProjectRuntime) *LifecycleOwner { return r.Session }

	requestFor := projectHandler(projects, func(m Mappers) func(context.Context, client.Object) []ProjectRequest { return m.RequestFor })
	route := func(object client.Object, kind RouteKind, when predicate.Predicate) mcsource.TypedSource[client.Object, RouteRequest] {
		return watchProjects(object, routeHandler(projects, kind), when)
	}
	machines, err := addController(mgr, "fleet-machine-events", ClusterProjectReconciler{Projects: projects, Owner: machineOwner},
		watchProjects(&fleetv1.Machine{}, requestFor, PrimaryPredicate()))
	if err != nil {
		return err
	}
	if err := machines.Watch(source.TypedFunc[ProjectRequest](machineWakes.start)); err != nil {
		return err
	}
	var machineSources []mcsource.TypedSource[client.Object, RouteRequest]
	for _, watched := range machineRoutes() {
		machineSources = append(machineSources, route(watched.object, watched.kind, watched.when))
	}
	if _, err := addController(mgr, "fleet-machine-routes", ClusterRouteReconciler{Projects: projects, Owner: machineOwner}, machineSources...); err != nil {
		return err
	}
	if options.ProviderCluster != nil {
		events, err := addController[ProviderEventRequest](mgr, "fleet-provider-machinecapacity-events", ClusterProviderEventReconciler{Projects: projects, Provider: options.ProviderProject, ProviderVerifier: options.ProviderVerifier})
		if err != nil {
			return err
		}
		for _, object := range []client.Object{
			&fleetv1.MachineCapacity{},
			// Custody, allocation and Device changes wake the consumer's
			// Machines, so the power projector reports a finished operation
			// or a discovered power change without a Machine event.
			&ops.DeviceCustody{}, &fleetv1.MachineAllocation{}, &inventory.Device{},
			// An installation's phase and result wake the consumer's
			// Installation that asked for it.
			&ops.DeviceInstallation{},
			// A power operation that waits or is refused changes only its
			// own status, which the Machine's power request reports.
			&ops.DevicePowerOperation{},
			// A management session's phase, connection and result wake the
			// customer's session that asked for it.
			&ops.DeviceManagementSession{},
			// An offering or assignment change can grant or withdraw a
			// pending Machine's access.
			&providerv1.MachineOffering{}, &providerv1.MachineOfferingAssignment{},
		} {
			if err := events.Watch(watchProvider(options, object)); err != nil {
				return err
			}
		}
		if options.ReleaseCluster != nil {
			if err := events.Watch(watchProviderIn(options, options.ReleaseCluster, &ops.DeviceWipe{})); err != nil {
				return err
			}
		}
	}
	installations, err := addController(mgr, "fleet-installation-events", ClusterProjectReconciler{Projects: projects, Owner: installationOwner},
		watchProjects(&fleetv1.Installation{}, requestFor, PrimaryPredicate()))
	if err != nil {
		return err
	}
	if err := installations.Watch(source.TypedFunc[ProjectRequest](installationWakes.start)); err != nil {
		return err
	}
	if _, err := addController(mgr, "fleet-session-events", ClusterProjectReconciler{Projects: projects, Owner: sessionOwner},
		watchProjects(&fleetv1.MachineManagementSession{}, requestFor, PrimaryPredicate())); err != nil {
		return err
	}
	_, err = addController(mgr, "fleet-installation-routes", ClusterRouteReconciler{Projects: projects, Owner: installationOwner},
		route(&fleetv1.Machine{}, RouteMachine, PrimaryPredicate()),
		route(&fleetv1.MachineImage{}, RouteImage, DependencyPredicate()),
		route(&fleetv1.Installation{}, RoutePredecessor, DependencyPredicate()))
	return err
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

// machineRoute is a dependency that wakes the Machines it routes to, with the
// changes that do.
type machineRoute struct {
	object client.Object
	kind   RouteKind
	when   predicate.Predicate
}

// machineRoutes are the dependencies the Machine controller watches.
func machineRoutes() []machineRoute {
	return []machineRoute{
		{&fleetv1.MachineClass{}, RouteClass, DependencyPredicate()},
		{&fleetv1.MachineProfile{}, RouteProfile, DependencyPredicate()},
		{&fleetv1.Installation{}, RouteInstallation, PrimaryPredicate()},
		// An install's result moves the Machine's OS status.
		{&fleetv1.Installation{}, RouteInstallationMachine, InstallationResultPredicate()},
		{&networkingv1.Network{}, RouteNetwork, DependencyPredicate()},
		{&networkingv1.NetworkInterfaceClaim{}, RouteInterfaceClaim, DependencyPredicate()},
		{&quotav1alpha1.ResourceClaim{}, RouteQuota, DependencyPredicate()},
		{&locationsv1alpha1.Location{}, RouteLocation, DependencyPredicate()},
		{&servicesv1alpha1.ServiceAvailability{}, RouteAvailability, DependencyPredicate()},
	}
}
