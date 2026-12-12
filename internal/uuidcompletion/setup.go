package uuidcompletion

import (
	"context"
	"errors"
	"time"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/registration"
)

const (
	cacheSyncPatience = 10 * 365 * 24 * time.Hour
	syncInterval      = 30 * time.Second
)

func Setup(mgr manager.Manager, project *rest.Config, adjust ...func(*Completer)) error {
	if err := RegisterMetrics(); err != nil {
		return err
	}
	bounded := rest.CopyConfig(project)
	bounded.Timeout = requestTimeout
	direct, err := client.New(bounded, client.Options{Scheme: mgr.GetScheme()})
	if err != nil {
		return err
	}
	devices, err := cluster.New(project, func(options *cluster.Options) {
		options.Scheme = mgr.GetScheme()
		options.Cache = cache.Options{DefaultNamespaces: map[string]cache.Config{registration.InventoryNamespace: {}}, DefaultTransform: cache.TransformStripManagedFields()}
	})
	if err != nil {
		return err
	}
	if err := mgr.Add(devices); err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return recordSyncs(ctx, devices.GetCache(), direct) })); err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		return countMismatches(ctx, devices.GetCache(), metrics.Registry, mismatchInterval)
	})); err != nil {
		return err
	}
	completer := NewCompleter(direct)
	for _, change := range adjust {
		change(completer)
	}
	incomplete := predicate.NewTypedPredicateFuncs(func(device *inventory.Device) bool { return device.Spec.Identity.SystemUUID == "" })
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("device-uuid-completer").
		WatchesRawSource(source.Kind(devices.GetCache(), &inventory.Device{}, &handler.TypedEnqueueRequestForObject[*inventory.Device]{}, incomplete)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1, CacheSyncTimeout: cacheSyncPatience}).
		Complete(completer); err != nil {
		return err
	}
	configured.Set(1)
	return nil
}

func recordSyncs(ctx context.Context, watched cache.Cache, direct client.Reader) error {
	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()
	for {
		if err := reach(ctx, watched, direct); err == nil {
			lastSync.SetToCurrentTime()
		} else if ctx.Err() == nil {
			log.FromContext(ctx).Info("the UUID completer cannot read Devices", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func reach(ctx context.Context, watched cache.Cache, direct client.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	informer, err := watched.GetInformer(ctx, &inventory.Device{})
	if err != nil {
		return err
	}
	if !informer.HasSynced() {
		return errors.New("the Device watch has not synced")
	}
	return direct.List(ctx, &inventory.DeviceList{}, client.InNamespace(registration.InventoryNamespace), client.Limit(1))
}
