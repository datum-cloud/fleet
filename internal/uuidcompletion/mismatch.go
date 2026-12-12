package uuidcompletion

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
)

const mismatchInterval = time.Minute

func newMismatchGauge() prometheus.Gauge {
	return prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_device_system_uuid_mismatch",
		Help: "Devices, Retired ones aside, whose BMC reports no System with the recorded system UUID, as of the last count. Absent until the first count.",
	})
}

func countMismatches(ctx context.Context, devices client.Reader, registry prometheus.Registerer, interval time.Duration) error {
	gauge := newMismatchGauge()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		var list inventory.DeviceList
		if err := devices.List(ctx, &list); err == nil {
			gauge.Set(float64(mismatched(list.Items)))
			var registered prometheus.AlreadyRegisteredError
			if err := registry.Register(gauge); err != nil && !errors.As(err, &registered) {
				return err
			}
		} else if ctx.Err() == nil {
			log.FromContext(ctx).Info("cannot count Devices with a system UUID mismatch", "error", err.Error())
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
	for index := range devices {
		device := &devices[index]
		if inventory.LifecycleOf(device) == inventory.DeviceRetired {
			continue
		}
		condition := meta.FindStatusCondition(device.Status.Conditions, inventory.ConditionIdentityMatched)
		if condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == bmcdiscovery.ReasonSystemUUIDMismatch {
			count++
		}
	}
	return count
}
