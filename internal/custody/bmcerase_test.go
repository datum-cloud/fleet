package custody

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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

func TestWhetherABMCEraseMayStillRun(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default", UID: "device-uid", Generation: 1},
		Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(1)}, BMC: &inventory.BMC{Endpoint: "https://192.0.2.10:443"}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Endpoint: "https://192.0.2.10:443", Systems: []inventory.ObservedSystem{{ID: "A", UUID: uid(1)}}}}
	device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionDiscovered, Status: metav1.ConditionFalse, Reason: ReasonBMCRedfishStuck, ObservedGeneration: 1}}
	small, large := hiddenDrive("disk-0", "SN-R0"), hiddenDrive("disk-1", "SN-R1")
	small.CapacityBytes, large.CapacityBytes = 1<<40, 4<<40
	small.TimePerTiB, large.TimePerTiB = &metav1.Duration{Duration: time.Hour}, &metav1.Duration{Duration: time.Hour}
	wipe := func(name string, ago time.Duration, change func(*ops.DeviceWipe)) *ops.DeviceWipe {
		finished := metav1.NewTime(now.Add(-ago))
		w := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: "device-uid"}},
			Spec:   ops.DeviceWipeSpec{Drives: []ops.PlannedDrive{small, large, plannedDrive("disk-2", "SN-2", ops.ProtocolNVMe, ops.MethodOverwrite)}},
			Status: ops.OperationStatus{Admission: &ops.OperationAdmission{Fence: 3}, Fence: 3, Phase: ops.PhaseFailed, Reason: ReasonStepFailed, FinishedAt: &finished}}
		if change != nil {
			change(w)
		}
		return w
	}
	erased := func(drives ...ops.PlannedDrive) func(*ops.DeviceWipe) {
		return func(w *ops.DeviceWipe) {
			evidence := ops.WipeEvidence{}
			for _, drive := range drives {
				evidence.Drives = append(evidence.Drives, bmcErasedDrive(drive))
			}
			raw, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			w.Status.Evidence = &runtime.RawExtension{Raw: raw}
		}
	}
	because := func(reason string) func(*ops.DeviceWipe) {
		return func(w *ops.DeviceWipe) { w.Status.Reason = reason }
	}
	// lost ends the wipe as one whose custody was lost, with a deadline that far
	// from now.
	lost := func(reason string, deadline time.Duration) func(*ops.DeviceWipe) {
		return func(w *ops.DeviceWipe) {
			at := metav1.NewTime(now.Add(deadline))
			w.Status.Reason, w.Status.Deadline = reason, &at
			w.Status.Conditions = custodyLost(w, reason, metav1.NewTime(now))
			w.Status.Outcome = lostOutcome(&Kind{Outcome: OutcomeWipe}, w, ops.PhaseFailed, reason, now)
		}
	}
	// interrupted ends the wipe with a site's own report of that reason, whose
	// cause no kind named.
	interrupted := func(reason string) func(*ops.DeviceWipe) {
		return func(w *ops.DeviceWipe) {
			deadline := metav1.NewTime(now.Add(24 * time.Hour))
			w.Status.Reason, w.Status.Deadline = reason, &deadline
			w.Status.Outcome, _ = decideOutcome(outcomeEnd{family: OutcomeWipe, phase: ops.PhaseFailed, reason: reason, admitted: true, site: &SiteResult{Phase: ops.PhaseFailed, Reason: reason, Cause: ops.CauseInterrupted}})
			if w.Status.Outcome.Result != ops.ResultInterrupted || CustodyWasLost(w.Status) {
				t.Fatalf("site's %s: outcome %+v, custody lost %v; want Interrupted with custody kept", reason, w.Status.Outcome, CustodyWasLost(w.Status))
			}
		}
	}
	refused := func(w *ops.DeviceWipe) {
		w.Status.Reason, w.Status.Admission = ReasonDeviceIdentityMismatch, nil
		w.Status.Outcome = unadmittedOutcome(&Kind{Outcome: OutcomeWipe}, w, ops.PhaseFailed, ReasonDeviceIdentityMismatch, false)
	}
	last := func(kind, reason string, ago time.Duration) *ops.OperationResult {
		return &ops.OperationResult{OperationReference: ops.OperationReference{Kind: kind, Name: "gone"}, Fence: 3, Phase: ops.PhaseFailed, Reason: reason, FinishedAt: metav1.NewTime(now.Add(-ago))}
	}
	for name, c := range map[string]struct {
		wipes []*ops.DeviceWipe
		last  *ops.OperationResult
		want  string
	}{
		"no wipe": {},
		"it failed inside the largest drive's time": {wipes: []*ops.DeviceWipe{wipe("a", 3*time.Hour, nil)}, want: "a"},
		"it failed before the largest drive's time": {wipes: []*ops.DeviceWipe{wipe("a", 5*time.Hour, nil)}},
		"its deadline passed":                       {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, because(ReasonDeadlineExceeded))}, want: "a"},
		"a newer operation overtook it":             {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, because(ReasonSuperseded))}, want: "a"},
		"the BMC could not be read":                 {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, because(ReasonBMCUnavailable))}},
		"only the small drive is left":              {wipes: []*ops.DeviceWipe{wipe("a", 2*time.Hour, erased(large))}},
		"the large drive is left":                   {wipes: []*ops.DeviceWipe{wipe("a", 2*time.Hour, erased(small))}, want: "a"},
		"the BMC erased both and it failed":         {wipes: []*ops.DeviceWipe{wipe("a", time.Minute, erased(small, large))}},
		"it still runs":                             {wipes: []*ops.DeviceWipe{wipe("a", 0, func(w *ops.DeviceWipe) { w.Status.Phase, w.Status.FinishedAt = ops.PhaseDispatched, nil })}, want: "a"},
		"a later wipe erased everything":            {wipes: []*ops.DeviceWipe{wipe("a", 3*time.Hour, nil), wipe("b", time.Hour, func(w *ops.DeviceWipe) { w.Status.Phase = ops.PhaseSucceeded })}},
		"an earlier wipe erased everything":         {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, nil), wipe("b", 3*time.Hour, func(w *ops.DeviceWipe) { w.Status.Phase = ops.PhaseSucceeded })}, want: "a"},
		"the Device was recorded again": {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, func(w *ops.DeviceWipe) {
			w.Labels, w.Status.Snapshot = nil, &ops.DeviceSnapshot{SystemUUID: strings.ToUpper(uid(1))}
		})}, want: "a"},
		"custody of it was lost":                              {wipes: []*ops.DeviceWipe{wipe("a", 3*time.Hour, lost(ReasonDeviceIdentityMismatch, -time.Hour))}, want: "a"},
		"it was lost, and its site had until later":           {wipes: []*ops.DeviceWipe{wipe("a", 6*time.Hour, lost(ReasonDeviceIdentityMismatch, -2*time.Hour))}, want: "a"},
		"it was lost, and its site has time left":             {wipes: []*ops.DeviceWipe{wipe("a", 6*time.Hour, lost(ReasonDeviceIdentityMismatch, 2*time.Hour))}, want: "a"},
		"it was lost, and the time since its deadline passed": {wipes: []*ops.DeviceWipe{wipe("a", 6*time.Hour, lost(ReasonDeviceIdentityMismatch, -5*time.Hour))}},
		"it was lost and cancelled":                           {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, func(w *ops.DeviceWipe) { lost(ReasonExpired, time.Hour)(w); w.Status.Phase = ops.PhaseCancelled })}, want: "a"},
		"the site refused it when it could not read the BMC":  {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, interrupted(ReasonBMCUnavailable))}},
		"the site lost its journal":                           {wipes: []*ops.DeviceWipe{wipe("a", 3*time.Hour, interrupted(ReasonStepFailed))}, want: "a"},
		"the site lost its journal long ago":                  {wipes: []*ops.DeviceWipe{wipe("a", 5*time.Hour, interrupted(ReasonStepFailed))}},
		"it was refused before it was admitted":               {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, refused)}},
		"the site refused it for the same reason": {wipes: []*ops.DeviceWipe{wipe("a", time.Hour, func(w *ops.DeviceWipe) {
			because(ReasonDeviceIdentityMismatch)(w)
			w.Status.Outcome = &ops.Outcome{Result: ops.ResultFailed}
		})}},
		"nothing ended it, and the time since its deadline passed": {wipes: []*ops.DeviceWipe{wipe("a", 0, func(w *ops.DeviceWipe) {
			deadline := metav1.NewTime(now.Add(-5 * time.Hour))
			w.Status.Phase, w.Status.FinishedAt, w.Status.Deadline = ops.PhaseAdmitted, nil, &deadline
		})}},
		"nothing ended it, and its deadline passed": {wipes: []*ops.DeviceWipe{wipe("a", 0, func(w *ops.DeviceWipe) {
			deadline := metav1.NewTime(now.Add(-3 * time.Hour))
			w.Status.Phase, w.Status.FinishedAt, w.Status.Deadline = ops.PhaseAdmitted, nil, &deadline
		})}, want: "a"},
		"the plan gives no time":         {wipes: []*ops.DeviceWipe{wipe("a", 48*time.Hour, func(w *ops.DeviceWipe) { w.Spec.Drives[1].TimePerTiB = nil })}, want: "a"},
		"the wipe was deleted":           {last: last("DeviceWipe", ReasonStepFailed, 48*time.Hour), want: "gone"},
		"the wipe was deleted long ago":  {last: last("DeviceWipe", ReasonStepFailed, MaxWipeDeadline)},
		"a deleted wipe sent nothing":    {last: last("DeviceWipe", ReasonBMCSystemUnanswered, time.Hour)},
		"the last operation was no wipe": {last: last("DeviceInstallation", ReasonStepFailed, time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for _, w := range c.wipes {
				builder = builder.WithObjects(w)
			}
			state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: device.Name, Namespace: "default"}, Spec: ops.DeviceCustodySpec{LastResult: c.last}}
			reader := builder.Build()
			got, err := BMCEraseMayRun(t.Context(), reader, device, state, now)
			if err != nil || got != c.want {
				t.Fatalf("wipe %q, %v; want %q", got, err, c.want)
			}
			// Custody holds Fleet's own reset back on it, and never one
			// that staff order.
			for _, creator := range []CreatorClass{CreatorReleaseController, CreatorStaff} {
				admission := &Admission{Device: device, Custody: state, Reader: reader, Now: now, Row: Rule{Creator: creator},
					Operation: &ops.DeviceBMCReset{Spec: ops.DeviceBMCResetSpec{ExpectedSystemUUID: uid(1), OnlyIfHung: creator == CreatorReleaseController, Method: ops.BMCResetIPMI}}}
				refusal := checkBMCReset(t.Context(), admission)
				if held := c.want != "" && creator == CreatorReleaseController; held != (refusal != nil) || held && (refusal.Reason != ReasonBMCBusy || refusal.Retry) {
					t.Fatalf("%s: refusal = %+v", creator, refusal)
				}
			}
			// The site reads the BMC as idle before every Redfish reset.
			hung := device.DeepCopyObject().(*inventory.Device)
			hung.Status.Conditions[0].Reason = ReasonBMCSystemUnanswered
			for _, method := range []ops.BMCResetMethod{"", ops.BMCResetRedfish} {
				refusal := checkBMCReset(t.Context(), &Admission{Device: hung, Custody: state, Reader: reader, Now: now, Row: Rule{Creator: CreatorReleaseController},
					Operation: &ops.DeviceBMCReset{Spec: ops.DeviceBMCResetSpec{ExpectedSystemUUID: uid(1), OnlyIfHung: true, Method: method}}})
				if held := c.want != "" && method == ""; held != (refusal != nil) {
					t.Fatalf("method %q: refusal = %+v", method, refusal)
				}
			}
		})
	}
	unread := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errors.New("unavailable")
	}})
	refusal := checkBMCReset(t.Context(), &Admission{Device: device, Custody: &ops.DeviceCustody{}, Reader: unread, Now: now, Row: Rule{Creator: CreatorReleaseController},
		Operation: &ops.DeviceBMCReset{Spec: ops.DeviceBMCResetSpec{ExpectedSystemUUID: uid(1), OnlyIfHung: true, Method: ops.BMCResetIPMI}}})
	if refusal == nil || !refusal.Retry {
		t.Fatalf("wipes that cannot be read: %+v", refusal)
	}
}

// TestTheLatestPossibleEndOfABMCEraseIsNamed names, of two wipes that may
// each have left an erase running, the one that may run longest, and no time
// when no record bounds it.
func TestTheLatestPossibleEndOfABMCEraseIsNamed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	device := freeDevice("node7", uid(1), "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7")
	device.SetUID("uid-node7")
	wipe := func(name string, ended time.Time) *ops.DeviceWipe {
		drive := hiddenDrive("disk-0", "EXAMPLE-DRIVE-7")
		drive.CapacityBytes, drive.TimePerTiB = 4<<40, &metav1.Duration{Duration: time.Hour}
		finished := metav1.NewTime(ended)
		out := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
			Status: ops.OperationStatus{Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Admission: &ops.OperationAdmission{Fence: 3}, FinishedAt: &finished}}
		out.Spec.Drives = []ops.PlannedDrive{drive}
		return out
	}
	allowed, _ := WipeTime(wipe("a", now).Spec.Drives)
	unbounded := wipe("c", now)
	unbounded.Status.Phase, unbounded.Status.FinishedAt = ops.PhaseDispatched, nil
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: device.Name, Namespace: "default"}}
	// The reader lists by name, so the latest comes first.
	late, early := wipe("a", now.Add(-time.Minute)), wipe("b", now.Add(-time.Hour))
	for name, c := range map[string]struct {
		wipes []client.Object
		want  string
		until time.Time
	}{
		"two wipes":                 {[]client.Object{early, late}, "a", now.Add(allowed - time.Minute)},
		"one that no record bounds": {[]client.Object{early, unbounded}, "c", time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c.wipes...).Build()
			got, until, err := BMCEraseMayRunUntil(t.Context(), reader, device, state, now)
			if err != nil || got != c.want || !until.Equal(c.until) {
				t.Fatalf("wipe %q until %s, %v; want %q until %s", got, until, err, c.want, c.until)
			}
		})
	}
}
