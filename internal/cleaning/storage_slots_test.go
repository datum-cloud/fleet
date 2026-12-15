package cleaning

import (
	"errors"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

func TestStorageOfOmitsOnlyBaysReportedEmpty(t *testing.T) {
	device := &inventory.Device{}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{Storage: &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{
		{ID: "nvme", SerialNumber: "A", Protocol: "NVMe", CapacityBytes: 1},
		{ID: "slot", SerialNumber: "B", Protocol: "USB", Absent: true},
		{ID: "bay", Protocol: "NVMe", Absent: true},
		{ID: "stick", SerialNumber: "C", Protocol: "USB", CapacityBytes: 1},
		{ID: "sd", SerialNumber: "D", Protocol: "USB"},
		{ID: "anonymous", Protocol: "USB"},
		{ID: "contradictory", SerialNumber: "E", Protocol: "USB", CapacityBytes: 1, Absent: true},
	}}}}}}
	storage := StorageOf(device)
	var ids []string
	for _, d := range storage.Drives {
		ids = append(ids, d.ID)
	}
	if len(ids) != 5 || ids[0] != "nvme" || ids[1] != "stick" || ids[2] != "sd" || ids[3] != "anonymous" || ids[4] != "contradictory" {
		t.Fatalf("drives %v", ids)
	}
	if len(device.Status.Discovery.Inventory.Systems[0].Storage.Drives) != 7 {
		t.Fatal("the Device's observation changed")
	}
}

func TestDrivesWithoutCapacityOrReportedAbsentAreUncovered(t *testing.T) {
	policy := purgePolicy()
	manifest, err := Manifest(policy, storage(nvme("SN-A", "EX1.3")))
	if err != nil {
		t.Fatal(err)
	}
	noCapacity := nvme("SN-B", "EX1.3")
	noCapacity.CapacityBytes = 0
	absent := nvme("SN-C", "EX1.3")
	absent.Absent = true
	for name, extra := range map[string]inventory.ObservedDrive{"no capacity": noCapacity, "absent with a capacity": absent} {
		if _, err := Manifest(policy, storage(nvme("SN-A", "EX1.3"), extra)); !errors.Is(err, ErrUncovered) {
			t.Errorf("%s: manifest err = %v, want ErrUncovered", name, err)
		}
		plan, err := Plan(policy, manifest, storage(nvme("SN-A", "EX1.3"), extra), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan) != 2 || plan[0].State != "" || plan[1].SerialNumber != extra.SerialNumber || plan[1].State != ops.DriveUncovered || Cleanable(plan) {
			t.Errorf("%s: plan = %+v", name, plan)
		}
		pinned := extra
		pinned.CapacityBytes, pinned.Absent = 3840755982336, false
		pins, err := Manifest(policy, storage(pinned))
		if err != nil {
			t.Fatal(err)
		}
		plan, err = Plan(policy, pins, storage(extra), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan) != 1 || plan[0].State != ops.DriveUncovered {
			t.Errorf("%s pinned: plan = %+v", name, plan)
		}
	}
}

func TestStorageOfOmitsTheBMCsOwnVirtualMedia(t *testing.T) {
	for _, model := range []string{"Virtual Cdrom Device", "Virtual HDisk Device"} {
		virtual := inventory.ObservedDrive{ID: "virtual", Model: model, Protocol: "USB", MediaType: "HDD"}
		withCapacity, otherBus := virtual, virtual
		withCapacity.ID, withCapacity.CapacityBytes = "with-capacity", 1
		otherBus.ID, otherBus.Protocol = "other-bus", "SATA"
		nearMiss := inventory.ObservedDrive{ID: "near-miss", Model: model + " 2", Protocol: "USB", MediaType: "HDD"}
		otherCase := inventory.ObservedDrive{ID: "other-case", Model: strings.ToLower(model), Protocol: "USB", MediaType: "HDD"}
		device := &inventory.Device{}
		device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{Storage: &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{
			nvme("SN-A", "EX1.3"), virtual, withCapacity, otherBus, nearMiss, otherCase,
		}}}}}}
		var ids []string
		for _, d := range StorageOf(device).Drives {
			ids = append(ids, d.ID)
		}
		if strings.Join(ids, ",") != "SN-A,with-capacity,other-bus,near-miss,other-case" {
			t.Errorf("%s: drives %v", model, ids)
		}
	}
}
