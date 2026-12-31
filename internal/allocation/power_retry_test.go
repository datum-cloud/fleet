package allocation

import (
	"math/rand/v2"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

var retryStart = time.Unix(1700000000, 0)

func retryMinute(minute int) time.Time {
	return retryStart.Add(time.Duration(minute) * time.Minute)
}

// retryAttempt is an attempt a reading asked for at one minute and that
// ended at another.
func retryAttempt(asked, ended int, phase ops.Phase, reason string) *ops.DevicePowerOperation {
	operation := &ops.DevicePowerOperation{Spec: ops.DevicePowerOperationSpec{Action: ops.PowerOn, MachineGeneration: 4, ReadingAt: &metav1.Time{Time: retryMinute(asked)}}}
	operation.Status.Phase, operation.Status.Reason = phase, reason
	operation.Status.FinishedAt = &metav1.Time{Time: retryMinute(ended)}
	return operation
}

func retryFailed(asked, ended int) *ops.DevicePowerOperation {
	return retryAttempt(asked, ended, ops.PhaseFailed, "PowerNotObserved")
}

func retrySucceeded(asked, ended int) *ops.DevicePowerOperation {
	return retryAttempt(asked, ended, ops.PhaseSucceeded, "")
}

func TestTheSettingWaitDoublesForAttemptsInARow(t *testing.T) {
	if SettingRetry("PowerNotObserved") != RetryAfterWait {
		t.Fatal("the reason used here must wait")
	}
	for name, c := range map[string]struct {
		attempts []*ops.DevicePowerOperation
		// since is the minute of pendingSince, or -1 when the reading being
		// decided is the first that differs.
		since int
		wait  time.Duration
	}{
		"one failure":            {[]*ops.DevicePowerOperation{retryFailed(0, 1)}, 0, time.Minute},
		"three failures":         {[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retryFailed(7, 8)}, 0, 4 * time.Minute},
		"listed out of order":    {[]*ops.DevicePowerOperation{retryFailed(7, 8), retryFailed(0, 1), retryFailed(3, 4)}, 0, 4 * time.Minute},
		"one success":            {[]*ops.DevicePowerOperation{retrySucceeded(0, 1)}, -1, time.Minute},
		"successes that slipped": {[]*ops.DevicePowerOperation{retrySucceeded(0, 1), retrySucceeded(3, 4), retrySucceeded(7, 8)}, -1, 4 * time.Minute},
		"a success among failures that slipped": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retrySucceeded(7, 8), retryFailed(13, 14)}, 13, 8 * time.Minute},
		"a success that held": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retrySucceeded(7, 8), retryFailed(900, 901)}, 900, time.Minute},
		"a second failure after a success that held": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retrySucceeded(7, 8), retryFailed(900, 901), retryFailed(903, 904)}, 900, 2 * time.Minute},
		"the setting met late and held": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retryFailed(900, 901)}, 900, time.Minute},
		"a slip after the setting was met late": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retryFailed(900, 901), retrySucceeded(903, 904)}, -1, 8 * time.Minute},
		"an old gap with no readings, then the setting met briefly": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retryFailed(900, 901), retryFailed(920, 921)}, 920, 8 * time.Minute},
		"an old gap with no readings, then a first differing reading": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retryFailed(900, 901)}, -1, 4 * time.Minute},
		"the setting met late and briefly": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retryFailed(20, 21)}, 20, 4 * time.Minute},
		"no reading for hours": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryFailed(3, 4), retryFailed(900, 901)}, 0, 4 * time.Minute},
		"an attempt that never ran": {
			[]*ops.DevicePowerOperation{retryFailed(0, 1), retryAttempt(3, 4, ops.PhaseCancelled, "Expired"), retryFailed(7, 8)}, 0, 2 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			var since *metav1.Time
			if c.since >= 0 {
				since = &metav1.Time{Time: retryMinute(c.since)}
			}
			last := lastAttempt(c.attempts, 4, ops.PowerOn)
			if got := retryAt(c.attempts, 4, ops.PowerOn, since).Sub(endedAt(last)); got != c.wait {
				t.Fatalf("wait = %v, want %v", got, c.wait)
			}
		})
	}
}

// TestAServerThatDoesNotHoldItsSettingIsNeverAskedSooner compares the wait
// with the rule before successes counted, for servers whose attempts fail or
// slip in any order. That rule waited for failures since the last success,
// and not at all after a success.
func TestAServerThatDoesNotHoldItsSettingIsNeverAskedSooner(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		var attempts []*ops.DevicePowerOperation
		minute, failures := 0, 0
		for range 12 {
			var since *metav1.Time
			if random.IntN(2) == 0 {
				failures++
				since = &metav1.Time{Time: retryMinute(minute)}
				attempts = append(attempts, retryFailed(minute, minute+1))
			} else {
				failures = 0
				attempts = append(attempts, retrySucceeded(minute, minute+1))
			}
			before := time.Duration(0)
			if failures > 0 {
				before = min(FirstSettingRetry<<(failures-1), LastSettingRetry)
			}
			next := retryAt(attempts, 4, ops.PowerOn, since)
			if got := next.Sub(retryMinute(minute + 1)); got < before {
				t.Fatalf("wait = %v after %d attempts, was %v", got, len(attempts), before)
			}
			// The next reading comes up to an hour after the wait.
			minute = int(next.Sub(retryStart)/time.Minute) + random.IntN(60)
		}
	}
}
