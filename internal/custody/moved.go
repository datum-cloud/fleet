package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReasonDriveMoved ends the proof of a wipe whose drive was used in another
// server since.
const ReasonDriveMoved = "DriveMoved"

const unrecordedClaim = "custody does not record that the server was claimed on it"

// wipeProof is what a wipe's evidence shows: each drive it erased, by serial
// number, and when it began.
func wipeProof(wipe string, fence int64, evidence *runtime.RawExtension, finished metav1.Time) *ops.WipeProof {
	proof := &ops.WipeProof{Wipe: wipe, Fence: fence, Began: finished}
	var recorded ops.WipeEvidence
	if evidence == nil || json.Unmarshal(evidence.Raw, &recorded) != nil {
		return proof
	}
	for _, drive := range recorded.Drives {
		proof.DriveSerials = addIdentity(proof.DriveSerials, drive.SerialNumber)
	}
	for _, step := range recorded.Steps {
		if step.CompletedAt.Time.Before(proof.Began.Time) {
			proof.Began = step.CompletedAt
		}
	}
	return proof
}

// driveReading is one read of a drive in a server that an allocation holds.
type driveReading struct {
	server, allocation string
	at                 time.Time
}

// heldDrives returns, by serial number, where discovery last read each drive
// of the servers that allocations hold. Discovery keeps only the last read of
// a server, so a drive that came and went between two reads is not in it. A
// server whose storage was not read, or whose discovered system UUID is not
// its Device's, has no drives here.
func heldDrives(devices []inventory.Device, custodies []ops.DeviceCustody) map[string][]driveReading {
	byName := make(map[string]*inventory.Device, len(devices))
	for index := range devices {
		byName[devices[index].Name] = &devices[index]
	}
	drives := map[string][]driveReading{}
	for index := range custodies {
		holder := custodies[index].Spec.Holder.AllocationRef
		if holder == nil {
			continue
		}
		device := byName[custodies[index].Name]
		storage := cleaning.StorageOf(device)
		if storage == nil {
			continue
		}
		reading := driveReading{server: device.Name, allocation: holder.Name, at: device.Status.Discovery.Inventory.ObservedAt.Time}
		for _, drive := range storage.Drives {
			if serial := identityKey(drive.SerialNumber); serial != "" {
				drives[serial] = append(drives[serial], reading)
			}
		}
	}
	return drives
}

// movedDrive returns why a wipe of the named Device no longer shows its
// drives clean, or "": discovery read one of them, after the wipe began, in
// another server that an allocation holds.
func movedDrive(drives map[string][]driveReading, name string, proof *ops.WipeProof) string {
	for _, serial := range proof.DriveSerials {
		for _, reading := range drives[serial] {
			if reading.server != name && !reading.at.Before(proof.Began.Time) {
				return BoundMessage(fmt.Sprintf("drive %s was read in server %s, which allocation %s holds, after the wipe began", serial, reading.server, reading.allocation))
			}
		}
	}
	return ""
}

// proofEnded returns why no wipe admitted at fence or before shows the server
// clean, or "".
func proofEnded(spec *ops.DeviceCustodySpec, fence int64) string {
	if spec.WipeProof == nil || spec.WipeProof.Fence < fence {
		return ""
	}
	return spec.WipeProof.Ended
}

// unproven returns why the server's last recorded proof ended, or "" when a
// later wipe succeeded and is still custody's last result.
func unproven(spec *ops.DeviceCustodySpec) string {
	if last := spec.LastResult; last != nil && last.Kind == "DeviceWipe" && last.Phase == ops.PhaseSucceeded {
		return proofEnded(spec, last.Fence)
	}
	return proofEnded(spec, 0)
}

// movedSince returns why the proof no longer shows the Device's server clean,
// from what is stored now, or "". An allocation that holds the server relies
// on the proof custody recorded at its claim, so with held set a proof that
// custody does not record is none.
func movedSince(ctx context.Context, reader client.Reader, device *inventory.Device, proof *ops.WipeProof, held bool) (string, error) {
	var devices inventory.DeviceList
	if err := reader.List(ctx, &devices, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	var custodies ops.DeviceCustodyList
	if err := reader.List(ctx, &custodies, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	recorded := false
	for index := range custodies.Items {
		if custodies.Items[index].Name != device.Name {
			continue
		}
		spec := &custodies.Items[index].Spec
		if ended := proofEnded(spec, proof.Fence); ended != "" {
			return ended, nil
		}
		recorded = spec.WipeProof != nil && spec.WipeProof.Wipe == proof.Wipe && spec.WipeProof.Fence == proof.Fence
	}
	if held && !recorded {
		return unrecordedClaim, nil
	}
	return movedDrive(heldDrives(devices.Items, custodies.Items), device.Name, proof), nil
}

// VoidMovedProofs ends every proof a server relies on, or could be claimed
// on, once discovery read one of its drives since in another server that an
// allocation holds. The proof stays ended when the drive comes back, and
// whatever runs on the server later, so the server needs a new wipe. It
// returns ErrHeldMarkDropped when the stored definition drops the record.
func (c *Coordinator) VoidMovedProofs(ctx context.Context, devices []inventory.Device, custodies []ops.DeviceCustody) error {
	drives := heldDrives(devices, custodies)
	var failed error
	for index := range custodies {
		name := custodies[index].Name
		if spec := proofsOf(custodies[index].Spec); !endProofs(&spec, drives, name) {
			continue
		}
		before, after := "", &ops.DeviceCustody{}
		err := c.update(ctx, name, func(custody *ops.DeviceCustody) error {
			if !endProofs(&custody.Spec, drives, name) {
				return errNoChange
			}
			before = custody.ResourceVersion
			return nil
		})
		if err == nil {
			err = c.Client.Get(ctx, client.ObjectKeyFromObject(&custodies[index]), after)
		}
		if err == nil && (after.ResourceVersion == before || after.Spec.WipeProof == nil) {
			err = fmt.Errorf("%s: %w", name, ErrHeldMarkDropped)
		}
		failed = errors.Join(failed, client.IgnoreNotFound(ignoreNoChange(err)))
	}
	// The boot disk record does not wait for a wipe proof: once the drives
	// it was made on are not the server's, it describes no disk. A record
	// made without a clean read takes the drives of the first one.
	for index := range custodies {
		name := custodies[index].Name
		if diskDrivesChanged(devices, custodies[index].Spec, name) == "" && diskDrivesRead(devices, custodies[index].Spec, name) == nil {
			continue
		}
		err := c.update(ctx, name, func(custody *ops.DeviceCustody) error {
			if reason := diskDrivesChanged(devices, custody.Spec, name); reason != "" {
				custody.Spec.OperatingSystem = diskDrivesUnknown(reason, c.now())
				return nil
			}
			drives := diskDrivesRead(devices, custody.Spec, name)
			if drives == nil {
				return errNoChange
			}
			record := *custody.Spec.OperatingSystem
			record.DriveSerials, record.DrivesUnread = drives, false
			custody.Spec.OperatingSystem = &record
			return nil
		})
		failed = errors.Join(failed, client.IgnoreNotFound(ignoreNoChange(err)))
	}
	return failed
}

func proofsOf(spec ops.DeviceCustodySpec) ops.DeviceCustodySpec {
	if spec.WipeProof != nil {
		proof := *spec.WipeProof
		spec.WipeProof = &proof
	}
	if spec.LastResult != nil {
		last := *spec.LastResult
		spec.LastResult = &last
	}
	return spec
}

// endProofs records on custody each proof that a moved drive ended, and
// reports whether it changed anything. The wipe of a release that still runs
// stays custody's last result until the release is done, because the release
// reads it.
func endProofs(spec *ops.DeviceCustodySpec, drives map[string][]driveReading, name string) bool {
	changed := false
	if proof := spec.WipeProof; proof != nil && proof.Ended == "" {
		proof.Ended = movedDrive(drives, name, proof)
		changed = proof.Ended != ""
	}
	last := spec.LastResult
	if last == nil || last.Kind != "DeviceWipe" || last.Phase != ops.PhaseSucceeded {
		return changed
	}
	ended := proofEnded(spec, last.Fence)
	if ended == "" {
		proof := wipeProof(last.Name, last.Fence, last.Evidence, last.FinishedAt)
		if ended = movedDrive(drives, name, proof); ended == "" {
			return changed
		}
		if spec.WipeProof == nil || spec.WipeProof.Fence < proof.Fence {
			proof.Ended = ended
			spec.WipeProof, changed = proof, true
		}
	}
	if spec.Holder.Type != ops.HolderRelease {
		last.Phase, last.Reason, last.Message = ops.PhaseFailed, ReasonDriveMoved, BoundMessage("the wipe no longer proves the server clean: "+ended)
		changed = true
	}
	return changed
}

// Ending reports custody that is being deleted and will go. Custody of a
// server an allocation held is kept whoever deletes it, so it goes on working.
func Ending(custody *ops.DeviceCustody) bool {
	return !custody.DeletionTimestamp.IsZero() && (custody.Spec.Held == nil || !slices.Contains(custody.Finalizers, ops.CustodyFinalizer))
}
