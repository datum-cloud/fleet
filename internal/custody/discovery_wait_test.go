package custody

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

func TestStaleDiscoveryWaitNamesTheLastFailedRead(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	read := metav1.NewTime(now.Add(-2 * time.Hour))
	endpoint := "https://192.0.2.10:443"
	device := func(discovered metav1.Condition) *inventory.Device {
		return &inventory.Device{
			ObjectMeta: metav1.ObjectMeta{Name: "node7", Generation: 1},
			Spec:       inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: endpoint}, Identity: inventory.DeviceIdentity{SystemUUID: "00000000-0000-4000-8000-000000000001"}},
			Status: inventory.DeviceStatus{
				Discovery: &inventory.DeviceDiscovery{
					TLS:       &inventory.ObservedTLS{ObservedAt: read, Endpoint: endpoint, PublicKeySHA256: strings.Repeat("a", 64)},
					Inventory: &inventory.ObservedInventory{ObservedAt: read, Endpoint: endpoint},
				},
				Conditions: []metav1.Condition{
					{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, Reason: "Matched", ObservedGeneration: 1},
					discovered,
				},
			},
		}
	}
	failed := metav1.Condition{Type: inventory.ConditionDiscovered, Status: metav1.ConditionUnknown, Reason: ReasonBMCSystemUnanswered,
		Message: "the BMC answered for the rest of its Redfish service but not for the System: ComputerSystem 1: redfish: HTTP 500"}
	refusal := identityRefusal(device(failed), now, time.Hour)
	if refusal == nil || refusal.Reason != ReasonDiscoveryNotCurrent || !refusal.Retry ||
		!strings.Contains(refusal.Message, "its last read failed (BMCSystemUnanswered): ") || !strings.Contains(refusal.Message, "ComputerSystem 1: redfish: HTTP 500") {
		t.Fatalf("refusal = %+v, want the wait to name the failed read", refusal)
	}
	completed := metav1.Condition{Type: inventory.ConditionDiscovered, Status: metav1.ConditionTrue, Reason: "InventoryRead", Message: "managers, systems and their Ethernet interfaces were read"}
	refusal = identityRefusal(device(completed), now, time.Hour)
	if refusal == nil || refusal.Reason != ReasonDiscoveryNotCurrent || strings.Contains(refusal.Message, "last read failed") {
		t.Fatalf("refusal = %+v, want no failure named for a read that completed", refusal)
	}
}
