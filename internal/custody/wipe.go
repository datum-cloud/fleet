package custody

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
)

const (
	// WipeDeadline is what a wipe gets beside the time its plan allows for
	// the drives: booting the cleaning environment before them, and
	// returning the server powered off after them.
	WipeDeadline = 40 * time.Minute
	// MaxWipeDeadline is the longest a wipe may be planned to take. A plan
	// that allows more is refused.
	MaxWipeDeadline = 7 * 24 * time.Hour

	// ReasonWipeTooLong refuses a wipe whose plan allows its drives more
	// time than MaxWipeDeadline. The server stays held.
	ReasonWipeTooLong = "WipeTooLong"

	// SnapshotWipeDrives is the snapshot field a manager that reads evidence
	// for each drive by serial number sets to WipeDrivesAccepted. It also
	// shows that the wipe's deadline came from its plan. A site worker that
	// erases physical drives runs no wipe without it.
	SnapshotWipeDrives = "wipeEvidenceDrives"
	WipeDrivesAccepted = "accepted"

	wipeEvidenceLimit = 16 << 10
)

const tebibyte = 1 << 40

// WipeTime is how long a wipe's plan allows for its drives, one after the
// other: each drive's capacity times the policy's time per TiB. It reports
// false for a plan that allows more than MaxWipeDeadline in all.
func WipeTime(drives []ops.PlannedDrive) (time.Duration, bool) {
	total := new(big.Int)
	for _, drive := range drives {
		if drive.TimePerTiB == nil || drive.TimePerTiB.Duration <= 0 || drive.CapacityBytes <= 0 {
			continue
		}
		total.Add(total, new(big.Int).Mul(big.NewInt(drive.CapacityBytes), big.NewInt(int64(drive.TimePerTiB.Duration))))
	}
	total.Add(total, big.NewInt(tebibyte-1)).Quo(total, big.NewInt(tebibyte))
	if total.Cmp(big.NewInt(int64(MaxWipeDeadline-WipeDeadline))) > 0 {
		return MaxWipeDeadline - WipeDeadline, false
	}
	return time.Duration(total.Int64()), true
}

func wipeDeadline(operation ops.Operation) time.Duration {
	drives, _ := WipeTime(operation.(*ops.DeviceWipe).Spec.Drives)
	return WipeDeadline + drives
}

func checkWipeTime(wipe *ops.DeviceWipe) *Refusal {
	if _, fits := WipeTime(wipe.Spec.Drives); !fits {
		return refuse(ReasonWipeTooLong, "the cleaning policy allows the planned drives more than %s in all, the longest a wipe may take", MaxWipeDeadline-WipeDeadline)
	}
	return nil
}

func wipeSnapshot(admission *Admission) map[string]string {
	extra := map[string]string{SnapshotWipeDrives: WipeDrivesAccepted}
	optional := map[string]string{SnapshotSerialNumber: admission.Device.Spec.Identity.Serial}
	if system := discoveredSystem(admission.Device); system != nil {
		optional[SnapshotSystemID] = system.ID
	}
	for key, value := range optional {
		if value != "" && validExtra(map[string]string{key: value}) == nil {
			extra[key] = value
		}
	}
	return extra
}

func validateWipeEvidence(_ ops.Operation, evidence *ops.WipeEvidence) error {
	if len(evidence.WipedDisks) > cleaning.MaxDrives || len(evidence.Drives) > cleaning.MaxDrives {
		return fmt.Errorf("evidence records at most %d disks", cleaning.MaxDrives)
	}
	for _, drive := range evidence.Drives {
		if drive.Name == "" || drive.SerialNumber == "" || drive.CapacityBytes <= 0 || drive.OverwrittenBytes < 0 || drive.VerifiedBytes < 0 {
			return errors.New("a wiped drive's evidence names it, its serial number and its capacity")
		}
	}
	return validateSteps(evidence.Steps)
}

// WipeProvesDrives reports why a wipe's evidence does not show that each
// planned drive, named by its serial number, was overwritten and read back
// from its first byte to its last, or nil when it does. A wipe of a physical
// server counts only with this.
func WipeProvesDrives(wipe *ops.DeviceWipe, evidence *ops.WipeEvidence) error {
	proven := map[string]ops.DriveWipeEvidence{}
	for _, drive := range evidence.Drives {
		if _, twice := proven[drive.SerialNumber]; twice {
			return fmt.Errorf("the wipe's evidence names drive %s twice", drive.SerialNumber)
		}
		proven[drive.SerialNumber] = drive
	}
	if len(wipe.Spec.Drives) == 0 || len(proven) != len(wipe.Spec.Drives) {
		return errors.New("the wipe's evidence does not name every planned drive by its serial number")
	}
	for _, planned := range wipe.Spec.Drives {
		drive, ok := proven[planned.SerialNumber]
		switch {
		case !ok || drive.Name != planned.Name || drive.CapacityBytes != planned.CapacityBytes:
			return fmt.Errorf("the wipe's evidence does not name planned drive %s by its serial number and size", planned.Name)
		case drive.Method != ops.MethodOverwrite || !slices.Contains(planned.Methods, drive.Method) || drive.Verify != ops.VerifyFull:
			return fmt.Errorf("the wipe's evidence shows drive %s cleaned another way than planned", planned.Name)
		case drive.OverwrittenBytes != planned.CapacityBytes || drive.VerifiedBytes != planned.CapacityBytes:
			return fmt.Errorf("the wipe's evidence does not show every byte of drive %s overwritten and read back", planned.Name)
		}
	}
	return nil
}

// EarlierHolder returns the record that shows the Device, or one of its
// drives, served an allocation other than except, or "" when none does. It
// counts an allocation in any phase that names the Device or pinned one of
// the drives, and an installation or wipe made under another allocation. A
// record is never forgotten because it ended: a server it names can hold a
// customer's data, whatever custody says, until a wipe proves otherwise.
func EarlierHolder(ctx context.Context, reader client.Reader, device *inventory.Device, except string) (string, error) {
	serials := map[string]bool{}
	if storage := cleaning.StorageOf(device); storage != nil {
		for _, drive := range storage.Drives {
			if drive.SerialNumber != "" {
				serials[drive.SerialNumber] = true
			}
		}
	}
	var allocations metal.MachineAllocationList
	if err := reader.List(ctx, &allocations, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	for index := range allocations.Items {
		allocation := &allocations.Items[index]
		if allocation.Name == except {
			continue
		}
		if allocation.Spec.DeviceRef.Name == device.Name || slices.ContainsFunc(allocation.Spec.Drives, func(drive ops.ManifestDrive) bool { return serials[drive.SerialNumber] }) {
			return "allocation " + allocation.Name, nil
		}
	}
	var installations ops.DeviceInstallationList
	if err := reader.List(ctx, &installations, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	var wipes ops.DeviceWipeList
	if err := reader.List(ctx, &wipes, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	operations := make([]ops.Operation, 0, len(installations.Items)+len(wipes.Items))
	for index := range installations.Items {
		operations = append(operations, &installations.Items[index])
	}
	for index := range wipes.Items {
		operations = append(operations, &wipes.Items[index])
	}
	for _, operation := range operations {
		envelope := operation.Envelope()
		if holder := envelope.Authority.AllocationRef; envelope.DeviceRef.Name == device.Name && holder != nil && holder.Name != except {
			return "operation " + operation.GetName() + " of allocation " + holder.Name, nil
		}
	}
	return "", nil
}
