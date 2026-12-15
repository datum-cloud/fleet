package bmcdiscovery

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
)

func TestObservedStorageKeepsUnknownApartFromEmpty(t *testing.T) {
	many := make([]redfish.Drive, 32)
	for i := range many {
		many[i] = redfish.Drive{ID: "d", SerialNumber: strings.Repeat("s", 300), Revision: strings.Repeat("r", 100), CapacityBytes: -1, InVolume: i == 0}
	}
	inv := redfish.Inventory{Systems: []redfish.InventorySystem{
		{ID: "unknown"},
		{ID: "empty", StorageReported: true},
		{ID: "full", StorageReported: true, Drives: many, ResetTypesAdvertised: true, ResetTypes: []string{"On"}},
		{ID: "blank-id", StorageReported: true, Drives: []redfish.Drive{{ID: "Storage/1/Drives/0"}, {ID: "   "}}},
		{ID: "too-many", StorageReported: true, Drives: make([]redfish.Drive, 33)},
	}}
	out, _ := observedInventory(inv, metav1.Now(), "https://bmc.example")
	if system := out.Systems[2]; !system.ResetTypesObserved || len(system.ResetTypes) != 1 || system.ResetTypes[0] != "On" {
		t.Fatalf("drive inventory lost the System's reset capabilities: %+v", system.ResetTypes)
	}
	if out.Systems[0].Storage != nil {
		t.Fatal("a System that links no Storage must stay unknown")
	}
	if out.Systems[1].Storage == nil || len(out.Systems[1].Storage.Drives) != 0 {
		t.Fatal("a reported Storage with no drives is a verified empty list")
	}
	drives := out.Systems[2].Storage.Drives
	if out.Systems[3].Storage != nil || out.Systems[4].Storage != nil {
		t.Fatal("a drive that cannot be recorded, or too many drives, leaves storage unknown rather than looking complete")
	}
	if len(drives) != 32 || len(drives[0].SerialNumber) != 253 || len(drives[0].Firmware) != 63 || drives[0].CapacityBytes != 0 || !drives[0].InVolume {
		t.Fatalf("drives are bounded and clipped: %d, %+v", len(drives), drives[0])
	}
}

func TestObservedProcessorsAndMemoryKeepUnknownApartFromZero(t *testing.T) {
	n := func(v int) *int { return &v }
	g := func(v float64) *float64 { return &v }
	inv := redfish.Inventory{Systems: []redfish.InventorySystem{
		{ID: "full", Processors: &redfish.ProcessorSummary{Model: " Example CPU ", Count: n(2), CoreCount: n(64), LogicalProcessorCount: n(128)}, MemoryGiB: g(512)},
		{ID: "unknown"},
		{ID: "out-of-bounds", Processors: &redfish.ProcessorSummary{Count: n(65), CoreCount: n(-1), LogicalProcessorCount: n(16385)}, MemoryGiB: g(65537)},
		{ID: "partial", Processors: &redfish.ProcessorSummary{Count: n(1)}, MemoryGiB: g(0.5)},
	}}
	out, _ := observedInventory(inv, metav1.Now(), "https://bmc.example")
	full := out.Systems[0]
	if full.Processors == nil || *full.Processors != (inventory.ObservedProcessors{Model: "Example CPU", Sockets: 2, Cores: 64, Threads: 128}) || full.MemoryMiB != 524288 {
		t.Fatalf("full summary = %+v, %d MiB", full.Processors, full.MemoryMiB)
	}
	if out.Systems[1].Processors != nil || out.Systems[1].MemoryMiB != 0 {
		t.Fatal("a System that reports no summary must stay unknown")
	}
	if out.Systems[2].Processors != nil || out.Systems[2].MemoryMiB != 0 {
		t.Fatalf("out-of-bound values must be dropped, not recorded: %+v, %d", out.Systems[2].Processors, out.Systems[2].MemoryMiB)
	}
	if p := out.Systems[3].Processors; p == nil || p.Sockets != 1 || p.Cores != 0 || out.Systems[3].MemoryMiB != 512 {
		t.Fatalf("partial summary = %+v, %d MiB", p, out.Systems[3].MemoryMiB)
	}
}
