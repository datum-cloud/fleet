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
	mismatches = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_device_system_uuid_mismatch",
		Help: "Devices whose BMC reports no System with the recorded system UUID, as of the last count.",
	})
)

func init() {
	for _, reason := range []string{refusedEvidence, refusedRateLimit, refusedDuplicate, refusedDenied, refusedConflict, refusedUncertain} {
		refusals.WithLabelValues(reason)
	}
}

func registerMetrics() error {
	for _, collector := range []prometheus.Collector{completions, refusals, mismatches} {
		var registered prometheus.AlreadyRegisteredError
		if err := metrics.Registry.Register(collector); err != nil && !errors.As(err, &registered) {
			return err
		}
	}
	return nil
}
