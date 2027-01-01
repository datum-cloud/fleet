package custody

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	diskWipeKind  = "DeviceDiskWipe"
	wipeTarget    = "S5XXNA0R123456"
	wipeDiskA     = "S5XXNA0R999999"
	wipeDiskB     = "S5XXNA0R888888"
	wipeUnlisted  = "S5XXNA0R777777"
	wipeRequested = "clear an old mirror before the install"
)

func diskWipeSpec(device *inventory.Device) ops.DeviceDiskWipeSpec {
	return ops.DeviceDiskWipeSpec{OperationEnvelope: envelope(device, staffUser, service(wipeRequested)),
		ExpectedSystemUUID: device.Spec.Identity.SystemUUID, InstallTarget: wipeTarget, Disks: []string{wipeDiskA}}
}

func wipeDrives(extra ...inventory.ObservedDrive) *inventory.ObservedStorage {
	storage := &inventory.ObservedStorage{}
	for index, serial := range []string{wipeTarget, wipeDiskA, wipeDiskB} {
		storage.Drives = append(storage.Drives, inventory.ObservedDrive{ID: fmt.Sprintf("Storage/1/Drives/%d", index), SerialNumber: serial, Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 1 << 40})
	}
	storage.Drives = append(storage.Drives, extra...)
	return storage
}

func (e *env) wipeDevice(name, uuid, key string) *inventory.Device {
	e.t.Helper()
	device := e.verified(name, uuid, key)
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		e.t.Fatal(err)
	}
	device.Status.Discovery.Inventory.Systems[0].Storage = wipeDrives()
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	return device
}

func (e *env) diskWipe(spec ops.DeviceDiskWipeSpec) *ops.DeviceDiskWipe {
	e.t.Helper()
	operation := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{GenerateName: spec.DeviceRef.Name + "-diskwipe-", Namespace: "default"}, Spec: spec}
	e.create(operation)
	return operation
}

func diskWipeEvidence(spec ops.DeviceDiskWipeSpec, at time.Time) string {
	started, completed := metav1.NewTime(at.Add(-2*time.Minute)), metav1.NewTime(at.Add(-time.Minute))
	evidence := ops.DiskWipeEvidence{Requester: spec.Creator, StartedAt: &started, CompletedAt: &completed, SourceAddress: "192.0.2.40", PowerAfter: "Off"}
	for _, step := range DiskWipeSteps {
		if !step.Optional {
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: step.Name, CompletedAt: completed})
		}
	}
	for index, serial := range spec.Disks {
		evidence.Disks = append(evidence.Disks, ops.WipedDiskEvidence{Serial: serial, SizeBytes: 1 << 40, Device: fmt.Sprintf("259:%d", index),
			Found: []string{"gpt", "PMBR", "btrfs"}, Removed: []string{"btrfs", "gpt", "PMBR"}})
	}
	data, _ := json.Marshal(evidence)
	return string(data)
}

func partialWipeEvidence(spec ops.DeviceDiskWipeSpec, at time.Time) string {
	started := metav1.NewTime(at.Add(-time.Minute))
	evidence := ops.DiskWipeEvidence{Requester: spec.Creator, StartedAt: &started, SourceAddress: "192.0.2.40",
		Disks: []ops.WipedDiskEvidence{{Serial: spec.Disks[0], SizeBytes: 1 << 40, Device: "259:4", Found: []string{"gpt"}, Removed: []string{"gpt"}}}}
	data, _ := json.Marshal(evidence)
	return string(data)
}

func TestOneAdminOrdersADiskWipe(t *testing.T) {
	e := startEnv(t)
	n := 1500
	fresh := func(e *env) *inventory.Device {
		n++
		return e.wipeDevice(fmt.Sprintf("server-wipe-%03d", n), uid(n), fmt.Sprintf("%064x", n))
	}

	t.Run("a wipe of a Device being deleted is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.diskWipe(diskWipeSpec(device))
		e.beginDeletion(device)
		e.settle(device.Name)
		e.requireDeleting(operation)
	})

	t.Run("a wipe one admin orders is admitted, records who ordered it and ends with its evidence", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device)
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Kind != diskWipeKind {
			t.Fatalf("custody = %+v", e.custody(device.Name).Spec)
		}
		if extra := active.Snapshot.Extra; extra[SnapshotWipeRequester] != staffUser || extra[SnapshotWipeRequesterUID] != staffUser+"-uid" || extra[SnapshotWipeBootRoot] != WipeBootRootAccepted ||
			extra[SnapshotWipeBootEntry] != WipeBootEntryAccepted || extra[SnapshotWipeDropped] != WipeDroppedAccepted || extra[SnapshotWipeWindow] != WipeWindowAccepted {
			t.Fatalf("snapshot = %+v", extra)
		}
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		counted := strings.Replace(diskWipeEvidence(spec, e.clock.Now()), `"found":`, `"foundDropped":4,"found":`, 1)
		if err := e.result(device.Name, ops.PhaseSucceeded, counted); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseSucceeded, "")
		var evidence ops.DiskWipeEvidence
		if err := json.Unmarshal(status.Evidence.Raw, &evidence); err != nil || evidence.Requester.Username != staffUser || len(evidence.Disks) != 1 || len(evidence.Disks[0].Removed) != 3 ||
			!ptr.Equal(evidence.Disks[0].FoundDropped, ptr.To[int32](4)) || evidence.Disks[0].RemovedDropped != nil {
			t.Fatalf("evidence = %s (%v)", status.Evidence.Raw, err)
		}
	})

	t.Run("a wipe that stopped after a disk ends Failed with that disk in its evidence", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device)
		spec.Disks = []string{wipeDiskA, wipeDiskB}
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		if err := e.result(device.Name, ops.PhaseFailed, partialWipeEvidence(spec, e.clock.Now())); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseFailed, "")
		var evidence ops.DiskWipeEvidence
		if status.Evidence == nil || json.Unmarshal(status.Evidence.Raw, &evidence) != nil || len(evidence.Disks) != 1 || evidence.Disks[0].Serial != wipeDiskA {
			t.Fatalf("status = %+v", status)
		}
	})

	t.Run("an install target other than the Device's record is refused and nothing is admitted", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		before := e.custody(device.Name).Spec
		spec := diskWipeSpec(device)
		spec.InstallTarget = wipeUnlisted
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDiskWipeTargetMismatch)
		e.requireCustodyUnchanged(device.Name, before)
	})

	t.Run("a disk the Device's hardware record does not list is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device)
		spec.Disks = []string{wipeDiskA, wipeUnlisted}
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDiskWipeDiskUnknown)
	})

	t.Run("the CRD refuses the install target among the disks and a kernel name", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device)
		spec.Disks = []string{wipeDiskA, wipeTarget}
		if err := e.admin.Create(e.ctx, &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{GenerateName: "w-", Namespace: "default"}, Spec: spec}); !apierrors.IsInvalid(err) {
			t.Fatalf("wipe: %v", err)
		}
		spec.Disks = []string{"/dev/nvme1n1"}
		if err := e.admin.Create(e.ctx, &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{GenerateName: "w-", Namespace: "default"}, Spec: spec}); !apierrors.IsInvalid(err) {
			t.Fatalf("a kernel name: %v", err)
		}
	})
}

func TestDiskWipeChecks(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-wipe-001", Namespace: "default", UID: "device-uid-1"},
		Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: "SERIAL-1", SystemUUID: uid(1)}},
		Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{
			{ID: "System-1", UUID: uid(1), Storage: wipeDrives(inventory.ObservedDrive{ID: "Storage/1/Drives/9", SerialNumber: "S5XXNA0R666666", InVolume: true},
				inventory.ObservedDrive{ID: "Storage/1/Drives/10", SerialNumber: "S5XXNA0R555555"}, inventory.ObservedDrive{ID: "Storage/1/Drives/11", SerialNumber: "S5XXNA0R555555"})},
		}}}}}
	base := diskWipeSpec(device)
	base.Disks = []string{wipeDiskA, wipeDiskB}
	installed := func(name, serial string, phase ops.Phase, finished time.Time) *ops.DeviceInstallation {
		at := metav1.NewTime(finished)
		installation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
			Spec:   ops.DeviceInstallationSpec{OperationEnvelope: envelope(device, staffUser, service("install")), TargetDisks: []string{"serial:" + serial}},
			Status: ops.OperationStatus{Phase: phase, AdmittedAt: &at, FinishedAt: &at}}
		return installation
	}
	memberFailure := func(name, serial string, finished time.Time) *ops.DeviceInstallation {
		installation := installed(name, serial, ops.PhaseFailed, finished)
		installation.Status.Message = InstallerFailedPrefix + diskMemberCode + "; another device, /dev/sdb, carries filesystem UUID 0f0e"
		return installation
	}
	check := func(t *testing.T, spec ops.DeviceDiskWipeSpec, target *inventory.Device, objects ...client.Object) *Refusal {
		t.Helper()
		reader := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).Build()
		wipe := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{Name: "wipe-1", Namespace: "default", UID: "wipe-1"}, Spec: spec}
		return checkDiskWipe(context.Background(), &Admission{Operation: wipe, Device: target, Reader: reader, Now: now})
	}

	if refusal := check(t, base, device); refusal != nil {
		t.Fatalf("a wipe with no earlier install: %+v", refusal)
	}
	if refusal := check(t, base, device, installed("old", "S5XXNA0R555555", ops.PhaseSucceeded, now.Add(-2*time.Hour)), installed("new", wipeTarget, ops.PhaseSucceeded, now.Add(-time.Hour)),
		installed("failed", wipeDiskA, ops.PhaseFailed, now)); refusal != nil {
		t.Fatalf("a wipe whose target the last install wrote: %+v", refusal)
	}

	if refusal := check(t, base, device, installed("old", wipeUnlisted, ops.PhaseSucceeded, now.Add(-time.Hour))); refusal != nil {
		t.Fatalf("a wipe after the last install's disk was replaced: %+v", refusal)
	}
	if refusal := check(t, base, device, installed("old", wipeDiskB, ops.PhaseSucceeded, now.Add(-2*time.Hour)), memberFailure("moved", wipeTarget, now.Add(-time.Hour))); refusal != nil {
		t.Fatalf("a wipe for the failed install that moved to another disk: %+v", refusal)
	}
	byPath := func(name string, phase ops.Phase, finished time.Time) *ops.DeviceInstallation {
		installation := installed(name, wipeTarget, phase, finished)
		installation.Spec.TargetDisks = []string{"/dev/nvme0n1"}
		return installation
	}
	multiDisk := func(name string, finished time.Time) *ops.DeviceInstallation {
		installation := installed(name, wipeTarget, ops.PhaseSucceeded, finished)
		installation.Spec.TargetDisks = []string{"serial:" + wipeTarget, "serial:" + wipeDiskB}
		return installation
	}
	customer := func(name string, finished time.Time) *ops.DeviceInstallation {
		installation := installed(name, wipeTarget, ops.PhaseSucceeded, finished)
		installation.Spec.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: "allocation-1"}}
		installation.Spec.TargetDisks = []string{"Storage/1/Drives/0"}
		return installation
	}
	notRun := func(name string, phase ops.Phase, admitted bool, finished time.Time) *ops.DeviceInstallation {
		installation := byPath(name, phase, finished)
		if !admitted {
			installation.Status.AdmittedAt = nil
			installation.Status.Reason = ReasonTargetDisks
		}
		return installation
	}
	if refusal := check(t, base, device, memberFailure("failed", wipeTarget, now.Add(-2*time.Hour)), notRun("pending", ops.PhasePending, false, now.Add(-time.Hour)),
		notRun("cancelled", ops.PhaseCancelled, true, now.Add(-time.Hour)), notRun("refused", ops.PhaseFailed, false, now)); refusal != nil {
		t.Fatalf("an install that never ran displaced the target-disk-member binding: %+v", refusal)
	}
	tied := func(name, serial string, created time.Time) *ops.DeviceInstallation {
		installation := installed(name, serial, ops.PhaseSucceeded, now.Add(-time.Hour))
		installation.CreationTimestamp = metav1.NewTime(created)
		return installation
	}
	if refusal := check(t, base, device, tied("a", wipeDiskB, now.Add(-3*time.Hour)), tied("b", wipeTarget, now.Add(-2*time.Hour))); refusal != nil {
		t.Fatalf("a finish-time tie is not broken by the later creation: %+v", refusal)
	}
	if refusal := check(t, base, device, tied("a", wipeDiskB, now.Add(-2*time.Hour)), tied("b", wipeTarget, now.Add(-2*time.Hour))); refusal != nil {
		t.Fatalf("a finish and creation tie is not broken by the name: %+v", refusal)
	}
	unknown := func(t *testing.T, objects ...client.Object) {
		t.Helper()
		refusal := check(t, base, device, objects...)
		if refusal == nil || refusal.Reason != ReasonDiskWipeTargetMismatch || !strings.Contains(refusal.Message, "the disk holding the installed OS is unknown") {
			t.Fatalf("refusal = %+v, want the installed OS's disk unknown", refusal)
		}
	}
	unknown(t, installed("old", wipeTarget, ops.PhaseSucceeded, now.Add(-2*time.Hour)), byPath("new", ops.PhaseSucceeded, now.Add(-time.Hour)))
	unknown(t, installed("old", wipeTarget, ops.PhaseSucceeded, now.Add(-2*time.Hour)), multiDisk("new", now.Add(-time.Hour)))
	unknown(t, installed("old", wipeTarget, ops.PhaseSucceeded, now.Add(-2*time.Hour)), customer("new", now.Add(-time.Hour)))
	unknown(t, memberFailure("failed", wipeTarget, now.Add(-2*time.Hour)), byPath("new", ops.PhaseFailed, now.Add(-time.Hour)))
	unknown(t, byPath("old", ops.PhaseSucceeded, now.Add(-2*time.Hour)), installed("failed", wipeTarget, ops.PhaseFailed, now.Add(-time.Hour)))
	unrecorded := copyOf(device)
	unrecorded.Status.Discovery.Inventory.Systems[0].Storage = nil
	if refusal := check(t, base, unrecorded); refusal == nil || !strings.Contains(refusal.Message, "the BMC must report the server's drives before a disk wipe") {
		t.Fatalf("a wipe with no record of drives: %+v", refusal)
	}

	other := copyOf(device)
	other.UID = types.UID("device-uid-2")
	for name, test := range map[string]struct {
		spec    func(*ops.DeviceDiskWipeSpec)
		device  *inventory.Device
		objects []client.Object
		reason  string
	}{
		"an install target the hardware record does not list":   {spec: func(s *ops.DeviceDiskWipeSpec) { s.InstallTarget = wipeUnlisted }, reason: ReasonDiskWipeTargetMismatch},
		"an install target behind a RAID volume":                {spec: func(s *ops.DeviceDiskWipeSpec) { s.InstallTarget = "S5XXNA0R666666" }, reason: ReasonDiskWipeTargetMismatch},
		"an install target two drives report":                   {spec: func(s *ops.DeviceDiskWipeSpec) { s.InstallTarget = "S5XXNA0R555555" }, reason: ReasonDiskWipeTargetMismatch},
		"an install target the last install did not write":      {objects: []client.Object{installed("new", wipeDiskB, ops.PhaseSucceeded, now.Add(-time.Hour))}, spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{wipeDiskA} }, reason: ReasonDiskWipeTargetMismatch},
		"a serial install newer than one by path":               {objects: []client.Object{byPath("path", ops.PhaseSucceeded, now.Add(-2*time.Hour)), installed("new", wipeDiskB, ops.PhaseSucceeded, now.Add(-time.Hour))}, spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{wipeDiskA} }, reason: ReasonDiskWipeTargetMismatch},
		"the newest install wins":                               {objects: []client.Object{installed("old", wipeTarget, ops.PhaseSucceeded, now.Add(-2*time.Hour)), installed("new", wipeDiskB, ops.PhaseSucceeded, now.Add(-time.Hour))}, spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{wipeDiskA} }, reason: ReasonDiskWipeTargetMismatch},
		"a failed install that named another target":            {objects: []client.Object{installed("old", wipeTarget, ops.PhaseSucceeded, now.Add(-2*time.Hour)), memberFailure("failed", wipeDiskB, now.Add(-time.Hour))}, spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{wipeDiskA} }, reason: ReasonDiskWipeTargetMismatch},
		"a disk the hardware record does not list":              {spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{wipeDiskA, wipeUnlisted} }, reason: ReasonDiskWipeDiskUnknown},
		"a disk behind a RAID volume":                           {spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{"S5XXNA0R666666"} }, reason: ReasonDiskWipeDiskUnknown},
		"no hardware record of drives":                          {device: unrecorded, reason: ReasonDiskWipeDiskUnknown},
		"the install target among the disks":                    {spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = append(s.Disks, wipeTarget) }, reason: ReasonDiskWipeInputs},
		"a kernel name":                                         {spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{"nvme1n1p2 "} }, reason: ReasonDiskWipeInputs},
		"another expected system UUID":                          {spec: func(s *ops.DeviceDiskWipeSpec) { s.ExpectedSystemUUID = uid(3) }, reason: ReasonSystemUUIDMismatch},
		"an earlier incarnation's install does not count first": {device: other, objects: []client.Object{installed("new", wipeDiskB, ops.PhaseSucceeded, now)}, spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{wipeDiskA, wipeUnlisted} }, reason: ReasonDiskWipeDiskUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			spec := base
			spec.Disks = append([]string(nil), base.Disks...)
			if test.spec != nil {
				test.spec(&spec)
			}
			target := device
			if test.device != nil {
				target = test.device
			}
			if refusal := check(t, spec, target, test.objects...); refusal == nil || refusal.Reason != test.reason {
				t.Fatalf("refusal = %+v, want %s", refusal, test.reason)
			}
		})
	}
}

func TestDiskWipeEvidence(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-wipe-001"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(1)}}}
	spec := diskWipeSpec(device)
	operation := &ops.DeviceDiskWipe{Spec: spec}
	kind := DeviceDiskWipeKind()
	now := time.Now().UTC().Truncate(time.Second)
	good := diskWipeEvidence(spec, now)
	canonical, err := kind.Evidence(operation, []byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if err := kind.ProvesSuccess(operation, canonical); err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []ops.BootRootOutcome{ops.BootRootRemoved, ops.BootRootAbsent, ops.BootRootKept} {
		withRoot := strings.Replace(good, `"powerAfter"`, `"bootRoot":"`+string(outcome)+`","powerAfter"`, 1)
		canonical, err := kind.Evidence(operation, []byte(withRoot))
		if err != nil || kind.ProvesSuccess(operation, canonical) != nil || !strings.Contains(string(canonical), `"bootRoot":"`+string(outcome)+`"`) {
			t.Fatalf("boot root %s: %v %s", outcome, err, canonical)
		}
	}
	kept := strings.Replace(good, `"powerAfter"`, `"bootRoot":"Kept","bootRootReason":"left for the install that follows","powerAfter"`, 1)
	if canonical, err := kind.Evidence(operation, []byte(kept)); err != nil || !strings.Contains(string(canonical), "left for the install that follows") {
		t.Fatalf("a kept root's reason: %v %s", err, canonical)
	}
	two := spec
	two.Disks = []string{wipeDiskA, wipeDiskB}
	canonical, err = kind.Evidence(&ops.DeviceDiskWipe{Spec: two}, []byte(partialWipeEvidence(two, now)))
	if err != nil {
		t.Fatalf("custody refuses a stopped wipe's evidence: %v", err)
	}
	if kind.ProvesSuccess(&ops.DeviceDiskWipe{Spec: two}, canonical) == nil {
		t.Fatal("a stopped wipe's evidence proves a success")
	}
	var booted ops.DiskWipeEvidence
	_ = json.Unmarshal([]byte(good), &booted)
	booted.Disks[0].BootEntry = "0003"
	data, _ := json.Marshal(booted)
	if canonical, err = kind.Evidence(operation, data); err != nil || kind.ProvesSuccess(operation, canonical) != nil {
		t.Fatalf("custody refuses a wipe that records the old boot entry: %v", err)
	}
	var old ops.DiskWipeEvidence
	if err := json.Unmarshal(canonical, &old); err != nil || old.Disks[0].FoundDropped != nil || old.Disks[0].RemovedDropped != nil {
		t.Fatalf("evidence with no dropped count reads as %+v (%v)", old.Disks, err)
	}
	if strings.Contains(good, "approv") {
		t.Fatalf("the evidence names an approval: %s", good)
	}
	for name, mutate := range map[string]func(*ops.DiskWipeEvidence){
		"another requester":         func(e *ops.DiskWipeEvidence) { e.Requester.Username = "carol@example.com" },
		"a disk the wipe names not": func(e *ops.DiskWipeEvidence) { e.Disks[0].Serial = wipeDiskB },
		"the install target":        func(e *ops.DiskWipeEvidence) { e.Disks[0].Serial = wipeTarget },
		"a kernel name as device":   func(e *ops.DiskWipeEvidence) { e.Disks[0].Device = "nvme1n1" },
		"steps out of order":        func(e *ops.DiskWipeEvidence) { e.Steps[0], e.Steps[1] = e.Steps[1], e.Steps[0] },
		"an unknown boot root":      func(e *ops.DiskWipeEvidence) { e.BootRoot = "Gone" },
		"a reason for a removed root": func(e *ops.DiskWipeEvidence) {
			e.BootRoot, e.BootRootReason = ops.BootRootRemoved, "left for the install that follows"
		},
		"a reason too long": func(e *ops.DiskWipeEvidence) {
			e.BootRoot, e.BootRootReason = ops.BootRootKept, strings.Repeat("a", maxBootRootReason+1)
		},
		"a negative dropped count": func(e *ops.DiskWipeEvidence) { e.Disks[0].FoundDropped = ptr.To[int32](-1) },
		"a boot entry not in hex":  func(e *ops.DiskWipeEvidence) { e.Disks[0].BootEntry = "Boot0003" },
	} {
		t.Run(name, func(t *testing.T) {
			var evidence ops.DiskWipeEvidence
			_ = json.Unmarshal([]byte(good), &evidence)
			mutate(&evidence)
			data, _ := json.Marshal(evidence)
			if _, err := kind.Evidence(operation, data); err == nil {
				t.Fatal("custody took the evidence")
			}
		})
	}
	if _, err := kind.Evidence(operation, []byte(strings.Replace(good, `"powerAfter"`, `"approver":{"username":"bob@example.com"},"powerAfter"`, 1))); err == nil {
		t.Fatal("custody took evidence that names an approver")
	}
	for name, mutate := range map[string]func(*ops.DiskWipeEvidence){
		"no disks":                    func(e *ops.DiskWipeEvidence) { e.Disks = nil },
		"the server left on":          func(e *ops.DiskWipeEvidence) { e.PowerAfter = "On" },
		"no steps":                    func(e *ops.DiskWipeEvidence) { e.Steps = nil },
		"completed before it started": func(e *ops.DiskWipeEvidence) { e.CompletedAt = &metav1.Time{Time: e.StartedAt.Add(-time.Second)} },
	} {
		t.Run(name, func(t *testing.T) {
			var evidence ops.DiskWipeEvidence
			_ = json.Unmarshal([]byte(good), &evidence)
			mutate(&evidence)
			data, _ := json.Marshal(evidence)
			canonical, err := kind.Evidence(operation, data)
			if err == nil {
				err = kind.ProvesSuccess(operation, canonical)
			}
			if err == nil {
				t.Fatal("the evidence proves the wipe")
			}
		})
	}
}

func TestTheWipeAndTheInstallCheckATargetAgainstTheSameDrives(t *testing.T) {
	const chassisOnly = "S5XXNA0R444444"
	mixed := &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{
		{ID: "Storage/1/Drives/0", SerialNumber: wipeTarget},
		{ID: "Storage/1/Drives/1", SerialNumber: "S5XXNA0R666666", InVolume: true},
		{ID: "Storage/1/Drives/2", SerialNumber: "S5XXNA0R555555"},
		{ID: "Storage/1/Drives/3", SerialNumber: "S5XXNA0R555555"},
	}}
	device := &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(1)}},
		Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{ID: "System-1", UUID: uid(1), Storage: mixed}}}}}}
	for _, serial := range []string{wipeTarget, chassisOnly, "S5XXNA0R666666", "S5XXNA0R555555"} {
		installs := checkTargetSerial(device, serial) == nil
		wipes := recordedDrive(mixed, serial) == ""
		if installs != wipes {
			t.Errorf("drive %s: the install admits it %t, the wipe %t", serial, installs, wipes)
		}
		if serial == chassisOnly && (installs || wipes) {
			t.Errorf("drive %s, which a BMC lists only under its Chassis while its Storage lists others, is admitted", serial)
		}
	}
}
