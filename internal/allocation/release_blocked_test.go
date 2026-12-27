package allocation

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestReleaseBlockedWaitsForADriveUntilTheGraceIsOver reads each kind of
// Cleaning condition.
func TestReleaseBlockedWaitsForADriveUntilTheGraceIsOver(t *testing.T) {
	now := time.Now()
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	a := &Allocator{Provider: fake.NewClientBuilder().WithScheme(scheme).Build(), Now: func() time.Time { return now }}
	for name, c := range map[string]struct {
		reason string
		age    time.Duration
		want   bool
	}{
		"no condition":                  {},
		"wipe failed":                   {custody.ReasonWipeFailed, 0, true},
		"no wipe method":                {custody.ReasonNoWipeMethod, 0, true},
		"custody lost":                  {custody.ReasonCustodyLost, 0, true},
		"drive missing in the grace":    {custody.ReasonDriveMissing, time.Minute, false},
		"drive uncovered in the grace":  {custody.ReasonDriveUncovered, time.Minute, false},
		"drive missing after the grace": {custody.ReasonDriveMissing, DefaultCleaningGrace, true},
	} {
		record := &fleetv1.MachineAllocation{}
		if c.reason != "" {
			record.Status.Conditions = []metav1.Condition{{Type: ConditionCleaning, Status: metav1.ConditionFalse, Reason: c.reason, LastTransitionTime: metav1.NewTime(now.Add(-c.age))}}
		}
		if got, err := a.ReleaseBlocked(context.Background(), record); err != nil || got != c.want {
			t.Errorf("%s: blocked = %v, %v, want %v", name, got, err, c.want)
		}
	}
}
