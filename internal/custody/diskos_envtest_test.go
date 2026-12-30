package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

const installedEvidence = `{"steps":[{"name":"Installer","completedAt":"2026-01-02T03:04:05Z"}]}`

// labelledInstallation is an allocation's installation that carries the
// image label and build date the allocator records.
func (e *env) labelledInstallation(device *inventory.Device, allocation, request, image string) *ops.DeviceInstallation {
	e.t.Helper()
	operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(allocation, request), Namespace: "default",
		Labels:      map[string]string{ops.LabelInstallationUID: request},
		Annotations: map[string]string{ops.AnnotationImageDisplayName: "Example OS " + image, ops.AnnotationImageBuildDate: "2026-02-01", ops.AnnotationPredecessor: e.predecessor(allocation)},
	}, Spec: ops.DeviceInstallationSpec{
		OperationEnvelope: envelope(device, providerUser, allocated(allocation)),
		Image:             ops.ImageInput{Name: image, Digest: imageDigest}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
	}}
	e.create(operation)
	return operation
}

// predecessor is the installation the allocation's next one names, as the
// Installation controller records it.
func (e *env) predecessor(allocation string) string {
	e.t.Helper()
	var list ops.DeviceInstallationList
	if err := e.admin.List(e.ctx, &list, client.InNamespace("default")); err != nil {
		e.t.Fatal(err)
	}
	return PredecessorOf(LastRun(list.Items, allocation))
}

// sameDiskRecord compares records as stored, whatever time zone a time was
// read back in.
func sameDiskRecord(a, b *ops.DiskOperatingSystem) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

// setDrives records a discovery of the Device at read that lists drives
// with the given serial numbers.
func (e *env) setDrives(device *inventory.Device, read time.Time, serials ...string) {
	e.t.Helper()
	current := e.read(device.Name)
	observed := current.Status.Discovery.Inventory
	observed.ObservedAt = metav1.NewTime(read)
	storage := &observed.Systems[0].Storage
	*storage = harnessStorage(device)
	template := (*storage).Drives[0]
	(*storage).Drives = nil
	for index, serial := range serials {
		drive := template
		drive.ID, drive.SerialNumber = fmt.Sprintf("Storage/1/Drives/%d", index), serial
		(*storage).Drives = append((*storage).Drives, drive)
	}
	if err := e.admin.Status().Update(e.ctx, current); err != nil {
		e.t.Fatal(err)
	}
}

// voidMoved runs the moved-drive pass of the custody loop over every
// Device and custody.
func (e *env) voidMoved() {
	e.t.Helper()
	var devices inventory.DeviceList
	var custodies ops.DeviceCustodyList
	if err := e.admin.List(e.ctx, &devices, client.InNamespace("default")); err != nil {
		e.t.Fatal(err)
	}
	if err := e.admin.List(e.ctx, &custodies, client.InNamespace("default")); err != nil {
		e.t.Fatal(err)
	}
	if err := e.coord.VoidMovedProofs(e.ctx, devices.Items, custodies.Items); err != nil {
		e.t.Fatal(err)
	}
}

// disk is custody's boot disk record now.
func (e *env) disk(name string) *ops.DiskOperatingSystem {
	e.t.Helper()
	return e.custody(name).Spec.OperatingSystem
}

// erasedEvidence is a release wipe's success that proves each planned drive
// by serial number.
func erasedEvidence(t *testing.T, wipe *ops.DeviceWipe) string {
	t.Helper()
	evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: metav1.Now()}}, PolicyDigest: wipe.Spec.Policy.Digest}
	for _, drive := range wipe.Spec.Drives {
		evidence.WipedDisks = append(evidence.WipedDisks, drive.Name)
		evidence.Drives = append(evidence.Drives, erasedDrive(drive))
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestTheCoordinatorRecordsTheBootDisk runs operations through custody
// against a real API server and checks the boot disk record custody keeps:
// each transition, the order custody gives them, and that a retry, a new
// coordinator or a racing one changes nothing.
func TestTheCoordinatorRecordsTheBootDisk(t *testing.T) {
	e := startEnv(t)
	n := 2600
	fresh := func(e *env) *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-disk-%04d", n), uid(n), fmt.Sprintf("%064x", n))
	}
	claimed := func(e *env) (*inventory.Device, string) {
		device := fresh(e)
		allocation := "alloc-disk-" + device.Name
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			e.t.Fatal(err)
		}
		return device, allocation
	}
	install := func(e *env, device *inventory.Device, allocation, request, image string) *ops.DeviceInstallation {
		e.t.Helper()
		operation := e.labelledInstallation(device, allocation, request, image)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		return operation
	}
	succeed := func(e *env, device *inventory.Device, operation *ops.DeviceInstallation) {
		e.t.Helper()
		if err := e.result(device.Name, ops.PhaseSucceeded, installedEvidence); err != nil {
			e.t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseSucceeded, "")
	}

	t.Run("a record from before it existed reads absent", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		if record := e.disk(device.Name); record != nil {
			t.Fatalf("new custody records %+v", record)
		}
	})

	t.Run("an install that succeeds records its image, and a retry or a new coordinator changes nothing", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		operation := install(e, device, allocation, "request-a", "debian-12")
		active := e.custody(device.Name).Spec.ActiveOperation
		succeed(e, device, operation)
		record := e.disk(device.Name)
		last := e.custody(device.Name).Spec.LastResult
		want := &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12", DisplayName: "Example OS debian-12", BuildDate: "2026-02-01"},
			InstalledAt: &last.FinishedAt, Operation: &ops.FencedOperation{OperationReference: active.OperationReference, Fence: active.Fence}, Since: &last.FinishedAt,
			DriveSerials: []string{strings.ToLower(harnessStorage(device).Drives[0].SerialNumber)}}
		if !reflect.DeepEqual(record, want) {
			t.Fatalf("record = %+v, want %+v", record, want)
		}

		// The site repeats its result after a lost answer, and a new
		// coordinator reconciles: custody is not written again.
		version := e.custody(device.Name).ResourceVersion
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded, Evidence: []byte(installedEvidence)}); err != nil {
			t.Fatal(err)
		}
		e.coord = e.coordinator(e.admin)
		e.settle(device.Name)
		if after := e.custody(device.Name); after.ResourceVersion != version || !reflect.DeepEqual(after.Spec.OperatingSystem, want) {
			t.Fatalf("custody changed to %+v at %s, was %s", after.Spec.OperatingSystem, after.ResourceVersion, version)
		}
	})

	t.Run("a later install that may have written the disk makes it Unknown, and the next success makes it known", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		second := install(e, device, allocation, "request-b", "talos-1")
		failed := e.custody(device.Name).Spec.ActiveOperation
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: failed.OperationReference, Fence: failed.Fence, Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Cause: ops.CauseConnectionLost}); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(second, ops.PhaseFailed, ReasonStepFailed)
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSUnknown || record.Reason != ops.DiskOSInstallNotCompleted || record.Image != nil ||
			record.Operation == nil || record.Operation.Name != second.Name || record.Operation.Fence != failed.Fence {
			t.Fatalf("record = %+v", record)
		}
		third := install(e, device, allocation, "request-c", "talos-2")
		succeed(e, device, third)
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSInstalled || record.Image.Name != "talos-2" || record.Operation.Name != third.Name {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("an install proven not to have written the disk keeps the record", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		before := e.disk(device.Name)
		install(e, device, allocation, "request-b", "talos-1")
		active := e.custody(device.Name).Spec.ActiveOperation
		evidence := []byte(`{"installer":{},"window":{"opened":true,"closed":true}}`)
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Cause: ops.CauseInstallerNotStarted, Evidence: evidence}); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if last := e.custody(device.Name).Spec.LastResult; last.Outcome == nil || last.Outcome.DiskEffect != ops.DiskUnchanged {
			t.Fatalf("outcome = %+v", last.Outcome)
		}
		if record := e.disk(device.Name); !reflect.DeepEqual(record, before) {
			t.Fatalf("record = %+v, want %+v", record, before)
		}
	})

	t.Run("a refused install sends nothing and keeps the record", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		before := e.disk(device.Name)
		refused := e.labelledInstallation(device, "alloc-someone-else", "request-x", "talos-1")
		e.settle(device.Name)
		if status := e.status(refused); status.Outcome == nil || status.Outcome.Result != ops.ResultRefused {
			t.Fatalf("status = %+v", status)
		}
		if record := e.disk(device.Name); !reflect.DeepEqual(record, before) {
			t.Fatalf("record = %+v, want %+v", record, before)
		}
	})

	t.Run("an install that passes its deadline makes it Unknown", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		install(e, device, allocation, "request-b", "talos-1")
		e.clock.Advance(InstallationDeadline + time.Hour)
		e.settle(device.Name)
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSUnknown || record.Reason != ops.DiskOSInstallNotCompleted {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("a stale result from an earlier fence changes nothing", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		install(e, device, allocation, "request-a", "debian-12")
		active := e.custody(device.Name).Spec.ActiveOperation
		stale := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence - 1, Phase: ops.PhaseSucceeded, Evidence: []byte(installedEvidence)}
		if err := e.coord.AcceptResult(e.ctx, stale); err != ErrStaleFence {
			t.Fatalf("stale result = %v", err)
		}
		if record := e.disk(device.Name); record != nil {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("a running install keeps the record until it ends", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		before := e.disk(device.Name)
		install(e, device, allocation, "request-b", "talos-1")
		if err := e.result(device.Name, ops.PhaseDispatched, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if state := e.custody(device.Name).Spec; state.ActiveOperation == nil || !reflect.DeepEqual(state.OperatingSystem, before) {
			t.Fatalf("custody = %+v", state)
		}
	})

	t.Run("a release wipe that proves each drive makes it NotInstalled, and one that fails makes it Unknown", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		if err := e.coord.BeginRelease(e.ctx, device.Name, allocation); err != nil {
			t.Fatal(err)
		}
		first := e.wipe(device, allocation, 1)
		e.settle(device.Name)
		e.requirePhase(first, ops.PhaseAdmitted, "")
		if err := e.result(device.Name, ops.PhaseFailed, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSUnknown || record.Reason != ops.DiskOSWipeNotCompleted || record.Operation.Name != first.Name {
			t.Fatalf("record after a failed wipe = %+v", record)
		}
		second := e.wipe(device, allocation, 2)
		e.settle(device.Name)
		e.requirePhase(second, ops.PhaseAdmitted, "")
		if err := e.result(device.Name, ops.PhaseSucceeded, erasedEvidence(t, second)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(second, ops.PhaseSucceeded, "")
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSNotInstalled || record.Image != nil || record.Operation.Name != second.Name {
			t.Fatalf("record after a proven wipe = %+v", record)
		}
	})

	t.Run("a staff disk wipe that clears other disks makes it Unknown", func(t *testing.T) {
		e := e.sub(t)
		n++
		device := e.wipeDevice(fmt.Sprintf("server-disk-%04d", n), uid(n), fmt.Sprintf("%064x", n))
		spec := diskWipeSpec(device)
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		if err := e.result(device.Name, ops.PhaseSucceeded, diskWipeEvidence(spec, e.clock.Now())); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseSucceeded, "")
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSUnknown || record.Reason != ops.DiskOSDisksWiped || record.Operation.Name != operation.Name {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("an adoption's claim records the existing system, and an install replaces it", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		allocation := "alloc-adopted-" + device.Name
		if err := e.coord.ClaimAdopted(e.ctx, device.Name, device.UID, allocation); err != nil {
			t.Fatal(err)
		}
		record := e.disk(device.Name)
		if record == nil || record.State != ops.DiskOSExistingSystem || record.Operation != nil || record.Since == nil {
			t.Fatalf("record = %+v", record)
		}
		// A retry of the claim writes nothing.
		version := e.custody(device.Name).ResourceVersion
		if err := e.coord.ClaimAdopted(e.ctx, device.Name, device.UID, allocation); err != nil {
			t.Fatal(err)
		}
		if after := e.custody(device.Name).ResourceVersion; after != version {
			t.Fatalf("a repeated claim wrote custody: %s, was %s", after, version)
		}
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSInstalled {
			t.Fatalf("record = %+v", record)
		}
	})

	setRecord := func(e *env, name string, record *ops.DiskOperatingSystem) {
		e.t.Helper()
		state := e.custody(name)
		state.Spec.OperatingSystem = record
		if err := e.admin.Update(e.ctx, state); err != nil {
			e.t.Fatal(err)
		}
	}
	proven := func(e *env) *ops.DiskOperatingSystem {
		at := metav1.NewTime(e.clock.Now().Add(-time.Hour))
		return &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at,
			Operation: &ops.FencedOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-a"}, Fence: 1}, Since: &at}
	}

	t.Run("an adoption's claim replaces a record Fleet proved", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		setRecord(e, device.Name, proven(e))
		if err := e.coord.ClaimAdopted(e.ctx, device.Name, device.UID, "alloc-adopted-"+device.Name); err != nil {
			t.Fatal(err)
		}
		record := e.disk(device.Name)
		if record == nil || record.State != ops.DiskOSExistingSystem || record.Image != nil || record.Adoption == nil || record.Adoption.Replaced == nil || record.Adoption.Replaced.State != ops.DiskOSInstalled ||
			!reflect.DeepEqual(record.DriveSerials, []string{strings.ToLower(harnessStorage(device).Drives[0].SerialNumber)}) {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("undoing an adoption's claim puts back the record it replaced", func(t *testing.T) {
		for name, before := range map[string]func(*env) *ops.DiskOperatingSystem{
			"none":             func(*env) *ops.DiskOperatingSystem { return nil },
			"an Installed one": proven,
			"an Unknown one": func(e *env) *ops.DiskOperatingSystem {
				at := metav1.NewTime(e.clock.Now().Add(-time.Hour))
				return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSInstallNotCompleted, Since: &at,
					Operation: &ops.FencedOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-b"}, Fence: 2}}
			},
		} {
			t.Run(name, func(t *testing.T) {
				e := e.sub(t)
				device := fresh(e)
				want := before(e)
				if want != nil {
					setRecord(e, device.Name, want)
				}
				allocation := "alloc-undone-" + device.Name
				if err := e.coord.ClaimAdopted(e.ctx, device.Name, device.UID, allocation); err != nil {
					t.Fatal(err)
				}
				if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSExistingSystem {
					t.Fatalf("record after the claim = %+v", record)
				}
				// No allocation of that name exists, so the claim is over.
				if err := e.coord.Unclaim(e.ctx, device.Name, allocation); err != nil {
					t.Fatal(err)
				}
				state := e.custody(device.Name).Spec
				if state.Holder.Type != ops.HolderNone || !sameDiskRecord(state.OperatingSystem, want) {
					t.Fatalf("after undoing the claim: holder %s, record %+v, want %+v", state.Holder.Type, state.OperatingSystem, want)
				}
			})
		}
	})

	t.Run("an adopted server's drive read in another server makes it Unknown", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		if err := e.coord.ClaimAdopted(e.ctx, device.Name, device.UID, "alloc-moved-"+device.Name); err != nil {
			t.Fatal(err)
		}
		if state := e.custody(device.Name).Spec; state.WipeProof != nil || state.Held == nil {
			t.Fatalf("custody = %+v, want a claim mark and no wipe proof", state)
		}
		other := fresh(e)
		e.discover(other, fmt.Sprintf("%064x", n), e.clock.Now().Add(time.Minute))
		other = e.read(other.Name)
		storage := other.Status.Discovery.Inventory.Systems[0].Storage
		storage.Drives = append(storage.Drives, harnessStorage(device).Drives[0])
		storage.Drives[1].ID = "Storage/1/Drives/1"
		if err := e.admin.Status().Update(e.ctx, other); err != nil {
			t.Fatal(err)
		}
		var devices inventory.DeviceList
		var custodies ops.DeviceCustodyList
		if err := e.admin.List(e.ctx, &devices, client.InNamespace("default")); err != nil {
			t.Fatal(err)
		}
		if err := e.admin.List(e.ctx, &custodies, client.InNamespace("default")); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.VoidMovedProofs(e.ctx, devices.Items, custodies.Items); err != nil {
			t.Fatal(err)
		}
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSUnknown || record.Reason != ops.DiskOSDriveMoved {
			t.Fatalf("record = %+v", record)
		}
		if record := e.disk(other.Name); record != nil {
			t.Fatalf("the other server's record = %+v", record)
		}
	})

	t.Run("a drive replaced before an install, read in another server later, keeps the record", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		old := harnessStorage(device).Drives[0].SerialNumber
		if held := e.custody(device.Name).Spec.Held; held == nil || !slices.Contains(held.DriveSerials, strings.ToLower(old)) {
			t.Fatalf("claim mark = %+v, want the first drive", held)
		}
		// Staff replace the drive, and discovery reads the new one.
		e.setDrives(device, e.clock.Now(), "EXAMPLE-NEW-"+device.Name)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		want := e.disk(device.Name)
		if want == nil || want.State != ops.DiskOSInstalled || !reflect.DeepEqual(want.DriveSerials, []string{strings.ToLower("EXAMPLE-NEW-" + device.Name)}) {
			t.Fatalf("record = %+v", want)
		}
		other := fresh(e)
		e.setDrives(other, e.clock.Now().Add(time.Minute), harnessStorage(other).Drives[0].SerialNumber, old)
		e.voidMoved()
		if record := e.disk(device.Name); !sameDiskRecord(record, want) {
			t.Fatalf("record = %+v, want %+v", record, want)
		}
	})

	t.Run("a foreign drive swapped into the server makes it Unknown", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		e.voidMoved()
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSInstalled {
			t.Fatalf("record before the swap = %+v", record)
		}
		e.setDrives(device, e.clock.Now().Add(time.Minute), harnessStorage(device).Drives[0].SerialNumber, "EXAMPLE-FOREIGN-1")
		e.voidMoved()
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSUnknown || record.Reason != ops.DiskOSDrivesChanged {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("an install with no read of the drives keeps its record at the next read, and takes those drives", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		// Discovery's last read lists no drive.
		e.setDrives(device, e.clock.Now())
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		record := e.disk(device.Name)
		if record == nil || record.State != ops.DiskOSInstalled || !record.DrivesUnread || record.DriveSerials != nil {
			t.Fatalf("record = %+v", record)
		}
		serial := harnessStorage(device).Drives[0].SerialNumber
		e.setDrives(device, e.clock.Now().Add(time.Minute), serial)
		e.voidMoved()
		want := *record
		want.DriveSerials, want.DrivesUnread = []string{strings.ToLower(serial)}, false
		if got := e.disk(device.Name); !sameDiskRecord(got, &want) {
			t.Fatalf("record = %+v, want %+v", got, &want)
		}
		// The drives it took now end it as any record's do.
		e.setDrives(device, e.clock.Now().Add(2*time.Minute), serial, "EXAMPLE-FOREIGN-2")
		e.voidMoved()
		if got := e.disk(device.Name); got == nil || got.State != ops.DiskOSUnknown || got.Reason != ops.DiskOSDrivesChanged {
			t.Fatalf("record = %+v", got)
		}
	})

	t.Run("an adoption with no read of the drives keeps its record at the next read", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.setDrives(device, e.clock.Now(), "Not Specified")
		if err := e.coord.ClaimAdopted(e.ctx, device.Name, device.UID, "alloc-adopted-"+device.Name); err != nil {
			t.Fatal(err)
		}
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSExistingSystem || !record.DrivesUnread || record.DriveSerials != nil {
			t.Fatalf("record = %+v", record)
		}
		e.setDrives(device, e.clock.Now().Add(time.Minute), "EXAMPLE-ADOPTED-1")
		e.voidMoved()
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSExistingSystem || record.DrivesUnread || !reflect.DeepEqual(record.DriveSerials, []string{"example-adopted-1"}) {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("a read with no drives or a placeholder serial keeps a proven record", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		want := e.disk(device.Name)
		serial := harnessStorage(device).Drives[0].SerialNumber
		for index, serials := range [][]string{{}, {serial, "Not Specified"}, {serial, "0"}} {
			e.setDrives(device, e.clock.Now().Add(time.Duration(index+1)*time.Minute), serials...)
			e.voidMoved()
			if record := e.disk(device.Name); !sameDiskRecord(record, want) {
				t.Fatalf("after a read of %q: record = %+v, want %+v", serials, record, want)
			}
		}
	})

	t.Run("only a result of a kind that writes the disk reads the Device", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		base, err := client.NewWithWatch(e.config, client.Options{Scheme: e.scheme})
		if err != nil {
			t.Fatal(err)
		}
		failing := e.coordinator(interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, ok := object.(*inventory.Device); ok {
				return errors.New("device read refused")
			}
			return api.Get(ctx, key, object, options...)
		}}))
		operation := e.staffOp(device, "power")
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		active := e.custody(device.Name).Spec.ActiveOperation
		if err := failing.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded}); err != nil {
			t.Fatalf("a result of a kind with no disk role read the Device: %v", err)
		}
		if last := e.custody(device.Name).Spec.LastResult; last == nil || last.Name != operation.Name || last.Phase != ops.PhaseSucceeded {
			t.Fatalf("last result = %+v", last)
		}
		claimedDevice, allocation := claimed(e)
		install(e, claimedDevice, allocation, "request-a", "debian-12")
		active = e.custody(claimedDevice.Name).Spec.ActiveOperation
		if err := failing.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: claimedDevice.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded, Evidence: []byte(installedEvidence)}); err == nil || !strings.Contains(err.Error(), "device read refused") {
			t.Fatalf("an install's success = %v, want the Device read", err)
		}
	})

	t.Run("an install withdrawn before delivery keeps the record", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		succeed(e, device, install(e, device, allocation, "request-a", "debian-12"))
		before := e.disk(device.Name)
		withdrawn := install(e, device, allocation, "request-b", "talos-1")
		// Its status ends before the admission was copied to it, so
		// nothing was delivered.
		finished := metav1.NewTime(e.clock.Now())
		withdrawn.Status = ops.OperationStatus{Admission: withdrawn.Status.Admission, Phase: ops.PhaseFailed, Reason: ReasonHolderMismatch, FinishedAt: &finished}
		if err := e.admin.Status().Update(e.ctx, withdrawn); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		state := e.custody(device.Name).Spec
		if state.ActiveOperation != nil || state.LastResult == nil || state.LastResult.Name != withdrawn.Name || state.LastResult.Reason != ReasonWithdrawn ||
			state.LastResult.Outcome == nil || state.LastResult.Outcome.DiskEffect != ops.DiskNothingSent {
			t.Fatalf("custody = %+v, last %+v", state, state.LastResult)
		}
		if !reflect.DeepEqual(state.OperatingSystem, before) {
			t.Fatalf("record = %+v, want %+v", state.OperatingSystem, before)
		}
	})

	t.Run("a plain claim leaves the record", func(t *testing.T) {
		e := e.sub(t)
		device, _ := claimed(e)
		if record := e.disk(device.Name); record != nil {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("custody that follows a recreated Device makes it Unknown", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		at := metav1.NewTime(e.clock.Now())
		state := e.custody(device.Name)
		state.Spec.OperatingSystem = &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at,
			Operation: &ops.FencedOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-a"}, Fence: 1}, Since: &at}
		if err := e.admin.Update(e.ctx, state); err != nil {
			t.Fatal(err)
		}
		if err := e.admin.Delete(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.device(device.Name, device.Spec.Identity.SystemUUID, fmt.Sprintf("%064x", n))
		e.settle(device.Name)
		if record := e.disk(device.Name); record == nil || record.State != ops.DiskOSUnknown || record.Reason != ops.DiskOSDeviceRecreated || record.Operation != nil {
			t.Fatalf("record = %+v", record)
		}
	})

	t.Run("two coordinators racing on one result record it once", func(t *testing.T) {
		e := e.sub(t)
		device, allocation := claimed(e)
		install(e, device, allocation, "request-a", "debian-12")
		active := e.custody(device.Name).Spec.ActiveOperation
		result := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded, Evidence: []byte(installedEvidence)}
		var wait sync.WaitGroup
		errs := make([]error, 4)
		for index := range errs {
			wait.Add(1)
			go func() {
				defer wait.Done()
				errs[index] = e.coordinator(e.admin).AcceptResult(e.ctx, result)
			}()
		}
		wait.Wait()
		for _, err := range errs {
			if err != nil && err != ErrStaleFence {
				t.Fatal(err)
			}
		}
		e.settle(device.Name)
		state := e.custody(device.Name).Spec
		if record := state.OperatingSystem; record == nil || record.State != ops.DiskOSInstalled || record.Operation.Fence != active.Fence || !record.Since.Equal(&state.LastResult.FinishedAt) {
			t.Fatalf("record = %+v, last result %+v", record, state.LastResult)
		}
	})

	t.Run("the schema refuses a record that contradicts itself", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
		operation := &ops.FencedOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-a"}, Fence: 1}
		adopted := func(replaced *ops.DiskReplaced) *ops.DiskOperatingSystem {
			return &ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem, Since: &at, Adoption: &ops.DiskAdoption{Allocation: "alloc-a", Replaced: replaced}}
		}
		for name, tc := range map[string]struct {
			record *ops.DiskOperatingSystem
			refuse string
		}{
			"Installed with no image":         {&ops.DiskOperatingSystem{State: ops.DiskOSInstalled, InstalledAt: &at, Operation: operation, Since: &at}, "exactly when the state is Installed"},
			"an image on NotInstalled":        {&ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Operation: operation, Since: &at}, "exactly when the state is Installed"},
			"Unknown with no reason":          {&ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Operation: operation, Since: &at}, "exactly when the state is Unknown"},
			"a reason on NotInstalled":        {&ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Reason: ops.DiskOSDisksWiped, Operation: operation, Since: &at}, "exactly when the state is Unknown"},
			"an operation's end, unnamed":     {&ops.DiskOperatingSystem{State: ops.DiskOSNotInstalled, Since: &at}, "names that operation"},
			"a recorded state with no time":   {&ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem}, "has a time"},
			"an unknown state":                {&ops.DiskOperatingSystem{State: "Formatted", Since: &at}, "Unsupported value"},
			"drives changed, by no operation": {&ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSDrivesChanged, Since: &at}, ""},
			"an adoption that replaced an install": {&ops.DiskOperatingSystem{State: ops.DiskOSExistingSystem, Since: &at, DriveSerials: []string{"sn-a"}, Adoption: &ops.DiskAdoption{Allocation: "alloc-a",
				Replaced: &ops.DiskReplaced{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Operation: operation, Since: &at, DriveSerials: []string{"sn-a"}}}}, ""},
			"a good record": {&ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Operation: operation, Since: &at}, ""},
			"drives listed on a record made without a read": {&ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Operation: operation, Since: &at,
				DriveSerials: []string{"sn-a"}, DrivesUnread: true}, "made without a read of the drives lists none"},
			"a replaced Unknown record with an image": {adopted(&ops.DiskReplaced{State: ops.DiskOSUnknown, Reason: ops.DiskOSDisksWiped, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Since: &at}),
				"exactly when the replaced state is Installed"},
			"a replaced Installed record with no image": {adopted(&ops.DiskReplaced{State: ops.DiskOSInstalled, Operation: operation, Since: &at}), "exactly when the replaced state is Installed"},
			"a replaced Installed record with a reason": {adopted(&ops.DiskReplaced{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12"}, InstalledAt: &at, Reason: ops.DiskOSDisksWiped, Since: &at}),
				"exactly when the replaced state is Unknown"},
			"a replaced Unknown record with no reason":  {adopted(&ops.DiskReplaced{State: ops.DiskOSUnknown, Since: &at}), "exactly when the replaced state is Unknown"},
			"a stored replaced record with no state":    {adopted(&ops.DiskReplaced{Reason: ops.DiskOSDisksWiped, Operation: operation, Since: &at}), ""},
			"a replaced record with no state or reason": {adopted(&ops.DiskReplaced{Since: &at}), "exactly when the replaced state is Unknown"},
			"a replaced record made without a read":     {adopted(&ops.DiskReplaced{State: ops.DiskOSNotInstalled, DriveSerials: []string{"sn-a"}, DrivesUnread: true, Operation: operation, Since: &at}), "made without a read of the drives lists none"},
		} {
			state := e.custody(device.Name)
			state.Spec.OperatingSystem = tc.record
			err := e.admin.Update(e.ctx, state)
			if tc.refuse == "" && err != nil || tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)) {
				t.Errorf("%s: update = %v, want %q", name, err, tc.refuse)
			}
		}
	})
}
