package delivery

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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
	report := custody.SiteActivity{Device: "device-a", Operation: ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-1"}, Fence: 3, Step: ops.StepErasing, StepStartedAt: at, ReportedAt: at, Series: at, Sequence: 1}
	remote.reports = []custody.SiteActivity{report}
	before := testutil.ToFloat64(droppedSteps.WithLabelValues("DeviceWipe"))
	for range 3 {
		if err := c.collectSteps(ctx, "cell", remote.reports); err != nil {
			t.Fatal(err)
		}
	}
	if got := testutil.ToFloat64(droppedSteps.WithLabelValues("DeviceWipe")) - before; got != 1 {
		t.Fatalf("dropped %v for one report sent three times, want 1", got)
	}
	remote.reports[0].Sequence = 2
	if err := c.collectSteps(ctx, "cell", remote.reports); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(droppedSteps.WithLabelValues("DeviceWipe")) - before; got != 2 {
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

// An operation that records no site leaves the coordinator nothing to check a
// report's site against, so only the courier keeps another site's report out.
func TestAStepReportFromAnotherSiteIsDroppedWhenTheOperationRecordsNoSite(t *testing.T) {
	ctx := context.Background()
	state := runningCustody("device-a")
	active := state.Spec.ActiveOperation
	active.OperationReference, active.Site = ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-1"}, ""
	wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "wipe-1"}, Status: ops.OperationStatus{Admission: &ops.OperationAdmission{Fence: active.Fence}, Phase: ops.PhaseDispatched}}
	c := &Courier{Namespace: "default", Coordinator: coordinator(t)}
	api := fake.NewClientBuilder().WithScheme(c.Coordinator.Client.Scheme()).WithObjects(state, wipe).WithStatusSubresource(wipe).Build()
	c.Coordinator.Client = api
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	remote := &reportingSite{reports: []custody.SiteActivity{{Device: "device-a", Operation: active.OperationReference, Fence: active.Fence, Step: ops.StepErasing, StepStartedAt: at, ReportedAt: at, Series: at, Sequence: 1}}}
	c.Sites = &Sites{Devices: map[string]string{"device-a": "other"}, Sites: map[string]Site{"cell": remote, "other": remote}}
	progress := func() *ops.OperationProgress {
		t.Helper()
		stored := &ops.DeviceWipe{}
		if err := api.Get(ctx, client.ObjectKeyFromObject(wipe), stored); err != nil {
			t.Fatal(err)
		}
		return stored.Status.Progress
	}

	if err := c.collectSteps(ctx, "cell", remote.reports); err != nil {
		t.Fatal(err)
	}
	if got := progress(); got != nil {
		t.Fatalf("progress = %+v from a site that does not serve the Device, want none", got)
	}
	// The same report from the site that serves the Device is accepted.
	if err := c.collectSteps(ctx, "other", remote.reports); err != nil {
		t.Fatal(err)
	}
	if got := progress(); got == nil || got.Step != ops.StepErasing {
		t.Fatalf("progress = %+v, want the report of the Device's site", got)
	}
}
