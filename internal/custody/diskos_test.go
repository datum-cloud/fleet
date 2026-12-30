package custody

import (
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestDiskAfter pins each transition of the boot disk record: what each
// outcome of each disk role makes of the record before it.
func TestDiskAfter(t *testing.T) {
	ended := metav1.NewTime(time.Date(2026, 3, 4, 5, 6, 7, 800, time.UTC))
	at := metav1.NewTime(ended.Truncate(time.Second))
	install := ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-a-install-0123456789ab"}
	wipe := ops.OperationReference{Kind: "DeviceWipe", Name: "alloc-a-wipe-1"}
	diskWipe := ops.OperationReference{Kind: "DeviceDiskWipe", Name: "node7-diskwipe-x1"}
	image := &ops.DiskImage{Name: "debian-12", DisplayName: "Debian 12", BuildDate: "2026-02-01"}
	installed := &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: image, InstalledAt: &at, Operation: &ops.FencedOperation{OperationReference: install, Fence: 3}, Since: &at}
	drives := &runtime.RawExtension{Raw: []byte(`{"policyDigest":"sha256:pinned","wipedDisks":["disk-0"],"drives":[{"name":"disk-0","serialNumber":"EXAMPLE-SN-1","capacityBytes":1024}]}`)}
	namesOnly := &runtime.RawExtension{Raw: []byte(`{"policyDigest":"sha256:pinned","wipedDisks":["disk-0"]}`)}

	outcome := func(result ops.OutcomeResult, effect ops.DiskEffect, proof ops.DiskProof) *ops.Outcome {
		return &ops.Outcome{Result: result, DiskEffect: effect, DiskProof: proof}
	}
	ending := func(reference ops.OperationReference, phase ops.Phase, out *ops.Outcome, evidence *runtime.RawExtension) ops.OperationResult {
		return ops.OperationResult{OperationReference: reference, Fence: 7, Phase: phase, FinishedAt: ended, Outcome: out, Evidence: evidence}
	}
	unknown := func(reference ops.OperationReference, reason ops.DiskOSReason) *ops.DiskOperatingSystem {
		return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: reason, Operation: &ops.FencedOperation{OperationReference: reference, Fence: 7}, Since: &at}
	}

	for name, tc := range map[string]struct {
		previous *ops.DiskOperatingSystem
		role     DiskRole
		result   ops.OperationResult
		image    *ops.DiskImage
		want     *ops.DiskOperatingSystem
	}{
		"an install that wrote the disk is Installed with its image": {
			role: DiskInstalls, result: ending(install, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofInstallerWritten), nil), image: image,
			want: &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: image, InstalledAt: &at, Operation: &ops.FencedOperation{OperationReference: install, Fence: 7}, Since: &at},
		},
		"an install over an earlier one replaces it": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofInstallerWritten), nil), image: &ops.DiskImage{Name: "talos-1"},
			want: &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "talos-1"}, InstalledAt: &at, Operation: &ops.FencedOperation{OperationReference: install, Fence: 7}, Since: &at},
		},
		"an install whose image cannot be read is Unknown": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofInstallerWritten), nil),
			want: unknown(install, ops.DiskOSImageNotRecorded),
		},
		"an install that may have written the disk is Unknown": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseFailed, outcome(ops.ResultUnknown, ops.DiskMayHaveChanged, ops.ProofNone), nil), image: image,
			want: unknown(install, ops.DiskOSInstallNotCompleted),
		},
		"an install that wrote the disk and then failed is Unknown": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseFailed, outcome(ops.ResultFailed, ops.DiskWritten, ops.ProofInstallerWritten), nil), image: image,
			want: unknown(install, ops.DiskOSInstallNotCompleted),
		},
		"an install whose end records no outcome is Unknown": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseFailed, nil, nil), image: image,
			want: unknown(install, ops.DiskOSInstallNotCompleted),
		},
		"an install that sent nothing keeps the record": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseFailed, outcome(ops.ResultRefused, ops.DiskNothingSent, ops.ProofNotAdmitted), nil), image: image,
			want: installed,
		},
		"an install proven not to write keeps the record": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseFailed, outcome(ops.ResultFailed, ops.DiskUnchanged, ops.ProofInstallerBeforeWrite), nil), image: image,
			want: installed,
		},
		"an install that sent nothing keeps no record absent": {
			role: DiskInstalls, result: ending(install, ops.PhaseCancelled, outcome(ops.ResultCancelled, ops.DiskNothingSent, ops.ProofNotDelivered), nil),
		},
		"a wipe that proved each drive erased is NotInstalled": {
			previous: installed, role: DiskErases, result: ending(wipe, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofErased), drives),
			want: &ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Operation: &ops.FencedOperation{OperationReference: wipe, Fence: 7}, Since: &at},
		},
		"a wipe that names its drives only by name is Unknown": {
			previous: installed, role: DiskErases, result: ending(wipe, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofErased), namesOnly),
			want: unknown(wipe, ops.DiskOSWipeNotProven),
		},
		"a wipe success with no evidence is Unknown": {
			previous: installed, role: DiskErases, result: ending(wipe, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofErased), nil),
			want: unknown(wipe, ops.DiskOSWipeNotProven),
		},
		"a wipe that may have changed the disk is Unknown": {
			previous: installed, role: DiskErases, result: ending(wipe, ops.PhaseFailed, outcome(ops.ResultFailed, ops.DiskMayHaveChanged, ops.ProofNone), drives),
			want: unknown(wipe, ops.DiskOSWipeNotCompleted),
		},
		"a wipe that never opened its window keeps the record": {
			previous: installed, role: DiskErases, result: ending(wipe, ops.PhaseFailed, outcome(ops.ResultFailed, ops.DiskUnchanged, ops.ProofBootWindowNeverOpened), nil),
			want: installed,
		},
		"a disk wipe that cleared other disks is Unknown, even on success": {
			previous: installed, role: DiskClearsOthers, result: ending(diskWipe, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofErased), nil),
			want: unknown(diskWipe, ops.DiskOSDisksWiped),
		},
		"a disk wipe that sent nothing keeps the record": {
			previous: installed, role: DiskClearsOthers, result: ending(diskWipe, ops.PhaseFailed, outcome(ops.ResultRefused, ops.DiskNothingSent, ops.ProofNotAdmitted), nil),
			want: installed,
		},
		"a kind with no disk role keeps the record": {
			previous: installed, result: ending(ops.OperationReference{Kind: "DevicePowerOperation", Name: "power-a"}, ops.PhaseFailed, nil, nil),
			want: installed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := DiskAfter(tc.previous, tc.role, tc.result, tc.image)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("record = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestEachKindThatWritesTheDiskNamesItsRole pins which built-in kinds change
// the boot disk record, and that a kind cannot record a disk effect without
// saying what it does to the boot disk.
func TestEachKindThatWritesTheDiskNamesItsRole(t *testing.T) {
	registry, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]DiskRole{"DeviceInstallation": DiskInstalls, "DeviceWipe": DiskErases, "DeviceDiskWipe": DiskClearsOthers}
	for _, kind := range registry.Kinds() {
		if kind.Disk != want[kind.GVK.Kind] {
			t.Errorf("%s: disk role %q, want %q", kind.GVK.Kind, kind.Disk, want[kind.GVK.Kind])
		}
	}
	for name, change := range map[string]func(*Kind){
		"a disk effect with no role": func(kind *Kind) { kind.Disk = "" },
		"a role with no disk effect": func(kind *Kind) { kind.Outcome = OutcomeBurnIn },
		"a role nobody knows":        func(kind *Kind) { kind.Disk = "Formats" },
	} {
		kind := DeviceInstallationKind()
		change(&kind)
		if err := NewRegistry().Register(kind); err == nil || !strings.Contains(err.Error(), "disk role") {
			t.Errorf("%s: register = %v", name, err)
		}
	}
}

// TestTheInstalledImageKeepsOnlyValidLabels reads the image from the
// install's spec and keeps the allocator's label and build date only when
// they are valid.
func TestTheInstalledImageKeepsOnlyValidLabels(t *testing.T) {
	installation := func(annotations map[string]string) *ops.DeviceInstallation {
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}
		operation.Spec.Image.Name = "debian-12"
		return operation
	}
	for name, tc := range map[string]struct {
		operation ops.Operation
		want      *ops.DiskImage
	}{
		"both recorded": {installation(map[string]string{ops.AnnotationImageDisplayName: "Debian 12", ops.AnnotationImageBuildDate: "2026-02-01"}),
			&ops.DiskImage{Name: "debian-12", DisplayName: "Debian 12", BuildDate: "2026-02-01"}},
		"none recorded":     {installation(nil), &ops.DiskImage{Name: "debian-12"}},
		"an invalid date":   {installation(map[string]string{ops.AnnotationImageBuildDate: "2026-02-30"}), &ops.DiskImage{Name: "debian-12"}},
		"a label too long":  {installation(map[string]string{ops.AnnotationImageDisplayName: strings.Repeat("x", 64)}), &ops.DiskImage{Name: "debian-12"}},
		"another kind":      {&ops.DeviceWipe{}, nil},
		"no operation read": {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			if got := installedImage(tc.operation); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("image = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestAnAdoptionReplacesOnlyAnUnprovenRecord pins that an adoption's claim
// keeps a record Fleet proved, and that undoing the claim puts back exactly
// what it replaced.
func TestAnAdoptionReplacesOnlyAnUnprovenRecord(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	claimed := at.Add(time.Hour)
	operation := &ops.FencedOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-a"}, Fence: 3}
	installed := &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Operation: operation, Since: &at}
	erased := &ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Operation: operation, Since: &at}
	unknown := &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSInstallNotCompleted, Operation: operation, Since: &at}
	for name, tc := range map[string]struct {
		previous *ops.DiskOperatingSystem
		adopted  bool
	}{
		"no record":        {nil, true},
		"an Unknown one":   {unknown, true},
		"an Installed one": {installed, false},
		"a proven wipe":    {erased, false},
	} {
		t.Run(name, func(t *testing.T) {
			record := diskAdopted(tc.previous, "alloc-a", claimed)
			if !tc.adopted {
				if record != tc.previous {
					t.Fatalf("a claim replaced the proven record %+v with %+v", tc.previous, record)
				}
				if back := diskUnadopted(record, "alloc-a"); back != tc.previous {
					t.Fatalf("undoing the claim changed the proven record to %+v", back)
				}
				return
			}
			if record.State != ops.DiskOSExistingSystem || record.Adoption == nil || record.Adoption.Allocation != "alloc-a" || !record.Since.Equal(&metav1.Time{Time: claimed}) {
				t.Fatalf("record = %+v", record)
			}
			if other := diskUnadopted(record, "alloc-b"); other != record {
				t.Fatalf("another allocation's undo changed the record to %+v", other)
			}
			if back := diskUnadopted(record, "alloc-a"); !reflect.DeepEqual(back, tc.previous) {
				t.Fatalf("undone = %+v, want %+v", back, tc.previous)
			}
		})
	}
}

// TestADriveReadElsewhereMakesTheRecordUnknown pins which reads of a drive
// in another server end the boot disk record, with or without a wipe proof.
func TestADriveReadElsewhereMakesTheRecordUnknown(t *testing.T) {
	since := metav1.NewTime(time.Date(2026, 3, 4, 5, 0, 0, 0, time.UTC))
	server := func(name, uuid string, read time.Time, serials ...string) inventory.Device {
		device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: "chassis-" + name, SystemUUID: uuid}}}
		system := inventory.ObservedSystem{UUID: uuid, Storage: &inventory.ObservedStorage{}}
		for _, serial := range serials {
			system.Storage.Drives = append(system.Storage.Drives, inventory.ObservedDrive{SerialNumber: serial})
		}
		device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: metav1.NewTime(read), Systems: []inventory.ObservedSystem{system}}}
		return device
	}
	adopted := ops.DeviceCustodySpec{Held: &ops.HeldServer{Allocation: "alloc-a", DriveSerials: []string{"sn-moved-1"}},
		OperatingSystem: &ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem, Since: &since, Adoption: &ops.DiskAdoption{Allocation: "alloc-a"}}}
	later, earlier := since.Add(time.Minute), since.Add(-time.Minute)
	for name, tc := range map[string]struct {
		spec    ops.DeviceCustodySpec
		devices []inventory.Device
		moved   bool
	}{
		"an adopted server's drive read in another server since": {adopted,
			[]inventory.Device{server("node7", uid(7), later), server("node8", uid(8), later, "SN-MOVED-1")}, true},
		"its own current drive read in another server since": {ops.DeviceCustodySpec{OperatingSystem: adopted.OperatingSystem},
			[]inventory.Device{server("node7", uid(7), later, "sn-own-1"), server("node8", uid(8), later, "sn-own-1")}, true},
		"a read before the record": {adopted,
			[]inventory.Device{server("node7", uid(7), later), server("node8", uid(8), earlier, "sn-moved-1")}, false},
		"another record of the same server": {adopted,
			[]inventory.Device{server("node7", uid(7), later), server("node7-again", uid(7), later, "sn-moved-1")}, false},
		"an Unknown record stays as it is": {ops.DeviceCustodySpec{Held: adopted.Held, OperatingSystem: &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSDisksWiped, Since: &since}},
			[]inventory.Device{server("node7", uid(7), later), server("node8", uid(8), later, "sn-moved-1")}, false},
		"no record": {ops.DeviceCustodySpec{Held: adopted.Held},
			[]inventory.Device{server("node7", uid(7), later), server("node8", uid(8), later, "sn-moved-1")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if moved := diskDrivesMoved(tc.devices, tc.spec, "node7"); moved != tc.moved {
				t.Fatalf("moved = %v, want %v", moved, tc.moved)
			}
		})
	}
}
