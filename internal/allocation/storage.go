package allocation

import (
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

// MachineHardware is the allocated hardware a Machine shows: the
// allocation's hardware without its disks, which Storage lists instead.
func MachineHardware(spec fleetv1.MachineAllocationSpec) fleetv1.Hardware {
	hardware := spec.Hardware
	hardware.Disks = nil
	return hardware
}

// Storage is the Machine's drive summary from its allocation's pinned drive
// manifest, or nil when the allocation pins none. The boot drive comes first,
// then the others in manifest order. The manifest's serial numbers resolve
// the install target and are never copied to the Machine.
func Storage(spec fleetv1.MachineAllocationSpec) *fleetv1.MachineStorage {
	if len(spec.Drives) == 0 {
		return nil
	}
	boot := bootDrive(spec)
	storage := &fleetv1.MachineStorage{Drives: make([]fleetv1.MachineDrive, 0, len(spec.Drives))}
	for index, drive := range spec.Drives {
		row := fleetv1.MachineDrive{Name: drive.Name, SizeBytes: max(drive.CapacityBytes, 0), Type: driveType(drive)}
		if index == boot {
			row.Boot = true
			storage.Drives = append([]fleetv1.MachineDrive{row}, storage.Drives...)
			continue
		}
		storage.Drives = append(storage.Drives, row)
	}
	return storage
}

// bootDrive is the index of the manifest drive the allocation's one install
// target names, or -1. A target by serial resolves to the drive with that
// serial; a plain name, which the allocator checked against the manifest, to
// the drive of that name. No target, more than one, or no single match marks
// none; size and order never choose it.
func bootDrive(spec fleetv1.MachineAllocationSpec) int {
	if len(spec.TargetDisks) != 1 {
		return -1
	}
	target := spec.TargetDisks[0]
	matches := func(drive ops.ManifestDrive) bool { return drive.Name == target }
	if strings.HasPrefix(target, httpsboot.TargetDiskPrefix) {
		serial, err := httpsboot.ParseTargetDisk(target)
		if err != nil {
			return -1
		}
		matches = func(drive ops.ManifestDrive) bool { return drive.SerialNumber == serial }
	}
	found := -1
	for index, drive := range spec.Drives {
		if !matches(drive) {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = index
	}
	return found
}

func driveType(drive ops.ManifestDrive) string {
	switch {
	case drive.Protocol == ops.ProtocolNVMe:
		return fleetv1.DriveNVMe
	case drive.MediaType == ops.MediaSSD:
		return fleetv1.DriveSSD
	case drive.MediaType == ops.MediaHDD:
		return fleetv1.DriveHDD
	}
	return ""
}
