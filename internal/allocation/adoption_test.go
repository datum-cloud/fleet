package allocation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site/fixture"
)

// declared is the hardware staff declare for an adopted fixture server. It
// matches the fixture profile.
func declared() fleetv1.Hardware {
	return fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64", Cores: 2}, Memory: fleetv1.HardwareMemory{Capacity: "2Gi"}}
}

// inUse adds a synthetic server that already runs a workload Fleet did not
// install: a Device with discovery and custody, never commissioned, whose
// capacity is Disabled.
func (e *env) inUse(n int) *inventory.Device {
	e.t.Helper()
	name := fmt.Sprintf("server-example-%03d", n)
	mac := fmt.Sprintf("02:00:00:00:00:%02x", n)
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"fleet.datumapis.com/hardware-model": "example"}}, Spec: inventory.DeviceSpec{
		ClaimRef:   inventory.LocalReference{Name: "claim-" + name},
		Identity:   inventory.DeviceIdentity{Model: "example", Serial: "serial-" + name, SystemUUID: uid(100 + n)},
		BMC:        &inventory.BMC{Endpoint: fmt.Sprintf("https://192.0.2.%d:443", n)},
		Interfaces: []inventory.Interface{{Name: "primary", MACAddress: mac}},
	}}
	e.create(device)
	e.enrollment[namespace+"/"+name] = fixture.Target{BMCEndpoint: device.Spec.BMC.Endpoint, SystemUUID: uid(100 + n), BootMACAddress: mac, BMCPublicKeySHA256: fmt.Sprintf("%064x", n), Disks: e.diskNames()}
	e.loop.Courier.Sites.Devices[name] = siteName
	e.create(&fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-" + name, Namespace: namespace, Labels: map[string]string{"pool": "example"}},
		Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: name}, DeviceRef: &fleetv1.LocalReference{Name: name}, LocationRef: &fleetv1.LocalReference{Name: locationName}, AllocationPolicy: "Disabled", CleaningPolicyRef: fleetv1.LocalReference{Name: "example-cleaning"}, ReclaimPolicy: "Retain"}})
	if err := fixture.Discover(e.ctx, e.admin, fixture.Enrollment{namespace + "/" + name: e.enrollment[namespace+"/"+name]}, time.Now()); err != nil {
		e.t.Fatal(err)
	}
	e.until("custody exists", func() bool { return e.custody(name) != nil })
	return e.device(name)
}

// adopt marks the Device's capacity adopted for the consumer, Disabled, as
// staff do.
func (e *env) adopt(device string, consumer fleetv1.TypedReference) {
	e.t.Helper()
	capacity := e.capacity(device)
	capacity.Spec.AllocationPolicy = "Disabled"
	capacity.Spec.ReservedFor = &consumer
	capacity.Spec.Adoption = &fleetv1.MachineAdoption{Hardware: declared()}
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		e.t.Fatal(err)
	}
}

// operations counts every operation of every kind on the Device.
func (e *env) operations(device string) map[string]int {
	e.t.Helper()
	counts := map[string]int{}
	for kind, list := range map[string]client.ObjectList{
		"DeviceCommissioning": &ops.DeviceCommissioningList{}, "DevicePowerOperation": &ops.DevicePowerOperationList{},
		"DeviceWipe": &ops.DeviceWipeList{}, "DeviceInstallation": &ops.DeviceInstallationList{}, "DeviceDiskWipe": &ops.DeviceDiskWipeList{}, "DeviceBMCReset": &ops.DeviceBMCResetList{},
	} {
		if err := e.admin.List(e.ctx, list, client.InNamespace(namespace)); err != nil {
			e.t.Fatal(err)
		}
		items, err := apiMeta.ExtractList(list)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, item := range items {
			if operation := item.(ops.Operation); operation.Envelope().DeviceRef.Name == device {
				counts[kind]++
			}
		}
	}
	return counts
}

// requireNoEffect checks that nothing ran on the Device: no operation of
// any kind exists, custody's fence has not moved and no operation is
// active, and the allocation records no boot claim, wipe or interface.
func (e *env) requireNoEffect(device string, fence int64, allocation *fleetv1.MachineAllocation) {
	e.t.Helper()
	if counts := e.operations(device); len(counts) != 0 {
		e.t.Fatalf("operations on the adopted server: %v", counts)
	}
	if state := e.custody(device); state.Spec.Fence != fence || state.Spec.ActiveOperation != nil {
		e.t.Fatalf("custody = %+v (fence was %d)", state.Spec, fence)
	}
	stored := e.read(allocation)
	if len(stored.Status.BootClaims) != 0 || stored.Status.Wipe != nil || stored.Status.Network != nil {
		e.t.Fatalf("allocation status = %+v", stored.Status)
	}
}

// TestAReservedOnlyMachineBindsAnAdoptedServerWithNoEffect adopts a server
// that was never commissioned. A reserved-only Machine of the reserved
// project binds it and Fleet runs nothing on it: no commissioning, power,
// wipe, install, boot claim or network attachment, before or after more
// coordinator passes. The power state and restart request the Machine
// carried when it was bound ask for nothing, and attaching is refused.
func TestAReservedOnlyMachineBindsAnAdoptedServerWithNoEffect(t *testing.T) {
	e := startEnv(t)
	device := e.inUse(1)
	owner := e.reservedOnly(1)
	owner.RestartRequest, owner.PowerState = "restart-at-create", "Off"
	e.adopt(device.Name, owner.Machine.Consumer)
	if offered, _, err := e.projector.Offer(e.ctx, e.capacity(device.Name)); err != nil || offered {
		t.Fatalf("the adopted server is offered: %v, %v", offered, err)
	}
	fence := e.custody(device.Name).Spec.Fence

	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	spec := bound.Spec
	if bound.Status.Phase != fleetv1.AllocationActive || spec.DeviceRef.Name != device.Name || !spec.Adopted() || spec.AllocationOnly || !spec.ReservedOnly ||
		spec.BootInterface != "primary" || len(spec.TargetDisks) != 0 || spec.InitialPowerState != "Off" || spec.HTTPSInstall != nil || spec.CleanHandoff != nil || len(spec.Drives) == 0 ||
		spec.Hardware.CPU.Cores != 2 || spec.Hardware.Memory.Capacity != "2Gi" || spec.MachineGeneration != 1 || spec.InitialRestartRequest != "restart-at-create" {
		t.Fatalf("adopted allocation = %+v, %s", spec, bound.Status.Phase)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef.Name != bound.Name {
		t.Fatalf("custody = %+v", holder)
	}
	for range 5 {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
	}
	e.requireNoEffect(device.Name, fence, bound)

	// The Machine as it was bound: it asks for Off, and the server is on. It
	// carries a restart request. Neither asks for anything, at the bind
	// generation or at a later one that leaves them alone.
	for _, generation := range []int64{1, 2} {
		machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: owner.Machine.Namespace, Name: owner.Machine.Name, UID: owner.Machine.UID, Generation: generation},
			Spec:   fleetv1.MachineSpec{PowerState: "Off", RestartRequest: "restart-at-create"},
			Status: fleetv1.MachineStatus{Power: &fleetv1.PowerStatus{State: "On"}}}
		if operation, err := e.allocator.Power(e.ctx, bound, owner.Machine, machine); err != nil || operation != nil {
			t.Fatalf("power at generation %d = %v, %v", generation, operation, err)
		}
	}
	machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: owner.Machine.Namespace, Name: owner.Machine.Name, UID: owner.Machine.UID, Generation: 2},
		Spec: fleetv1.MachineSpec{NetworkInterfaces: []fleetv1.NetworkInterfaceRequest{{Name: "primary"}}}}
	e.allocator.Network = refusingNetwork{}
	if _, _, err := e.allocator.Attach(e.ctx, bound, machine); !errors.Is(err, ErrAdopted) {
		t.Fatalf("attach = %v, want %v", err, ErrAdopted)
	}
	e.requireNoEffect(device.Name, fence, bound)
}

// TestAnAdoptedServerIsNotReinstalledOnTheGlobalTargetDisks binds an adopted
// server at a site whose allocator names global target disks, and finds
// nothing ran and no target was pinned from them. A reinstall is refused
// with a reason, and creates nothing, because staff declared no install
// target for this server. The release still wipes the server, and the
// commissioning that predates the adoption still does not prepare it.
func TestAnAdoptedServerIsNotReinstalledOnTheGlobalTargetDisks(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner := e.reservedOnly(1)
	e.adopt(device.Name, owner.Machine.Consumer)
	// Staff declare the firmware mode, which the image must boot in.
	capacity := e.capacity(device.Name)
	capacity.Spec.Adoption.Hardware.Firmware = &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI}
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	if len(e.allocator.TargetDisks) == 0 {
		t.Fatal("the fixture allocator names no global target disks, so the test proves nothing")
	}
	// The commissioning that predates the adoption is the only operation.
	fence, before := e.custody(device.Name).Spec.Fence, e.operations(device.Name)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(bound.Spec.TargetDisks) != 0 || bound.Spec.HTTPSInstall != nil || bound.Spec.CleanHandoff != nil {
		t.Fatalf("the adopted allocation pins an install target: %+v", bound.Spec)
	}
	for range 5 {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
	}
	if after := e.operations(device.Name); !maps.Equal(after, before) {
		t.Fatalf("operations after the bind = %v, before %v", after, before)
	}
	if state := e.custody(device.Name); state.Spec.Fence != fence || state.Spec.ActiveOperation != nil {
		t.Fatalf("custody after the bind = %+v (fence was %d)", state.Spec, fence)
	}

	for _, installation := range []*fleetv1.Installation{e.installation(1, "reinstall", ""), overWorkload(e.installation(1, "reinstall", ""))} {
		if _, err := e.allocator.Install(e.ctx, bound, Installation{Installation: installation, Image: image()}); !errors.Is(err, ErrAdoptedNoTarget) || !errors.Is(err, ErrUnsupported) {
			t.Fatalf("install over %s = %v, want %v", installation.Spec.ExpectedPredecessor.Type, err, ErrAdoptedNoTarget)
		}
	}
	if after := e.operations(device.Name); !maps.Equal(after, before) {
		t.Fatalf("operations after the refused install = %v, before %v", after, before)
	}

	e.release(bound, owner.Machine)
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(bound.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("release wipe = %+v, %v", wipe.Status, err)
	}
	if prepared := e.projectedPrepared(device.Name); prepared == nil || prepared.Status != metav1.ConditionFalse || prepared.Reason != custody.ReasonAdopted {
		t.Fatalf("Prepared after the release = %+v", prepared)
	}
	again := e.reservedOnly(1)
	again.Machine.UID, again.Machine.Name = "00000000-0000-4000-8000-000000000995", "again"
	if _, err := e.allocator.Allocate(e.ctx, again); !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrAdoptionBlocked) {
		t.Fatalf("a second adoption of the released server: %v", err)
	}
}

// TestAnAdoptedServerReinstallsOnlyOnTheDiskStaffDeclared binds an adopted
// server at a physical site. Its target is the disk serial staff declared
// for the server, checked against the drives discovery lists, and a serial
// discovery does not list refuses the bind. The reinstall targets that one
// disk, and the allocation records no clean handoff.
func TestAnAdoptedServerReinstallsOnlyOnTheDiskStaffDeclared(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	storage := cleaning.StorageOf(device)
	storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	owner := e.reservedOnly(1)
	e.adopt(device.Name, owner.Machine.Consumer)
	e.allocator.PhysicalHTTPS = true
	declare := func(serial string) {
		capacity := e.capacity(device.Name)
		capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: serial}
		if err := e.admin.Update(e.ctx, capacity); err != nil {
			t.Fatal(err)
		}
	}
	declare("SERIAL-NOT-IN-DISCOVERY")
	if _, err := e.allocator.Allocate(e.ctx, owner); !errors.Is(err, ErrPhysicalInputs) {
		t.Fatalf("a declared disk discovery does not list: %v", err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("custody = %+v", holder)
	}
	declare(storage.Drives[0].SerialNumber)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{httpsboot.TargetDisk(storage.Drives[0].SerialNumber)}; !slices.Equal(bound.Spec.TargetDisks, want) || bound.Spec.HTTPSInstall == nil || bound.Spec.CleanHandoff != nil {
		t.Fatalf("the adopted allocation's install target = %+v", bound.Spec)
	}
	request := Installation{Installation: overWorkload(e.installation(1, "reinstall", "")), Consumer: e.admin, Image: image()}
	request.Image.Definition.HTTPSInstall = &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}
	operation, err := e.allocator.Install(e.ctx, bound, request)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(operation.Spec.TargetDisks, bound.Spec.TargetDisks) || operation.Spec.HTTPSInstall == nil {
		t.Fatalf("installation = %+v", operation.Spec)
	}
}

// adoptedTarget binds an adopted server with a declared install target at a
// physical site, with the given Installations recorded as existing at the
// bind, and returns the allocation and an HTTPS image to install.
func (e *env) adoptedTarget(recorded *[]string) (*fleetv1.MachineAllocation, catalog.Image) {
	e.t.Helper()
	device := e.server(1)
	storage := cleaning.StorageOf(device)
	storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	owner := e.reservedOnly(1)
	owner.Installations = recorded
	e.adopt(device.Name, owner.Machine.Consumer)
	e.allocator.PhysicalHTTPS = true
	capacity := e.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		e.t.Fatal(err)
	}
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		e.t.Fatal(err)
	}
	picked := image()
	picked.Definition.HTTPSInstall = &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}
	return bound, picked
}

// TestAnAdoptedServerInstallsOnlyWhatWasAskedForAfterTheBind refuses an
// Installation that existed when the Machine was bound, with no operation
// created, and installs one created later. The record is the allocation's
// own, so it holds across a restart of the manager, and an allocation that
// lacks it installs nothing.
func TestAnAdoptedServerInstallsOnlyWhatWasAskedForAfterTheBind(t *testing.T) {
	e := startEnv(t)
	bound, picked := e.adoptedTarget(&[]string{"asked-before"})
	if bound.Spec.InstallationsAtBind == nil || !slices.Equal(*bound.Spec.InstallationsAtBind, []string{"asked-before"}) {
		t.Fatalf("the allocation records %v", bound.Spec.InstallationsAtBind)
	}
	if _, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: e.installation(1, "asked-before", ""), Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("an Installation asked for before the bind = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
	if got := e.operations(e.read(bound).Spec.DeviceRef.Name)["DeviceInstallation"]; got != 0 {
		t.Fatalf("a refused Installation created %d operations", got)
	}
	// The intent to erase the workload does not make up for the wrong time.
	if _, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: overWorkload(e.installation(1, "asked-before", "")), Consumer: e.admin, Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("an Installation over the workload asked for before the bind = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
	if _, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: e.installation(2, "asked-after", ""), Consumer: e.admin, Image: picked}); !errors.Is(err, ErrWorkloadNotAcknowledged) {
		t.Fatalf("an Installation that does not speak of the workload = %v, want %v", err, ErrWorkloadNotAcknowledged)
	}
	if got := e.operations(e.read(bound).Spec.DeviceRef.Name)["DeviceInstallation"]; got != 0 {
		t.Fatalf("refused Installations created %d operations", got)
	}
	if operation, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: overWorkload(e.installation(4, "over-workload", "")), Consumer: e.admin, Image: picked}); err != nil || operation == nil {
		t.Fatalf("an Installation over the workload asked for after the bind = %v, %v", operation, err)
	}

	// An allocation that records nothing installs nothing.
	unrecorded := e.read(bound)
	unrecorded.Spec.InstallationsAtBind = nil
	if _, err := e.allocator.Install(e.ctx, unrecorded, Installation{Installation: e.installation(3, "asked-later", ""), Consumer: e.admin, Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("an allocation with no record = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
}

// TestAnAdoptedBindNeedsTheMachinesInstallations refuses to bind adopted
// capacity for a caller that did not read the Machine's Installations.
func TestAnAdoptedBindNeedsTheMachinesInstallations(t *testing.T) {
	e := startEnv(t)
	device := e.inUse(1)
	owner := e.reservedOnly(1)
	owner.Installations = nil
	e.adopt(device.Name, owner.Machine.Consumer)
	if _, err := e.allocator.Allocate(e.ctx, owner); !errors.Is(err, errAdoptedInstallations) {
		t.Fatalf("allocate = %v, want %v", err, errAdoptedInstallations)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("custody = %+v", holder)
	}
}

// TestAnEarlierAdoptedAllocationRefusesTheInstallationsThatPrecededIt
// stores an adopted allocation as #664 made it, with no Machine generation
// and no record of Installations. The first Installation read lists the
// Machine's, records them as seen after the bind, and refuses every one of
// them; one created after the record installs. A reader that cannot list
// them installs nothing.
func TestAnEarlierAdoptedAllocationRefusesTheInstallationsThatPrecededIt(t *testing.T) {
	e := startEnv(t)
	bound, picked := e.adoptedTarget(&[]string{})
	device := bound.Spec.DeviceRef.Name
	for _, name := range []string{"old-one", "old-two"} {
		installation := e.installation(1, name, "")
		installation.UID = ""
		if err := e.admin.Create(e.ctx, installation); err != nil {
			t.Fatal(err)
		}
	}
	earlier := func() *fleetv1.MachineAllocation {
		current := e.read(bound)
		current.Spec.MachineGeneration, current.Spec.InitialPowerState, current.Spec.InstallationsAtBind = 0, "", nil
		return current
	}

	// No reader: nothing is read, so nothing installs.
	if _, err := e.allocator.Install(e.ctx, earlier(), Installation{Installation: e.installation(1, "old-one", ""), Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("no consumer reader = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
	if e.read(bound).Status.InstallationsSeenAfterBind != nil {
		t.Fatal("a record was written with no reader")
	}

	// The first read records both, and refuses the one it was asked for.
	if _, err := e.allocator.Install(e.ctx, earlier(), Installation{Installation: e.installation(1, "old-one", ""), Consumer: e.admin, Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("an Installation that preceded the upgrade = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
	if got := e.read(bound).Status.InstallationsSeenAfterBind; got == nil || !slices.Equal(*got, []string{"old-one", "old-two"}) {
		t.Fatalf("the recorded Installations = %v", got)
	}

	// The record stands as the first read left it, as for a manager that
	// restarted: the other old one is refused, and a new one installs.
	created := e.installation(2, "new-one", "")
	created.UID = ""
	if err := e.admin.Create(e.ctx, created); err != nil {
		t.Fatal(err)
	}
	if _, err := e.allocator.Install(e.ctx, earlier(), Installation{Installation: e.installation(1, "old-two", ""), Consumer: e.admin, Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("the other old Installation = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
	if got := e.operations(device)["DeviceInstallation"]; got != 0 {
		t.Fatalf("refused Installations created %d operations", got)
	}
	if operation, err := e.allocator.Install(e.ctx, earlier(), Installation{Installation: overWorkload(e.installation(2, "new-one", "")), Consumer: e.admin, Image: picked}); err != nil || operation == nil {
		t.Fatalf("an Installation created after the record = %v, %v", operation, err)
	}
}

// TestAnAdoptedBindNeedsTheMachineGeneration refuses to bind adopted
// capacity for a caller that did not say which Machine generation it read:
// without it, the power request the Machine carried at the bind could run
// on the server.
func TestAnAdoptedBindNeedsTheMachineGeneration(t *testing.T) {
	e := startEnv(t)
	device := e.inUse(1)
	owner := e.reservedOnly(1)
	owner.MachineGeneration = 0
	e.adopt(device.Name, owner.Machine.Consumer)
	if _, err := e.allocator.Allocate(e.ctx, owner); !errors.Is(err, errAdoptedGeneration) {
		t.Fatalf("allocate = %v, want %v", err, errAdoptedGeneration)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("custody = %+v", holder)
	}
}

// TestOnlyAReservedOnlyMachineOfTheProjectBindsAdoptedCapacity offers an
// adopted server to every other kind of request. The normal search never
// offers it, to the reserved project or anyone else; another project's
// reserved-only Machine never binds it; then the reserved project's
// reserved-only Machine does.
func TestOnlyAReservedOnlyMachineOfTheProjectBindsAdoptedCapacity(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner := e.reservedOnly(1)
	e.adopt(device.Name, owner.Machine.Consumer)

	for name, request := range map[string]Request{
		"the project's ordinary Machine":     e.request(1),
		"another project's ordinary Machine": e.request(2),
		"another project's reserved Machine": e.reservedOnly(2),
	} {
		if _, err := e.allocator.Allocate(e.ctx, request); !errors.Is(err, ErrInsufficientCapacity) {
			t.Fatalf("%s: %v, want insufficient capacity", name, err)
		}
		if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
			t.Fatalf("%s changed custody: %+v", name, holder)
		}
	}
	if _, _, _, err := e.allocator.candidate(e.ctx, owner, map[string]bool{}); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("the normal search for the reserved project: %v, want insufficient capacity", err)
	}
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil || !bound.Spec.Adopted() || bound.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("the reserved project's reserved-only Machine: %+v, %v", bound, err)
	}
}

// TestAdoptionRacingOtherMachinesBindsExactlyOne races, for one adopted
// server, two reserved-only Machines of the reserved project, an ordinary
// Machine of it, and an allocation an ordinary Machine made while the
// capacity was on sale and that has not claimed the Device. Exactly one
// allocation holds the server, and it is adopted.
func TestAdoptionRacingOtherMachinesBindsExactlyOne(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	first, second, ordinary := e.reservedOnly(1), e.reservedOnly(1), e.request(1)
	second.Machine.UID, second.Machine.Name = "00000000-0000-4000-8000-000000000999", "second"
	ordinary.Machine.UID, ordinary.Machine.Name = "00000000-0000-4000-8000-000000000998", "ordinary"
	selected := e.request(3)
	selected.Machine.Consumer, selected.Machine.ConsumerUID = first.Machine.Consumer, first.Machine.ConsumerUID
	pending, err := e.allocator.newAllocation(e.ctx, selected, e.capacity(device.Name), e.device(device.Name), fleetv1.Hardware{}, "")
	if err != nil {
		t.Fatal(err)
	}
	e.create(pending)
	e.adopt(device.Name, first.Machine.Consumer)

	resume := Request{Machine: selected.Machine, Authority: selected.Authority}
	var wait sync.WaitGroup
	for _, request := range []Request{first, second, ordinary, resume} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, _ = e.allocator.Allocate(e.ctx, request)
		}()
	}
	wait.Wait()
	var allocations fleetv1.MachineAllocationList
	if err := e.admin.List(e.ctx, &allocations, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	var active []fleetv1.MachineAllocation
	for _, allocation := range allocations.Items {
		if allocation.Status.Phase == fleetv1.AllocationActive {
			active = append(active, allocation)
		}
	}
	holder := e.custody(device.Name).Spec.Holder
	if len(active) != 1 || !active[0].Spec.Adopted() || holder.AllocationRef == nil || holder.AllocationRef.Name != active[0].Name {
		t.Fatalf("active = %d, holder = %+v", len(active), holder)
	}
	if !e.withdrawn(pending) {
		t.Fatal("the ordinary allocation made before the adoption was not withdrawn")
	}
}

// TestAnAdoptedMachineOutlivesItsReservationAndRestarts binds an adopted
// server, clears the reservation and reclaims: the Retain policy keeps the
// Machine on its server. A fresh allocator, as after a manager restart,
// resumes the same allocation.
func TestAnAdoptedMachineOutlivesItsReservationAndRestarts(t *testing.T) {
	e := startEnv(t)
	device := e.inUse(1)
	owner := e.reservedOnly(1)
	e.adopt(device.Name, owner.Machine.Consumer)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	e.reserve(device.Name, nil)
	if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(bound)); err != nil || !done {
		t.Fatalf("reclaim = %v, %v", done, err)
	}
	restarted := *e.allocator
	resumed, err := restarted.Allocate(e.ctx, Request{Machine: owner.Machine, Authority: owner.Authority})
	if err != nil || resumed.Name != bound.Name || resumed.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("resumed = %+v, %v", resumed, err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef.Name != bound.Name {
		t.Fatalf("custody = %+v", holder)
	}
}

// TestAManagerRestartMidAdoptionConverges stops an adoption after the
// allocation is created and before custody is claimed, and after custody
// is claimed and before the phase is written. A fresh allocator resumes
// each to one Active allocation on the server, with no operation.
func TestAManagerRestartMidAdoptionConverges(t *testing.T) {
	e := startEnv(t)
	for n, stop := range []string{"before the claim", "before the phase"} {
		device := e.inUse(n + 1)
		owner := e.reservedOnly(n + 1)
		e.adopt(device.Name, owner.Machine.Consumer)
		fence := e.custody(device.Name).Spec.Fence
		pending, err := e.allocator.newAllocation(e.ctx, owner, e.capacity(device.Name), e.device(device.Name), declared(), "")
		if err != nil {
			t.Fatal(err)
		}
		e.create(pending)
		if stop == "before the phase" {
			if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, pending.Name); err != nil {
				t.Fatal(err)
			}
		}
		restarted := *e.allocator
		resumed, err := restarted.Allocate(e.ctx, Request{Machine: owner.Machine, Authority: owner.Authority})
		if err != nil || resumed.Name != pending.Name || resumed.Status.Phase != fleetv1.AllocationActive || !resumed.Spec.Adopted() {
			t.Fatalf("%s: resumed = %+v, %v", stop, resumed, err)
		}
		if holder := e.custody(device.Name).Spec.Holder; holder.AllocationRef == nil || holder.AllocationRef.Name != pending.Name {
			t.Fatalf("%s: custody = %+v", stop, holder)
		}
		e.requireNoEffect(device.Name, fence, resumed)
	}
}

// TestWhileAdoptedStaffOperationsAreRefused binds an adopted server and
// asks, as staff, to commission, power, disk-wipe, wipe and install it. Custody holds the
// server for the allocation, so each ends without being admitted and
// nothing runs.
func TestWhileAdoptedStaffOperationsAreRefused(t *testing.T) {
	e := startEnv(t)
	device := e.inUse(1)
	owner := e.reservedOnly(1)
	e.adopt(device.Name, owner.Machine.Consumer)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	fence := e.custody(device.Name).Spec.Fence
	staff := ops.Creator{Username: "operator@example.com", UID: uid(805)}
	request := ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "staff request on an adopted server"}}
	envelope := ops.OperationEnvelope{Creator: staff, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: request}
	labels := map[string]string{ops.LabelDeviceUID: string(device.UID)}
	commissioning, err := custody.NewCommissioning(e.device(device.Name), e.plan, staff, "staff request on an adopted server")
	if err != nil {
		t.Fatal(err)
	}
	staffOperations := []ops.Operation{
		commissioning,
		&ops.DevicePowerOperation{ObjectMeta: metav1.ObjectMeta{GenerateName: "staff-power-", Namespace: namespace, Labels: labels},
			Spec: ops.DevicePowerOperationSpec{OperationEnvelope: envelope, Action: ops.PowerForceOff, ExpectedSystemUUID: device.Spec.Identity.SystemUUID}},
		&ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{GenerateName: "staff-wipe-", Namespace: namespace, Labels: labels},
			Spec: ops.DeviceDiskWipeSpec{OperationEnvelope: envelope, ExpectedSystemUUID: device.Spec.Identity.SystemUUID, InstallTarget: "serial-disk-target", Disks: []string{"serial-disk-a"}}},
		&ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: "staff-install-", Namespace: namespace, Labels: labels},
			Spec: ops.DeviceInstallationSpec{OperationEnvelope: envelope, Image: ops.ImageInput{Name: imageName, Digest: imageDigest}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}}},
		// No row lets staff create the release controller's kind.
		&ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: custody.WipeName("staff-request", 1), Namespace: namespace, Labels: labels},
			Spec: ops.DeviceWipeSpec{OperationEnvelope: envelope, Step: 1, BootInterface: "primary", Assurance: ops.AssuranceClear,
				Policy: ops.CleaningPolicyReference{Name: "example-cleaning", Generation: 1, Digest: imageDigest},
				Drives: []ops.PlannedDrive{{ManifestDrive: ops.ManifestDrive{Name: "disk-0", SerialNumber: "EXAMPLE-SN-0001", Model: "EXAMPLE-NVME", Firmware: "EX1", Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD, CapacityBytes: 2 << 30, Rule: "nvme-ssd"},
					Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: &ops.VerifySpec{Mode: ops.VerifyFull}}},
				WipeRequest: &ops.LocalReference{Name: "staff-request"}}},
	}
	for _, operation := range staffOperations {
		e.create(operation)
	}
	e.until("every staff operation ended", func() bool {
		for _, operation := range staffOperations {
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
				t.Fatal(err)
			}
			if !operation.OperationStatus().Phase.Ended() {
				return false
			}
		}
		return true
	})
	for _, operation := range staffOperations {
		status := operation.OperationStatus()
		want := custody.ReasonHolderMismatch
		if _, release := operation.(*ops.DeviceWipe); release {
			want = custody.ReasonCreatorNotPermitted
		}
		if status.Admission != nil || status.Phase == ops.PhaseSucceeded || status.Reason != want {
			t.Fatalf("%T %s = %+v, want refused with %s", operation, operation.GetName(), status, want)
		}
	}
	if state := e.custody(device.Name); state.Spec.Fence != fence || state.Spec.ActiveOperation != nil || state.Spec.Holder.AllocationRef.Name != bound.Name {
		t.Fatalf("custody = %+v (fence was %d)", state.Spec, fence)
	}
}

// TestAnAdoptedReleaseAlwaysWipesAndNeedsCommissioning adopts a server
// that passed commissioning before it was adopted. Its release wipes it,
// and afterwards it is not Prepared or offered, and is not adopted again:
// the commissioning that predates the adoption no longer counts. A
// commissioning after the release makes it Prepared again, and once staff
// clear the adoption and put it on sale it is offered.
func TestAnAdoptedReleaseAlwaysWipesAndNeedsCommissioning(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	owner := e.reservedOnly(1)
	e.adopt(device.Name, owner.Machine.Consumer)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	e.release(bound, owner.Machine)

	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(bound.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("release wipe = %+v, %v", wipe.Status, err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("custody after release = %+v", holder)
	}
	projection, err := e.projector.Evaluate(e.ctx, e.capacity(device.Name))
	if err != nil {
		t.Fatal(err)
	}
	if prepared := apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionPrepared); prepared == nil || prepared.Status != metav1.ConditionFalse || prepared.Reason != custody.ReasonAdopted {
		t.Fatalf("Prepared after the release = %+v", prepared)
	}
	again := e.reservedOnly(1)
	again.Machine.UID, again.Machine.Name = "00000000-0000-4000-8000-000000000997", "again"
	if _, err := e.allocator.Allocate(e.ctx, again); !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrAdoptionBlocked) {
		t.Fatalf("a second adoption of the released server: %v", err)
	}

	capacity := e.capacity(device.Name)
	capacity.Spec.Adoption, capacity.Spec.AllocationPolicy = nil, "Enabled"
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	if offered, _, err := e.projector.Offer(e.ctx, e.capacity(device.Name)); err != nil || offered {
		t.Fatalf("offered without a new commissioning: %v, %v", offered, err)
	}
	// Commissioning timestamps have second precision; a later second shows
	// the new run finished after the adoption.
	time.Sleep(time.Second)
	e.commission(e.device(device.Name), e.capacity(device.Name))
}

// refusingNetwork is a network owner that admits nothing. An adopted
// allocation is refused before it is asked.
type refusingNetwork struct{ Networks }

// TestAnAdoptedMachineDeletedBeforeTheClaimDoesNotBlockReadoption deletes a
// Machine after its adopted allocation was created and before the
// allocation claimed custody. Nothing touched the server, so the allocation
// is deleted, not Released, custody stays as it was, and another Machine
// still adopts the server.
func TestAnAdoptedMachineDeletedBeforeTheClaimDoesNotBlockReadoption(t *testing.T) {
	e := startEnv(t)
	device := e.inUse(1)
	owner := e.reservedOnly(1)
	e.adopt(device.Name, owner.Machine.Consumer)
	pending, err := e.allocator.newAllocation(e.ctx, owner, e.capacity(device.Name), e.device(device.Name), declared(), "")
	if err != nil {
		t.Fatal(err)
	}
	e.create(pending)
	before := e.custody(device.Name)

	if released, err := e.allocator.ReleaseMachine(e.ctx, owner.Machine); err != nil || !released {
		t.Fatalf("release = %v, %v", released, err)
	}
	if !e.withdrawn(pending) {
		t.Fatal("the adopted allocation that never held the server was kept")
	}
	if after := e.custody(device.Name); after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("custody changed: %+v", after.Spec)
	}
	if prepared := e.projectedPrepared(device.Name); prepared == nil || prepared.Reason == custody.ReasonAdopted {
		t.Fatalf("Prepared = %+v, want the server never counted as adopted", prepared)
	}

	next := e.reservedOnly(1)
	next.Machine.UID, next.Machine.Name = "00000000-0000-4000-8000-000000000996", "next"
	bound, err := e.allocator.Allocate(e.ctx, next)
	if err != nil || bound.Spec.DeviceRef.Name != device.Name || !bound.Spec.Adopted() {
		t.Fatalf("readoption = %+v, %v", bound, err)
	}
}

// projectedPrepared is the Prepared condition the projector computes for
// the Device's capacity now.
func (e *env) projectedPrepared(device string) *metav1.Condition {
	e.t.Helper()
	projection, err := e.projector.Evaluate(e.ctx, e.capacity(device))
	if err != nil {
		e.t.Fatal(err)
	}
	return apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionPrepared)
}

// TestAnAdoptedServerThatIsBlockedForNowIsWaitedFor holds the adopted
// server's custody for another allocation while the project's ordinary
// reserved server is free. The reserved-only Machine waits with the reason
// and does not bind the ordinary server in its place; once custody frees it
// binds the adopted one.
func TestAnAdoptedServerThatIsBlockedForNowIsWaitedFor(t *testing.T) {
	e := startEnv(t)
	adopted := e.inUse(1)
	ordinary := e.server(2)
	owner := e.reservedOnly(1)
	e.adopt(adopted.Name, owner.Machine.Consumer)
	e.reserve(ordinary.Name, &owner.Machine.Consumer)
	if err := e.allocator.Custody.Claim(e.ctx, adopted.Name, adopted.UID, "squatter"); err != nil {
		t.Fatal(err)
	}

	_, err := e.allocator.Allocate(e.ctx, owner)
	if !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrAdoptionBlocked) {
		t.Fatalf("allocate = %v, want insufficient capacity naming the blocked adoption", err)
	}
	if waits := AdoptionWaits(err); len(waits) != 1 || waits[0] != "custody is not free" {
		t.Fatalf("waits = %q", waits)
	}
	if holder := e.custody(ordinary.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the Machine bound the ordinary server: %+v", holder)
	}
	if existing, err := e.allocator.Get(e.ctx, owner.Machine); err != nil || existing != nil {
		t.Fatalf("allocation = %+v, %v", existing, err)
	}
}

// TestAnInstallationCreatedAsTheAllocationIsMadeNeverRuns creates an
// Installation after the caller listed the Machine's Installations for the
// bind and before the allocation exists, so the allocation's spec does not
// name it. The list taken once the allocation exists does, and the
// Installation is refused with no operation. One created after that list
// installs.
func TestAnInstallationCreatedAsTheAllocationIsMadeNeverRuns(t *testing.T) {
	e := startEnv(t)
	bound, picked := e.adoptedTarget(&[]string{})
	racer := e.installation(1, "racer", "")
	racer.UID = ""
	if err := e.admin.Create(e.ctx, racer); err != nil {
		t.Fatal(err)
	}
	if err := e.allocator.RecordInstallationsAfterBind(e.ctx, e.read(bound), e.admin); err != nil {
		t.Fatal(err)
	}
	if got := e.read(bound).Status.InstallationsSeenAfterBind; got == nil || !slices.Equal(*got, []string{"racer"}) {
		t.Fatalf("the Installations seen after the bind = %v", got)
	}
	if _, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: e.installation(1, "racer", ""), Consumer: e.admin, Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("an Installation created as the allocation was made = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
	if got := e.operations(bound.Spec.DeviceRef.Name)["DeviceInstallation"]; got != 0 {
		t.Fatalf("a refused Installation created %d operations", got)
	}
	// The record is written once: a later list does not replace it.
	late := e.installation(2, "late", "")
	late.UID = ""
	if err := e.admin.Create(e.ctx, late); err != nil {
		t.Fatal(err)
	}
	if err := e.allocator.RecordInstallationsAfterBind(e.ctx, e.read(bound), e.admin); err != nil {
		t.Fatal(err)
	}
	rewritten := e.read(bound)
	rewritten.Status.InstallationsSeenAfterBind = &[]string{"racer", "late"}
	if err := e.admin.Status().Update(e.ctx, rewritten); err == nil {
		t.Fatal("the API server let the record be rewritten")
	}
	if operation, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: overWorkload(e.installation(2, "late", "")), Consumer: e.admin, Image: picked}); err != nil || operation == nil {
		t.Fatalf("an Installation created after the record = %v, %v", operation, err)
	}
}

// TestAnAdoptedAllocationWithoutItsRecordWaits loses the status write of the
// list taken after the bind, and then reads the allocation from before
// another writer recorded it. Neither installs: the first returns the write's
// error, and the second fails on the allocation's resource version.
func TestAnAdoptedAllocationWithoutItsRecordWaits(t *testing.T) {
	e := startEnv(t)
	bound, picked := e.adoptedTarget(&[]string{})
	created := e.installation(1, "pending", "")
	created.UID = ""
	if err := e.admin.Create(e.ctx, created); err != nil {
		t.Fatal(err)
	}
	lost := errors.New("the status write was lost")
	provider := e.allocator.Provider
	e.allocator.Provider = losingStatus{Client: provider, err: lost}
	if _, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: e.installation(1, "pending", ""), Consumer: e.admin, Image: picked}); !errors.Is(err, lost) {
		t.Fatalf("a lost record = %v, want %v", err, lost)
	}
	e.allocator.Provider = provider
	if got := e.read(bound).Status.InstallationsSeenAfterBind; got != nil {
		t.Fatalf("a lost write recorded %v", *got)
	}

	stale := e.read(bound)
	if err := e.allocator.RecordInstallationsAfterBind(e.ctx, e.read(bound), e.admin); err != nil {
		t.Fatal(err)
	}
	if _, err := e.allocator.Install(e.ctx, stale, Installation{Installation: e.installation(2, "after", ""), Consumer: e.admin, Image: picked}); !apierrors.IsConflict(err) {
		t.Fatalf("a stale allocation = %v, want a conflict", err)
	}
	if got := e.operations(bound.Spec.DeviceRef.Name)["DeviceInstallation"]; got != 0 {
		t.Fatalf("an unrecorded allocation created %d operations", got)
	}
	if _, err := e.allocator.Install(e.ctx, e.read(bound), Installation{Installation: e.installation(1, "pending", ""), Consumer: e.admin, Image: picked}); !errors.Is(err, ErrCreatedBeforeAdoption) {
		t.Fatalf("the Installation the record names = %v, want %v", err, ErrCreatedBeforeAdoption)
	}
}

// losingStatus is a client whose status patches fail.
type losingStatus struct {
	client.Client
	err error
}

func (c losingStatus) Status() client.SubResourceWriter {
	return losingWriter{SubResourceWriter: c.Client.Status(), err: c.err}
}

type losingWriter struct {
	client.SubResourceWriter
	err error
}

func (w losingWriter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return w.err
}
