package uuidcompletion

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	refusedEvidence  = "evidence"
	refusedRateLimit = "rate_limit"
	refusedDuplicate = "duplicate"
	refusedDenied    = "denied"
	refusedConflict  = "conflict"
	refusedUncertain = "uncertain"
)

var (
	completions = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "fleet_device_uuid_completions_total",
		Help: "Device system UUIDs the UUID completer wrote.",
	})
	refusals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fleet_device_uuid_completion_refusals_total",
		Help: "Evaluations of a Device without a system UUID that confirmed no write, by reason.",
	}, []string{"reason"})
	configured = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_device_uuid_completer_configured",
		Help: "1 when the UUID completer asked for is set up, 0 when it was left off because its kubeconfig could not be used.",
	})
	lastSync = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_device_uuid_completer_last_sync_timestamp_seconds",
		Help: "Unix time the leading UUID completer last had a synced watch and read Devices; 0 if it never has.",
	})
)

func init() {
	for _, reason := range []string{refusedEvidence, refusedRateLimit, refusedDuplicate, refusedDenied, refusedConflict, refusedUncertain} {
		refusals.WithLabelValues(reason)
	}
}

func RegisterMetrics() error {
	for _, collector := range []prometheus.Collector{completions, refusals, configured, lastSync} {
		var registered prometheus.AlreadyRegisteredError
		if err := metrics.Registry.Register(collector); err != nil && !errors.As(err, &registered) {
			return err
		}
	}
	return nil
}
