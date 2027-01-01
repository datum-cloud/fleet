package custody

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	DiskWipeDeadline     = 30 * time.Minute
	diskWipeEvidenceSize = 16 << 10
	maxBootRootReason    = 512
)

const (
	ReasonDiskWipeInputs         = "DiskWipeInputs"
	ReasonDiskWipeTargetMismatch = "DiskWipeTargetMismatch"
	ReasonDiskWipeDiskUnknown    = "DiskWipeDiskUnknown"
)

const (
	InstallerFailedPrefix = "the installer failed before writing the disk: "
	diskMemberCode        = "target-disk-member"
)

const (
	SnapshotWipeRequester    = "wipeRequester"
	SnapshotWipeRequesterUID = "wipeRequesterUID"
	SnapshotWipeBootRoot     = "wipeEvidenceBootRoot"
	WipeBootRootAccepted     = "accepted"
	SnapshotWipeBootEntry    = "wipeEvidenceBootEntry"
	WipeBootEntryAccepted    = "accepted"
	SnapshotWipeDropped      = "wipeEvidenceDropped"
	WipeDroppedAccepted      = "accepted"
	// SnapshotWipeWindow is the snapshot field a manager that reads a failed
	// wipe's boot window sets to WipeWindowAccepted, on disk wipes and release
	// wipes. A site worker leaves the window out without it. A manager from
	// before it refuses a disk wipe's whole evidence for a field it does not
	// know, and takes any evidence of a refused release wipe to mean that
	// another try may succeed.
	SnapshotWipeWindow = "wipeEvidenceWindow"
	WipeWindowAccepted = "accepted"
)

const (
	DiskWipeWindow      = "diskwipe-window"
	DiskWipeEnrollRoot  = "diskwipe-enroll-root"
	DiskWipePowerOff    = "diskwipe-power-off"
	DiskWipeArm         = "diskwipe-arm"
	DiskWipePowerOn     = "diskwipe-power-on"
	DiskWipeRestore     = "diskwipe-restore"
	DiskWipeWritten     = "diskwipe-written"
	DiskWipeFinalOff    = "diskwipe-final-off"
	DiskWipeClose       = "diskwipe-close"
	DiskWipeCloseFailed = "diskwipe-close-failed"
)

var DiskWipeSteps = []struct {
	Name     string
	Optional bool
}{{DiskWipeWindow, false}, {DiskWipeEnrollRoot, true}, {DiskWipePowerOff, true}, {DiskWipeArm, false}, {DiskWipePowerOn, false},
	{DiskWipeRestore, false}, {DiskWipeWritten, false}, {DiskWipeFinalOff, false}, {DiskWipeClose, false}}

func DeviceDiskWipeKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceDiskWipe"),
		Outcome: OutcomeWipe,
		Disk:    DiskClearsOthers,
		New:     func() ops.Operation { return &ops.DeviceDiskWipe{} },
		NewList: func() client.ObjectList { return &ops.DeviceDiskWipeList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceDiskWipeList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceDiskWipe).Spec)
		},
		Naming:        GeneratedName,
		Deadline:      DiskWipeDeadline,
		BootInterface: func(ops.Operation) string { return CommissioningBootInterface },
		Check:         checkDiskWipe,
		Reasons: []Reason{
			{Name: ReasonDiskWipeInputs, RaisedBy: RaisedByBoth},
			{Name: ReasonDiskWipeTargetMismatch, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDiskWipeDiskUnknown, RaisedBy: RaisedByCoordinator},
			{Name: ReasonSystemUUIDNotRecorded, RaisedBy: RaisedByCoordinator},
			{Name: ReasonSystemUUIDMismatch, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDeviceNotActive, RaisedBy: RaisedByCoordinator},
			{Name: ReasonMediaWindowRefused, RaisedBy: RaisedByWorker},
			{Name: ReasonTargetUnsupported, RaisedBy: RaisedByWorker},
			{Name: ReasonInputsUnreadable, RaisedBy: RaisedByWorker},
		},
		SnapshotExtra:    diskWipeSnapshot,
		Evidence:         StrictEvidence(diskWipeEvidenceSize, validateDiskWipeEvidence),
		EvidenceRequired: true,
		ProvesSuccess:    TypedProof(proveDiskWipe),
	}
}

func DiskWipeRules() []Rule {
	return []Rule{
		{Kind: "DeviceDiskWipe", Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderNone}},
	}
}

func checkDiskWipe(ctx context.Context, admission *Admission) *Refusal {
	wipe := admission.Operation.(*ops.DeviceDiskWipe)
	spec := wipe.Spec
	if err := httpsboot.WipeDisks(spec.InstallTarget, spec.Disks); err != nil {
		return refuse(ReasonDiskWipeInputs, "%v", strings.TrimPrefix(err.Error(), "httpsboot: "))
	}
	if state := NotActive(admission.Device); state != "" {
		return refuse(ReasonDeviceNotActive, "the Device is %s", state)
	}
	recorded := admission.Device.Spec.Identity.SystemUUID
	switch {
	case recorded == "":
		return refuse(ReasonSystemUUIDNotRecorded, "the Device has no system UUID on record")
	case !strings.EqualFold(spec.ExpectedSystemUUID, recorded):
		return refuse(ReasonSystemUUIDMismatch, "expectedSystemUUID %s is not the recorded system UUID", spec.ExpectedSystemUUID)
	}
	if refusal := checkNoOccupant(ctx, admission); refusal != nil {
		return refusal
	}
	if refusal := storageUnread(admission.Device, ReasonDiskWipeDiskUnknown); refusal != nil {
		return refusal
	}
	system := discoveredSystem(admission.Device)
	if system == nil || system.Storage == nil {
		return refuse(ReasonDiskWipeDiskUnknown, "the BMC must report the server's drives before a disk wipe: the Device's hardware record lists no drives for the recorded system, so no disk can be checked")
	}
	if why := recordedDrive(system.Storage, spec.InstallTarget); why != "" {
		return refuse(ReasonDiskWipeTargetMismatch, "install target %s: %s", spec.InstallTarget, why)
	}
	installs, err := deviceInstalls(ctx, admission.Reader, admission.Device)
	if err != nil {
		refusal := refuse(ReasonDiskWipeTargetMismatch, "waiting: the Device's installations could not be read: %v", err)
		refusal.Retry = true
		return refusal
	}
	switch newest, last := installs.newest, installs.succeeded; {
	case newest == nil:
	case newest.target == "":
		return refuse(ReasonDiskWipeTargetMismatch, "the Device's newest install, %s, names its disk another way than one drive serial, so the disk holding the installed OS is unknown", newest.installation.Name)
	case diskMemberFailure(newest.installation):
		if newest.target != spec.InstallTarget {
			return refuse(ReasonDiskWipeTargetMismatch, "install target %s is not %s, the target of the Device's newest install, which failed %s", spec.InstallTarget, newest.target, diskMemberCode)
		}
	case last == nil:
	case last.target == "":
		return refuse(ReasonDiskWipeTargetMismatch, "the Device's last succeeded install, %s, names its disk another way than one drive serial, so the disk holding the installed OS is unknown", last.installation.Name)
	case last.target != spec.InstallTarget && listsDrive(system.Storage, last.target):
		return refuse(ReasonDiskWipeTargetMismatch, "install target %s is not %s, the target of the Device's last install, which the hardware record still lists", spec.InstallTarget, last.target)
	}
	for _, serial := range spec.Disks {
		if why := recordedDrive(system.Storage, serial); why != "" {
			return refuse(ReasonDiskWipeDiskUnknown, "disk %s: %s", serial, why)
		}
	}
	return nil
}

func listsDrive(storage *inventory.ObservedStorage, serial string) bool {
	return slices.ContainsFunc(storage.Drives, func(drive inventory.ObservedDrive) bool {
		return strings.TrimSpace(drive.SerialNumber) == serial
	})
}

func recordedDrive(storage *inventory.ObservedStorage, serial string) string {
	var matched []inventory.ObservedDrive
	for _, drive := range storage.Drives {
		if strings.TrimSpace(drive.SerialNumber) == serial {
			matched = append(matched, drive)
		}
	}
	switch {
	case len(matched) == 0:
		return "the Device's hardware record lists no drive with this serial"
	case len(matched) > 1:
		return fmt.Sprintf("the Device's hardware record lists %d drives with this serial", len(matched))
	case matched[0].InVolume:
		return "the drive backs a RAID volume, so the host does not address it"
	case matched[0].BehindRAIDController:
		return "the drive sits behind a RAID controller, so the host does not address it; only a release wipe erases it, through the BMC"
	}
	return ""
}

type targetedInstall struct {
	installation *ops.DeviceInstallation
	target       string
}

type deviceInstallations struct {
	newest, succeeded *targetedInstall
}

func deviceInstalls(ctx context.Context, reader client.Reader, device *inventory.Device) (deviceInstallations, error) {
	var out deviceInstallations
	if reader == nil {
		return out, errors.New("no reader")
	}
	installations := &ops.DeviceInstallationList{}
	if err := reader.List(ctx, installations, client.InNamespace(device.Namespace)); err != nil {
		return out, err
	}
	for index := range installations.Items {
		installation := &installations.Items[index]
		if installation.Spec.DeviceRef.Name != device.Name || installation.Labels[ops.LabelDeviceUID] != string(device.UID) || !ran(installation) {
			continue
		}
		target, _ := ServiceInstallSerial(installation.Spec)
		this := &targetedInstall{installation: installation, target: target}
		if out.newest == nil || newer(installation, out.newest.installation) {
			out.newest = this
		}
		if installation.Status.Phase == ops.PhaseSucceeded && (out.succeeded == nil || newer(installation, out.succeeded.installation)) {
			out.succeeded = this
		}
	}
	return out, nil
}

func ran(installation *ops.DeviceInstallation) bool {
	phase := installation.Status.Phase
	return installation.Status.AdmittedAt != nil && (phase == ops.PhaseSucceeded || phase == ops.PhaseFailed)
}

func newer(a, b *ops.DeviceInstallation) bool {
	if at, bt := finishedAt(a), finishedAt(b); !at.Equal(bt) {
		return at.After(bt)
	}
	if ac, bc := a.CreationTimestamp.Time, b.CreationTimestamp.Time; !ac.Equal(bc) {
		return ac.After(bc)
	}
	return a.Name > b.Name
}

func finishedAt(installation *ops.DeviceInstallation) time.Time {
	if at := installation.Status.FinishedAt; at != nil {
		return at.Time
	}
	return installation.CreationTimestamp.Time
}

func diskMemberFailure(installation *ops.DeviceInstallation) bool {
	message := installation.Status.Message
	if installation.Status.Phase != ops.PhaseFailed || !strings.HasPrefix(message, InstallerFailedPrefix) {
		return false
	}
	code, _, _ := strings.Cut(strings.TrimPrefix(message, InstallerFailedPrefix), ";")
	return code == diskMemberCode
}

func diskWipeSnapshot(admission *Admission) map[string]string {
	extra := map[string]string{SnapshotSerialNumber: admission.Device.Spec.Identity.Serial}
	if system := discoveredSystem(admission.Device); system != nil && system.ID != "" {
		extra[SnapshotSystemID] = system.ID
	}
	wipe := admission.Operation.(*ops.DeviceDiskWipe)
	extra[SnapshotWipeRequester], extra[SnapshotWipeRequesterUID] = wipe.Spec.Creator.Username, wipe.Spec.Creator.UID
	extra[SnapshotWipeBootRoot], extra[SnapshotWipeBootEntry], extra[SnapshotWipeDropped] = WipeBootRootAccepted, WipeBootEntryAccepted, WipeDroppedAccepted
	extra[SnapshotWipeWindow] = WipeWindowAccepted
	for key, value := range extra {
		if value == "" {
			delete(extra, key)
		}
	}
	return extra
}

func validateDiskWipeEvidence(operation ops.Operation, evidence *ops.DiskWipeEvidence) error {
	spec := operation.(*ops.DeviceDiskWipe).Spec
	switch {
	case evidence.Requester != spec.Creator:
		return errors.New("a disk wipe's evidence names its requester")
	case len(evidence.Disks) > len(spec.Disks):
		return errors.New("a disk wipe's evidence lists more disks than the wipe names")
	case !slices.Contains([]ops.BootRootOutcome{"", ops.BootRootRemoved, ops.BootRootAbsent, ops.BootRootKept}, evidence.BootRoot):
		return errors.New("a disk wipe's evidence names its boot root outcome as Removed, Absent or Kept")
	case evidence.BootRootReason != "" && evidence.BootRoot != ops.BootRootKept:
		return errors.New("a disk wipe's evidence gives a boot root reason only when the root is kept")
	case len(evidence.BootRootReason) > maxBootRootReason:
		return fmt.Errorf("a disk wipe's boot root reason is at most %d bytes", maxBootRootReason)
	}
	seen, booted := map[string]bool{}, false
	for _, disk := range evidence.Disks {
		wiped := httpsboot.WipedDisk{Serial: disk.Serial, SizeBytes: disk.SizeBytes, Device: disk.Device, Found: disk.Found, Removed: disk.Removed, BootEntry: disk.BootEntry,
			FoundDropped: disk.FoundDropped, RemovedDropped: disk.RemovedDropped}
		if err := wiped.Validate(); err != nil {
			return fmt.Errorf("a wiped disk: %w", err)
		}
		if disk.BootEntry != "" && booted {
			return errors.New("a disk wipe's evidence names at most one disk the first boot entry starts from")
		}
		booted = booted || disk.BootEntry != ""
		if seen[disk.Serial] || !slices.Contains(spec.Disks, disk.Serial) || disk.Serial == spec.InstallTarget {
			return fmt.Errorf("the evidence lists disk %s, which the wipe does not name once", disk.Serial)
		}
		seen[disk.Serial] = true
	}
	return validateDiskWipeSteps(evidence.Steps)
}

func validateDiskWipeSteps(steps []ops.StepEvidence) error {
	if len(steps) == 0 {
		return nil
	}
	next := 0
	for _, want := range DiskWipeSteps {
		name := ""
		if next < len(steps) {
			name = steps[next].Name
		}
		switch {
		case name == want.Name, want.Name == DiskWipeClose && name == DiskWipeCloseFailed:
			next++
		case !want.Optional:
			return errors.New("a disk wipe records each of its steps once, in order")
		}
	}
	if next != len(steps) {
		return errors.New("a disk wipe records each of its steps once, in order")
	}
	return nil
}

func proveDiskWipe(operation ops.Operation, evidence *ops.DiskWipeEvidence) error {
	spec := operation.(*ops.DeviceDiskWipe).Spec
	switch {
	case len(evidence.Steps) == 0:
		return errors.New("a disk wipe's success records its steps")
	case len(evidence.Disks) != len(spec.Disks):
		return errors.New("a disk wipe's success lists every disk it names")
	case evidence.StartedAt == nil || evidence.CompletedAt == nil || evidence.CompletedAt.Before(evidence.StartedAt):
		return errors.New("a disk wipe's success records when it started and completed")
	case evidence.PowerAfter != "Off":
		return errors.New("a disk wipe's success leaves the server off")
	}
	return nil
}
