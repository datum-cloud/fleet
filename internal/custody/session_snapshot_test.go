package custody

import (
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A site serves a session from its admission snapshot, so the snapshot names
// the Redfish System discovery read with the Device's recorded UUID. A Device
// discovery has not read records none, and the site then refuses.
func TestTheSessionSnapshotNamesTheDiscoveredSystem(t *testing.T) {
	const uuid = "00000000-0000-4000-8000-000000000001"
	device := &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uuid}}}
	if extra := DeviceManagementSessionKind().SnapshotExtra(&Admission{Device: device}); extra[SnapshotSystemID] != "" {
		t.Fatalf("snapshot before discovery = %v", extra)
	}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: metav1.NewTime(time.Now()),
		Systems: []inventory.ObservedSystem{{ID: "Other", UUID: "00000000-0000-4000-8000-000000000002"}, {ID: "Self", UUID: uuid}}}}
	if extra := DeviceManagementSessionKind().SnapshotExtra(&Admission{Device: device}); extra[SnapshotSystemID] != "Self" {
		t.Fatalf("snapshot after discovery = %v", extra)
	}
}
