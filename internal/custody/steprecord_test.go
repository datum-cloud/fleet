package custody

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

var recordStart = time.Date(2026, 12, 24, 14, 24, 20, 0, time.UTC)

func at(minutes int) time.Time { return recordStart.Add(time.Duration(minutes) * time.Minute) }

func entry(step string, start int, end *int, state ops.StepState) ops.OperationStep {
	out := ops.OperationStep{Step: step, StartedAt: metav1.NewTime(at(start)), State: state}
	if end != nil {
		ended := metav1.NewTime(at(*end))
		out.EndedAt = &ended
	}
	return out
}

func ended(minute int) *int { return &minute }

func sameRecord(t *testing.T, got, want []ops.OperationStep) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("record = %+v, want %+v", got, want)
	}
	for index := range got {
		g, w := got[index], want[index]
		if g.Step != w.Step || !g.StartedAt.Equal(&w.StartedAt) || g.State != w.State || (g.EndedAt == nil) != (w.EndedAt == nil) || (g.EndedAt != nil && !g.EndedAt.Equal(w.EndedAt)) {
			t.Fatalf("entry %d = %+v, want %+v; record %+v", index, g, w, got)
		}
	}
}

// TestMergeStepsKeepsEveryStepInOrder merges step lists the way reports
// bring them: repeated, out of order, with steps that began and ended
// between two reads, and past the record's bound.
func TestMergeStepsKeepsEveryStepInOrder(t *testing.T) {
	t.Run("a later step ends the one before Done, and the last runs", func(t *testing.T) {
		record, omitted, added := MergeSteps(nil, 0, []SiteStep{{ops.StepPoweringOff, at(0)}, {ops.StepArmingBoot, at(1)}, {ops.StepPoweringOn, at(2)}})
		if added != 3 || omitted != 0 {
			t.Fatalf("added %d, omitted %d", added, omitted)
		}
		sameRecord(t, record, []ops.OperationStep{entry(ops.StepPoweringOff, 0, ended(1), ops.StepDone), entry(ops.StepArmingBoot, 1, ended(2), ops.StepDone), entry(ops.StepPoweringOn, 2, nil, ops.StepRunning)})
	})
	t.Run("a list read again adds nothing", func(t *testing.T) {
		list := []SiteStep{{ops.StepPoweringOff, at(0)}, {ops.StepArmingBoot, at(1)}}
		record, _, _ := MergeSteps(nil, 0, list)
		again, _, added := MergeSteps(record, 0, list)
		if added != 0 {
			t.Fatalf("a repeated list added %d", added)
		}
		sameRecord(t, again, record)
	})
	t.Run("a step that began and ended between two reads is kept in its place", func(t *testing.T) {
		record, _, _ := MergeSteps(nil, 0, []SiteStep{{ops.StepPoweringOff, at(0)}})
		record, _, _ = MergeSteps(record, 0, []SiteStep{{ops.StepPoweringOn, at(2)}})
		record, _, _ = MergeSteps(record, 0, []SiteStep{{ops.StepPoweringOff, at(0)}, {ops.StepArmingBoot, at(1)}, {ops.StepPoweringOn, at(2)}})
		sameRecord(t, record, []ops.OperationStep{entry(ops.StepPoweringOff, 0, ended(1), ops.StepDone), entry(ops.StepArmingBoot, 1, ended(2), ops.StepDone), entry(ops.StepPoweringOn, 2, nil, ops.StepRunning)})
	})
	t.Run("the step before Undoing ends Failed", func(t *testing.T) {
		record, _, _ := MergeSteps(nil, 0, []SiteStep{{ops.StepAwaitingInstaller, at(0)}, {ops.StepUndoing, at(20)}})
		sameRecord(t, record, []ops.OperationStep{entry(ops.StepAwaitingInstaller, 0, ended(20), ops.StepFailed), entry(ops.StepUndoing, 20, nil, ops.StepRunning)})
		closed := CloseSteps(record, ops.StepFailed, metav1.NewTime(at(21)))
		sameRecord(t, closed, []ops.OperationStep{entry(ops.StepAwaitingInstaller, 0, ended(20), ops.StepFailed), entry(ops.StepUndoing, 20, ended(21), ops.StepFailed)})
	})
	t.Run("a repeated step is a second entry", func(t *testing.T) {
		record, _, _ := MergeSteps(nil, 0, []SiteStep{{ops.StepPoweringOff, at(0)}, {ops.StepArmingBoot, at(1)}, {ops.StepPoweringOff, at(2)}})
		if len(record) != 3 || record[2].Step != ops.StepPoweringOff {
			t.Fatalf("record = %+v", record)
		}
	})
	t.Run("an entry closed Unknown at a new admission keeps its end", func(t *testing.T) {
		record, _, _ := MergeSteps(nil, 0, []SiteStep{{ops.StepPoweringOff, at(0)}, {ops.StepWritingImage, at(5)}})
		record = CloseSteps(record, ops.StepUnknown, metav1.NewTime(at(10)))
		record, _, _ = MergeSteps(record, 0, []SiteStep{{ops.StepResuming, at(12)}})
		sameRecord(t, record, []ops.OperationStep{entry(ops.StepPoweringOff, 0, ended(5), ops.StepDone), entry(ops.StepWritingImage, 5, ended(10), ops.StepUnknown), entry(ops.StepResuming, 12, nil, ops.StepRunning)})
	})
	t.Run("more than the bound keeps the first and the latest", func(t *testing.T) {
		var record []ops.OperationStep
		var omitted int32
		var all []SiteStep
		for minute := range 40 {
			step := ops.StepPoweringOff
			if minute%2 == 1 {
				step = ops.StepPoweringOn
			}
			all = append(all, SiteStep{step, at(minute)})
			record, omitted, _ = MergeSteps(record, omitted, all[max(0, len(all)-ops.MaxOperationSteps):])
		}
		if len(record) != ops.MaxOperationSteps || omitted != 8 {
			t.Fatalf("record holds %d, omitted %d; want %d and 8", len(record), omitted, ops.MaxOperationSteps)
		}
		if !record[0].StartedAt.Time.Equal(at(0)) || !record[1].StartedAt.Time.Equal(at(9)) || !record[len(record)-1].StartedAt.Time.Equal(at(39)) {
			t.Fatalf("record starts %s, %s and ends %s", record[0].StartedAt, record[1].StartedAt, record[len(record)-1].StartedAt)
		}
		// An omitted entry read again is not added back.
		again, omittedAgain, added := MergeSteps(record, omitted, all[1:5])
		if added != 0 || omittedAgain != omitted || len(again) != len(record) {
			t.Fatalf("an omitted entry came back: added %d, omitted %d", added, omittedAgain)
		}
	})
	t.Run("closing ends only an open entry, never before its start", func(t *testing.T) {
		record, _, _ := MergeSteps(nil, 0, []SiteStep{{ops.StepWritingImage, at(5)}})
		closed := CloseSteps(record, ops.StepDone, metav1.NewTime(at(1)))
		sameRecord(t, closed, []ops.OperationStep{entry(ops.StepWritingImage, 5, ended(5), ops.StepDone)})
		if again := CloseSteps(closed, ops.StepUnknown, metav1.NewTime(at(9))); again[0].State != ops.StepDone {
			t.Fatalf("a closed entry was closed again: %+v", again)
		}
	})
}

// TestHowAResultLeavesTheOpenStep words the end of the record's open entry
// for each way an operation ends.
func TestHowAResultLeavesTheOpenStep(t *testing.T) {
	for _, c := range []struct {
		phase  ops.Phase
		reason string
		want   ops.StepState
	}{
		{ops.PhaseSucceeded, "", ops.StepDone},
		{ops.PhaseCancelled, ReasonStopped, ops.StepCancelled},
		{ops.PhaseFailed, ReasonStepFailed, ops.StepFailed},
		{ops.PhaseFailed, ReasonDeadlineExceeded, ops.StepUnknown},
		{ops.PhaseFailed, ReasonInvalidEvidence, ops.StepUnknown},
	} {
		t.Run(fmt.Sprintf("%s %s", c.phase, c.reason), func(t *testing.T) {
			if got := endedStepState(ops.OperationResult{Phase: c.phase, Reason: c.reason}); got != c.want {
				t.Fatalf("state = %s, want %s", got, c.want)
			}
		})
	}
}

// TestEveryPendingReasonWaitsInTheSharedSet maps the coordinator's pending
// reasons to the waiting set both portals name.
func TestEveryPendingReasonWaitsInTheSharedSet(t *testing.T) {
	for reason, want := range map[string]ops.WaitingReason{
		ReasonOperationInProgress: ops.WaitingServerBusy,
		ReasonDiscoveryNotCurrent: ops.WaitingServerCheck,
		ReasonDeviceUnplaced:      ops.WaitingSiteUnavailable,
		ReasonDeliveryNotOffered:  ops.WaitingSiteUnavailable,
		ReasonBootAddress:         ops.WaitingAddressUnavailable,
		ReasonPredecessorMismatch: ops.WaitingDelayed,
		"SomethingElse":           ops.WaitingDelayed,
	} {
		if got := WaitingFor(reason); got != want {
			t.Fatalf("%s waits as %s, want %s", reason, got, want)
		}
	}
	for _, reason := range ops.WaitingReasons {
		if ops.WaitingMessages[reason] == "" {
			t.Fatalf("%s has no customer sentence", reason)
		}
	}
}
