package delivery

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

type reportingSite struct {
	Site
	reports []custody.SiteActivity
}

func (s *reportingSite) Reports(context.Context) ([]site.Stored, []custody.SiteActivity, error) {
	return nil, s.reports, nil
}

func TestADroppedStepReportIsCountedOnce(t *testing.T) {
	ctx := context.Background()
	c := &Courier{Namespace: "default", Coordinator: coordinator(t)}
	remote := &reportingSite{}
	// The Device is served by another site, so every report from this one is dropped.
	c.Sites = &Sites{Devices: map[string]string{"device-a": "other"}, Sites: map[string]Site{"cell": remote}}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	report := custody.SiteActivity{Device: "device-a", Operation: ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-1"}, Fence: 3, Step: ops.WipeStepErasing, StepStartedAt: at, ReportedAt: at, Series: at, Sequence: 1}
	remote.reports = []custody.SiteActivity{report}
	before := testutil.ToFloat64(droppedSteps)
	for range 3 {
		if err := c.collectSteps(ctx, "cell", remote.reports); err != nil {
			t.Fatal(err)
		}
	}
	if got := testutil.ToFloat64(droppedSteps) - before; got != 1 {
		t.Fatalf("dropped %v for one report sent three times, want 1", got)
	}
	remote.reports[0].Sequence = 2
	if err := c.collectSteps(ctx, "cell", remote.reports); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(droppedSteps) - before; got != 2 {
		t.Fatalf("dropped %v after a new report, want 2", got)
	}
	// A Device the site no longer reports is forgotten.
	remote.reports = nil
	if err := c.collectSteps(ctx, "cell", remote.reports); err != nil {
		t.Fatal(err)
	}
	if len(c.dropped) != 0 {
		t.Fatalf("dropped = %v, want none held", c.dropped)
	}
}
