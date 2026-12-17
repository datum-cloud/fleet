package bmcdiscovery

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/bmctest"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

type recorded struct {
	status metav1.ConditionStatus
	reason string
}

func faultHarness(t *testing.T, bmc *bmctest.Server, timeout time.Duration) *harness {
	t.Helper()
	h := newHarness(t, device("example-device-01", bmc.URL), secret("example-device-01", bmc.Pin))
	h.r.BMC = RedfishBMC{Timeout: timeout}
	return h
}

func requireRecorded(t *testing.T, status inventory.DeviceStatus, want map[string]recorded) {
	t.Helper()
	for kind, expected := range want {
		if got := condition(t, status, kind); got.Status != expected.status || got.Reason != expected.reason {
			t.Errorf("%s = %+v, want %+v", kind, got, expected)
		}
	}
}

func TestWhatDiscoveryRecordsForEachBMCFault(t *testing.T) {
	forbidden := bmctest.Fault{RefuseStatus: http.StatusForbidden}
	stuck := map[string]recorded{
		inventory.ConditionReachable:     {metav1.ConditionTrue, ReasonServiceRootUnreadable},
		inventory.ConditionAuthenticated: {metav1.ConditionUnknown, ReasonRedfishStuck},
		inventory.ConditionDiscovered:    {metav1.ConditionFalse, ReasonRedfishStuck},
	}
	for name, test := range map[string]struct {
		fault   bmctest.Fault
		timeout time.Duration
		want    map[string]recorded
	}{
		"the System fails and the rest answers": {bmctest.SystemFails, 5 * time.Second, map[string]recorded{
			inventory.ConditionReachable:     {metav1.ConditionTrue, ReasonServiceRootRead},
			inventory.ConditionAuthenticated: {metav1.ConditionUnknown, ReasonReadFailed},
			inventory.ConditionDiscovered:    {metav1.ConditionUnknown, ReasonSystemUnanswered},
		}},
		"Redfish refuses everyone with 401": {bmctest.RefusesEveryone, 5 * time.Second, stuck},
		"Redfish refuses everyone with 403": {forbidden, 5 * time.Second, stuck},
		"Redfish never replies": {bmctest.NeverReplies, time.Second, map[string]recorded{
			inventory.ConditionReachable:     {metav1.ConditionTrue, ReasonServiceRootUnreadable},
			inventory.ConditionAuthenticated: {metav1.ConditionUnknown, ReasonReadFailed},
			inventory.ConditionDiscovered:    {metav1.ConditionUnknown, ReasonReadFailed},
		}},
		"the TLS handshake never finishes": {bmctest.NeverHandshakes, time.Second, map[string]recorded{
			inventory.ConditionReachable:     {metav1.ConditionFalse, ReasonConnectFailed},
			inventory.ConditionAuthenticated: {metav1.ConditionUnknown, ReasonNotAttempted},
			inventory.ConditionDiscovered:    {metav1.ConditionUnknown, ReasonUnreachable},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := bmctest.New(t, test.fault)
			h := faultHarness(t, bmc, test.timeout)
			h.reconcile(t, "example-device-01")
			got := h.get(t, "example-device-01")
			requireRecorded(t, got.Status, test.want)
			if fault, want := custody.BMCFault(got), test.want[inventory.ConditionDiscovered].reason; fault != want {
				t.Errorf("custody reads the fault as %q, want %q", fault, want)
			}
			if slices.ContainsFunc(bmc.Requests(), func(request string) bool { return !strings.HasPrefix(request, "GET ") }) {
				t.Errorf("discovery sent more than reads: %v", bmc.Requests())
			}

			bmc.Restart()
			h.r.BMC = RedfishBMC{Timeout: 5 * time.Second}
			h.now = h.now.Add(2 * time.Hour)
			h.reconcile(t, "example-device-01")
			got = h.get(t, "example-device-01")
			requireRecorded(t, got.Status, map[string]recorded{
				inventory.ConditionReachable:     {metav1.ConditionTrue, ReasonServiceRootRead},
				inventory.ConditionAuthenticated: {metav1.ConditionTrue, ReasonCredentialAccepted},
				inventory.ConditionDiscovered:    {metav1.ConditionTrue, ReasonInventoryRead},
			})
			if fault := custody.BMCFault(got); fault != "" {
				t.Errorf("after a restart custody reads the fault as %q", fault)
			}
		})
	}
}

func TestPollingTheSystemUsesUpTheReadsAnMSIControllerServes(t *testing.T) {
	const reads = 5
	bmc := bmctest.New(t, bmctest.Fault{SystemReads: reads})
	h := faultHarness(t, bmc, 5*time.Second)
	client, err := redfish.NewPinnedClient(bmc.URL, bmctest.Username, bmctest.Password, bmc.Pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	system := redfish.System{Path: bmctest.SystemPath, ID: bmctest.SystemID, UUID: bmctest.SystemUUID}
	for read := range reads {
		if _, err := client.Observe(context.Background(), system); err != nil {
			t.Fatalf("read %d of %d: %v", read+1, reads, err)
		}
	}
	h.reconcile(t, "example-device-01")
	requireRecorded(t, h.get(t, "example-device-01").Status, map[string]recorded{
		inventory.ConditionDiscovered: {metav1.ConditionUnknown, ReasonSystemUnanswered},
	})
}
