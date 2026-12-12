package uuidcompletion

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/registration"
)

const (
	cacheSyncPatience = 10 * 365 * 24 * time.Hour
	mismatchInterval  = time.Minute
)

func Setup(mgr manager.Manager, project *rest.Config) error {
	return setup(mgr, project, settleTime)
}

func setup(mgr manager.Manager, project *rest.Config, settle time.Duration) error {
	if err := registerMetrics(); err != nil {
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
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return countMismatches(ctx, devices.GetCache()) })); err != nil {
		return err
	}
	incomplete := predicate.NewTypedPredicateFuncs(func(device *inventory.Device) bool { return device.Spec.Identity.SystemUUID == "" })
	return ctrl.NewControllerManagedBy(mgr).
		Named("device-uuid-completer").
		WatchesRawSource(source.Kind(devices.GetCache(), &inventory.Device{}, &handler.TypedEnqueueRequestForObject[*inventory.Device]{}, incomplete)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1, CacheSyncTimeout: cacheSyncPatience}).
		Complete(NewCompleter(direct, settle))
}

func countMismatches(ctx context.Context, devices client.Reader) error {
	ticker := time.NewTicker(mismatchInterval)
	defer ticker.Stop()
	for {
		var list inventory.DeviceList
		if err := devices.List(ctx, &list); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.FromContext(ctx).Error(err, "count Devices with a system UUID mismatch")
		} else {
			mismatches.Set(float64(mismatched(list.Items)))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func mismatched(devices []inventory.Device) int {
	count := 0
	for _, device := range devices {
		condition := meta.FindStatusCondition(device.Status.Conditions, inventory.ConditionIdentityMatched)
		if condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == bmcdiscovery.ReasonSystemUUIDMismatch {
			count++
		}
	}
	return count
}
