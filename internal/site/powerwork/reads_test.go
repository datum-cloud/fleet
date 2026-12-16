package powerwork

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/systemreads"
)

const (
	onReads               = 8
	forceOffReads         = 8
	forceRestartReads     = 8
	powerCycleReads       = 11
	gracefulRestartReads  = 18
	lastingUnprovenReads  = 36
	restartUnprovenReads  = 96
	gracefulUnprovenReads = 306
)

type change struct {
	after time.Duration
	apply func(*bmc)
}

func on(b *bmc)      { b.power = "On" }
func off(b *bmc)     { b.power = "Off" }
func swapped(b *bmc) { b.uuid = otherUUID }

func timed(t *testing.T, action ops.PowerAction, changes ...change) (result custody.SiteResult, reads int, took time.Duration) {
	t.Helper()
	power := "On"
	if action == ops.PowerOn {
		power = "Off"
	}
	b := newBMC(t, power)
	b.hideReset, b.drop, b.hold = true, true, 0
	var sent time.Time
	b.onReset = func() {
		sent = time.Now()
		go func() {
			for _, change := range changes {
				time.Sleep(change.after)
				b.set(change.apply)
			}
		}()
	}
	worker := runner(t, b)
	memory := systemreads.Serve(t, b.server, path)
	access := worker.Access.(site.RedfishAccess)
	access.Dial = memory.Dial
	worker.Access, worker.Poll = access, 0
	worker.Kinds["DevicePowerOperation"] = Power{}
	work := assignment(b, "op-1", staff(action))
	work.Deadline = time.Now().Add(custody.GracefulRestartDeadline)
	result, err := worker.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	if b.count() != 1 {
		t.Fatalf("%d resets, want 1", b.count())
	}
	return result, memory.Reads(), time.Since(sent)
}

func TestSystemReadsOfAPowerOperation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		action  ops.PowerAction
		changes []change
		phase   ops.Phase
		budget  int
	}{
		{"On", ops.PowerOn, []change{{5 * time.Second, on}}, ops.PhaseSucceeded, onReads},
		{"ForceOff", ops.PowerForceOff, []change{{5 * time.Second, off}}, ops.PhaseSucceeded, forceOffReads},
		{"ForceRestart", ops.PowerForceRestart, []change{{time.Second, off}, {5 * time.Second, on}}, ops.PhaseSucceeded, forceRestartReads},
		{"PowerCycle", ops.PowerCycle, []change{{time.Second, off}, {10 * time.Second, on}}, ops.PhaseSucceeded, powerCycleReads},
		{"GracefulRestart", ops.PowerGracefulRestart, []change{{20 * time.Second, off}, {5 * time.Second, on}}, ops.PhaseSucceeded, gracefulRestartReads},
		{"On that never shows", ops.PowerOn, nil, ops.PhaseFailed, lastingUnprovenReads},
		{"ForceOff that never shows", ops.PowerForceOff, nil, ops.PhaseFailed, lastingUnprovenReads},
		{"ForceRestart that stays off", ops.PowerForceRestart, []change{{time.Second, off}}, ops.PhaseFailed, lastingUnprovenReads},
		{"ForceRestart that never shows", ops.PowerForceRestart, nil, ops.PhaseFailed, restartUnprovenReads},
		{"GracefulRestart that never shows", ops.PowerGracefulRestart, nil, ops.PhaseFailed, gracefulUnprovenReads},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "-"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				result, reads, _ := timed(t, tc.action, tc.changes...)
				if result.Phase != tc.phase {
					t.Fatalf("result = %+v", result)
				}
				systemreads.Within(t, tc.name, reads, tc.budget)
			})
		})
	}
}

func TestALateRestartIsStillSeenOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		result, _, _ := timed(t, ops.PowerGracefulRestart, change{9*time.Minute + 500*time.Millisecond, off}, change{defaultPoll, on})
		if result.Phase != ops.PhaseSucceeded || !strings.Contains(string(result.Evidence), string(ops.ResetObservedOff)) {
			t.Fatalf("result = %+v, evidence %s", result, result.Evidence)
		}
	})
}

func TestAPowerOperationNoticesAChangeWithinItsInterval(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action ops.PowerAction
		at     time.Duration
		apply  func(*bmc)
		within time.Duration
		reason string
	}{
		{"an early power on", ops.PowerOn, 11 * time.Second, on, 2 * time.Second, ""},
		{"a late power on", ops.PowerOn, 91 * time.Second, on, 10 * time.Second, ""},
		{"a late power off", ops.PowerForceOff, 91 * time.Second, off, 10 * time.Second, ""},
		{"another server late in a power on", ops.PowerOn, 91 * time.Second, swapped, 10 * time.Second, ReasonSystemUUIDMismatch},
		{"another server late in a restart", ops.PowerForceRestart, 91 * time.Second, swapped, 2 * time.Second, ReasonSystemUUIDMismatch},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "-"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				result, _, took := timed(t, tc.action, change{tc.at, tc.apply})
				if result.Reason != tc.reason || (result.Phase == ops.PhaseSucceeded) != (tc.reason == "") {
					t.Fatalf("result = %+v", result)
				}
				if noticed := took - tc.at; noticed > tc.within {
					t.Fatalf("noticed after %s, want within %s", noticed, tc.within)
				}
			})
		})
	}
}
