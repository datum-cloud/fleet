package custody

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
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
	// SnapshotWipeBlockErase is the snapshot field a manager that takes a
	// drive's BlockErase evidence as proof sets to WipeBlockEraseAccepted.
	// A site worker plans no block erase without it, so a manager from
	// before it never receives evidence it would refuse after the drives
	// were erased.
	SnapshotWipeBlockErase = "wipeEvidenceBlockErase"
	WipeBlockEraseAccepted = "accepted"
	// SnapshotWipeCanary is the snapshot field a manager that takes a
	// block erase's Canary evidence as proof sets to WipeCanaryAccepted. A
	// site worker plans no Canary check without it, so a manager from
	// before it never receives evidence it would refuse after the drives
	// were erased.
	SnapshotWipeCanary = "wipeEvidenceCanary"
	WipeCanaryAccepted = "accepted"
	// SnapshotWipeBMCErase is the snapshot field a manager that takes the
	// BMC's erase task as proof for a drive behind a RAID controller sets to
	// WipeBMCEraseAccepted. A site worker sends no BMC erase without it, so
	// a manager from before it never receives evidence it would refuse
	// after the drives were erased.
	SnapshotWipeBMCErase = "wipeEvidenceBMCErase"
	WipeBMCEraseAccepted = "accepted"
	// SnapshotWipeBootEntries is the snapshot field a manager that reads what
	// a wipe did with Fleet's firmware boot entries sets to
	// WipeBootEntriesAccepted. A site worker leaves that out of the evidence
	// without it, because a manager from before it refuses the whole evidence
	// for a field it does not know. The wipe deletes the entries either way.
	SnapshotWipeBootEntries = "wipeEvidenceBootEntries"
	WipeBootEntriesAccepted = "accepted"

	// wipeEvidenceLimit is 16 KiB for the drives and steps, and 2 KiB for the
	// boot entries, so they never take evidence of the drives over the limit.
	wipeEvidenceLimit = 18 << 10

	maxBMCPath = 253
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
	extra := map[string]string{SnapshotWipeDrives: WipeDrivesAccepted, SnapshotWipeBlockErase: WipeBlockEraseAccepted, SnapshotWipeCanary: WipeCanaryAccepted,
		SnapshotWipeBMCErase: WipeBMCEraseAccepted, SnapshotWipeBootEntries: WipeBootEntriesAccepted, SnapshotWipeWindow: WipeWindowAccepted}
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
		if drive.Samples != 0 && (drive.Verify != ops.VerifyCanary || drive.Samples < cleaning.MinSamples || drive.Samples > cleaning.MaxSamples) {
			return fmt.Errorf("a wiped drive's evidence names %d to %d samples only for a Canary check", cleaning.MinSamples, cleaning.MaxSamples)
		}
		if task := drive.BMCTask; task != nil && (len(task.Drive) > maxBMCPath || len(task.SerialNumber) > maxBMCPath || len(task.Task) > maxBMCPath || len(task.State) > 31 || len(task.Status) > 31) {
			return fmt.Errorf("a wiped drive's BMC task evidence names its drive and task in at most %d bytes, and its state and status in at most 31", maxBMCPath)
		}
	}
	if entries := evidence.BootEntries; entries != nil {
		if err := bootEntriesOf(entries).Validate(); err != nil {
			return errors.New(strings.TrimPrefix(err.Error(), "httpsboot: "))
		}
	}
	return validateSteps(evidence.Steps)
}

// bootEntriesOf is the evidence as the installer reports it, whose form
// Validate checks.
func bootEntriesOf(evidence *ops.BootEntriesEvidence) httpsboot.BootEntries {
	list := func(entries []ops.BootEntryEvidence) []httpsboot.BootEntry {
		var out []httpsboot.BootEntry
		for _, entry := range entries {
			out = append(out, httpsboot.BootEntry(entry))
		}
		return out
	}
	return httpsboot.BootEntries{Outcome: evidence.Outcome, Deleted: list(evidence.Deleted), DeletedMore: evidence.DeletedMore,
		Left: list(evidence.Left), LeftMore: evidence.LeftMore, BootNext: evidence.BootNext}
}

// WipeProvesDrives reports why a wipe's evidence does not show that each
// planned drive, named by its serial number, was erased by Overwrite or
// BlockErase, as its plan allows, over its whole capacity, and checked as
// its plan says, or nil when it does. A drive planned with Full verification
// is read back from its first byte to its last. A drive planned with Canary
// verification was block erased and every one of its planned samples read
// back, which is the only Canary evidence counted. A drive planned behind a
// RAID controller, which the host cannot see, is proven only by the BMC's
// erase task for it, as bmcErased says. A wipe of a physical server counts
// only with this.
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
		case !slices.Contains(ProvenMethods, drive.Method) || !slices.Contains(planned.Methods, drive.Method) || planned.Verify == nil || drive.Verify != planned.Verify.Mode:
			return fmt.Errorf("the wipe's evidence shows drive %s cleaned another way than planned", planned.Name)
		case drive.Verify == ops.VerifyBMCTask:
			if err := bmcErased(planned, drive); err != nil {
				return err
			}
			continue
		case drive.BMCTask != nil || drive.Method == ops.MethodBMCSecureErase:
			return fmt.Errorf("the wipe's evidence shows drive %s cleaned another way than planned", planned.Name)
		case drive.OverwrittenBytes != planned.CapacityBytes:
			return fmt.Errorf("the wipe's evidence does not show every byte of drive %s erased", planned.Name)
		}
		switch drive.Verify {
		case ops.VerifyFull:
			if drive.Samples != 0 || drive.VerifiedBytes != planned.CapacityBytes {
				return fmt.Errorf("the wipe's evidence does not show every byte of drive %s erased and read back", planned.Name)
			}
		case ops.VerifyCanary:
			switch {
			case !slices.Contains(ProvenCanaryMethods, drive.Method):
				return fmt.Errorf("the wipe's evidence shows drive %s checked by Canary verification after %s, which only a block erase is", planned.Name, drive.Method)
			case drive.Samples != planned.Verify.Samples:
				return fmt.Errorf("the wipe's evidence shows drive %s checked at %d samples, not the %d planned", planned.Name, drive.Samples, planned.Verify.Samples)
			case drive.VerifiedBytes <= 0 || drive.VerifiedBytes != httpsboot.CanarySampleBytes(planned.CapacityBytes, planned.Verify.Samples):
				return fmt.Errorf("the wipe's evidence does not show every planned sample of drive %s read back", planned.Name)
			}
		default:
			return fmt.Errorf("the wipe's evidence shows drive %s checked another way than planned", planned.Name)
		}
	}
	return nil
}

// bmcErased reports why a drive's evidence does not show the BMC erased it,
// or nil when it does. Only a drive planned behind a RAID controller, for a
// BMCSecureErase checked by the BMC's task, is proven so: the evidence must
// name the drive the erase was sent to, under the path Fleet sends erases
// to, listed there by the BMC with the planned serial number and size, and
// the task the BMC answered with, which must have ended Completed
// with no Critical status, read after the erase was sent. Nothing reads such
// a drive back, so the evidence claims no erased or verified bytes.
func bmcErased(planned ops.PlannedDrive, drive ops.DriveWipeEvidence) error {
	task := drive.BMCTask
	switch {
	case planned.Attachment != ops.AttachmentRAIDController || drive.Method != ops.MethodBMCSecureErase:
		return fmt.Errorf("the wipe's evidence shows drive %s erased through the BMC, which its plan does not", planned.Name)
	case task == nil || task.Task == "" || !redfish.SecureErasable(task.Drive):
		return fmt.Errorf("the wipe's evidence names no BMC erase task for drive %s under a drive Fleet erases through the BMC", planned.Name)
	case task.SerialNumber != planned.SerialNumber || task.CapacityBytes != planned.CapacityBytes:
		return fmt.Errorf("the wipe's evidence shows the BMC's erase task for drive %s sent to a drive listed with another serial number or size", planned.Name)
	case task.State != "Completed" || task.Status == "Critical":
		return fmt.Errorf("the wipe's evidence shows the BMC's erase task for drive %s %s, not Completed without a Critical status", planned.Name, orNone(strings.TrimSpace(task.State+" "+task.Status)))
	case task.SentAt.IsZero() || task.CompletedAt.IsZero() || task.CompletedAt.Before(&task.SentAt):
		return fmt.Errorf("the wipe's evidence does not show when the BMC's erase task for drive %s was sent and seen completed", planned.Name)
	case drive.Samples != 0 || drive.OverwrittenBytes != 0 || drive.VerifiedBytes != 0:
		return fmt.Errorf("the wipe's evidence claims bytes of drive %s written or read back, and nothing reads a drive the BMC erases", planned.Name)
	}
	return nil
}
