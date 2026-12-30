package custody

import (
	"encoding/json"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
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

// diskAdopted is the record an adoption's claim writes: the server runs a
// workload Fleet did not install.
func diskAdopted(at time.Time) *ops.DiskOperatingSystem {
	return &ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem, Since: secondAt(at)}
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
