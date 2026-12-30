package manager

import (
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// requireOneCopy fails unless every power Event stored is a single copy whose
// UID is the one its name derives with.
func (b *bench) requireOneCopy() {
	b.t.Helper()
	machine := b.machine()
	for name, copies := range b.milo.stored {
		if len(copies) != 1 {
			b.t.Fatalf("Event %s stored %d times", name, len(copies))
		}
		event := copies[0]
		key := map[string]string{EventPowerApplied: "applied", EventPowerPending: "pending", EventPowerReapplied: "reapplied"}[event.Reason]
		want, uid := powerEventIdentity(machine, key, event.FirstTimestamp.Time)
		if want != name || event.UID != uid {
			b.t.Fatalf("Event %s has UID %s, want %s with UID %s", name, event.UID, want, uid)
		}
	}
}

// TestEachPowerEventIsRecordedOnce runs the passes that earn a power Event
// again against an Events API that, like Milo's, keeps every copy of a
// name: repeated passes, a projector made new for each pass as after a
// manager restart, and a status write that fails before the Event. Each
// Event is stored once, with the UID its name derives with.
func TestEachPowerEventIsRecordedOnce(t *testing.T) {
	t.Run("repeated passes and a restart", func(t *testing.T) {
		b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
		b.event()
		b.mark(ops.PhaseDispatched, "", nil)
		b.now = b.now.Add(powerPendingAfter)
		// Every pass after ten minutes earns the warning again. Each pass
		// is a projector made new, as a restarted manager runs.
		for range 5 {
			b.event()
			b.now = b.now.Add(time.Second)
		}
		b.requireEvents(EventPowerPending)
		b.requireOneCopy()
	})

	t.Run("a failed status write", func(t *testing.T) {
		b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
		b.event()
		b.mark(ops.PhaseDispatched, "", nil)
		b.now = b.now.Add(powerPendingAfter)
		b.event()
		b.requireEvents(EventPowerPending)
		// A new reading changes the status. Its write fails, so the pass
		// ends before any Event, and the retry earns the warning again.
		b.now = b.now.Add(time.Minute)
		b.read("On")
		b.statusErr = errors.New("the status write failed")
		if outcome := b.pass(); outcome.RetryError == nil {
			t.Fatal("a failed status write was not retried")
		}
		b.statusErr = nil
		b.event()
		b.requireEvents(EventPowerPending)
		b.requireOneCopy()

		// A shutdown from inside the OS starts an operation that sets the
		// power back. The status write of that pass fails; the retry finds
		// the operation and records PowerReapplied once.
		b = startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "On")
		b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
		b.now = b.now.Add(5 * time.Minute)
		b.read("Off")
		b.statusErr = errors.New("the status write failed")
		if outcome := b.pass(); outcome.RetryError == nil {
			t.Fatal("a failed status write was not retried")
		}
		b.statusErr = nil
		b.requireOperations(1)
		b.requireEvents()
		b.event()
		b.event()
		b.requireOperations(1)
		b.requireEvents(EventPowerReapplied + ":On")
		b.requireOneCopy()
	})

	t.Run("a failed read skips the Event", func(t *testing.T) {
		b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
		b.event()
		b.mark(ops.PhaseDispatched, "", nil)
		b.now = b.now.Add(powerPendingAfter)
		// The Event may exist, so a pass that cannot read it records none,
		// and its status is still written.
		b.milo.readErr = errors.New("the Events API is unavailable")
		writes := b.writes
		b.read("On")
		b.event()
		if b.writes == writes {
			t.Fatal("a failed Event read held back the status")
		}
		b.requireEvents()
		b.milo.readErr = nil
		b.event()
		b.event()
		b.requireEvents(EventPowerPending)
		b.requireOneCopy()
	})
}
