package manager

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestPowerRequestConditionFollowsTheRequest walks one setting through every
// phase, the drift that undoes it, and the settings that replace and
// withdraw it.
func TestPowerRequestConditionFollowsTheRequest(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	b.require("On", "", "")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.requireOperations(0)

	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	operation := b.operations()[0]
	if operation.Spec.ReadingAt == nil || operation.Name != custody.PowerSettingName(allocation.Name(b.owner), b.machine().Generation, operation.Spec.ReadingAt.Time) {
		t.Fatalf("operation = %s %+v", operation.Name, operation.Spec)
	}
	b.mark(ops.PhasePending, custody.ReasonOperationInProgress, nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForOtherWork)
	b.mark(ops.PhasePending, custody.ReasonSharedPublicKey, nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForProvider)
	b.mark(ops.PhaseDispatched, "", nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	if b.machine().Status.Power.PendingSince == nil {
		t.Fatal("a setting Datum is carrying out has no pendingSince")
	}
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOff))
	b.require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	if b.machine().Status.Power.PendingSince != nil {
		t.Fatal("a met setting kept pendingSince")
	}
	b.requireEvents(EventPowerApplied)

	// The server is turned on by something Datum did not do. A current
	// reading shows it, and the setting is applied again.
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(2)
	b.requireEvents(EventPowerApplied, EventPowerReapplied+":Off")

	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	if b.machine().Status.Power.PendingSince != nil {
		t.Fatal("a cleared setting kept pendingSince")
	}
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(2)
}

// TestAWithdrawnRequestKeepsItsConditionOnAnEarlierAdoptedAllocation withdraws
// a request that still runs on an adopted allocation stored by an earlier
// build, whose first power read Fleet has not recorded.
func TestAWithdrawnRequestKeepsItsConditionOnAnEarlierAdoptedAllocation(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	held := &fleetv1.MachineAllocation{}
	key := client.ObjectKey{Namespace: namespace, Name: allocation.Name(b.owner)}
	if err := b.provider.Get(context.Background(), key, held); err != nil {
		t.Fatal(err)
	}
	held.Spec.MachineGeneration, held.Spec.Adoption = 0, &fleetv1.MachineAdoption{}
	if err := b.provider.Update(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	if !allocation.AwaitsFirstPowerRead(held) {
		t.Fatalf("allocation = %+v, want one that awaits its first power read", held)
	}

	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	if err := b.provider.Get(context.Background(), key, held); err != nil {
		t.Fatal(err)
	}
	if held.Status.FirstSeenPowerState == nil || *held.Status.FirstSeenPowerState != "" {
		t.Fatalf("first seen = %v, want it recorded empty", held.Status.FirstSeenPowerState)
	}
	b.requireOperations(1)
}

// TestPowerRequestConditionShowsARefusal covers a refusal that only the
// manager's log carried, an action the server does not offer, which is not
// tried again, and an allocation Fleet does not power.
func TestPowerRequestConditionShowsARefusal(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.deny = apierrors.NewForbidden(schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicepoweroperations"}, "staff@example.com", nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerRefused)
	b.deny = nil
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhaseFailed, custody.ReasonResetTypeNotOffered, nil)
	for range 3 {
		b.now = b.now.Add(time.Hour)
		b.read("On")
		b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerNotSupported)
	}
	b.requireOperations(1)
	// A changed setting asks again.
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(2)

	b = startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	held := &fleetv1.MachineAllocation{}
	if err := b.provider.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: allocation.Name(b.owner)}, held); err != nil {
		t.Fatal(err)
	}
	held.Spec.AllocationOnly = true
	if err := b.provider.Update(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerNotSupported)
	b.requireOperations(0)
}

// TestAFailedSettingIsRetriedAfterAWait fails a power-off twice. Power is
// Unknown until the server is read again, as #720 describes; then each
// retry waits for a reading after a wait that doubles. pendingSince stays
// from the first differing reading to the one that shows the setting.
func TestAFailedSettingIsRetriedAfterAWait(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	since := b.machine().Status.Power.PendingSince
	if since == nil {
		t.Fatal("no pendingSince")
	}
	b.mark(ops.PhaseFailed, custody.ReasonStepFailed, nil)
	b.event()
	if power, message := b.machine().Status.Power, apimetaMessage(b.machine()); power.State != "Unknown" || message != powerWaitingForReading.message {
		t.Fatalf("after the failure: %+v, %q", power, message)
	}

	// The first reading after the failure comes before the one-minute wait.
	b.now = b.now.Add(time.Second)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerRetrying)
	b.requireOperations(1)
	if got := apimetaMessage(b.machine()); got != "The server did not turn off in time. Datum tries again." {
		t.Fatalf("message = %q", got)
	}
	// A reading after the wait sends the second attempt.
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(2)
	b.mark(ops.PhaseFailed, custody.ReasonBMCUnavailable, nil)
	b.now = b.now.Add(time.Minute + time.Second)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerRetrying)
	b.requireOperations(2)
	// The second wait is two minutes.
	b.now = b.now.Add(time.Minute)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(3)
	if got := b.machine().Status.Power.PendingSince; got == nil || !got.Equal(since) {
		t.Fatalf("pendingSince = %v, want %v kept through the retries", got, since)
	}
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOff))
	b.require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.requireOperations(3)
}

// settle ends the running attempt, one minute after it started.
func (b *bench) settle(succeeds bool) {
	b.t.Helper()
	b.now = b.now.Add(time.Minute)
	if succeeds {
		b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOff))
	} else {
		b.mark(ops.PhaseFailed, custody.ReasonStepFailed, nil)
	}
	b.event()
}

// failUntilTheLongestWait fails every attempt until the wait is an hour.
func (b *bench) failUntilTheLongestWait() {
	b.t.Helper()
	for attempts := 1; attempts <= 7; attempts++ {
		for len(b.operations()) < attempts {
			b.now = b.now.Add(5 * time.Minute)
			b.read("On")
			b.event()
		}
		b.settle(false)
	}
}

// TestAServerThatKeepsLeavingItsSettingBacksOff reads a server every five
// minutes for a day. It reaches Off on each command and is on again at the
// next reading, which sent one command per reading, 288 in all.
func TestAServerThatKeepsLeavingItsSettingBacksOff(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	told := false
	for start := b.now; b.now.Sub(start) < 24*time.Hour; {
		b.read("On")
		b.event()
		if pendingOperation(b) {
			b.settle(true)
			b.now = b.now.Add(4 * time.Minute)
			continue
		}
		if got := apimetaMessage(b.machine()); got != retryNotHeld.message {
			t.Fatalf("message while it waits = %q", got)
		}
		told = true
		b.now = b.now.Add(5 * time.Minute)
	}
	for _, event := range b.events() {
		if event == EventPowerPending {
			t.Fatal("a setting that took effect was reported as not in effect")
		}
	}
	if got := len(b.operations()); got < 24 || got > 30 {
		t.Fatalf("%d commands in a day, want about one an hour after the first few", got)
	}
	if !told {
		t.Fatal("the Machine never said that Datum waits")
	}
}

// slip applies Off and reads the server on again within the wait.
func slip(t *testing.T) *bench {
	t.Helper()
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.settle(true)
	b.now = b.now.Add(30 * time.Second)
	b.read("On")
	b.event()
	b.requireOperations(1)
	b.requireEvents(EventPowerApplied)
	return b
}

// TestADelayedReapplyIsRecorded waits out the retry wait before the setting
// is applied again. PowerReapplied is recorded once, through a failed status
// write and a stale reading, and not after other work Datum finished.
func TestADelayedReapplyIsRecorded(t *testing.T) {
	reapplied := []string{EventPowerApplied, EventPowerReapplied + ":Off"}
	t.Run("after the wait", func(t *testing.T) {
		b := slip(t)
		b.now = b.now.Add(5 * time.Minute)
		b.read("On")
		b.statusErr = errors.New("the status write failed")
		if outcome := b.pass(); outcome.RetryError == nil {
			t.Fatal("a failed status write was not retried")
		}
		b.statusErr = nil
		b.event()
		b.event()
		b.requireOperations(2)
		b.requireEvents(reapplied...)
		b.requireOneCopy()
	})
	t.Run("after the reading turned stale", func(t *testing.T) {
		b := slip(t)
		b.now = b.now.Add(time.Hour)
		b.event()
		b.read("On")
		b.event()
		b.requireOperations(2)
		b.requireEvents(reapplied...)
	})
	t.Run("not after an install", func(t *testing.T) {
		b := slip(t)
		b.now = b.now.Add(time.Minute)
		b.custody(func(state *ops.DeviceCustody) {
			state.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(b.now)}
		})
		b.now = b.now.Add(5 * time.Minute)
		b.read("On")
		b.event()
		b.requireOperations(2)
		b.requireEvents(EventPowerApplied)
	})
}

// TestAnOpenReapplyStillWarns leaves the operation after a success open. The
// warning comes ten minutes after the reading that asked for it.
func TestAnOpenReapplyStillWarns(t *testing.T) {
	b := slip(t)
	b.now = b.now.Add(5 * time.Minute)
	b.read("On")
	b.event()
	b.now = b.now.Add(9 * time.Minute)
	b.event()
	b.requireEvents(EventPowerApplied, EventPowerReapplied+":Off")
	b.now = b.now.Add(time.Minute)
	b.event()
	b.requireEvents(EventPowerApplied, EventPowerPending, EventPowerReapplied+":Off")
}

// TestAServerUnreadAfterItLeftItsSettingWarns stops reading a server that
// left its setting after a success, so no operation opens. The warning comes
// once the longest wait and ten minutes have passed since the success.
func TestAServerUnreadAfterItLeftItsSettingWarns(t *testing.T) {
	b := slip(t)
	due := b.operations()[0].Status.FinishedAt.Add(allocation.LastSettingRetry + powerPendingAfter)
	b.now = due.Add(-time.Second)
	if wake := b.event().WakeAfter; wake != time.Second {
		t.Fatalf("wake = %v, want the second to the warning", wake)
	}
	b.requireEvents(EventPowerApplied)
	b.now = due
	b.event()
	b.now = due.Add(30 * time.Hour)
	b.event()
	b.requireOperations(1)
	b.requireEvents(EventPowerApplied, EventPowerPending)
}

// TestARefusalKeepsPendingSince refuses the second attempt. The setting has
// not been met since the first, so pendingSince stays, and goes once a
// current reading shows the setting or the setting changes.
func TestARefusalKeepsPendingSince(t *testing.T) {
	refuse := func(t *testing.T) *bench {
		b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
		b.event()
		since := b.machine().Status.Power.PendingSince
		b.settle(false)
		b.now = b.now.Add(5 * time.Minute)
		b.read("On")
		b.deny = apierrors.NewForbidden(schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicepoweroperations"}, "staff@example.com", nil)
		b.event()
		if got := b.machine().Status.Power.PendingSince; since == nil || got == nil || !got.Equal(since) {
			t.Fatalf("pendingSince = %v, want %v kept", got, since)
		}
		return b
	}
	b := refuse(t)
	b.now = b.now.Add(time.Minute)
	b.read("Off")
	b.event()
	if got := b.machine().Status.Power.PendingSince; got != nil {
		t.Fatalf("a met setting kept pendingSince %v", got)
	}
	b = refuse(t)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	b.event()
	if got := b.machine().Status.Power.PendingSince; got != nil {
		t.Fatalf("a new generation kept pendingSince %v", got)
	}
}

func pendingOperation(b *bench) bool {
	return slices.ContainsFunc(b.operations(), func(o ops.DevicePowerOperation) bool { return !o.Status.Phase.Ended() })
}

// TestASettingMetLateResetsTheWait fails until the wait is an hour, then
// reads the server at its setting with no command. Only a server that kept
// the setting starts again at one minute. One that left it soon, or that
// could not be read for as long, keeps the hour.
func TestASettingMetLateResetsTheWait(t *testing.T) {
	for name, c := range map[string]struct {
		met  bool
		away time.Duration
		wait time.Duration
	}{
		"it held":             {met: true, away: 3 * time.Hour, wait: time.Minute},
		"it left soon":        {met: true, away: 10 * time.Minute, wait: time.Hour},
		"it was never read":   {met: false, away: 3 * time.Hour, wait: time.Hour},
		"it left at the hour": {met: true, away: time.Hour + time.Minute, wait: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
			b.event()
			b.failUntilTheLongestWait()
			ended := b.now
			if c.met {
				b.now = ended.Add(5 * time.Minute)
				b.read("Off")
				b.event()
			}
			b.now = ended.Add(c.away)
			b.read("On")
			b.event()
			if c.away < time.Hour {
				b.requireOperations(7)
				b.now = ended.Add(time.Hour)
				b.read("On")
				b.event()
			}
			b.requireOperations(8)
			b.settle(false)
			ended = b.now
			b.now = ended.Add(c.wait - time.Second)
			b.read("On")
			b.event()
			b.requireOperations(8)
			b.now = ended.Add(c.wait)
			b.read("On")
			b.event()
			b.requireOperations(9)
		})
	}
}

// TestOneReadingSendsOneCommand ends an attempt before it ran. It is tried
// again at once, but only on a new reading: the same reading names the same
// operation.
func TestOneReadingSendsOneCommand(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.mark(ops.PhaseCancelled, custody.ReasonExpired, nil)
	// Custody's last result is the expired operation, which finished after
	// the reading: the reading no longer counts.
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.custody(func(state *ops.DeviceCustody) { state.Spec.LastResult = nil })
	for range 3 {
		b.event()
	}
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerRetrying)
	b.requireOperations(1)
	b.now = b.now.Add(time.Second)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(2)
}

// TestAStaleReadingKeepsItsValueAndStartsNothing ages the reading past the
// limit, from discovery and from an operation's proof, with each fault
// discovery writes. The value stays with its time; nothing is decided on it.
func TestAStaleReadingKeepsItsValueAndStartsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		status metav1.ConditionStatus
		fault  string
		want   string
	}{
		"discovery stopped":        {"", "", fleetv1.ReasonPowerWaitingForReading},
		"the System is unanswered": {metav1.ConditionUnknown, custody.ReasonBMCSystemUnanswered, fleetv1.ReasonPowerServerNotResponding},
		"Redfish is stuck":         {metav1.ConditionFalse, custody.ReasonBMCRedfishStuck, fleetv1.ReasonPowerServerNotResponding},
	} {
		t.Run(name, func(t *testing.T) {
			b := startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "On")
			read := b.now
			if c.fault != "" {
				b.fault(c.status, c.fault)
			}
			// The projector wakes the Machine when the reading turns stale.
			if wake := b.event().WakeAfter; wake != fleetv1.PowerReadingStaleAfter+time.Second {
				t.Fatalf("wake = %v", wake)
			}
			b.now = b.now.Add(fleetv1.PowerReadingStaleAfter)
			b.event()
			if message := apimetaMessage(b.machine()); message != powerFulfilled.message {
				t.Fatalf("at the limit: %q", message)
			}
			b.now = read.Add(fleetv1.PowerReadingStaleAfter + time.Second)
			b.require("On", metav1.ConditionUnknown, c.want)
			if got := b.machine().Status.Power.ObservedAt; got == nil || !got.Time.Equal(read) {
				t.Fatalf("observedAt = %v, want %v", got, read)
			}
			b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
			b.require("On", metav1.ConditionUnknown, c.want)
			b.requireOperations(0)
			if b.machine().Status.Power.PendingSince != nil {
				t.Fatal("a stale reading set pendingSince")
			}
			b.read("On")
			b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
			b.requireOperations(1)
		})
	}

	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOff))
	b.require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.now = b.now.Add(fleetv1.PowerReadingStaleAfter)
	b.require("Off", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.requireOperations(1)
}

// TestAReadingAheadOfTheClockIsCurrent reads the server at a time the
// manager's clock has not reached.
func TestAReadingAheadOfTheClockIsCurrent(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.now = b.now.Add(-time.Hour)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(1)
}

// TestAnUnknownReadingStillReplacesAPendingOppositeRequest keeps an owner who
// changed their mind while the server could not be read from the older
// request. It creates one replacement, and none for a restart.
func TestAnUnknownReadingStillReplacesAPendingOppositeRequest(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.mark(ops.PhasePending, custody.ReasonDiscoveryNotCurrent, nil)
	b.now = b.now.Add(fleetv1.PowerReadingStaleAfter + time.Second)
	b.require("On", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.requireOperations(1)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	b.event()
	b.event()
	operations := b.operations()
	if len(operations) != 2 || !slices.ContainsFunc(operations, func(o ops.DevicePowerOperation) bool {
		return o.Spec.Action == ops.PowerOn && o.Spec.MachineGeneration == b.machine().Generation
	}) {
		t.Fatalf("operations = %+v", operations)
	}

	b = startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "On")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	b.event()
	b.mark(ops.PhasePending, custody.ReasonDiscoveryNotCurrent, nil)
	b.now = b.now.Add(fleetv1.PowerReadingStaleAfter + time.Second)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "" })
	b.require("On", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.requireOperations(1)
}

func TestPowerRequestConditionFollowsARestart(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	if name := b.operations()[0].Name; name != custody.PowerName(allocation.Name(b.owner), b.machine().Generation) {
		t.Fatalf("restart = %s", name)
	}
	b.mark(ops.PhaseFailed, custody.ReasonStepFailed, nil)
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerResultUnknown)
	b.read("On")
	b.require("On", metav1.ConditionUnknown, fleetv1.ReasonPowerResultUnknown)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-2" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOn))
	b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(3)
}

// TestTheSettingWaitsForOtherWorkAndFollowsAnInstall holds the server with
// an installation. Nothing is created while it runs and no pendingSince is
// set; once it ends and the server is read again, Off powers the server
// off, with no PowerReapplied, because Datum's own install turned it on.
func TestTheSettingWaitsForOtherWorkAndFollowsAnInstall(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "Off")
	b.require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.custody(func(state *ops.DeviceCustody) {
		state.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Phase: ops.PhaseDispatched}
	})
	// The install powers the server on, and a reading shows it.
	b.now = b.now.Add(time.Minute)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForOtherWork)
	b.requireOperations(0)
	if b.machine().Status.Power.PendingSince != nil {
		t.Fatal("work that holds the server set pendingSince")
	}
	b.now = b.now.Add(time.Minute)
	b.custody(func(state *ops.DeviceCustody) {
		state.Spec.ActiveOperation = nil
		state.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(b.now)}
	})
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.now = b.now.Add(time.Second)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(1)
	if action := b.operations()[0].Spec.Action; action != ops.PowerForceOff {
		t.Fatalf("action = %s", action)
	}
	b.requireEvents()

	// With On, the install's power-on meets the setting: nothing follows.
	b = startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "Off")
	b.custody(func(state *ops.DeviceCustody) {
		state.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Phase: ops.PhaseDispatched}
	})
	b.require("Off", metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForOtherWork)
	b.requireOperations(0)
	b.now = b.now.Add(time.Minute)
	b.custody(func(state *ops.DeviceCustody) {
		state.Spec.ActiveOperation = nil
		state.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(b.now)}
	})
	b.now = b.now.Add(time.Second)
	b.read("On")
	b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.requireOperations(0)
}

// TestAShutdownFromInsideTheOSIsUndone turns off a server set to On, as a
// shutdown from its OS does. The next current reading powers it on again
// and records PowerReapplied once, however many events follow.
func TestAShutdownFromInsideTheOSIsUndone(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "On")
	b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.now = b.now.Add(5 * time.Minute)
	b.read("Off")
	b.require("Off", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.event()
	b.requireOperations(1)
	b.requireEvents(EventPowerReapplied + ":On")
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOn))
	b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.requireEvents(EventPowerApplied, EventPowerReapplied+":On")
}

// TestAPendingSettingWarnsOnce waits past ten minutes with the setting not
// shown. The projector wakes the Machine for the warning, and records it
// once.
func TestAPendingSettingWarnsOnce(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.mark(ops.PhaseDispatched, "", nil)
	start := b.now
	for range 3 {
		b.now = b.now.Add(4 * time.Minute)
		b.read("On")
		b.event()
	}
	if b.now.Sub(start) < powerPendingAfter {
		t.Fatal("the test did not wait long enough")
	}
	b.event()
	b.requireEvents(EventPowerPending)
}

// TestAPendingSettingWakesTheMachine names the wake for the PowerPending
// warning when it comes before the reading turns stale.
func TestAPendingSettingWakesTheMachine(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.mark(ops.PhaseDispatched, "", nil)
	b.now = b.now.Add(9 * time.Minute)
	b.read("On")
	if wake := b.event().WakeAfter; wake != time.Minute {
		t.Fatalf("wake = %v, want the minute to the warning", wake)
	}
}

// TestTheMachineReportsTheBootOverride reads the boot override with the
// power, and drops it once an operation may have changed it.
func TestTheMachineReportsTheBootOverride(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	b.device(func(d *inventory.Device) {
		d.Status.Discovery.Inventory.Systems[0].BootOverride = &inventory.ObservedBootOverride{Enabled: "Once", Target: "Pxe"}
	})
	b.event()
	if got := b.machine().Status.Power.BootOverride; got == nil || *got != (fleetv1.BootOverrideStatus{Enabled: "Once", Target: "Pxe"}) {
		t.Fatalf("boot override = %+v", got)
	}
	// The power-only read is newer and reports no override.
	b.now = b.now.Add(5 * time.Minute)
	b.device(func(d *inventory.Device) {
		d.Status.Discovery.Power = &inventory.ObservedPower{State: "On", ObservedAt: metav1.NewTime(b.now), SystemUUID: d.Spec.Identity.SystemUUID,
			BootOverride: &inventory.ObservedBootOverride{Enabled: "Disabled", Target: "None"}}
	})
	b.event()
	if got := b.machine().Status.Power; got.BootOverride == nil || got.BootOverride.Enabled != "Disabled" || !got.ObservedAt.Time.Equal(b.now) {
		t.Fatalf("power = %+v", got)
	}
	b.now = b.now.Add(time.Minute)
	b.custody(func(state *ops.DeviceCustody) {
		state.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Phase: ops.PhaseFailed, FinishedAt: metav1.NewTime(b.now)}
	})
	b.event()
	if got := b.machine().Status.Power; got.State != "Unknown" || got.ObservedAt != nil || got.BootOverride != nil {
		t.Fatalf("power after an operation = %+v", got)
	}
}

// TestAnUnknownBootOverrideLeavesThePowerCurrent reads a boot override the
// Machine API does not accept, from each kind of discovery read. The Machine
// omits it and keeps reporting power, and the Device keeps the value.
func TestAnUnknownBootOverrideLeavesThePowerCurrent(t *testing.T) {
	for _, enabled := range []string{"Enabled", "once", "UefiHttp"} {
		raw := inventory.ObservedBootOverride{Enabled: enabled, Target: "Pxe"}
		b := startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "On")
		b.device(func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems[0].BootOverride = &raw })
		b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
		if got := b.machine().Status.Power.BootOverride; got != nil {
			t.Fatalf("%s: boot override = %+v, want none", enabled, got)
		}
		b.now = b.now.Add(5 * time.Minute)
		b.device(func(d *inventory.Device) {
			d.Status.Discovery.Power = &inventory.ObservedPower{State: "On", ObservedAt: metav1.NewTime(b.now), SystemUUID: d.Spec.Identity.SystemUUID, BootOverride: &raw}
		})
		b.event()
		if got := b.machine().Status.Power; got.State != "On" || got.ObservedAt == nil || !got.ObservedAt.Time.Equal(b.now) || got.BootOverride != nil {
			t.Fatalf("%s: power = %+v", enabled, got)
		}
		b.requireOperations(0)
		b.device(func(d *inventory.Device) {
			if got := d.Status.Discovery.Power.BootOverride; got == nil || *got != raw {
				t.Fatalf("%s: the Device reports %+v", enabled, got)
			}
		})
	}
}

// TestEveryPowerReasonHasACustomerAnswer fails when a reason is added that a
// power operation may carry and a customer is told nothing about, for a
// restart and for a setting.
func TestEveryPowerReasonHasACustomerAnswer(t *testing.T) {
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	declared := registry.Reasons("DevicePowerOperation")
	if !slices.Contains(declared, custody.ReasonStepFailed) || !slices.Contains(declared, custody.ReasonResetTypeNotOffered) {
		t.Fatalf("reasons = %v", declared)
	}
	for _, reason := range declared {
		if _, ok := endedPower[reason]; !ok {
			t.Errorf("reason %s has no answer for the customer", reason)
		}
		for _, action := range []ops.PowerAction{ops.PowerOn, ops.PowerForceOff} {
			answer := settingRetry(&ops.DevicePowerOperation{Spec: ops.DevicePowerOperationSpec{Action: action}, Status: ops.OperationStatus{Phase: ops.PhaseFailed, Reason: reason}})
			if answer.reason == fleetv1.ReasonPowerFailed || answer.reason == fleetv1.ReasonPowerResultUnknown || answer.message == "" {
				t.Errorf("a setting that ended %s reads %+v", reason, answer)
			}
		}
	}
	for reason, answer := range endedPower {
		if !slices.Contains(declared, reason) {
			t.Errorf("%s is no power reason", reason)
		}
		if len(answer.message) == 0 || len(answer.message) > 256 {
			t.Errorf("%s has a message of %d characters", reason, len(answer.message))
		}
	}
}

func apimetaMessage(machine *fleetv1.Machine) string {
	for _, condition := range machine.Status.Conditions {
		if condition.Type == fleetv1.ConditionPowerRequestFulfilled {
			return condition.Message
		}
	}
	return ""
}
