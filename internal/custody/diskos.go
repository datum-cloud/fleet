package custody

import (
	"encoding/json"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/cleaning"
)

// DiskRole is what an operation of a kind does to the server's boot disk.
type DiskRole string

const (
	// DiskInstalls writes an image to the boot disk. A success proves the
	// image is there.
	DiskInstalls DiskRole = "Installs"
	// DiskErases erases every drive of the server. A success proves each
	// planned drive erased.
	DiskErases DiskRole = "Erases"
	// DiskClearsOthers clears disks other than the install target. A
	// success proves nothing about the boot disk.
	DiskClearsOthers DiskRole = "ClearsOthers"
)

func (r DiskRole) known() bool {
	return r == DiskInstalls || r == DiskErases || r == DiskClearsOthers
}

// DiskAfter is the boot disk record once an operation ended with result,
// from the record before it. It reads only the outcome the coordinator
// decided, for an install the image the operation recorded, and for a wipe
// whether its accepted evidence records each drive. It never reads progress
// or messages. A kind with no disk role, and an outcome that
// proves nothing was sent or the disk unchanged, keep the record as it was.
// Anything else that is not a proven success reads Unknown.
//
// drives are the server's drives from discovery's last clean read, or none
// without one. An install's record keeps them, or says it read none, and a
// wipe's keeps the drives its evidence erased.
func DiskAfter(previous *ops.DiskOperatingSystem, role DiskRole, result ops.OperationResult, image *ops.DiskImage, drives []string) *ops.DiskOperatingSystem {
	if !role.known() {
		return previous
	}
	outcome := result.Outcome
	if outcome != nil && (outcome.DiskEffect == ops.DiskNothingSent || outcome.DiskEffect == ops.DiskUnchanged) {
		return previous
	}
	at := second(result.FinishedAt)
	since := &at
	operation := &ops.FencedOperation{OperationReference: result.OperationReference, Fence: result.Fence}
	unknown := func(reason ops.DiskOSReason) *ops.DiskOperatingSystem {
		return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: reason, Operation: operation, Since: since}
	}
	succeeded := result.Phase == ops.PhaseSucceeded && outcome != nil && outcome.Result == ops.ResultSucceeded && outcome.DiskEffect == ops.DiskWritten
	switch role {
	case DiskInstalls:
		switch {
		case !succeeded || outcome.DiskProof != ops.ProofInstallerWritten:
			return unknown(ops.DiskOSInstallNotCompleted)
		case image == nil || image.Name == "":
			return unknown(ops.DiskOSImageNotRecorded)
		}
		installed, installedAt := *image, at
		read := serialSet(drives)
		return &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &installed, InstalledAt: &installedAt, Operation: operation, Since: since, DriveSerials: read, DrivesUnread: read == nil}
	case DiskErases:
		erased := erasedDrives(result.Evidence)
		switch {
		case !succeeded || outcome.DiskProof != ops.ProofErased:
			return unknown(ops.DiskOSWipeNotCompleted)
		case len(erased) == 0:
			return unknown(ops.DiskOSWipeNotProven)
		}
		return &ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Operation: operation, Since: since, DriveSerials: erased}
	}
	return unknown(ops.DiskOSDisksWiped)
}

// erasedDrives returns, by serial number, the drives a wipe's accepted
// evidence records erasing, or none. Custody accepts a success that names
// its drives only by name, which shows no physical drive erased, so that
// success does not show the boot disk blank. With drive records, the success
// passed WipeProvesDrives, which checks each planned drive.
func erasedDrives(evidence *runtime.RawExtension) []string {
	if evidence == nil {
		return nil
	}
	var wipe ops.WipeEvidence
	if json.Unmarshal(evidence.Raw, &wipe) != nil {
		return nil
	}
	serials := make([]string, 0, len(wipe.Drives))
	for _, drive := range wipe.Drives {
		serials = append(serials, drive.SerialNumber)
	}
	return serialSet(serials)
}

// serialSet is serials as a record keeps them: lowercase, without
// placeholders or repeats, sorted. It is nil when none is left.
func serialSet(serials []string) []string {
	var out []string
	for _, serial := range serials {
		if key := identityKey(serial); key != "" && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// readDrives are the serial numbers of the drives discovery last read in
// the Device's System, and whether that read is clean. A clean read lists at
// least one drive, and every drive but the BMC's virtual media has a serial
// that identifies it. Only a clean read can make a record or end one by its
// set of drives; a serial from any read still shows where that drive is.
func readDrives(device *inventory.Device) ([]string, bool) {
	storage := cleaning.StorageOf(device)
	if storage == nil {
		return nil, false
	}
	physical, blank := 0, false
	serials := make([]string, 0, len(storage.Drives))
	for _, drive := range storage.Drives {
		if cleaning.VirtualMedia(drive) {
			continue
		}
		physical++
		blank = blank || identityKey(drive.SerialNumber) == ""
		serials = append(serials, drive.SerialNumber)
	}
	return serialSet(serials), physical > 0 && !blank
}

// cleanDrives are the drives of the Device's last clean read, or none.
func cleanDrives(device *inventory.Device) []string {
	if drives, clean := readDrives(device); clean {
		return drives
	}
	return nil
}

// installedImage is the image a DeviceInstallation wrote, with the label and
// build date the allocator recorded on it when they are valid.
func installedImage(operation ops.Operation) *ops.DiskImage {
	installation, ok := operation.(*ops.DeviceInstallation)
	if !ok || installation == nil || installation.Spec.Image.Name == "" {
		return nil
	}
	image := &ops.DiskImage{Name: installation.Spec.Image.Name}
	if name := installation.Annotations[ops.AnnotationImageDisplayName]; catalog.ValidDisplayName(name) {
		image.DisplayName = name
	}
	if date := installation.Annotations[ops.AnnotationImageBuildDate]; catalog.ValidBuildDate(date) {
		image.BuildDate = date
	}
	return image
}

// recordDisk updates custody's boot disk record for the operation that
// ends with result, in the same write. operation is the operation the
// coordinator read for the result, or nil.
//
// device is the Device as read for the result, or nil.
func (c *Coordinator) recordDisk(spec *ops.DeviceCustodySpec, result ops.OperationResult, operation ops.Operation, device *inventory.Device) {
	kind := c.Registry.Kind(result.Kind)
	if kind == nil || kind.Disk == "" {
		return
	}
	var image *ops.DiskImage
	if kind.Disk == DiskInstalls && operation != nil && admittedAt(operation, result.Fence) {
		image = installedImage(operation)
	}
	spec.OperatingSystem = DiskAfter(spec.OperatingSystem, kind.Disk, result, image, cleanDrives(device))
}

// diskAdopted is the record an adoption's claim for allocation writes over
// previous: the server runs a workload Fleet did not install. The adoption
// is the newer word on the server, so it replaces any record, and keeps
// that record to put back if the claim is undone. Over an earlier adoption
// it keeps what that one replaced. drives are the server's drives from
// discovery's last clean read, or none without one.
func diskAdopted(previous *ops.DiskOperatingSystem, allocation string, at time.Time, drives []string) *ops.DiskOperatingSystem {
	adoption := &ops.DiskAdoption{Allocation: allocation}
	switch {
	case previous == nil:
	case previous.State == ops.DiskOSExistingSystem && previous.Adoption != nil:
		adoption.Replaced = previous.Adoption.Replaced
	default:
		adoption.Replaced = &ops.DiskReplaced{State: previous.State, Image: previous.Image, InstalledAt: previous.InstalledAt, Operation: previous.Operation,
			Reason: previous.Reason, Since: previous.Since, DriveSerials: previous.DriveSerials, DrivesUnread: previous.DrivesUnread}
	}
	read := serialSet(drives)
	return &ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem, Since: secondAt(at), DriveSerials: read, DrivesUnread: read == nil, Adoption: adoption}
}

// diskUnadopted is the record once the claim for allocation is undone with
// nothing run since: the record that claim replaced. Any other record stays.
func diskUnadopted(record *ops.DiskOperatingSystem, allocation string) *ops.DiskOperatingSystem {
	if record == nil || record.State != ops.DiskOSExistingSystem || record.Adoption == nil || record.Adoption.Allocation != allocation {
		return record
	}
	replaced := record.Adoption.Replaced
	if replaced == nil {
		return nil
	}
	state := replaced.State
	if state == "" {
		// Before a replaced record kept its state, only an Unknown one was.
		state = ops.DiskOSUnknown
	}
	return &ops.DiskOperatingSystem{State: state, Image: replaced.Image, InstalledAt: replaced.InstalledAt, Operation: replaced.Operation,
		Reason: replaced.Reason, Since: replaced.Since, DriveSerials: replaced.DriveSerials, DrivesUnread: replaced.DrivesUnread}
}

// diskDrivesChanged returns why the named server's record no longer
// describes its disks, or "". Discovery reads at or after the record's time
// count:
//   - DriveMoved: a drive the record was made on is read in another Device
//     that is not a record of the same server;
//   - DrivesChanged: the server's own clean read lists another set of drives
//     than the record was made on.
//
// An absent or Unknown record has nothing to lose. A record made without a
// clean read lists no drives, so its server's own read does not end it.
func diskDrivesChanged(devices []inventory.Device, spec ops.DeviceCustodySpec, name string) ops.DiskOSReason {
	record := spec.OperatingSystem
	if record == nil || record.State == ops.DiskOSUnknown || record.Since == nil {
		return ""
	}
	self := deviceNamed(devices, name)
	for index := range devices {
		other := &devices[index]
		if other.Name == name || self != nil && sameChassis(self, other) || !readSince(other, record.Since) {
			continue
		}
		if drives, _ := readDrives(other); slices.ContainsFunc(drives, func(serial string) bool { return slices.Contains(record.DriveSerials, serial) }) {
			return ops.DiskOSDriveMoved
		}
	}
	if record.DrivesUnread || !readSince(self, record.Since) {
		return ""
	}
	if drives, clean := readDrives(self); clean && !slices.Equal(drives, serialSet(record.DriveSerials)) {
		return ops.DiskOSDrivesChanged
	}
	return ""
}

// diskDrivesRead returns the drives to record on the named server's record
// made without a clean read, from the server's first clean read at or after
// the record's time, or none.
func diskDrivesRead(devices []inventory.Device, spec ops.DeviceCustodySpec, name string) []string {
	record := spec.OperatingSystem
	if record == nil || !record.DrivesUnread || record.State == ops.DiskOSUnknown || record.Since == nil {
		return nil
	}
	self := deviceNamed(devices, name)
	if !readSince(self, record.Since) {
		return nil
	}
	return cleanDrives(self)
}

func deviceNamed(devices []inventory.Device, name string) *inventory.Device {
	for index := range devices {
		if devices[index].Name == name {
			return &devices[index]
		}
	}
	return nil
}

// readSince reports whether discovery read the Device at or after since.
func readSince(device *inventory.Device, since *metav1.Time) bool {
	if device == nil || device.Status.Discovery == nil || device.Status.Discovery.Inventory == nil {
		return false
	}
	return !device.Status.Discovery.Inventory.ObservedAt.Before(since)
}

// diskDrivesUnknown is the record once the server's drives are not the ones
// its record was made on.
func diskDrivesUnknown(reason ops.DiskOSReason, at time.Time) *ops.DiskOperatingSystem {
	return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: reason, Since: secondAt(at)}
}

// diskRecreated is the record once custody follows a new incarnation of its
// Device, which may be another server.
func diskRecreated(at time.Time) *ops.DiskOperatingSystem {
	return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSDeviceRecreated, Since: secondAt(at)}
}

func secondAt(at time.Time) *metav1.Time {
	whole := second(metav1.NewTime(at))
	return &whole
}
