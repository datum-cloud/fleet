package staging

import (
	"sync"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
)

// A bound Machine keeps the transition time of every condition whose status
// did not change: a write caused by a change of status shape, such as the
// disks moving from status.allocatedHardware to status.storage, and a
// manager restart, leave when the server was assigned as it was.
func TestBoundMachineKeepsConditionTransitionTimes(t *testing.T) {
	s := startStack(t)
	s.server(1)
	claim := s.claim("kept-times")
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	assertPhase(t, s.get(claim), "Ready")

	// The status as an earlier manager wrote it: bound days ago, the disks
	// in the allocated hardware and no drive summary.
	bound := metav1.NewTime(time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC))
	old := s.get(claim)
	if old.Status.Storage == nil || len(old.Status.Storage.Drives) == 0 {
		t.Fatalf("storage = %#v, want the drive summary", old.Status.Storage)
	}
	old.Status.AllocatedHardware.Hardware.Disks = []fleetv1.HardwareDisk{{Name: "disk-0"}}
	old.Status.Storage = nil
	apiMeta.SetStatusCondition(&old.Status.Conditions, metav1.Condition{Type: controller.ConditionRequestResolved, Status: metav1.ConditionTrue, Reason: "Resolved", ObservedGeneration: old.Generation})
	for i := range old.Status.Conditions {
		old.Status.Conditions[i].LastTransitionTime = bound
	}
	if err := s.public.Status().Update(s.ctx, old); err != nil {
		t.Fatal(err)
	}
	assertKept := func(when string, got *fleetv1.Machine) {
		t.Helper()
		for _, kind := range []string{"Accepted", "Bound", "NetworkReady", "Ready", controller.ConditionRequestResolved} {
			found := apiMeta.FindStatusCondition(got.Status.Conditions, kind)
			if found == nil || !found.LastTransitionTime.Equal(&bound) {
				t.Fatalf("%s: %s condition = %#v, want lastTransitionTime %s", when, kind, found, bound)
			}
		}
	}

	// A new manager, a later clock: the handler rewrites the status in the
	// new shape.
	restarted := func(at time.Time) Handler {
		handler := s.handler()
		handler.Now = func() time.Time { return at }
		handler.waits, handler.siteAsks, handler.siteWaits = &sync.Map{}, &sync.Map{}, &sync.Map{}
		return handler
	}
	drive(t, s.ctx, restarted(time.Now().Add(time.Hour)), consumerProject, claim, 1)
	got := s.get(claim)
	if got.Status.Storage == nil || len(got.Status.Storage.Drives) == 0 || got.Status.AllocatedHardware.Hardware.Disks != nil {
		t.Fatalf("status was not rewritten in the new shape: storage %#v, disks %#v", got.Status.Storage, got.Status.AllocatedHardware.Hardware.Disks)
	}
	assertKept("after the shape change", got)

	// A plain restart writes nothing and moves no time.
	drive(t, s.ctx, restarted(time.Now().Add(2*time.Hour)), consumerProject, claim, 1)
	again := s.get(claim)
	if again.ResourceVersion != got.ResourceVersion {
		t.Fatalf("a restart wrote the Machine: resourceVersion %s, was %s", again.ResourceVersion, got.ResourceVersion)
	}
	assertKept("after a restart", again)
}

// Only a status change is a transition: a condition whose reason or message
// changes keeps its time, and one whose status changes takes the new time.
func TestPreserveRequestMovesOnlyChangedTransitions(t *testing.T) {
	then := metav1.NewTime(time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC))
	now := metav1.NewTime(time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC))
	current := fleetv1.MachineStatus{
		Conditions: []metav1.Condition{
			{Type: "Bound", Status: metav1.ConditionTrue, Reason: "MachineAllocationActive", LastTransitionTime: then},
			{Type: "Ready", Status: metav1.ConditionTrue, Reason: "PoweredOffHandoff", LastTransitionTime: then},
		},
		Network: &fleetv1.NetworkStatus{Interfaces: []fleetv1.NetworkInterfaceStatus{{Name: "eth0", Conditions: []metav1.Condition{
			{Type: "Programmed", Status: metav1.ConditionUnknown, Reason: "NotReported", LastTransitionTime: then},
		}}}},
	}
	next := fleetv1.MachineStatus{
		Conditions: []metav1.Condition{
			{Type: "Bound", Status: metav1.ConditionTrue, Reason: "MachineAllocationActive", Message: "reworded", LastTransitionTime: now},
			{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NetworkNotReady", LastTransitionTime: now},
			{Type: "NetworkReady", Status: metav1.ConditionFalse, Reason: "NetworkNotReady", LastTransitionTime: now},
		},
		Network: &fleetv1.NetworkStatus{Interfaces: []fleetv1.NetworkInterfaceStatus{{Name: "eth0", Conditions: []metav1.Condition{
			{Type: "Programmed", Status: metav1.ConditionUnknown, Reason: "NotReported"},
		}}}},
	}
	got := preserveRequest(current, next)
	for kind, want := range map[string]metav1.Time{"Bound": then, "Ready": now, "NetworkReady": now} {
		if found := apiMeta.FindStatusCondition(got.Conditions, kind); found == nil || !found.LastTransitionTime.Equal(&want) {
			t.Fatalf("%s condition = %#v, want lastTransitionTime %s", kind, found, want)
		}
	}
	if found := got.Network.Interfaces[0].Conditions[0]; !found.LastTransitionTime.Equal(&then) {
		t.Fatalf("interface condition = %#v, want lastTransitionTime %s", found, then)
	}
}

// An interface condition that carries the network owner's time shows that
// time, and a newer one is written even when nothing else changed: the status
// changed and changed back between two writes. One without a time keeps the
// time it had while its status is the same, and causes no write.
func TestInterfaceConditionsShowTheNetworkOwnersTime(t *testing.T) {
	then := metav1.NewTime(time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC))
	later := metav1.NewTime(time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC))
	status := func(conditions ...metav1.Condition) fleetv1.MachineStatus {
		return fleetv1.MachineStatus{Network: &fleetv1.NetworkStatus{Interfaces: []fleetv1.NetworkInterfaceStatus{{Name: "eth0", Conditions: conditions}}}}
	}
	timeOf := func(status fleetv1.MachineStatus, kind string) metav1.Time {
		return apiMeta.FindStatusCondition(status.Network.Interfaces[0].Conditions, kind).LastTransitionTime
	}
	allocated := metav1.Condition{Type: "Allocated", Status: metav1.ConditionTrue, Reason: "Allocated", LastTransitionTime: then}
	silent := metav1.Condition{Type: "Programmed", Status: metav1.ConditionUnknown, Reason: "NotReported"}

	first := preserveRequest(fleetv1.MachineStatus{}, status(allocated, silent))
	stamped := timeOf(first, "Programmed")
	if got := timeOf(first, "Allocated"); !got.Equal(&then) || stamped.IsZero() {
		t.Fatalf("first times = %s and %s, want %s and the current time", got, stamped, then)
	}
	same := preserveRequest(first, status(allocated, silent))
	if got := timeOf(same, "Programmed"); !got.Equal(&stamped) || !sameStatus(first, same) {
		t.Fatalf("unchanged conditions moved from %s to %s, or are written again", stamped, got)
	}

	allocated.LastTransitionTime = later
	flipped := preserveRequest(first, status(allocated, silent))
	if got := timeOf(flipped, "Allocated"); !got.Equal(&later) {
		t.Fatalf("lastTransitionTime = %s, want the network owner's %s", got, later)
	}
	if sameStatus(first, flipped) {
		t.Fatal("the network owner's newer time is not written")
	}

	silent.Status = metav1.ConditionFalse
	if got := timeOf(preserveRequest(status(metav1.Condition{Type: "Programmed", Status: metav1.ConditionUnknown, LastTransitionTime: then}), status(silent)), "Programmed"); got.IsZero() || got.Equal(&then) {
		t.Fatalf("a changed condition without a time shows %s, want the current time", got)
	}
}
