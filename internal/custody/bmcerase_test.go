package custody

import (
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

const hiddenBay = "/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/Disk.Bay.0"

// hiddenDrive is a drive planned behind a RAID controller, for the BMC's
// secure erase.
func hiddenDrive(name, serial string) ops.PlannedDrive {
	return ops.PlannedDrive{
		ManifestDrive: ops.ManifestDrive{Name: name, SerialNumber: serial, Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD, CapacityBytes: 1 << 30},
		Methods:       []ops.CleaningMethod{ops.MethodBMCSecureErase},
		Verify:        &ops.VerifySpec{Mode: ops.VerifyBMCTask},
		Attachment:    ops.AttachmentRAIDController,
	}
}

// bmcWipe is what an HTTPS site with the BMC erase reports.
var bmcWipe = WipeCapability{
	Protocols:  []ops.DriveProtocol{ops.ProtocolNVMe},
	Methods:    []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase},
	MaxDrives:  16,
	BMCMethods: []ops.CleaningMethod{ops.MethodBMCSecureErase},
	Installer:  true,
}

// A drive behind a RAID controller is never named to the installer: the
// site erases it through the BMC, so the installer gets only the others.
func TestPlanEraseGivesTheInstallerOnlyTheDrivesTheHostAddresses(t *testing.T) {
	drives := []ops.PlannedDrive{hiddenDrive("disk-0", "SN-R0"), plannedDrive("disk-1", "SN-1", ops.ProtocolNVMe, ops.MethodOverwrite), hiddenDrive("disk-2", "SN-R1")}
	disks, err := PlanErase(bmcWipe, drives)
	if err != nil {
		t.Fatal(err)
	}
	if len(disks) != 1 || disks[0].Serial != "SN-1" {
		t.Fatalf("the installer is told of %+v", disks)
	}
	bmc, host := BMCDrives(drives)
	if len(bmc) != 2 || bmc[0].Name != "disk-0" || bmc[1].Name != "disk-2" || len(host) != 1 || host[0].Name != "disk-1" {
		t.Fatalf("bmc %+v host %+v", bmc, host)
	}
	for name, tc := range map[string]struct {
		capability WipeCapability
		drives     []ops.PlannedDrive
		want       string
	}{
		"a site with no BMC erase": {nvmeWipe, drives, "drive disk-0 (serial SN-R0) sits behind a RAID controller, hidden from the host, and has no method in its cleaning plan that the site runs through the BMC (none)"},
		"a manager that takes no BMC evidence": {bmcWipe.Accepting(ops.MethodOverwrite, ops.MethodBlockErase), drives,
			"has no method in its cleaning plan that the site runs through the BMC (none)"},
		"hidden drives only": {bmcWipe, []ops.PlannedDrive{hiddenDrive("disk-0", "SN-R0")}, "every planned drive sits behind a RAID controller"},
		"a hidden drive with a host method": {bmcWipe, []ops.PlannedDrive{func() ops.PlannedDrive {
			d := hiddenDrive("disk-0", "SN-R0")
			d.Methods, d.Verify = []ops.CleaningMethod{ops.MethodOverwrite}, &ops.VerifySpec{Mode: ops.VerifyFull}
			return d
		}(), plannedDrive("disk-1", "SN-1", ops.ProtocolNVMe, ops.MethodOverwrite)}, "has no method in its cleaning plan that the site runs through the BMC"},
		"the BMC method for a host drive": {bmcWipe, []ops.PlannedDrive{func() ops.PlannedDrive {
			d := hiddenDrive("disk-0", "SN-R0")
			d.Attachment = ""
			return d
		}(), plannedDrive("disk-1", "SN-1", ops.ProtocolNVMe, ops.MethodOverwrite)}, "has no method in its cleaning plan that the site runs through the BMC"},
		"a hidden drive sharing a serial": {bmcWipe, []ops.PlannedDrive{hiddenDrive("disk-0", "SN-1"), plannedDrive("disk-1", "SN-1", ops.ProtocolNVMe, ops.MethodOverwrite)},
			"drive disk-1 (serial SN-1) shares its serial number with drive disk-0"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := PlanErase(tc.capability, tc.drives); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	// The bind counts the BMC's evidence, which this manager proves.
	if err := ErasableBy([]WipeCapability{bmcWipe}, drives); err != nil {
		t.Fatalf("erasable = %v", err)
	}
	if err := ErasableBy([]WipeCapability{nvmeWipe}, drives); !errors.Is(err, ErrDrivesNotErasable) {
		t.Fatalf("a site from before the BMC erase: %v", err)
	}
}

func bmcErasedDrive(drive ops.PlannedDrive) ops.DriveWipeEvidence {
	sent := metav1.NewTime(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	done := metav1.NewTime(sent.Add(9 * time.Second))
	return ops.DriveWipeEvidence{Name: drive.Name, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes, Method: ops.MethodBMCSecureErase, Verify: ops.VerifyBMCTask,
		BMCTask: &ops.BMCTaskEvidence{Drive: hiddenBay, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes, Task: "/redfish/v1/TaskService/Tasks/7", State: "Completed", Status: "OK", SentAt: sent, CompletedAt: done}}
}

// The Cleaning gate's proof takes the BMC's task for a drive behind a RAID
// controller, and the installer's read-back for the others; any gap in
// either keeps the wipe unproven.
func TestABMCEraseProvesAHiddenDriveOnlyByItsCompletedTask(t *testing.T) {
	host := plannedDrive("disk-1", "SN-1", ops.ProtocolNVMe, ops.MethodOverwrite)
	wipe := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Policy: ops.CleaningPolicyReference{Digest: "sha256:pinned"}, Drives: []ops.PlannedDrive{hiddenDrive("disk-0", "SN-R0"), host}}}
	for name, test := range map[string]struct {
		change func(*ops.WipeEvidence)
		ok     bool
	}{
		"task and read-back": {func(*ops.WipeEvidence) {}, true},
		"task monitor done": {func(e *ops.WipeEvidence) {
			e.Drives[0].BMCTask.Task, e.Drives[0].BMCTask.Status = "/redfish/v1/TaskMonitors/1", ""
		}, true},
		"no task evidence":            {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask = nil }, false},
		"no task named":               {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.Task = "" }, false},
		"a task still running":        {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.State = "Running" }, false},
		"a task that ended Exception": {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.State = "Exception" }, false},
		"a Critical completion":       {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.Status = "Critical" }, false},
		"no state":                    {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.State = "" }, false},
		"a backplane drive": {func(e *ops.WipeEvidence) {
			e.Drives[0].BMCTask.Drive = "/redfish/v1/Chassis/NVMeSSD.0.Group.0.StorageBackplane/Drives/Disk.Bay.0"
		}, false},
		// The task must be for the drive the BMC listed with the planned
		// serial number and size, not any drive under the allowlist.
		"another drive's serial": {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.SerialNumber = "SN-R1" }, false},
		"no serial":              {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.SerialNumber = "" }, false},
		"another size":           {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.CapacityBytes++ }, false},
		"completed before it was sent": {func(e *ops.WipeEvidence) {
			e.Drives[0].BMCTask.CompletedAt = metav1.NewTime(time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC))
		}, false},
		"no send time":            {func(e *ops.WipeEvidence) { e.Drives[0].BMCTask.SentAt = metav1.Time{} }, false},
		"bytes claimed read back": {func(e *ops.WipeEvidence) { e.Drives[0].VerifiedBytes = e.Drives[0].CapacityBytes }, false},
		"an overwrite claimed": {func(e *ops.WipeEvidence) {
			e.Drives[0].Method, e.Drives[0].Verify = ops.MethodOverwrite, ops.VerifyFull
		}, false},
		"the hidden drive missing": {func(e *ops.WipeEvidence) { e.Drives = e.Drives[1:] }, false},
		"a host drive by the BMC": {func(e *ops.WipeEvidence) {
			e.Drives[1] = bmcErasedDrive(host)
		}, false},
		"a host drive with a task too": {func(e *ops.WipeEvidence) { e.Drives[1].BMCTask = e.Drives[0].BMCTask }, false},
	} {
		t.Run(name, func(t *testing.T) {
			evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: metav1.Now()}}, WipedDisks: []string{"disk-0", "disk-1"}, PolicyDigest: "sha256:pinned",
				Drives: []ops.DriveWipeEvidence{bmcErasedDrive(wipe.Spec.Drives[0]), erasedDrive(host)}}
			test.change(&evidence)
			raw := []byte(encode(t, evidence))
			if err := PhysicalWipeProven(wipe, &runtime.RawExtension{Raw: raw}); (err == nil) != test.ok {
				t.Fatalf("proven = %v, want %v", err, test.ok)
			}
			if canonical, err := DeviceWipeKind().Evidence(wipe, raw); err == nil {
				if err := DeviceWipeKind().ProvesSuccess(wipe, canonical); (err == nil) != test.ok {
					t.Fatalf("the coordinator takes it as %v, want %v", err, test.ok)
				}
			}
		})
	}
	// A host drive planned as one is never proven by the BMC.
	plain := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Policy: ops.CleaningPolicyReference{Digest: "sha256:pinned"}, Drives: []ops.PlannedDrive{host}}}
	evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: metav1.Now()}}, WipedDisks: []string{"disk-1"}, PolicyDigest: "sha256:pinned",
		Drives: []ops.DriveWipeEvidence{bmcErasedDrive(host)}}
	if PhysicalWipeProven(plain, &runtime.RawExtension{Raw: []byte(encode(t, evidence))}) == nil {
		t.Fatal("the BMC's task proved a drive the host addresses")
	}
}

func TestAWipeSnapshotSaysTheManagerTakesTheBMCsTask(t *testing.T) {
	extra := DeviceWipeKind().SnapshotExtra(&Admission{Device: &inventory.Device{}})
	if extra[SnapshotWipeBMCErase] != WipeBMCEraseAccepted || validExtra(extra) != nil {
		t.Fatalf("snapshot fields = %v", extra)
	}
}

// Neither a staff disk wipe nor an install may name a drive the host cannot
// address.
func TestAHiddenDriveIsNeitherWipedByStaffNorInstalledTo(t *testing.T) {
	storage := &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{{ID: "x", SerialNumber: "SN-R0", BehindRAIDController: true}}}
	if why := recordedDrive(storage, "SN-R0"); !strings.Contains(why, "behind a RAID controller") {
		t.Fatalf("disk wipe: %q", why)
	}
}
