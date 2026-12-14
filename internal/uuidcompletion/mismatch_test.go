package uuidcompletion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
)

func TestMismatchedCountsOnlySystemUUIDMismatch(t *testing.T) {
	with := func(status metav1.ConditionStatus, reason string) inventory.Device {
		return inventory.Device{Status: inventory.DeviceStatus{Conditions: []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: status, Reason: reason}}}}
	}
	retired, leaving := with(metav1.ConditionFalse, bmcdiscovery.ReasonSystemUUIDMismatch), with(metav1.ConditionFalse, bmcdiscovery.ReasonSystemUUIDMismatch)
	retired.Spec.Lifecycle, leaving.Spec.Lifecycle = inventory.DeviceRetired, inventory.DeviceDecommissioning
	if got := mismatched([]inventory.Device{{}, retired, leaving, with(metav1.ConditionTrue, "Matched"), with(metav1.ConditionFalse, "SerialMismatch"), with(metav1.ConditionFalse, bmcdiscovery.ReasonSystemUUIDMismatch)}); got != 2 {
		t.Fatalf("counted %d", got)
	}
}

func TestMismatchIsAbsentUntilTheFirstCount(t *testing.T) {
	device := observed("serial")
	device.Status.Conditions[2].Status, device.Status.Conditions[2].Reason = metav1.ConditionFalse, bmcdiscovery.ReasonSystemUUIDMismatch
	registry := prometheus.NewRegistry()
	exported := func() []float64 {
		families, err := registry.Gather()
		must(t, err)
		var values []float64
		for _, family := range families {
			values = append(values, family.GetMetric()[0].GetGauge().GetValue())
		}
		return values
	}
	lists := make(chan []float64)
	healthy := false
	reader := interceptor.NewClient(fakePlane(t, device), interceptor.Funcs{List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
		lists <- exported()
		if !healthy {
			healthy = true
			return errors.New("unreachable")
		}
		return api.List(ctx, list, options...)
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- countMismatches(ctx, reader, registry, time.Millisecond) }()
	for step, want := range [][]float64{nil, nil, {1}} {
		if got := <-lists; len(got) != len(want) || (len(want) == 1 && got[0] != want[0]) {
			t.Fatalf("list %d: exported %v, want %v", step, got, want)
		}
	}
	cancel()
	for {
		select {
		case <-lists:
		case err := <-done:
			must(t, err)
			return
		}
	}
}
