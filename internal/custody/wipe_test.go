package custody

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

func plannedNVMe(name string, capacity int64, perTiB time.Duration) ops.PlannedDrive {
	return ops.PlannedDrive{ManifestDrive: ops.ManifestDrive{Name: name, SerialNumber: "serial-" + name, Protocol: ops.ProtocolNVMe, CapacityBytes: capacity},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: &ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: &metav1.Duration{Duration: perTiB}}
}

// TestAWipeMayTakeAsLongAsItsDrivesNeed checks the deadline a wipe gets: its
// plan's time for each drive's size, beside the time to boot and shut down.
func TestAWipeMayTakeAsLongAsItsDrivesNeed(t *testing.T) {
	const tib = int64(1) << 40
	for name, test := range map[string]struct {
		drives   []ops.PlannedDrive
		deadline time.Duration
		refused  bool
	}{
		"no time planned":          {[]ops.PlannedDrive{{ManifestDrive: ops.ManifestDrive{CapacityBytes: tib}}}, 40 * time.Minute, false},
		"one small drive":          {[]ops.PlannedDrive{plannedNVMe("a", tib/64, 6*time.Hour)}, 40*time.Minute + 6*time.Hour/64, false},
		"16 TiB at 6 hours a TiB":  {[]ops.PlannedDrive{plannedNVMe("a", 4*tib, 6*time.Hour), plannedNVMe("b", 4*tib, 6*time.Hour), plannedNVMe("c", 4*tib, 6*time.Hour), plannedNVMe("d", 4*tib, 6*time.Hour)}, 96*time.Hour + 40*time.Minute, false},
		"more than a week":         {[]ops.PlannedDrive{plannedNVMe("a", 64*tib, 6*time.Hour)}, MaxWipeDeadline, true},
		"more than a number holds": {[]ops.PlannedDrive{plannedNVMe("a", 1<<62, 1<<62)}, MaxWipeDeadline, true},
	} {
		t.Run(name, func(t *testing.T) {
			wipe := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Drives: test.drives}}
			if deadline := DeviceWipeKind().DeadlineFor(wipe); deadline != test.deadline {
				t.Fatalf("deadline = %s, want %s", deadline, test.deadline)
			}
			if refusal := checkWipeTime(wipe); (refusal != nil) != test.refused || (refusal != nil && refusal.Reason != ReasonWipeTooLong) {
				t.Fatalf("refusal = %+v, want refused %v", refusal, test.refused)
			}
		})
	}
}

// TestAPhysicalWipeIsProvenDriveByDrive changes one thing at a time in
// evidence that proves a plan of two drives.
func TestAPhysicalWipeIsProvenDriveByDrive(t *testing.T) {
	wipe := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Policy: ops.CleaningPolicyReference{Digest: "sha256:pinned"}, Drives: []ops.PlannedDrive{plannedNVMe("disk-0", 4096, time.Hour), plannedNVMe("disk-1", 8192, time.Hour)}}}
	for name, test := range map[string]struct {
		change func(*ops.WipeEvidence)
		ok     bool
	}{
		"each drive":                  {func(*ops.WipeEvidence) {}, true},
		"names only":                  {func(e *ops.WipeEvidence) { e.Drives = nil }, false},
		"a missed drive":              {func(e *ops.WipeEvidence) { e.Drives = e.Drives[:1] }, false},
		"an extra drive":              {func(e *ops.WipeEvidence) { e.Drives = append(e.Drives, erasedDrive(plannedNVMe("disk-2", 1, 0))) }, false},
		"one drive twice":             {func(e *ops.WipeEvidence) { e.Drives[1] = e.Drives[0] }, false},
		"another serial number":       {func(e *ops.WipeEvidence) { e.Drives[1].SerialNumber = "serial-other" }, false},
		"another size":                {func(e *ops.WipeEvidence) { e.Drives[1].CapacityBytes = 4096 }, false},
		"a drive not all overwritten": {func(e *ops.WipeEvidence) { e.Drives[1].OverwrittenBytes-- }, false},
		"a drive not all read back":   {func(e *ops.WipeEvidence) { e.Drives[1].VerifiedBytes-- }, false},
		"a drive read back in part":   {func(e *ops.WipeEvidence) { e.Drives[1].Verify = "Sampled" }, false},
		"another method":              {func(e *ops.WipeEvidence) { e.Drives[1].Method = "Sanitize" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: metav1.Now()}}, WipedDisks: []string{"disk-0", "disk-1"}, PolicyDigest: "sha256:pinned"}
			for _, drive := range wipe.Spec.Drives {
				evidence.Drives = append(evidence.Drives, erasedDrive(drive))
			}
			test.change(&evidence)
			raw := []byte(encode(t, evidence))
			if err := PhysicalWipeProven(wipe, &runtime.RawExtension{Raw: raw}); (err == nil) != test.ok {
				t.Fatalf("proven = %v, want %v", err, test.ok)
			}
			if canonical, err := DeviceWipeKind().Evidence(wipe, raw); len(evidence.Drives) != 0 && err == nil {
				if err := DeviceWipeKind().ProvesSuccess(wipe, canonical); (err == nil) != test.ok {
					t.Fatalf("the coordinator takes it as %v, want %v", err, test.ok)
				}
			}
		})
	}
	if PhysicalWipeProven(wipe, nil) == nil {
		t.Fatal("no evidence proves a wipe")
	}
}

// TestBootEntriesNeverDecideAWipe sends evidence with and without the boot
// entries through the coordinator's check and the handoff's.
func TestBootEntriesNeverDecideAWipe(t *testing.T) {
	wipe := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Policy: ops.CleaningPolicyReference{Digest: "sha256:pinned"}, Drives: []ops.PlannedDrive{plannedNVMe("disk-0", 4096, time.Hour)}}}
	deleted := []ops.BootEntryEvidence{{Number: "0004", Label: "Fleet Debian 12"}}
	for name, test := range map[string]struct {
		entries *ops.BootEntriesEvidence
		refused bool
	}{
		"evidence from before them":   {},
		"none found":                  {entries: &ops.BootEntriesEvidence{Outcome: "Clean"}},
		"one deleted":                 {entries: &ops.BootEntriesEvidence{Outcome: "Clean", Deleted: deleted, BootNext: "Cleared"}},
		"one left":                    {entries: &ops.BootEntriesEvidence{Outcome: "Incomplete", Left: deleted}},
		"unreadable":                  {entries: &ops.BootEntriesEvidence{Outcome: "Unknown"}},
		"an outcome nobody writes":    {entries: &ops.BootEntriesEvidence{Outcome: "Done"}, refused: true},
		"one left on a clean server":  {entries: &ops.BootEntriesEvidence{Outcome: "Clean", Left: deleted}, refused: true},
		"a number that is not one":    {entries: &ops.BootEntriesEvidence{Outcome: "Clean", Deleted: []ops.BootEntryEvidence{{Number: "Boot0004", Label: "Fleet Talos"}}}, refused: true},
		"an entry deleted that stays": {entries: &ops.BootEntriesEvidence{Outcome: "Incomplete", Deleted: deleted, Left: deleted}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: metav1.Now()}}, WipedDisks: []string{"disk-0"}, PolicyDigest: "sha256:pinned",
				Drives: []ops.DriveWipeEvidence{erasedDrive(wipe.Spec.Drives[0])}, BootEntries: test.entries}
			canonical, err := DeviceWipeKind().Evidence(wipe, []byte(encode(t, evidence)))
			if (err != nil) != test.refused {
				t.Fatalf("the coordinator's check says %v", err)
			}
			if test.refused {
				return
			}
			var kept ops.WipeEvidence
			if err := json.Unmarshal(canonical, &kept); err != nil || !reflect.DeepEqual(kept.BootEntries, test.entries) {
				t.Fatalf("kept %+v, %v", kept.BootEntries, err)
			}
			if test.entries == nil && strings.Contains(string(canonical), "bootEntries") {
				t.Fatalf("evidence without the boot entries became %s", canonical)
			}
			if err := DeviceWipeKind().ProvesSuccess(wipe, canonical); err != nil {
				t.Fatal(err)
			}
			if err := PhysicalWipeProven(wipe, &runtime.RawExtension{Raw: canonical}); err != nil {
				t.Fatal(err)
			}
			// They prove nothing either.
			kept.Drives[0].VerifiedBytes--
			if PhysicalWipeProven(wipe, &runtime.RawExtension{Raw: []byte(encode(t, kept))}) == nil {
				t.Fatal("a drive that was not read back is proven")
			}
		})
	}
}

// TestABlockEraseProvesADriveOnlyAsItsPlanAllows plans disk-1 for a block
// erase, with an overwrite to fall back on, and disk-0 for an overwrite.
func TestABlockEraseProvesADriveOnlyAsItsPlanAllows(t *testing.T) {
	blockErased := plannedNVMe("disk-1", 8192, time.Hour)
	blockErased.Methods = []ops.CleaningMethod{ops.MethodBlockErase, ops.MethodOverwrite}
	wipe := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Policy: ops.CleaningPolicyReference{Digest: "sha256:pinned"}, Drives: []ops.PlannedDrive{plannedNVMe("disk-0", 4096, time.Hour), blockErased}}}
	for name, test := range map[string]struct {
		change func(*ops.WipeEvidence)
		ok     bool
	}{
		"a block erase read back in full":       {func(e *ops.WipeEvidence) { e.Drives[1].Method = ops.MethodBlockErase }, true},
		"the overwrite the plan falls back on":  {func(*ops.WipeEvidence) {}, true},
		"a block erase the plan does not allow": {func(e *ops.WipeEvidence) { e.Drives[0].Method = ops.MethodBlockErase }, false},
		"a block erase checked by canaries": {func(e *ops.WipeEvidence) {
			e.Drives[1].Method, e.Drives[1].Verify = ops.MethodBlockErase, ops.VerifyCanary
		}, false},
		"a block erase not read back in full": {func(e *ops.WipeEvidence) {
			e.Drives[1].Method, e.Drives[1].VerifiedBytes = ops.MethodBlockErase, e.Drives[1].VerifiedBytes-1
		}, false},
		"a method no site proves": {func(e *ops.WipeEvidence) { e.Drives[1].Method = ops.MethodSanitizeOverwrite }, false},
	} {
		t.Run(name, func(t *testing.T) {
			evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: metav1.Now()}}, WipedDisks: []string{"disk-0", "disk-1"}, PolicyDigest: "sha256:pinned"}
			for _, drive := range wipe.Spec.Drives {
				evidence.Drives = append(evidence.Drives, erasedDrive(drive))
			}
			test.change(&evidence)
			if err := PhysicalWipeProven(wipe, &runtime.RawExtension{Raw: []byte(encode(t, evidence))}); (err == nil) != test.ok {
				t.Fatalf("proven = %v, want %v", err, test.ok)
			}
		})
	}
}

// TestACanaryCheckProvesABlockEraseOnlyAsPlanned plans disk-1 for a block
// erase checked by 64 Canary samples, beside disk-0 overwritten and read
// back in full, and changes one thing at a time in evidence that proves it.
func TestACanaryCheckProvesABlockEraseOnlyAsPlanned(t *testing.T) {
	const size = 1<<40 + 4096
	canary := plannedNVMe("disk-1", size, time.Hour)
	canary.Methods, canary.Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64}
	samples := httpsboot.CanarySampleBytes(size, 64)
	wipe := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Policy: ops.CleaningPolicyReference{Digest: "sha256:pinned"}, Drives: []ops.PlannedDrive{plannedNVMe("disk-0", 4096, time.Hour), canary}}}
	// fallback is the same plan with an overwrite listed after the block
	// erase, which no valid policy allows with Canary verification.
	fallback := wipe.DeepCopyObject().(*ops.DeviceWipe)
	fallback.Spec.Drives[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase, ops.MethodOverwrite}
	for name, test := range map[string]struct {
		wipe   *ops.DeviceWipe
		change func(*ops.WipeEvidence)
		ok     bool
	}{
		"every planned sample read back": {wipe, func(*ops.WipeEvidence) {}, true},
		"a sample left unread":           {wipe, func(e *ops.WipeEvidence) { e.Drives[1].VerifiedBytes-- }, false},
		"no sample read back":            {wipe, func(e *ops.WipeEvidence) { e.Drives[1].VerifiedBytes = 0 }, false},
		"a drive not all erased":         {wipe, func(e *ops.WipeEvidence) { e.Drives[1].OverwrittenBytes-- }, false},
		"fewer samples than planned": {wipe, func(e *ops.WipeEvidence) {
			e.Drives[1].Samples, e.Drives[1].VerifiedBytes = 32, httpsboot.CanarySampleBytes(size, 32)
		}, false},
		"more samples than planned": {wipe, func(e *ops.WipeEvidence) {
			e.Drives[1].Samples, e.Drives[1].VerifiedBytes = 128, httpsboot.CanarySampleBytes(size, 128)
		}, false},
		"no samples":                        {wipe, func(e *ops.WipeEvidence) { e.Drives[1].Samples = 0 }, false},
		"a Canary overwrite":                {wipe, func(e *ops.WipeEvidence) { e.Drives[1].Method = ops.MethodOverwrite }, false},
		"a Canary overwrite the plan lists": {fallback, func(e *ops.WipeEvidence) { e.Drives[1].Method = ops.MethodOverwrite }, false},
		"a method no site proves":           {wipe, func(e *ops.WipeEvidence) { e.Drives[1].Method = ops.MethodCryptographicErase }, false},
		"a full read back of a Canary plan": {wipe, func(e *ops.WipeEvidence) {
			e.Drives[1].Verify, e.Drives[1].Samples, e.Drives[1].VerifiedBytes = ops.VerifyFull, 0, size
		}, false},
		"Canary evidence of a drive planned for a full read back": {wipe, func(e *ops.WipeEvidence) {
			e.Drives[0].Method, e.Drives[0].Verify, e.Drives[0].Samples = ops.MethodBlockErase, ops.VerifyCanary, 64
		}, false},
		"samples beside a full read back": {wipe, func(e *ops.WipeEvidence) { e.Drives[0].Samples = 64 }, false},
	} {
		t.Run(name, func(t *testing.T) {
			evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: metav1.Now()}}, WipedDisks: []string{"disk-0", "disk-1"}, PolicyDigest: "sha256:pinned"}
			evidence.Drives = append(evidence.Drives, erasedDrive(test.wipe.Spec.Drives[0]))
			evidence.Drives = append(evidence.Drives, ops.DriveWipeEvidence{Name: "disk-1", SerialNumber: canary.SerialNumber, CapacityBytes: size, Method: ops.MethodBlockErase,
				Verify: ops.VerifyCanary, Samples: 64, OverwrittenBytes: size, VerifiedBytes: samples})
			test.change(&evidence)
			raw := []byte(encode(t, evidence))
			if err := PhysicalWipeProven(test.wipe, &runtime.RawExtension{Raw: raw}); (err == nil) != test.ok {
				t.Fatalf("proven = %v, want %v", err, test.ok)
			}
			if canonical, err := DeviceWipeKind().Evidence(test.wipe, raw); err == nil {
				if err := DeviceWipeKind().ProvesSuccess(test.wipe, canonical); (err == nil) != test.ok {
					t.Fatalf("the coordinator takes it as %v, want %v", err, test.ok)
				}
			} else if test.ok {
				t.Fatalf("evidence = %v", err)
			}
		})
	}
}

// TestAWipeSnapshotSaysTheManagerReadsDriveEvidence checks the fields a site
// worker needs before it erases anything.
func TestAWipeSnapshotSaysTheManagerReadsDriveEvidence(t *testing.T) {
	device := &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: "SERIAL-1"}}}
	extra := DeviceWipeKind().SnapshotExtra(&Admission{Device: device})
	if extra[SnapshotWipeDrives] != WipeDrivesAccepted || extra[SnapshotWipeBlockErase] != WipeBlockEraseAccepted || extra[SnapshotWipeCanary] != WipeCanaryAccepted || extra[SnapshotWipeBootEntries] != WipeBootEntriesAccepted || extra[SnapshotWipeWindow] != WipeWindowAccepted ||
		extra[SnapshotSerialNumber] != "SERIAL-1" || validExtra(extra) != nil {
		t.Fatalf("snapshot fields = %v", extra)
	}
}

type records struct {
	client.Reader
	allocations   []metal.MachineAllocation
	installations []ops.DeviceInstallation
	wipes         []ops.DeviceWipe
	custodies     []ops.DeviceCustody
	err           error
}

func (r records) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	switch list := list.(type) {
	case *metal.MachineAllocationList:
		list.Items = r.allocations
	case *ops.DeviceCustodyList:
		list.Items = r.custodies
	case *ops.DeviceInstallationList:
		list.Items = r.installations
	case *ops.DeviceWipeList:
		list.Items = r.wipes
		return r.err
	}
	return nil
}

func TestEarlierHolderFindsEveryTrace(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(1), Serial: "SERIAL-1"}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{UUID: uid(1), Storage: &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{{SerialNumber: "serial-disk-0", CapacityBytes: 4096}}}}}}}
	allocation := func(name, deviceName, serial, phase string) metal.MachineAllocation {
		return metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: metal.MachineAllocationSpec{DeviceRef: metal.AllocatedDeviceReference{Name: deviceName}, Drives: []ops.ManifestDrive{{SerialNumber: serial}}}, Status: metal.MachineAllocationStatus{Phase: phase}}
	}
	operation := func(deviceName, holder string) ops.OperationEnvelope {
		envelope := ops.OperationEnvelope{DeviceRef: ops.DeviceReference{Name: deviceName}}
		if holder != "" {
			envelope.Authority.AllocationRef = &ops.LocalReference{Name: holder}
		}
		return envelope
	}
	marked := func(name string, held ops.HeldServer) records {
		return records{custodies: []ops.DeviceCustody{{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: ops.DeviceCustodySpec{Held: &held}}}}
	}
	ranOn := func(snapshot ops.DeviceSnapshot) records {
		return records{installations: []ops.DeviceInstallation{{Spec: ops.DeviceInstallationSpec{OperationEnvelope: operation("server-example-002", "theirs")}, Status: ops.OperationStatus{Snapshot: &snapshot}}}}
	}
	for name, test := range map[string]struct {
		records records
		held    bool
	}{
		"this allocation's own mark":           {marked(device.Name, ops.HeldServer{Allocation: "mine", SystemUUIDs: []string{uid(1)}}), false},
		"the mark of an earlier allocation":    {marked(device.Name, ops.HeldServer{Allocation: "theirs"}), true},
		"a mark with this system UUID":         {marked("server-example-002", ops.HeldServer{Allocation: "theirs", SystemUUIDs: []string{uid(1)}}), true},
		"a mark with this serial number":       {marked("server-example-002", ops.HeldServer{Allocation: "theirs", SerialNumbers: []string{"serial-1"}}), true},
		"a mark with one of these drives":      {marked("server-example-002", ops.HeldServer{Allocation: "theirs", DriveSerials: []string{"serial-disk-0"}}), true},
		"its own mark under another name":      {marked("server-example-002", ops.HeldServer{Allocation: "mine", SystemUUIDs: []string{uid(1)}}), true},
		"another server's mark":                {marked("server-example-002", ops.HeldServer{Allocation: "theirs", SystemUUIDs: []string{uid(2)}, SerialNumbers: []string{"serial-2"}, DriveSerials: []string{"serial-other"}}), false},
		"an installation on this system UUID":  {ranOn(ops.DeviceSnapshot{SystemUUID: strings.ToUpper(uid(1))}), true},
		"an installation on this serial":       {ranOn(ops.DeviceSnapshot{Extra: map[string]string{SnapshotSerialNumber: "SERIAL-1"}}), true},
		"an installation on another server":    {ranOn(ops.DeviceSnapshot{SystemUUID: uid(2)}), false},
		"nothing":                              {records{}, false},
		"this allocation's own records":        {records{allocations: []metal.MachineAllocation{allocation("mine", device.Name, "serial-disk-0", metal.AllocationActive)}, installations: []ops.DeviceInstallation{{Spec: ops.DeviceInstallationSpec{OperationEnvelope: operation(device.Name, "mine")}}}}, false},
		"a released allocation":                {records{allocations: []metal.MachineAllocation{allocation("theirs", device.Name, "", metal.AllocationReleased)}}, true},
		"an allocation that never finished":    {records{allocations: []metal.MachineAllocation{allocation("theirs", device.Name, "", "")}}, true},
		"a drive that moved here":              {records{allocations: []metal.MachineAllocation{allocation("theirs", "server-example-002", "serial-disk-0", metal.AllocationReleased)}}, true},
		"another server's allocation":          {records{allocations: []metal.MachineAllocation{allocation("theirs", "server-example-002", "serial-other", metal.AllocationActive)}}, false},
		"an installation whose holder is gone": {records{installations: []ops.DeviceInstallation{{Spec: ops.DeviceInstallationSpec{OperationEnvelope: operation(device.Name, "theirs")}}}}, true},
		"a staff installation":                 {records{installations: []ops.DeviceInstallation{{Spec: ops.DeviceInstallationSpec{OperationEnvelope: operation(device.Name, "")}}}}, false},
		"a wipe whose holder is gone":          {records{wipes: []ops.DeviceWipe{{Spec: ops.DeviceWipeSpec{OperationEnvelope: operation(device.Name, "theirs")}}}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if found, err := EarlierHolder(context.Background(), test.records, device, "mine"); err != nil || (found != "") != test.held {
				t.Fatalf("earlier holder = %q, %v, want held %v", found, err, test.held)
			}
		})
	}
	if _, err := EarlierHolder(context.Background(), records{err: errors.New("the API server is unavailable")}, device, "mine"); err == nil {
		t.Fatal("records that cannot be read show no earlier holder")
	}
}
