package bmcdiscovery

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

const requestedDevice = "example-device-01"

func waitingInstallation(name string, deviceUID types.UID, created time.Time, status ops.OperationStatus) *ops.DeviceInstallation {
	return &ops.DeviceInstallation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: deviceNS, CreationTimestamp: metav1.NewTime(created), Labels: map[string]string{ops.LabelDeviceUID: string(deviceUID)}},
		Spec:       ops.DeviceInstallationSpec{OperationEnvelope: ops.OperationEnvelope{DeviceRef: ops.DeviceReference{Name: requestedDevice}}},
		Status:     status,
	}
}

func (h *harness) request(t *testing.T, installations ...client.Object) {
	t.Helper()
	scheme, err := NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	h.r.Requests = fake.NewClientBuilder().WithScheme(scheme).WithObjects(installations...).WithIndex(&ops.DeviceInstallation{}, RequestDeviceIndex, RequestDevice).Build()
}

func requestedHarness(t *testing.T) (*harness, types.UID) {
	t.Helper()
	d := device(requestedDevice, "https://192.0.2.10:443")
	d.UID = "device-requested"
	return newHarness(t, d, secret(requestedDevice, pinA)), d.UID
}

var waitingForDiscovery = ops.OperationStatus{Phase: ops.PhasePending, Reason: custody.ReasonDiscoveryNotCurrent, Message: "waiting for discovery to read the BMC again"}

func TestAnInstallationWaitingForDiscoveryGetsOneReadAtOnce(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.request(t, waitingInstallation("install-a", uid, t0.Add(5*time.Minute), waitingForDiscovery))

	h.now = t0.Add(10 * time.Minute)
	if res := h.reconcile(t, requestedDevice); res.RequeueAfter != time.Hour {
		t.Fatalf("requeue after the requested read = %v, want the interval", res.RequeueAfter)
	}
	if probes, invs := h.bmc.calls(); probes != 2 || invs != 2 {
		t.Fatalf("probes %d, inventory reads %d; want one more read for the waiting installation", probes, invs)
	}
	if got := h.get(t, requestedDevice).Status.Discovery.Inventory.ObservedAt.Time; !got.Equal(h.now.UTC().Truncate(time.Second)) {
		t.Fatalf("inventory observed at %v, want the requested read at %v", got, h.now)
	}

	h.now = t0.Add(12 * time.Minute)
	h.reconcile(t, requestedDevice)
	if probes, _ := h.bmc.calls(); probes != 2 {
		t.Fatalf("probes = %d; a request already answered must not contact the BMC again", probes)
	}
}

func TestARequestedReadRestartsTheBackoff(t *testing.T) {
	h, uid := requestedHarness(t)
	h.bmc.probeErr = redfish.ErrNoHandshake
	for range 10 {
		h.reconcile(t, requestedDevice)
		h.now = h.now.Add(2 * time.Hour)
	}
	h.request(t, waitingInstallation("install-a", uid, h.now.Add(-time.Minute), waitingForDiscovery))
	if res := h.reconcile(t, requestedDevice); res.RequeueAfter != 30*time.Second {
		t.Fatalf("retry after a requested read = %v, want the first backoff step", res.RequeueAfter)
	}
}

func TestOnlyAPendingInstallationOfThisDeviceRequestsARead(t *testing.T) {
	for name, installation := range map[string]*ops.DeviceInstallation{
		"another Device incarnation":   waitingInstallation("install-a", "device-other", t0.Add(5*time.Minute), waitingForDiscovery),
		"another pending reason":       waitingInstallation("install-a", "device-requested", t0.Add(5*time.Minute), ops.OperationStatus{Phase: ops.PhasePending, Reason: custody.ReasonOperationInProgress}),
		"an admitted installation":     waitingInstallation("install-a", "device-requested", t0.Add(5*time.Minute), ops.OperationStatus{Phase: ops.PhaseAdmitted}),
		"created before the last read": waitingInstallation("install-a", "device-requested", t0.Add(-time.Minute), waitingForDiscovery),
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := requestedHarness(t)
			h.reconcile(t, requestedDevice)
			h.request(t, installation)
			h.now = t0.Add(10 * time.Minute)
			h.reconcile(t, requestedDevice)
			if probes, _ := h.bmc.calls(); probes != 1 {
				t.Fatalf("probes = %d, want no extra read", probes)
			}
		})
	}
}

func TestARequestIsStillSubjectToTheEndpointGap(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.request(t, waitingInstallation("install-a", uid, t0.Add(10*time.Second), waitingForDiscovery))
	h.now = t0.Add(20 * time.Second)
	if res := h.reconcile(t, requestedDevice); res.RequeueAfter != 40*time.Second {
		t.Fatalf("requeue = %v, want the rest of the 1m endpoint gap", res.RequeueAfter)
	}
	if probes, _ := h.bmc.calls(); probes != 1 {
		t.Fatalf("probes = %d, want the gap kept", probes)
	}
	h.now = t0.Add(time.Minute)
	h.reconcile(t, requestedDevice)
	if probes, _ := h.bmc.calls(); probes != 2 {
		t.Fatalf("probes = %d, want the read once the gap passed", probes)
	}
}
