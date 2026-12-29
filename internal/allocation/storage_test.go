package allocation

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

func manifestDrive(name, serial string, protocol ops.DriveProtocol, media ops.MediaType, size int64) ops.ManifestDrive {
	return ops.ManifestDrive{Name: name, SerialNumber: serial, Model: "EXAMPLE-MODEL", Firmware: "EX01", Protocol: protocol, MediaType: media, CapacityBytes: size, Rule: "example"}
}

func TestStorageListsTheManifestAndMarksTheTargetBySerial(t *testing.T) {
	drives := []ops.ManifestDrive{
		manifestDrive("disk-0", "SYNTH0000000001", ops.ProtocolSATA, ops.MediaHDD, 4000787030016),
		manifestDrive("disk-1", "SYNTH0000000002", ops.ProtocolNVMe, ops.MediaSSD, 960197124096),
		manifestDrive("disk-2", "SYNTH0000000003", ops.ProtocolSAS, ops.MediaSSD, 1920383410176),
		manifestDrive("disk-3", "SYNTH0000000004", ops.ProtocolSATA, "", 0),
	}
	for _, test := range []struct {
		name    string
		targets []string
		drives  []ops.ManifestDrive
		boot    string
	}{
		{"serial target", []string{httpsboot.TargetDisk("SYNTH0000000002")}, drives, "disk-1"},
		// A plain name agrees with the site's enrolled disk by name only.
		{"plain manifest name", []string{"disk-2"}, drives, ""},
		{"no target", nil, drives, ""},
		{"two targets", []string{"disk-0", "disk-1"}, drives, ""},
		{"serial of no drive", []string{httpsboot.TargetDisk("SYNTH0000000009")}, drives, ""},
		{"malformed serial target", []string{httpsboot.TargetDiskPrefix + "bad serial"}, drives, ""},
		{"name of no drive", []string{"disk-9"}, drives, ""},
		{"serial shared by two drives", []string{httpsboot.TargetDisk("SYNTH0000000001")}, append(append([]ops.ManifestDrive(nil), drives...), manifestDrive("disk-4", "SYNTH0000000001", ops.ProtocolSATA, ops.MediaHDD, 1)), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			storage := Storage(fleetv1.MachineAllocationSpec{Drives: test.drives, TargetDisks: test.targets})
			if storage == nil || len(storage.Drives) != len(test.drives) {
				t.Fatalf("storage = %+v", storage)
			}
			var order []string
			boots := 0
			for _, drive := range storage.Drives {
				order = append(order, drive.Name)
				if drive.Boot {
					boots++
					if drive.Name != test.boot {
						t.Fatalf("boot drive = %s, want %q", drive.Name, test.boot)
					}
				}
			}
			if want := map[bool]int{true: 1, false: 0}[test.boot != ""]; boots != want {
				t.Fatalf("%d boot drives, want %d", boots, want)
			}
			// The boot drive comes first, then manifest order.
			var want []string
			if test.boot != "" {
				want = append(want, test.boot)
			}
			for _, drive := range test.drives {
				if drive.Name != test.boot {
					want = append(want, drive.Name)
				}
			}
			if !reflect.DeepEqual(order, want) {
				t.Fatalf("order = %v, want %v", order, want)
			}
		})
	}

	storage := Storage(fleetv1.MachineAllocationSpec{Drives: drives})
	want := []fleetv1.MachineDrive{
		{Name: "disk-0", SizeBytes: 4000787030016, Type: fleetv1.DriveHDD},
		{Name: "disk-1", SizeBytes: 960197124096, Type: fleetv1.DriveNVMe},
		{Name: "disk-2", SizeBytes: 1920383410176, Type: fleetv1.DriveSSD},
		{Name: "disk-3"},
	}
	if !reflect.DeepEqual(storage.Drives, want) {
		t.Fatalf("drives = %+v", storage.Drives)
	}
	// Nothing that names the physical drive reaches the Machine.
	encoded, err := json.Marshal(storage)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"SYNTH", "EXAMPLE-MODEL", "EX01", "serial", "model", "firmware", "rule"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("storage %s carries %q", encoded, private)
		}
	}
}

func TestStorageIsAbsentWithoutAManifest(t *testing.T) {
	if storage := Storage(fleetv1.MachineAllocationSpec{AllocationOnly: true, Drives: []ops.ManifestDrive{}}); storage != nil {
		t.Fatalf("allocation-only storage = %+v", storage)
	}
}

func TestMachineHardwareDropsDisksOnly(t *testing.T) {
	spec := fleetv1.MachineAllocationSpec{Hardware: fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64", Cores: 24}, Disks: []fleetv1.HardwareDisk{{Name: "disk-0", Capacity: "960Gi"}}}}
	hardware := MachineHardware(spec)
	if hardware.Disks != nil || hardware.CPU.Cores != 24 || len(spec.Hardware.Disks) != 1 {
		t.Fatalf("hardware = %+v, allocation %+v", hardware, spec.Hardware)
	}
}
