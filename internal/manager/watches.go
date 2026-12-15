package manager

import (
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mccontroller "sigs.k8s.io/multicluster-runtime/pkg/controller"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
	mcsource "sigs.k8s.io/multicluster-runtime/pkg/source"
)

// A release can add a kind whose definition is installed only after this
// manager is ready. Both sources below are controller-runtime's own, which
// logs a kind its API server does not serve and tries it again until the
// kind is installed. multicluster-runtime's source fails on one instead, and
// that failure stops the manager or the project's engagement.

// watchProvider watches a kind of the provider project. Hiding the source's
// WaitForSync keeps a kind that is not installed from failing the controller
// when its cache sync times out; reads still wait for their own cache.
func watchProvider(options SetupOptions, object client.Object) source.TypedSource[ProviderEventRequest] {
	return source.TypedFunc[ProviderEventRequest](source.TypedKind(options.ProviderCluster.GetCache(), object, typedProviderEventMap(options.ProviderProject), DependencyPredicate()).Start)
}

type projectKind[request mcreconcile.ClusterAware[request]] struct {
	object     client.Object
	handler    mchandler.TypedEventHandlerFunc[client.Object, request]
	predicates []predicate.Predicate
}

// watchProjects watches a kind in every engaged project.
func watchProjects[request mcreconcile.ClusterAware[request]](object client.Object, handler mchandler.TypedEventHandlerFunc[client.Object, request], predicates ...predicate.Predicate) mcsource.TypedSource[client.Object, request] {
	return projectKind[request]{object: object, handler: handler, predicates: predicates}
}

func (k projectKind[request]) ForCluster(name multicluster.ClusterName, cl ctrlcluster.Cluster) (source.TypedSource[request], bool, error) {
	return source.TypedKind(cl.GetCache(), k.object, k.handler(name, cl), k.predicates...), true, nil
}

// addController registers a controller over the engaged projects. The
// multicluster builder takes no source of ours for those projects.
func addController[request mcreconcile.ClusterAware[request]](mgr mcmanager.Manager, name string, reconciler reconcile.TypedReconciler[request], watches ...mcsource.TypedSource[client.Object, request]) (mccontroller.TypedController[request], error) {
	c, err := mccontroller.NewTyped(name, mgr, ctrlcontroller.TypedOptions[request]{Reconciler: mcreconcile.NewClusterNotFoundWrapper(reconciler), Logger: mgr.GetLogger()})
	if err != nil {
		return nil, err
	}
	for _, watch := range watches {
		if err := c.MultiClusterWatch(watch); err != nil {
			return nil, err
		}
	}
	return c, nil
}
