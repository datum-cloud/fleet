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

// wipedDrives returns the serial number of each drive a wipe's evidence
// names, and when the wipe began.
func wipedDrives(evidence *runtime.RawExtension, finished metav1.Time) ([]string, time.Time) {
	var recorded ops.WipeEvidence
	if evidence == nil || json.Unmarshal(evidence.Raw, &recorded) != nil {
		return nil, time.Time{}
	}
	var serials []string
	for _, drive := range recorded.Drives {
		serials = addIdentity(serials, drive.SerialNumber)
	}
	began := finished.Time
	for _, step := range recorded.Steps {
		if step.CompletedAt.Time.Before(began) {
			began = step.CompletedAt.Time
		}
	}
	return serials, began
}

// movedDrive returns why a wipe of the named Device no longer shows its
// drives clean, or "": discovery read one of them, after the wipe began, in
// another server that an allocation holds. Discovery keeps only the last read
// of a server, so a drive that came and went between two reads is not seen.
func movedDrive(devices []inventory.Device, custodies []ops.DeviceCustody, name string, wiped []string, began time.Time) string {
	if len(wiped) == 0 {
		return ""
	}
	for index := range custodies {
		custody := &custodies[index]
		if custody.Name == name || custody.Spec.Holder.AllocationRef == nil {
			continue
		}
		at := slices.IndexFunc(devices, func(device inventory.Device) bool { return device.Name == custody.Name })
		if at < 0 {
			continue
		}
		storage := cleaning.StorageOf(&devices[at])
		if storage == nil || devices[at].Status.Discovery.Inventory.ObservedAt.Time.Before(began) {
			continue
		}
		for _, drive := range storage.Drives {
			if slices.Contains(wiped, identityKey(drive.SerialNumber)) {
				return fmt.Sprintf("drive %s was read in server %s, which allocation %s holds, after the wipe began", drive.SerialNumber, custody.Name, custody.Spec.Holder.AllocationRef.Name)
			}
		}
	}
	return ""
}

// movedSince is movedDrive for the wipe admitted at fence, from what is
// stored now. It also returns why VoidMovedProofs ended that wipe's proof.
func movedSince(ctx context.Context, reader client.Reader, device *inventory.Device, fence int64, evidence *runtime.RawExtension, finished metav1.Time) (string, error) {
	var devices inventory.DeviceList
	if err := reader.List(ctx, &devices, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	var custodies ops.DeviceCustodyList
	if err := reader.List(ctx, &custodies, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	for index := range custodies.Items {
		if last := custodies.Items[index].Spec.LastResult; custodies.Items[index].Name == device.Name && last != nil && last.Fence == fence && last.Reason == ReasonDriveMoved {
			return last.Message, nil
		}
	}
	wiped, began := wipedDrives(evidence, finished)
	return movedDrive(devices.Items, custodies.Items, device.Name, wiped, began), nil
}

// VoidMovedProofs ends the proof of every wipe whose drive discovery read
// since in another server that an allocation holds. The proof stays ended
// when the drive comes back, so the server needs a new wipe. A release that
// still runs is left until it is done, because it reads its own wipe.
func (c *Coordinator) VoidMovedProofs(ctx context.Context, devices []inventory.Device, custodies []ops.DeviceCustody) error {
	var failed error
	for index := range custodies {
		last := custodies[index].Spec.LastResult
		if last == nil || last.Kind != "DeviceWipe" || last.Phase != ops.PhaseSucceeded || custodies[index].Spec.Holder.Type == ops.HolderRelease {
			continue
		}
		wiped, began := wipedDrives(last.Evidence, last.FinishedAt)
		moved := movedDrive(devices, custodies, custodies[index].Name, wiped, began)
		if moved == "" {
			continue
		}
		failed = errors.Join(failed, ignoreNoChange(c.update(ctx, custodies[index].Name, func(custody *ops.DeviceCustody) error {
			current := custody.Spec.LastResult
			if current == nil || current.OperationReference != last.OperationReference || current.Fence != last.Fence || current.Phase != ops.PhaseSucceeded || custody.Spec.Holder.Type == ops.HolderRelease {
				return errNoChange
			}
			current.Phase, current.Reason, current.Message = ops.PhaseFailed, ReasonDriveMoved, BoundMessage("the wipe no longer proves the server clean: "+moved)
			return nil
		})))
	}
	return failed
}

// Ending reports custody that is being deleted and will go. Custody of a
// server an allocation held is kept whoever deletes it, so it goes on working.
func Ending(custody *ops.DeviceCustody) bool {
	return !custody.DeletionTimestamp.IsZero() && (custody.Spec.Held == nil || !slices.Contains(custody.Finalizers, ops.CustodyFinalizer))
}
