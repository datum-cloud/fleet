package allocation

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestTheSettingWaitDoublesOnlyForConsecutiveFailures reads a setting whose
// early attempts failed and then succeeded. A later failure is the first
// since that success, so it waits one minute and not the doubled wait the
// older failures would give.
func TestTheSettingWaitDoublesOnlyForConsecutiveFailures(t *testing.T) {
	start := time.Unix(1700000000, 0)
	attempt := func(minute int, phase ops.Phase) *ops.DevicePowerOperation {
		operation := &ops.DevicePowerOperation{Spec: ops.DevicePowerOperationSpec{Action: ops.PowerOn, MachineGeneration: 4}}
		operation.Status.Phase = phase
		if phase != ops.PhaseSucceeded {
			operation.Status.Reason = "PowerNotObserved"
		}
		operation.Status.FinishedAt = &metav1.Time{Time: start.Add(time.Duration(minute) * time.Minute)}
		return operation
	}
	if SettingRetry("PowerNotObserved") != RetryAfterWait {
		t.Fatal("the reason used here must wait")
	}
	failed := []*ops.DevicePowerOperation{attempt(0, ops.PhaseFailed), attempt(2, ops.PhaseFailed), attempt(6, ops.PhaseFailed)}
	if got, want := retryAt(failed, 4, ops.PowerOn, failed[2]), start.Add(6*time.Minute+4*time.Minute); !got.Equal(want) {
		t.Fatalf("after three failures = %v, want %v", got, want)
	}
	later := append(failed, attempt(20, ops.PhaseSucceeded), attempt(900, ops.PhaseFailed))
	if got, want := retryAt(later, 4, ops.PowerOn, later[4]), start.Add(901*time.Minute); !got.Equal(want) {
		t.Fatalf("the first failure after a success = %v, want %v", got, want)
	}
	again := append(later, attempt(905, ops.PhaseFailed))
	if got, want := retryAt(again, 4, ops.PowerOn, again[5]), start.Add(907*time.Minute); !got.Equal(want) {
		t.Fatalf("the second failure after a success = %v, want %v", got, want)
	}
}
