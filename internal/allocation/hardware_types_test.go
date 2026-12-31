package allocation

import (
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/custody"
)

// A profile that names drive media and interface and a port's type and speed
// matches a
// server whose commissioning recorded them, as a site records them from the
// BMC. A server commissioned by an earlier build recorded none of them and
// does not match until it is commissioned again.
func TestAProfileNamingDriveAndPortTypesMatchesACommissionedServer(t *testing.T) {
	five, two := int64(5), int64(2)
	profile := fleetv1.MachineProfileSpec{
		CPU:        fleetv1.CPURequirement{Architecture: "amd64", Cores: 64},
		Memory:     fleetv1.MemoryRequirement{Capacity: "512Gi"},
		Disks:      []fleetv1.DiskRequirement{{Name: "data", Count: fleetv1.Constraint{Exact: &five}, Capacity: fleetv1.QuantityConstraint{Min: "30T"}, Media: "SSD", Interface: "NVMe"}},
		Interfaces: []fleetv1.InterfaceRequirement{{Name: "uplink-a", Type: "Ethernet", Speed: fleetv1.QuantityConstraint{Exact: "100G"}}, {Name: "uplink-b", Type: "Ethernet", Speed: fleetv1.QuantityConstraint{Exact: "100G"}}},
	}
	server := func(types bool) fleetv1.Hardware {
		hw := &ops.InspectedHardware{CPU: ops.InspectedCPU{Architecture: "amd64", Sockets: 2, Cores: 64}, Memory: "512Gi"}
		for _, name := range []string{"Disk.Bay.0", "Disk.Bay.1", "Disk.Bay.2", "Disk.Bay.3", "Disk.Bay.4"} {
			disk := ops.InspectedDisk{Name: name, Capacity: "30720G"}
			if types {
				disk.Media, disk.Interface = "SSD", "NVMe"
			}
			hw.Disks = append(hw.Disks, disk)
		}
		for i := range two {
			nic := ops.InspectedInterface{Name: "NIC.Slot.1-" + string(rune('1'+i)), Speed: "100000Mbps"}
			if types {
				nic.Type = "Ethernet"
			}
			hw.Interfaces = append(hw.Interfaces, nic)
		}
		return capacity.Hardware(custody.CapacityProjection{Hardware: hw})
	}
	if !matches(profile, server(true)) {
		t.Fatal("a server with five NVMe SSDs and two Ethernet ports does not match a profile that names them")
	}
	if matches(profile, server(false)) {
		t.Fatal("a server whose commissioning recorded no types matches a profile that names them")
	}
	// The site records an unmapped media as empty, which a profile that
	// names one does not match.
	hdd := server(true)
	hdd.Disks[0].Media = ""
	if matches(profile, hdd) {
		t.Fatal("a drive of unknown media counts toward a profile that names SSD")
	}
	// A port recorded at another speed does not count toward 100G.
	slow := server(true)
	slow.Interfaces[0].Speed = "25000Mbps"
	if matches(profile, slow) {
		t.Fatal("a 25G port counts toward a profile that names 100G")
	}
}

func TestSpeedQuantityReadsCommissionedSpeeds(t *testing.T) {
	for in, want := range map[string]string{"100000Mbps": "100000M", "1000Mbps": "1000M", "100G": "100G", "25000000000": "25000000000", "Mbps": "Mbps", "1.5Mbps": "1.5Mbps", "": ""} {
		if got := speedQuantity(in); got != want {
			t.Errorf("speedQuantity(%q) = %q, want %q", in, got, want)
		}
	}
	if !matchesQuantity(fleetv1.QuantityConstraint{Exact: "100G"}, speedQuantity("100000Mbps")) || !matchesQuantity(fleetv1.QuantityConstraint{Min: "10G"}, speedQuantity("25000Mbps")) ||
		matchesQuantity(fleetv1.QuantityConstraint{Min: "100G"}, speedQuantity("25000Mbps")) {
		t.Fatal("a commissioned speed does not compare by value")
	}
}
