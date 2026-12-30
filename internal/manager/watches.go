package manager

import (
	"context"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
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
// manager is ready. controller-runtime's source logs a kind its API server
// does not serve and tries it again until the kind is installed.
// multicluster-runtime's source fails on one, and that failure stops the
// manager or the project's engagement.

// watchProvider watches a kind of the provider project. Hiding the source's
// WaitForSync keeps a kind that is not installed from failing the controller
// when its cache sync times out; reads still wait for their own cache.
func watchProvider(options SetupOptions, object client.Object) source.TypedSource[ProviderEventRequest] {
	return watchProviderIn(options, options.ProviderCluster, object)
}

// watchProviderIn is watchProvider through another identity's cache of the
// provider project, such as the release controller's.
func watchProviderIn(options SetupOptions, cluster ctrlcluster.Cluster, object client.Object) source.TypedSource[ProviderEventRequest] {
	watch := source.TypedKind(cluster.GetCache(), object, typedProviderEventMap(options.ProviderProject), DependencyPredicate())
	return source.TypedFunc[ProviderEventRequest](func(ctx context.Context, queue workqueue.TypedRateLimitingInterface[ProviderEventRequest]) error {
		synced := unsynced.begin(ctx, sideProvider, options.ProviderProject.RouteName, object, cluster.GetScheme())
		if err := watch.Start(ctx, queue); err != nil {
			return err
		}
		go func() {
			if watch.WaitForSync(ctx) == nil {
				synced()
			}
		}()
		return nil
	})
}

type projectKind[request mcreconcile.ClusterAware[request]] struct {
	mcsource.TypedSource[client.Object, request]
	object client.Object
}

// watchProjects watches a kind in every engaged project.
func watchProjects[request mcreconcile.ClusterAware[request]](object client.Object, handler mchandler.TypedEventHandlerFunc[client.Object, request], predicates ...predicate.Predicate) mcsource.TypedSource[client.Object, request] {
	return projectKind[request]{TypedSource: mcsource.TypedKind(object, handler, predicates...), object: object}
}

// ForCluster starts multicluster-runtime's source, which detaches when the
// project leaves. Only where the project does not serve the kind does it
// first wait, on a controller-runtime source that enqueues nothing.
func (k projectKind[request]) ForCluster(name multicluster.ClusterName, cl ctrlcluster.Cluster) (source.TypedSource[request], bool, error) {
	watch, engage, err := k.TypedSource.ForCluster(name, cl)
	if err != nil {
		return nil, engage, err
	}
	return source.TypedFunc[request](func(ctx context.Context, queue workqueue.TypedRateLimitingInterface[request]) error {
		synced := unsynced.begin(ctx, sideProject, string(name), k.object, cl.GetScheme())
		err := watch.Start(ctx, queue)
		if err == nil {
			synced()
		}
		if !apiMeta.IsNoMatchError(err) {
			return err
		}
		installed := source.TypedKind(cl.GetCache(), k.object, handler.TypedFuncs[client.Object, request]{})
		if err := installed.Start(ctx, queue); err != nil {
			return err
		}
		go func() {
			if installed.WaitForSync(ctx) != nil {
				return
			}
			if err := watch.Start(ctx, queue); err == nil {
				synced()
			} else if ctx.Err() == nil {
				log.FromContext(ctx).Error(err, "a kind installed after the manager started is not watched", "project", name)
			}
		}()
		return nil
	}), engage, nil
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
