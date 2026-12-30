package custody

import (
	"encoding/json"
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
func DiskAfter(previous *ops.DiskOperatingSystem, role DiskRole, result ops.OperationResult, image *ops.DiskImage) *ops.DiskOperatingSystem {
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
		return &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &installed, InstalledAt: &installedAt, Operation: operation, Since: since}
	case DiskErases:
		switch {
		case !succeeded || outcome.DiskProof != ops.ProofErased:
			return unknown(ops.DiskOSWipeNotCompleted)
		case !erasedEachDrive(result.Evidence):
			return unknown(ops.DiskOSWipeNotProven)
		}
		return &ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Operation: operation, Since: since}
	}
	return unknown(ops.DiskOSDisksWiped)
}

// erasedEachDrive reports whether a wipe's accepted evidence records each
// drive it erased by serial number. Custody accepts a success that names its
// drives only by name, which shows no physical drive erased, so that success
// does not show the boot disk blank. With drive records, the success passed
// WipeProvesDrives, which checks each planned drive.
func erasedEachDrive(evidence *runtime.RawExtension) bool {
	if evidence == nil {
		return false
	}
	var wipe ops.WipeEvidence
	return json.Unmarshal(evidence.Raw, &wipe) == nil && len(wipe.Drives) != 0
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
func (c *Coordinator) recordDisk(spec *ops.DeviceCustodySpec, result ops.OperationResult, operation ops.Operation) {
	kind := c.Registry.Kind(result.Kind)
	if kind == nil || kind.Disk == "" {
		return
	}
	var image *ops.DiskImage
	if kind.Disk == DiskInstalls && operation != nil && admittedAt(operation, result.Fence) {
		image = installedImage(operation)
	}
	spec.OperatingSystem = DiskAfter(spec.OperatingSystem, kind.Disk, result, image)
}

// diskAdopted is the record an adoption's claim for allocation writes over
// previous: the server runs a workload Fleet did not install. Fleet's own
// proof outranks the adoption's word, so a claim replaces only an absent or
// Unknown record, and keeps that record to put back if the claim is undone.
func diskAdopted(previous *ops.DiskOperatingSystem, allocation string, at time.Time) *ops.DiskOperatingSystem {
	adoption := &ops.DiskAdoption{Allocation: allocation}
	switch {
	case previous == nil:
	case previous.State == ops.DiskOSUnknown:
		adoption.Replaced = &ops.DiskUnknown{Reason: previous.Reason, Operation: previous.Operation, Since: previous.Since}
	default:
		return previous
	}
	return &ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem, Since: secondAt(at), Adoption: adoption}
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
	return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: replaced.Reason, Operation: replaced.Operation, Since: replaced.Since}
}

// diskDrivesMoved reports whether a drive of the named server was read in
// another server since its record was made: a drive its claim, its wipe
// proof or its own last read lists, read by discovery at or after the
// record's time in a Device that is not a record of the same server. An
// absent or Unknown record has nothing to lose.
func diskDrivesMoved(devices []inventory.Device, spec ops.DeviceCustodySpec, name string) bool {
	record := spec.OperatingSystem
	if record == nil || record.State == ops.DiskOSUnknown || record.Since == nil {
		return false
	}
	var self *inventory.Device
	for index := range devices {
		if devices[index].Name == name {
			self = &devices[index]
		}
	}
	owned := map[string]bool{}
	add := func(serials ...string) {
		for _, serial := range serials {
			if key := identityKey(serial); key != "" {
				owned[key] = true
			}
		}
	}
	if spec.Held != nil {
		add(spec.Held.DriveSerials...)
	}
	if spec.WipeProof != nil {
		add(spec.WipeProof.DriveSerials...)
	}
	if storage := cleaning.StorageOf(self); storage != nil {
		for _, drive := range storage.Drives {
			add(drive.SerialNumber)
		}
	}
	for index := range devices {
		other := &devices[index]
		storage := cleaning.StorageOf(other)
		if other.Name == name || storage == nil || self != nil && sameChassis(self, other) || other.Status.Discovery.Inventory.ObservedAt.Before(record.Since) {
			continue
		}
		for _, drive := range storage.Drives {
			if key := identityKey(drive.SerialNumber); key != "" && owned[key] {
				return true
			}
		}
	}
	return false
}

// diskDriveMoved is the record once a drive of the server was read in
// another server.
func diskDriveMoved(at time.Time) *ops.DiskOperatingSystem {
	return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSDriveMoved, Since: secondAt(at)}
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
