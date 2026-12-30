package custody

import (
	"reflect"
	"slices"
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
			want: &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: image, InstalledAt: &at, Operation: &ops.FencedOperation{OperationReference: install, Fence: 7}, Since: &at, DriveSerials: []string{"sn-read-1", "sn-read-2"}},
		},
		"an install over an earlier one replaces it": {
			previous: installed, role: DiskInstalls, result: ending(install, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofInstallerWritten), nil), image: &ops.DiskImage{Name: "talos-1"},
			want: &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "talos-1"}, InstalledAt: &at, Operation: &ops.FencedOperation{OperationReference: install, Fence: 7}, Since: &at, DriveSerials: []string{"sn-read-1", "sn-read-2"}},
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
			want: &ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Operation: &ops.FencedOperation{OperationReference: wipe, Fence: 7}, Since: &at, DriveSerials: []string{"example-sn-1"}},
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
			got := DiskAfter(tc.previous, tc.role, tc.result, tc.image, []string{"SN-Read-2", "sn-read-1"})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("record = %+v, want %+v", got, tc.want)
			}
		})
	}
	// An install with no clean read of the drives says so and lists none.
	got := DiskAfter(nil, DiskInstalls, ending(install, ops.PhaseSucceeded, outcome(ops.ResultSucceeded, ops.DiskWritten, ops.ProofInstallerWritten), nil), image, nil)
	if want := (&ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: image, InstalledAt: &at, Operation: &ops.FencedOperation{OperationReference: install, Fence: 7}, Since: &at, DrivesUnread: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("record without a read = %+v, want %+v", got, want)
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

// TestAnAdoptionReplacesAnyRecord pins that an adoption's claim records
// ExistingSystem over any record, and that undoing the claim puts back
// exactly the record it replaced.
func TestAnAdoptionReplacesAnyRecord(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	claimed := at.Add(time.Hour)
	operation := &ops.FencedOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-a"}, Fence: 3}
	installed := &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12", DisplayName: "Debian 12"}, InstalledAt: &at, Operation: operation, Since: &at, DriveSerials: []string{"sn-a"}}
	erased := &ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Operation: operation, Since: &at, DriveSerials: []string{"sn-a", "sn-b"}}
	unknown := &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSInstallNotCompleted, Operation: operation, Since: &at}
	for name, previous := range map[string]*ops.DiskOperatingSystem{"no record": nil, "an Unknown one": unknown, "an Installed one": installed, "a proven wipe": erased} {
		t.Run(name, func(t *testing.T) {
			record := diskAdopted(previous, "alloc-a", claimed, []string{"SN-C"})
			if record.State != ops.DiskOSExistingSystem || record.Adoption == nil || record.Adoption.Allocation != "alloc-a" || !record.Since.Equal(&metav1.Time{Time: claimed}) ||
				!reflect.DeepEqual(record.DriveSerials, []string{"sn-c"}) || record.Image != nil {
				t.Fatalf("record = %+v", record)
			}
			if other := diskUnadopted(record, "alloc-b"); other != record {
				t.Fatalf("another allocation's undo changed the record to %+v", other)
			}
			if back := diskUnadopted(record, "alloc-a"); !reflect.DeepEqual(back, previous) {
				t.Fatalf("undone = %+v, want %+v", back, previous)
			}
			// A second adoption over the first keeps what the first replaced.
			again := diskAdopted(record, "alloc-b", claimed, nil)
			if back := diskUnadopted(again, "alloc-b"); !reflect.DeepEqual(back, previous) {
				t.Fatalf("undoing the second adoption = %+v, want %+v", back, previous)
			}
		})
	}
	// An adoption with no clean read of the drives says so, and its undo
	// puts back a record made the same way.
	unread := &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Operation: operation, Since: &at, DrivesUnread: true}
	record := diskAdopted(unread, "alloc-a", claimed, nil)
	if !record.DrivesUnread || record.DriveSerials != nil {
		t.Fatalf("adoption without a read = %+v", record)
	}
	if back := diskUnadopted(record, "alloc-a"); !reflect.DeepEqual(back, unread) {
		t.Fatalf("undone = %+v, want %+v", back, unread)
	}
	// A replaced record stored before it kept its state was an Unknown one.
	stored := &ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem, Since: &at, Adoption: &ops.DiskAdoption{Allocation: "alloc-a", Replaced: &ops.DiskReplaced{Reason: ops.DiskOSDisksWiped, Since: &at}}}
	if back := diskUnadopted(stored, "alloc-a"); !reflect.DeepEqual(back, &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSDisksWiped, Since: &at}) {
		t.Fatalf("undoing a stored adoption = %+v", back)
	}
}

// TestOnlyItsDrivesEndTheDiskRecord pins which discovery reads end a boot disk
// record: a drive it was made on read in another server, or a read of the
// server itself that lists other drives.
func TestOnlyItsDrivesEndTheDiskRecord(t *testing.T) {
	since := metav1.NewTime(time.Date(2026, 3, 4, 5, 0, 0, 0, time.UTC))
	server := func(name, uuid string, read time.Time, serials ...string) inventory.Device {
		device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: "chassis-" + name, SystemUUID: uuid}}}
		system := inventory.ObservedSystem{UUID: uuid, Storage: &inventory.ObservedStorage{}}
		for _, serial := range serials {
			drive := inventory.ObservedDrive{SerialNumber: serial, CapacityBytes: 1 << 40}
			if serial == virtualMediaDrive {
				drive = inventory.ObservedDrive{Protocol: "USB", Model: "Virtual HDisk Device", CapacityBytes: 1 << 20}
			}
			system.Storage.Drives = append(system.Storage.Drives, drive)
		}
		device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: metav1.NewTime(read), Systems: []inventory.ObservedSystem{system}}}
		return device
	}
	record := func(state ops.DiskOSState, serials ...string) ops.DeviceCustodySpec {
		os := &ops.DiskOperatingSystem{State: state, Since: &since, DriveSerials: serials}
		if state == ops.DiskOSExistingSystem {
			os.Adoption = &ops.DiskAdoption{Allocation: "alloc-a"}
		}
		if state == ops.DiskOSUnknown {
			os.Reason = ops.DiskOSDisksWiped
		}
		return ops.DeviceCustodySpec{OperatingSystem: os}
	}
	later, earlier := since.Add(time.Minute), since.Add(-time.Minute)
	// The claim mark and a wipe proof name a drive replaced before the
	// record; the record names the drive the server has now.
	replaced := record(ops.DiskOSInstalled, "sn-now-1")
	replaced.Held = &ops.HeldServer{Allocation: "alloc-a", DriveSerials: []string{"sn-old-1"}}
	replaced.WipeProof = &ops.WipeProof{Wipe: "alloc-a-wipe-1", Fence: 1, Began: metav1.NewTime(earlier), DriveSerials: []string{"sn-old-1"}}
	for name, tc := range map[string]struct {
		spec    ops.DeviceCustodySpec
		devices []inventory.Device
		want    ops.DiskOSReason
	}{
		"a drive the record was made on read in another server since": {record(ops.DiskOSExistingSystem, "sn-moved-1"),
			[]inventory.Device{server("node7", uid(7), earlier, "sn-moved-1"), server("node8", uid(8), later, "SN-MOVED-1")}, ops.DiskOSDriveMoved},
		"a drive replaced before the record, read in another server later": {replaced,
			[]inventory.Device{server("node7", uid(7), later, "sn-now-1"), server("node8", uid(8), later, "sn-old-1")}, ""},
		"a foreign drive swapped into the server": {record(ops.DiskOSNotInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later, "sn-now-1", "sn-foreign-1")}, ops.DiskOSDrivesChanged},
		"a drive taken out of the server": {record(ops.DiskOSInstalled, "sn-now-1", "sn-now-2"),
			[]inventory.Device{server("node7", uid(7), later, "SN-NOW-2")}, ops.DiskOSDrivesChanged},
		"a record from before drives were kept, read with drives": {record(ops.DiskOSInstalled),
			[]inventory.Device{server("node7", uid(7), later, "sn-now-1")}, ops.DiskOSDrivesChanged},
		"a record made without a read, read with drives": {unread(record(ops.DiskOSInstalled)),
			[]inventory.Device{server("node7", uid(7), later, "sn-now-1")}, ""},
		"a read that lists no drives": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later)}, ""},
		"a read with a blank serial": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later, " ")}, ""},
		"a read with a placeholder serial": {record(ops.DiskOSNotInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later, "To Be Filled By O.E.M.")}, ""},
		"virtual media without a serial is not a drive": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later, "sn-now-1", virtualMediaDrive)}, ""},
		"a foreign drive read beside virtual media": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later, "sn-foreign-1", virtualMediaDrive)}, ops.DiskOSDrivesChanged},
		"a drive read in another server beside a blank serial": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), earlier, "sn-now-1"), server("node8", uid(8), later, "sn-now-1", "")}, ops.DiskOSDriveMoved},
		"the same drives read again": {record(ops.DiskOSInstalled, "sn-now-1", "sn-now-2"),
			[]inventory.Device{server("node7", uid(7), later, "SN-NOW-2", "sn-now-1")}, ""},
		"another set read before the record": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), earlier, "sn-other-1"), server("node8", uid(8), earlier, "sn-now-1")}, ""},
		"another record of the same server": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), earlier, "sn-now-1"), server("node7-again", uid(7), later, "sn-now-1")}, ""},
		"an Unknown record stays as it is": {record(ops.DiskOSUnknown, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later, "sn-foreign-1"), server("node8", uid(8), later, "sn-now-1")}, ""},
		"no record": {ops.DeviceCustodySpec{},
			[]inventory.Device{server("node7", uid(7), later, "sn-foreign-1")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := diskDrivesChanged(tc.devices, tc.spec, "node7"); got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
	// A record made without a clean read takes the drives of the first
	// clean read after it, and no other.
	for name, tc := range map[string]struct {
		spec    ops.DeviceCustodySpec
		devices []inventory.Device
		want    []string
	}{
		"a clean read after the record": {unread(record(ops.DiskOSExistingSystem)),
			[]inventory.Device{server("node7", uid(7), later, "SN-NOW-2", "sn-now-1", virtualMediaDrive)}, []string{"sn-now-1", "sn-now-2"}},
		"a read before the record": {unread(record(ops.DiskOSInstalled)),
			[]inventory.Device{server("node7", uid(7), earlier, "sn-now-1")}, nil},
		"a read with a blank serial": {unread(record(ops.DiskOSInstalled)),
			[]inventory.Device{server("node7", uid(7), later, "sn-now-1", "")}, nil},
		"a read that lists no drives": {unread(record(ops.DiskOSInstalled)),
			[]inventory.Device{server("node7", uid(7), later, virtualMediaDrive)}, nil},
		"a record made on its drives": {record(ops.DiskOSInstalled, "sn-now-1"),
			[]inventory.Device{server("node7", uid(7), later, "sn-now-1")}, nil},
	} {
		t.Run("stamp/"+name, func(t *testing.T) {
			if got := diskDrivesRead(tc.devices, tc.spec, "node7"); !slices.Equal(got, tc.want) {
				t.Fatalf("drives = %v, want %v", got, tc.want)
			}
		})
	}
}

// virtualMediaDrive stands for the BMC's virtual media device in a read.
const virtualMediaDrive = "\x00virtual-media"

func unread(spec ops.DeviceCustodySpec) ops.DeviceCustodySpec {
	spec.OperatingSystem.DrivesUnread = true
	return spec
}
