package cleaning

import (
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

// TestStorageOfOmitsEmptyRemovableSlots: a BMC's empty virtual-media slots
// are not drives, and a USB drive that reports a capacity still is.
func TestStorageOfOmitsEmptyRemovableSlots(t *testing.T) {
	device := &inventory.Device{}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{Storage: &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{
		{ID: "nvme", SerialNumber: "A", Protocol: "NVMe", CapacityBytes: 1},
		{ID: "slot", SerialNumber: "B", Protocol: "USB"},
		{ID: "stick", SerialNumber: "C", Protocol: "USB", CapacityBytes: 1},
	}}}}}}
	storage := StorageOf(device)
	if len(storage.Drives) != 2 || storage.Drives[0].ID != "nvme" || storage.Drives[1].ID != "stick" {
		t.Fatalf("drives %+v", storage.Drives)
	}
	if len(device.Status.Discovery.Inventory.Systems[0].Storage.Drives) != 3 {
		t.Fatal("the Device's observation changed")
	}
}
