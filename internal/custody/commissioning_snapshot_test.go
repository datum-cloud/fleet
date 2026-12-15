package custody

import (
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The commissioning snapshot names the Redfish System discovery read with
// the Device's recorded UUID, so a site needs no enrollment to find it. A
// Device discovery has not read records none, and the site then refuses.
func TestTheCommissioningSnapshotNamesTheDiscoveredSystem(t *testing.T) {
	const uuid = "00000000-0000-4000-8000-000000000001"
	device := &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: "SERIAL-1", SystemUUID: uuid}}}
	extra := DeviceCommissioningKind().SnapshotExtra(&Admission{Device: device})
	if _, named := extra[SnapshotSystemID]; named || extra[SnapshotSerialNumber] != "SERIAL-1" {
		t.Fatalf("snapshot before discovery = %v", extra)
	}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: metav1.NewTime(time.Now()),
		Systems: []inventory.ObservedSystem{{ID: "Other", UUID: "00000000-0000-4000-8000-000000000002"}, {ID: "Self", UUID: uuid}}}}
	extra = DeviceCommissioningKind().SnapshotExtra(&Admission{Device: device})
	if extra[SnapshotSystemID] != "Self" || extra[SnapshotSerialNumber] != "SERIAL-1" {
		t.Fatalf("snapshot after discovery = %v", extra)
	}
}
