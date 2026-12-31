package capacity

import (
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// The sale record carries each drive's media and interface and each port's
// type from the commissioning evidence. Evidence from an earlier build has
// none of them and still projects, with them empty.
func TestHardwareCarriesInspectedTypes(t *testing.T) {
	inspected := &ops.InspectedHardware{CPU: ops.InspectedCPU{Architecture: "amd64", Cores: 2}, Memory: "2Gi",
		Disks:      []ops.InspectedDisk{{Name: "disk-0", Capacity: "64Gi", Media: "SSD", Interface: "NVMe"}, {Name: "disk-1", Capacity: "64Gi"}},
		Interfaces: []ops.InspectedInterface{{Name: "NIC0", MACAddress: "02:00:00:00:00:01", Speed: "1000Mbps", Type: "Ethernet"}, {Name: "NIC1"}}}
	got := Hardware(custody.CapacityProjection{Hardware: inspected})
	wantDisks := []metal.HardwareDisk{{Name: "disk-0", Capacity: "64Gi", Media: "SSD", Interface: "NVMe"}, {Name: "disk-1", Capacity: "64Gi"}}
	wantInterfaces := []metal.HardwareInterface{{Name: "NIC0", Type: "Ethernet", Speed: "1000Mbps"}, {Name: "NIC1"}}
	if len(got.Disks) != len(wantDisks) || got.Disks[0] != wantDisks[0] || got.Disks[1] != wantDisks[1] {
		t.Fatalf("disks = %+v, want %+v", got.Disks, wantDisks)
	}
	if len(got.Interfaces) != len(wantInterfaces) || got.Interfaces[0] != wantInterfaces[0] || got.Interfaces[1] != wantInterfaces[1] {
		t.Fatalf("interfaces = %+v, want %+v", got.Interfaces, wantInterfaces)
	}
}
