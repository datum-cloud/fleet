package bmcdiscovery

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
)

const powerDevice = "example-device-power"

// powerHarness is a Device with a recorded system UUID, discovered once at
// t0, with power reads every five minutes.
func powerHarness(t *testing.T) (*harness, types.UID) {
	t.Helper()
	d := device(powerDevice, "https://192.0.2.10:443")
	d.UID = "device-power"
	d.Spec.Identity.SystemUUID = system().UUID
	h := newHarness(t, d, secret(powerDevice, pinA))
	h.r.PowerInterval = DefaultPowerReadInterval
	h.reconcile(t, powerDevice)
	return h, d.UID
}

// hold delivers a custody watch event for the Device, held by an allocation
// or by nothing, and reports whether it queued the Device.
func (h *harness) hold(uid types.UID, holder ops.HolderType) bool {
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer queue.ShutDown()
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: powerDevice, Namespace: deviceNS, Labels: map[string]string{ops.LabelDeviceUID: string(uid)}},
		Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: powerDevice}, Holder: ops.Holder{Type: holder}}}
	h.r.custodyEvents().Update(context.Background(), event.TypedUpdateEvent[*ops.DeviceCustody]{ObjectOld: state, ObjectNew: state}, queue)
	return queue.Len() == 1
}

func TestAHeldServerGetsAPowerReadEveryFiveMinutes(t *testing.T) {
	h, uid := powerHarness(t)
	if !h.hold(uid, ops.HolderAllocation) {
		t.Fatal("a server an allocation starts to hold was not queued for its first power read")
	}
	if h.hold(uid, ops.HolderAllocation) {
		t.Fatal("a second event for the same holder queued the server again")
	}
	h.bmc.inv.Systems[0].BootOverride = &redfish.BootOverride{Enabled: "Once", Target: "Pxe"}
	// Not yet due: the full read at t0 is the newest reading.
	h.now = t0.Add(time.Minute)
	if res := h.reconcile(t, powerDevice); res.RequeueAfter != 4*time.Minute {
		t.Fatalf("requeue = %v, want the four minutes to the power read", res.RequeueAfter)
	}
	if h.bmc.powerCalls() != 0 {
		t.Fatal("the power read ran before it was due")
	}
	h.now = t0.Add(5 * time.Minute)
	if res := h.reconcile(t, powerDevice); res.RequeueAfter != DefaultPowerReadInterval {
		t.Fatalf("requeue after the power read = %v", res.RequeueAfter)
	}
	power := h.get(t, powerDevice).Status.Discovery.Power
	if power == nil || power.State != "On" || !power.ObservedAt.Time.Equal(h.now) || power.Endpoint != "https://192.0.2.10:443" || power.SystemUUID != system().UUID ||
		power.BootOverride == nil || *power.BootOverride != (inventory.ObservedBootOverride{Enabled: "Once", Target: "Pxe"}) {
		t.Fatalf("power read = %+v", power)
	}
	if got := h.bmc.powers; len(got) != 1 || got[0] != "https://192.0.2.10:443 "+pinA+" "+system().UUID {
		t.Fatalf("power reads = %v, want one pinned read of the recorded system", got)
	}
	if probes, _ := h.bmc.calls(); probes != 1 {
		t.Fatalf("probes = %d: the power read made a full pass", probes)
	}
	// Events in between read nothing.
	h.now = t0.Add(7 * time.Minute)
	h.reconcile(t, powerDevice)
	h.now = t0.Add(10 * time.Minute)
	h.reconcile(t, powerDevice)
	if h.bmc.powerCalls() != 2 {
		t.Fatalf("power reads = %d, want two in ten minutes", h.bmc.powerCalls())
	}

	// A server the allocation no longer holds keeps the hourly pass only.
	if h.hold(uid, ops.HolderNone) {
		t.Fatal("a released server was queued")
	}
	h.now = t0.Add(20 * time.Minute)
	h.reconcile(t, powerDevice)
	if h.bmc.powerCalls() != 2 {
		t.Fatal("a server no allocation holds got a power read")
	}
}

func TestAFreeOrReplacedServerGetsNoPowerRead(t *testing.T) {
	h, _ := powerHarness(t)
	h.now = t0.Add(10 * time.Minute)
	h.reconcile(t, powerDevice)
	// Custody of another incarnation of the Device.
	h.hold("device-other", ops.HolderAllocation)
	h.now = t0.Add(20 * time.Minute)
	h.reconcile(t, powerDevice)
	if h.bmc.powerCalls() != 0 {
		t.Fatalf("power reads = %d", h.bmc.powerCalls())
	}
}

func TestAFailedPowerReadRecordsNothing(t *testing.T) {
	h, uid := powerHarness(t)
	h.hold(uid, ops.HolderAllocation)
	h.bmc.powerErr = errors.New("connection reset")
	h.now = t0.Add(5 * time.Minute)
	writes := len(h.writes)
	if res := h.reconcile(t, powerDevice); res.RequeueAfter != DefaultPowerReadInterval {
		t.Fatalf("requeue after a failed read = %v", res.RequeueAfter)
	}
	if h.get(t, powerDevice).Status.Discovery.Power != nil || len(h.writes) != writes {
		t.Fatal("a failed power read wrote the Device")
	}
	// The next read waits the interval, not the minimum contact interval.
	h.now = t0.Add(7 * time.Minute)
	h.reconcile(t, powerDevice)
	if h.bmc.powerCalls() != 1 {
		t.Fatalf("power reads = %d, want the failed one only", h.bmc.powerCalls())
	}
	h.bmc.powerErr = nil
	h.now = t0.Add(10 * time.Minute)
	h.reconcile(t, powerDevice)
	if h.get(t, powerDevice).Status.Discovery.Power == nil {
		t.Fatal("the next power read recorded nothing")
	}
}

func TestARefusedPowerReadWaitsForTheFullPass(t *testing.T) {
	h, uid := powerHarness(t)
	h.hold(uid, ops.HolderAllocation)
	h.bmc.powerErr = redfish.ErrUnauthorized
	for minutes := 5; minutes < 60; minutes += 5 {
		h.now = t0.Add(time.Duration(minutes) * time.Minute)
		h.reconcile(t, powerDevice)
	}
	if h.bmc.powerCalls() != 1 {
		t.Fatalf("power reads = %d: a refused credential was sent again before the full pass judged it", h.bmc.powerCalls())
	}
	h.bmc.powerErr = nil
	h.now = t0.Add(time.Hour)
	h.reconcile(t, powerDevice)
	h.now = t0.Add(time.Hour + 5*time.Minute)
	h.reconcile(t, powerDevice)
	if h.bmc.powerCalls() != 2 {
		t.Fatalf("power reads after the full pass = %d", h.bmc.powerCalls())
	}
}

func TestAPowerReadNeedsAnAcceptedCredentialAndTheApprovedPin(t *testing.T) {
	d := device(powerDevice, "https://192.0.2.10:443")
	d.UID = "device-power"
	d.Spec.Identity.SystemUUID = system().UUID
	h := newHarness(t, d, secret(powerDevice, ""))
	h.r.PowerInterval = DefaultPowerReadInterval
	h.reconcile(t, powerDevice)
	h.hold(d.UID, ops.HolderAllocation)
	h.now = t0.Add(10 * time.Minute)
	h.reconcile(t, powerDevice)
	if h.bmc.powerCalls() != 0 {
		t.Fatal("a power read sent a credential with no approved pin")
	}
}
