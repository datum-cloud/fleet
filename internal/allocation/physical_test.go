package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/simwork"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type handoffSite struct {
	delivery.Site
	deliveries int
}

func (remote *handoffSite) Deliver(context.Context, site.Assignment, *site.Payload) error {
	remote.deliveries++
	return nil
}

type provenWipe struct{ simwork.Wipe }

func (k provenWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	result, err := k.Wipe.Run(ctx, work)
	if err != nil {
		return nil, err
	}
	var spec ops.DeviceWipeSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return nil, err
	}
	evidence := result.(ops.WipeEvidence)
	for _, drive := range spec.Drives {
		evidence.Drives = append(evidence.Drives, ops.DriveWipeEvidence{Name: drive.Name, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes,
			Method: ops.MethodOverwrite, Verify: ops.VerifyFull, OverwrittenBytes: drive.CapacityBytes, VerifiedBytes: drive.CapacityBytes})
	}
	return evidence, nil
}

func unverified(t *testing.T) (*env, *inventory.Device, *fleetv1.MachineAllocation) {
	t.Helper()
	env := startEnv(t)
	device := env.server(1)
	for index := range device.Status.Discovery.Inventory.Systems {
		if system := &device.Status.Discovery.Inventory.Systems[index]; system.Storage != nil {
			system.Storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
		}
	}
	if err := env.admin.Status().Update(env.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := env.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: cleaning.StorageOf(device).Drives[0].SerialNumber}
	if err := env.admin.Update(env.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	env.allocator.PhysicalHTTPS, env.allocator.UnverifiedHandoff = true, true
	env.loop.Coordinator.Config.UnverifiedHandoff = true
	first, err := env.allocator.Allocate(env.ctx, env.request(1))
	if err != nil {
		t.Fatal(err)
	}
	if first.Spec.CleanHandoff != nil {
		t.Fatalf("allocation = %+v", first.Spec)
	}
	return env, device, first
}

func TestPhysicalHTTPSInstallAdmission(t *testing.T) {
	env := startEnv(t)
	device := env.server(1)
	storage := cleaning.StorageOf(device)
	storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := env.admin.Status().Update(env.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := env.capacity(device.Name)
	target := &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
	capacity.Spec.HTTPSInstall = target
	if err := env.admin.Update(env.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	env.runner.Kinds["DeviceWipe"] = provenWipe{}
	env.allocator.PhysicalHTTPS = true
	if _, err := env.allocator.Allocate(env.ctx, env.request(2)); !errors.Is(err, ErrPhysicalInputs) {
		t.Fatalf("allocation without prior wipe: %v", err)
	}
	if state := env.custody(device.Name); state.Spec.Holder.Type != ops.HolderNone {
		t.Fatal("failed allocation claimed custody")
	}
	env.allocator.PhysicalHTTPS = false
	previous, err := env.allocator.Allocate(env.ctx, env.request(1))
	if err != nil {
		t.Fatal(err)
	}
	env.release(previous, machine(1))
	env.allocator.PhysicalHTTPS = true
	state := env.custody(device.Name)
	if err := env.allocator.Custody.ClaimAfterWipe(env.ctx, device.Name, device.UID, "wrong-handoff", state.Spec.LastResult.Name, state.Spec.Fence-1); !errors.Is(err, custody.ErrUnavailable) {
		t.Fatalf("stale wipe fence: %v", err)
	}
	reset := &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-bmcreset-", Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}, Spec: ops.DeviceBMCResetSpec{
		OperationEnvelope:  ops.OperationEnvelope{Creator: ops.Creator{Username: "staff@example.com", UID: "staff-uid"}, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "the BMC stopped answering"}}},
		ExpectedSystemUUID: device.Spec.Identity.SystemUUID}}
	if err := env.admin.Create(env.ctx, reset); err != nil {
		t.Fatal(err)
	}
	for env.custody(device.Name).Spec.ActiveOperation == nil {
		if outcome, err := env.loop.Coordinator.Reconcile(env.ctx, device.Name); err != nil || !outcome.Changed {
			t.Fatalf("the BMC reset was not admitted: %+v, %v", outcome, err)
		}
	}
	active := env.custody(device.Name).Spec.ActiveOperation
	sent, answered := metav1.NewTime(time.Now().Add(-time.Minute)), metav1.Now()
	evidence, err := json.Marshal(ops.BMCResetEvidence{Method: ops.BMCResetRedfish, SystemBefore: ops.BMCSystemUnanswered, ResetType: ops.ManagerForceRestart, RequestSentAt: &sent, SystemAnsweredAt: &answered, Proof: ops.BMCResetSystemRecovered})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.loop.Coordinator.AcceptResult(env.ctx, custody.SiteResult{Site: siteName, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded, Evidence: evidence}); err != nil {
		t.Fatal(err)
	}
	if after := env.custody(device.Name).Spec; after.Fence <= state.Spec.Fence || after.LastBMCResult == nil || after.LastBMCResult.Phase != ops.PhaseSucceeded {
		t.Fatalf("the BMC reset did not run between the wipe and the next allocation: %+v", after)
	}
	allocation, err := env.allocator.Allocate(env.ctx, env.request(2))
	if err != nil {
		t.Fatal(err)
	}
	if allocation.Spec.CleanHandoff == nil || allocation.Spec.CleanHandoff.Wipe != state.Spec.LastResult.Name || allocation.Spec.CleanHandoff.Fence != state.Spec.Fence || allocation.Spec.HTTPSInstall == nil || allocation.Spec.HTTPSInstall.BootMACAddress != device.Spec.Interfaces[0].MACAddress || !slices.Equal(allocation.Spec.TargetDisks, []string{httpsboot.TargetDisk(target.TargetDiskSerial)}) {
		t.Fatalf("incorrect pinned allocation: %+v", allocation.Spec)
	}
	request := Installation{Installation: env.installation(2, "physical-example", ""), Image: image()}
	if _, err := env.allocator.Install(env.ctx, allocation, request); !errors.Is(err, ErrPhysicalInputs) || !errors.Is(err, ErrImageUnusable) {
		t.Fatalf("missing artifacts: %v", err)
	}
	artifacts := &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}
	request.Image.Definition.HTTPSInstall = artifacts
	operation, err := env.allocator.Install(env.ctx, allocation, request)
	if err != nil {
		t.Fatal(err)
	}
	if operation.Spec.HTTPSInstall == nil || *operation.Spec.HTTPSInstall != *allocation.Spec.HTTPSInstall || !slices.Equal(operation.Spec.TargetDisks, allocation.Spec.TargetDisks) || operation.Spec.Image.Digest != imageDigest || !slices.Equal(operation.Spec.Image.Downloads, []ops.DownloadInput{{Name: httpsboot.OSDownloadName, Reference: artifacts.OSReference}}) {
		t.Fatalf("incorrect operation: %+v", operation.Spec)
	}
	if operation.Spec.Hostname != allocation.Spec.MachineRef.Name || operation.Spec.Hostname == "" {
		t.Fatalf("hostname %q; want the Machine's name %q", operation.Spec.Hostname, allocation.Spec.MachineRef.Name)
	}
	if again, err := env.allocator.Install(env.ctx, allocation, request); err != nil || again.UID != operation.UID {
		t.Fatalf("replay: %v", err)
	}
	artifacts.OSReference = "https://images.example/os.raw@sha256:" + strings.Repeat("c", 64)
	if _, err := env.allocator.Install(env.ctx, allocation, request); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed download on replay: %v", err)
	}
	for {
		outcome, err := env.loop.Coordinator.Reconcile(env.ctx, device.Name)
		if err != nil {
			t.Fatal(err)
		}
		if !outcome.Changed {
			break
		}
	}
	remote := &handoffSite{Site: env.site}
	courier := env.loop.Courier
	courier.Sites.Sites[siteName] = remote
	before := env.device(device.Name)
	env.addDrive(device.Name, "disk-1")
	var refusal *custody.Refusal
	if err := courier.Deliver(env.ctx, device.Name); !errors.As(err, &refusal) || refusal.Reason != custody.ReasonTargetDisks || remote.deliveries != 0 {
		t.Fatalf("dispatch after an uncleaned drive appeared: delivered=%d err=%v", remote.deliveries, err)
	}
	current := env.device(device.Name)
	current.Status.Discovery = before.Status.Discovery
	observed := current.Status.Discovery.Inventory.ObservedAt
	current.Status.Discovery.Inventory.ObservedAt.Time = time.Now().Add(-2 * custody.DefaultDiscoveryMaxAge)
	if err := env.admin.Status().Update(env.ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := courier.Deliver(env.ctx, device.Name); !errors.As(err, &refusal) || refusal.Reason != custody.ReasonDiscoveryNotCurrent || remote.deliveries != 0 {
		t.Fatalf("dispatch with stale matching inventory: delivered=%d err=%v", remote.deliveries, err)
	}
	current.Status.Discovery.Inventory.ObservedAt = observed
	if err := env.admin.Status().Update(env.ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := courier.Deliver(env.ctx, device.Name); err != nil || remote.deliveries != 1 {
		t.Fatalf("dispatch with original inventory: delivered=%d err=%v", remote.deliveries, err)
	}
}

func TestPhysicalTargetUsesNamedInterfaceAndExactCoveredSerial(t *testing.T) {
	device := &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(200)}, Interfaces: []inventory.Interface{{Name: "other", MACAddress: "02:00:00:00:00:01"}, {Name: "uplink", MACAddress: "02-AA-BB-CC-DD-EE"}}}}
	target := &fleetv1.HTTPSInstallTarget{BootInterface: "uplink", TargetDiskSerial: "serial-Z"}
	drive := ops.ManifestDrive{Name: "disk-1", SerialNumber: "serial-Z", Rule: "covered", CapacityBytes: httpsboot.DefaultMinDiskBytes}
	drives := []ops.ManifestDrive{{Name: "disk-0", SerialNumber: "serial-A"}, drive}
	pin, err := pinPhysicalTarget(target, device, drives)
	if err != nil || pin.BootMACAddress != "02:aa:bb:cc:dd:ee" {
		t.Fatalf("pin=%+v err=%v", pin, err)
	}
	for name, invalid := range map[string][]ops.ManifestDrive{"absent": drives[:1], "duplicate": {drive, drive}, "too small": {{SerialNumber: "serial-Z", Rule: "covered", CapacityBytes: 1}}, "no cleaning rule": {{SerialNumber: "serial-Z", CapacityBytes: httpsboot.DefaultMinDiskBytes}}} {
		t.Run(name, func(t *testing.T) {
			if _, err := pinPhysicalTarget(target, device, invalid); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	device.Spec.Interfaces[0].MACAddress = pin.BootMACAddress
	if _, err := pinPhysicalTarget(target, device, drives); err == nil {
		t.Fatal("accepted shared MAC")
	}
}

// A server nobody has held binds with no clean handoff, only when the manager
// says so. The same input otherwise still needs a prior wipe.
func TestPhysicalUnverifiedHandoffBindsWithoutAWipe(t *testing.T) {
	env := startEnv(t)
	device := env.server(1)
	storage := cleaning.StorageOf(device)
	// StorageOf returns a copy, so the capacity is set on the stored system.
	for index := range device.Status.Discovery.Inventory.Systems {
		if system := &device.Status.Discovery.Inventory.Systems[index]; system.Storage != nil {
			system.Storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
		}
	}
	if err := env.admin.Status().Update(env.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := env.capacity(device.Name)
	target := &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
	capacity.Spec.HTTPSInstall = target
	if err := env.admin.Update(env.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	env.allocator.PhysicalHTTPS = true

	if _, err := env.allocator.Allocate(env.ctx, env.request(1)); !errors.Is(err, ErrPhysicalInputs) {
		t.Fatalf("allocation without a wipe or the setting: %v", err)
	}
	if state := env.custody(device.Name); state.Spec.Holder.Type != ops.HolderNone {
		t.Fatal("a refused allocation claimed custody")
	}

	env.allocator.UnverifiedHandoff = true
	allocation, err := env.allocator.Allocate(env.ctx, env.request(1))
	if err != nil {
		t.Fatal(err)
	}
	spec := allocation.Spec
	if spec.CleanHandoff != nil || spec.HTTPSInstall == nil || spec.HTTPSInstall.BootMACAddress != device.Spec.Interfaces[0].MACAddress || !slices.Equal(spec.TargetDisks, []string{httpsboot.TargetDisk(target.TargetDiskSerial)}) {
		t.Fatalf("allocation = %+v", spec)
	}
	if holder := env.custody(device.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != allocation.Name {
		t.Fatalf("holder = %+v", holder)
	}
	// Binding again finds the same allocation and claims nothing more.
	if again, err := env.allocator.Allocate(env.ctx, env.request(1)); err != nil || again.Name != allocation.Name {
		t.Fatalf("second allocate = %v, %v", again, err)
	}
}

// The setting skips the wipe proof when a physical server is bound. It does
// not open the way back: a server released under it stays held for its
// release, and is offered to no one, until a wipe of it has succeeded. The
// next project then binds it with that wipe's proof, whatever the setting.
func TestPhysicalUnverifiedHandoffReleaseStillNeedsAVerifiedWipe(t *testing.T) {
	env := startEnv(t)
	device := env.server(1)
	storage := cleaning.StorageOf(device)
	for index := range device.Status.Discovery.Inventory.Systems {
		if system := &device.Status.Discovery.Inventory.Systems[index]; system.Storage != nil {
			system.Storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
		}
	}
	if err := env.admin.Status().Update(env.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := env.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
	if err := env.admin.Update(env.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	env.allocator.PhysicalHTTPS, env.allocator.UnverifiedHandoff = true, true
	first, err := env.allocator.Allocate(env.ctx, env.request(1))
	if err != nil {
		t.Fatal(err)
	}
	if first.Spec.CleanHandoff != nil || first.Spec.AllocationOnly {
		t.Fatalf("allocation = %+v", first.Spec)
	}

	// The site accepts the wipe and never reports a result.
	env.runner.Kinds["DeviceWipe"] = provenWipe{}
	env.site.mu.Lock()
	env.site.holdDeliver = true
	env.site.mu.Unlock()
	env.until("the release waits for its wipe", func() bool {
		if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(first), first); err != nil {
			t.Fatal(err)
		}
		if released, err := env.allocator.Release(env.ctx, first, machine(1)); released {
			t.Fatal("the allocation was released with no wipe")
		} else if err != nil {
			t.Logf("release: %v", err)
		}
		active := env.custody(device.Name).Spec.ActiveOperation
		return active != nil && active.Kind == "DeviceWipe"
	})
	for range 5 {
		if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(first), first); err != nil {
			t.Fatal(err)
		}
		if released, _ := env.allocator.Release(env.ctx, first, machine(1)); released {
			t.Fatal("the allocation was released with no wipe")
		}
		if err := env.loop.Pass(env.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
	}
	state := env.custody(device.Name)
	if holder := state.Spec.Holder; holder.Type != ops.HolderRelease || !slices.Contains(holder.OpenGates, ops.GateCleaning) || Free(state, env.device(device.Name)) {
		t.Fatalf("holder with no wipe = %+v", holder)
	}
	if second, err := env.allocator.Allocate(env.ctx, env.request(2)); err == nil {
		t.Fatalf("another project bound the unwiped server: %+v", second.Spec)
	}
	if holder := env.custody(device.Name).Spec.Holder; holder.Type != ops.HolderRelease || holder.AllocationRef == nil || holder.AllocationRef.Name != first.Name {
		t.Fatalf("holder after the refused bind = %+v", holder)
	}

	// Once the wipe runs and succeeds, the server is free, and custody's
	// last result is that wipe at the current fence.
	env.site.mu.Lock()
	env.site.holdDeliver = false
	env.site.mu.Unlock()
	env.release(first, machine(1))
	state = env.custody(device.Name)
	if last := state.Spec.LastResult; state.Spec.Holder.Type != ops.HolderNone || last == nil || last.Kind != "DeviceWipe" || last.Phase != ops.PhaseSucceeded || last.Fence != state.Spec.Fence {
		t.Fatalf("custody after the release = %+v", state.Spec)
	}
	second, err := env.allocator.Allocate(env.ctx, env.request(2))
	if err != nil {
		t.Fatal(err)
	}
	if second.Spec.CleanHandoff == nil || second.Spec.CleanHandoff.Wipe != state.Spec.LastResult.Name {
		t.Fatalf("the next project binds with no proof: %+v", second.Spec)
	}
	if holder := env.custody(device.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != second.Name {
		t.Fatalf("holder after the wipe = %+v", holder)
	}
}

// TestPhysicalUnverifiedHandoffFreesNoServerOnAPlanEchoedBack gives a physical
// server a wipe whose evidence only repeats the plan's drive names, as a
// simulated site's does. The wipe is recorded, and the server stays held.
func TestPhysicalUnverifiedHandoffFreesNoServerOnAPlanEchoedBack(t *testing.T) {
	env, device, first := unverified(t)
	env.releaseUntilWipeFails(first, machine(1), "the server was freed on evidence that names no drive's serial number")
	env.requireReleaseStillOpen(device, first)
	if second, err := env.allocator.Allocate(env.ctx, env.request(2)); err == nil {
		t.Fatalf("another project bound the server: %+v", second.Spec)
	}
}

// TestAWipeWorkerThatArrivesLateStartsNoWipeByItself releases a server at a
// site with no wipe worker until its release gave up, and then gives the site
// one. The server stays held for a person, and nothing is erased.
func TestAWipeWorkerThatArrivesLateStartsNoWipeByItself(t *testing.T) {
	env, device, first := unverified(t)
	delete(env.runner.Kinds, "DeviceWipe")
	env.releaseUntilWipeFails(first, machine(1), "the server was freed by a site that cannot wipe it")
	env.requireEveryWipeStepFailed(first, site.ReasonUnsupportedKind)
	env.runner.Kinds["DeviceWipe"] = provenWipe{}
	for range 5 {
		if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(first), first); err != nil {
			t.Fatal(err)
		}
		if released, err := env.allocator.Release(env.ctx, first, machine(1)); released || !errors.Is(err, ErrWipeFailed) {
			t.Fatalf("release = %v, %v", released, err)
		}
		if err := env.loop.Pass(env.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
	}
	env.requireEveryWipeStepFailed(first, site.ReasonUnsupportedKind)
	if err := env.admin.Get(env.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(first.Name, maxWipeSteps+1)}, &ops.DeviceWipe{}); err == nil {
		t.Fatal("the new worker got a wipe nobody asked for")
	}
	env.requireReleaseStillOpen(device, first)
}

// TestCommissioningEndsTheHandoffAWipeProved commissions a server whose
// release wiped it. The wipe is no longer custody's current result once the
// commissioning is admitted, so no install Machine gets the server, with or
// without the unverified handoff setting: a server that was wiped was held.
func TestCommissioningEndsTheHandoffAWipeProved(t *testing.T) {
	env := startEnv(t)
	device := env.server(1)
	cleaning.StorageOf(device).Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := env.admin.Status().Update(env.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := env.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: cleaning.StorageOf(device).Drives[0].SerialNumber}
	if err := env.admin.Update(env.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	env.runner.Kinds["DeviceWipe"] = provenWipe{}
	previous, err := env.allocator.Allocate(env.ctx, env.request(1))
	if err != nil {
		t.Fatal(err)
	}
	env.release(previous, machine(1))
	env.allocator.PhysicalHTTPS = true
	if handoff, err := env.allocator.cleanHandoff(env.ctx, env.device(device.Name), previous.Spec.CleaningPolicy, previous.Spec.Drives); err != nil || handoff == nil {
		t.Fatalf("the release's wipe proves no handoff, so nothing is tested: %+v, %v", handoff, err)
	}

	commissioning, err := custody.NewCommissioning(env.device(device.Name), env.plan, ops.Creator{Username: "staff@example.com", UID: "staff-uid"}, "qualify a wiped server")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.admin.Create(env.ctx, commissioning); err != nil {
		t.Fatal(err)
	}
	for env.custody(device.Name).Spec.ActiveOperation == nil {
		if outcome, err := env.loop.Coordinator.Reconcile(env.ctx, device.Name); err != nil || !outcome.Changed {
			t.Fatalf("the commissioning was not admitted: %+v, %v", outcome, err)
		}
	}
	if state := env.custody(device.Name).Spec; custody.CurrentResult(&state) != nil {
		t.Fatalf("the wipe is still current once the commissioning is admitted: %+v", state)
	}
	for pass := 0; !Free(env.custody(device.Name), env.device(device.Name)); pass++ {
		if pass == 50 {
			t.Fatalf("the commissioning did not finish: %+v", env.custody(device.Name).Spec)
		}
		if err := env.loop.Pass(env.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if last := env.custody(device.Name).Spec.LastResult; last == nil || last.Kind != "DeviceCommissioning" || last.Phase != ops.PhaseSucceeded {
		t.Fatalf("the latest result = %+v, want a finished commissioning", last)
	}
	for _, unverified := range []bool{false, true} {
		env.allocator.UnverifiedHandoff = unverified
		if next, err := env.allocator.Allocate(env.ctx, env.request(2)); !errors.Is(err, ErrPhysicalInputs) || !strings.Contains(err.Error(), "no current successful wipe") {
			t.Errorf("unverified handoff %v: the next Machine's request = %+v, %v", unverified, next, err)
		}
	}
}

// TestPhysicalUnverifiedHandoffNeverReachesAServerThatWasHeld frees a server
// by hand, with no wipe, as staff with write access to custody could. The
// setting must not let another project have it, at the bind or at the claim.
func TestPhysicalUnverifiedHandoffNeverReachesAServerThatWasHeld(t *testing.T) {
	env, device, first := unverified(t)
	if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(first), first); err != nil {
		t.Fatal(err)
	}
	first.Status.Phase = fleetv1.AllocationReleased
	if err := env.admin.Status().Update(env.ctx, first); err != nil {
		t.Fatal(err)
	}
	state := env.custody(device.Name)
	state.Spec.Holder, state.Spec.Fence = ops.Holder{Type: ops.HolderNone}, state.Spec.Fence+1
	if err := env.admin.Update(env.ctx, state); err != nil {
		t.Fatal(err)
	}
	if !Free(env.custody(device.Name), env.device(device.Name)) {
		t.Fatal("custody does not read free, so nothing is tested")
	}
	if second, err := env.allocator.Allocate(env.ctx, env.request(2)); !errors.Is(err, ErrPhysicalInputs) {
		t.Fatalf("another project's request for the unwiped server = %+v, %v", second, err)
	}
	if err := env.allocator.Custody.ClaimNeverHeld(env.ctx, device.Name, device.UID, "allocation-of-another-project"); !errors.Is(err, custody.ErrUnavailable) {
		t.Fatalf("a claim of the unwiped server = %v", err)
	}
	if !Free(env.custody(device.Name), env.device(device.Name)) {
		t.Fatal("a refused bind took the server")
	}

	if err := env.admin.Delete(env.ctx, first); err != nil {
		t.Fatal(err)
	}
	if second, err := env.allocator.Allocate(env.ctx, env.request(2)); !errors.Is(err, ErrPhysicalInputs) {
		t.Fatalf("another project's request once the allocation's record was deleted = %+v, %v", second, err)
	}
}

// TestStaffReinstallAUsedServerAndNoCustomerGetsItWithoutAWipe reinstalls a
// server whose release failed and whom staff then freed by hand. The staff
// installation is admitted, sent to the site and finishes, whatever the
// unverified handoff setting. The next project still cannot bind the server.
func TestStaffReinstallAUsedServerAndNoCustomerGetsItWithoutAWipe(t *testing.T) {
	env, device, first := unverified(t)
	delete(env.runner.Kinds, "DeviceWipe")
	env.releaseUntilWipeFails(first, machine(1), "the server was freed by a site that cannot wipe it")
	if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(first), first); err != nil {
		t.Fatal(err)
	}
	first.Status.Phase = fleetv1.AllocationReleased
	if err := env.admin.Status().Update(env.ctx, first); err != nil {
		t.Fatal(err)
	}
	state := env.custody(device.Name)
	state.Spec.Holder, state.Spec.Fence = ops.Holder{Type: ops.HolderNone}, state.Spec.Fence+1
	if err := env.admin.Update(env.ctx, state); err != nil {
		t.Fatal(err)
	}
	remote := &handoffSite{Site: env.site}
	env.loop.Courier.Sites.Sites[siteName] = remote
	serial := cleaning.StorageOf(device).Drives[0].SerialNumber
	digest := "sha256:" + strings.Repeat("b", 64)
	for round, setting := range []bool{true, false} {
		env.allocator.UnverifiedHandoff, env.loop.Coordinator.Config.UnverifiedHandoff = setting, setting
		staff := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-install-", Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}, Spec: ops.DeviceInstallationSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "staff@example.com", UID: "staff-uid"}, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "reinstall a used server"}}},
			Image:             ops.ImageInput{Name: "example-os", Digest: imageDigest, FirmwareModes: []string{"UEFI"}, Downloads: []ops.DownloadInput{{Name: httpsboot.OSDownloadName, Reference: "https://images.example/os.raw@" + digest}}},
			BootInterface:     device.Spec.Interfaces[0].Name, TargetDisks: []string{httpsboot.TargetDisk(serial)}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}}}
		if err := env.admin.Create(env.ctx, staff); err != nil {
			t.Fatal(err)
		}
		settle := func() {
			t.Helper()
			for changed := true; changed; {
				outcome, err := env.loop.Coordinator.Reconcile(env.ctx, device.Name)
				if err != nil {
					t.Fatal(err)
				}
				changed = outcome.Changed
			}
			if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(staff), staff); err != nil {
				t.Fatal(err)
			}
		}
		settle()
		active := env.custody(device.Name).Spec.ActiveOperation
		if staff.Status.Phase != ops.PhaseAdmitted || active == nil || active.Name != staff.Name {
			t.Fatalf("setting %v: the staff installation = %+v", setting, staff.Status)
		}
		if err := env.loop.Courier.Deliver(env.ctx, device.Name); err != nil || remote.deliveries != round+1 {
			t.Fatalf("setting %v: dispatched %d times, %v", setting, remote.deliveries, err)
		}
		at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
		evidence, err := json.Marshal(ops.InstallationEvidence{Steps: []ops.StepEvidence{{Name: "install-report-verified", CompletedAt: at}},
			FirstBoot: &ops.FirstBootEvidence{SystemUUID: strings.ToLower(staff.Status.Snapshot.SystemUUID), RootDiskSerial: serial, ImageDigest: digest, BootMode: "UEFI", ReportedAt: at, From: "192.0.2.22"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := env.loop.Coordinator.AcceptResult(env.ctx, custody.SiteResult{Site: siteName, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded, Evidence: evidence}); err != nil {
			t.Fatal(err)
		}
		settle()
		if staff.Status.Phase != ops.PhaseSucceeded || !Free(env.custody(device.Name), env.device(device.Name)) {
			t.Fatalf("setting %v: the staff installation ended %+v", setting, staff.Status)
		}
		// The site still cannot wipe, so the server is refused for that
		// first. A site that wipes is no reason to bind it either.
		if next, err := env.allocator.Allocate(env.ctx, env.request(2)); !errors.Is(err, ErrNoReleaseWipe) {
			t.Fatalf("setting %v: another project's request at a site that cannot wipe = %+v, %v", setting, next, err)
		}
		sites := env.allocator.Sites
		env.allocator.Sites = wiping{sites}
		if next, err := env.allocator.Allocate(env.ctx, env.request(2)); !errors.Is(err, ErrPhysicalInputs) {
			t.Fatalf("setting %v: another project's request after the staff installation = %+v, %v", setting, next, err)
		}
		env.allocator.Sites = sites
	}
}

// TestAWipeProofDoesNotOutliveItsDrivesUseElsewhere frees a wiped server, and
// then its drive is read in a server another customer holds and is back
// before anyone asks for the first server. Discovery never reads the first
// server without the drive.
func TestAWipeProofDoesNotOutliveItsDrivesUseElsewhere(t *testing.T) {
	for _, test := range []struct {
		name  string
		read  time.Duration
		bound bool
	}{{"after the wipe", time.Minute, false}, {"only before the wipe", -time.Hour, true}} {
		t.Run(test.name, func(t *testing.T) {
			env := startEnv(t)
			device := env.server(1)
			storage := cleaning.StorageOf(device)
			storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
			if err := env.admin.Status().Update(env.ctx, device); err != nil {
				t.Fatal(err)
			}
			capacity := env.capacity(device.Name)
			capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
			if err := env.admin.Update(env.ctx, capacity); err != nil {
				t.Fatal(err)
			}
			env.runner.Kinds["DeviceWipe"] = provenWipe{}
			first, err := env.allocator.Allocate(env.ctx, env.request(1))
			if err != nil {
				t.Fatal(err)
			}
			env.release(first, machine(1))
			env.allocator.PhysicalHTTPS = true

			other := env.server(2)
			if err := env.loop.Coordinator.Claim(env.ctx, other.Name, other.UID, "allocation-of-customer-2"); err != nil {
				t.Fatal(err)
			}
			own := cleaning.StorageOf(other).Drives[0].SerialNumber
			finished := env.custody(device.Name).Spec.LastResult.FinishedAt
			for _, read := range []struct {
				serial string
				at     time.Duration
			}{{storage.Drives[0].SerialNumber, test.read}, {own, test.read + time.Second}} {
				other = env.device(other.Name)
				other.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = read.serial
				other.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(finished.Add(read.at))
				if err := env.admin.Status().Update(env.ctx, other); err != nil {
					t.Fatal(err)
				}
				if err := env.loop.Pass(env.ctx); err != nil {
					t.Fatal(err)
				}
			}
			bound, err := env.allocator.Allocate(env.ctx, env.request(3))
			if test.bound && (err != nil || bound.Spec.CleanHandoff == nil) || !test.bound && !errors.Is(err, ErrInsufficientCapacity) {
				t.Fatalf("the next customer's request = %+v, %v", bound, err)
			}
			if !test.bound {
				if available := apiMeta.FindStatusCondition(env.capacity(device.Name).Status.Conditions, custody.ConditionAvailable); available == nil || available.Status != metav1.ConditionFalse || available.Reason != "WipeProofEnded" || !strings.Contains(available.Message, other.Name) {
					t.Fatalf("the capacity says %+v", available)
				}
			}
			if wipe := (&ops.DeviceWipe{}); env.admin.Get(env.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(first.Name, 1)}, wipe) != nil || wipe.Status.Phase != ops.PhaseSucceeded {
				t.Fatalf("the wipe's own record changed: %+v", wipe.Status)
			}
		})
	}
}

// wiped returns a physical server that a release wiped and freed.
func wiped(t *testing.T) (*env, *inventory.Device) {
	t.Helper()
	env := startEnv(t)
	device := env.server(1)
	storage := cleaning.StorageOf(device)
	storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := env.admin.Status().Update(env.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := env.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
	if err := env.admin.Update(env.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	env.runner.Kinds["DeviceWipe"] = provenWipe{}
	first, err := env.allocator.Allocate(env.ctx, env.request(1))
	if err != nil {
		t.Fatal(err)
	}
	env.release(first, machine(1))
	env.allocator.PhysicalHTTPS = true
	return env, device
}

// TestARefusedClaimIsLogged ends the proof of a wipe after an allocation was
// made on it and before custody is claimed. The allocation goes, so the log is
// where staff learn why.
func TestARefusedClaimIsLogged(t *testing.T) {
	env, device := wiped(t)
	capacity, current := env.capacity(device.Name), env.device(device.Name)
	made, err := env.allocator.newAllocation(env.ctx, env.request(2), capacity, current, fleetv1.Hardware{}, "fleet-machine-602")
	if err != nil {
		t.Fatal(err)
	}
	env.create(made)
	state := env.custody(device.Name)
	proof := made.Spec.CleanHandoff
	state.Spec.WipeProof = &ops.WipeProof{Wipe: proof.Wipe, Fence: proof.Fence, Began: metav1.Now(), Ended: "EXAMPLE-WHY-IT-ENDED"}
	if err := env.admin.Update(env.ctx, state); err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	ctx := log.IntoContext(env.ctx, funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{}))
	if held, err := env.allocator.claim(ctx, made); err != nil || held {
		t.Fatalf("claim = %v, %v", held, err)
	}
	if !strings.Contains(logged.String(), "EXAMPLE-WHY-IT-ENDED") || !strings.Contains(logged.String(), made.Name) {
		t.Fatalf("the log says %q", logged.String())
	}
}

// TestAUsedServerWhoseCustodyWasDeletedByHandIsOfferedAgain deletes the
// custody of a wiped server. Custody is kept for its mark and is still
// Terminating when the next customer asks.
func TestAUsedServerWhoseCustodyWasDeletedByHandIsOfferedAgain(t *testing.T) {
	env, device := wiped(t)
	if err := env.admin.Delete(env.ctx, env.custody(device.Name)); err != nil {
		t.Fatal(err)
	}
	if err := env.loop.Pass(env.ctx); err != nil {
		t.Fatal(err)
	}
	if state := env.custody(device.Name); state == nil || state.DeletionTimestamp.IsZero() {
		t.Fatalf("custody = %+v, so nothing is tested", state)
	}
	if bound, err := env.allocator.Allocate(env.ctx, env.request(2)); err != nil || bound.Spec.CleanHandoff == nil {
		t.Fatalf("the next customer's request = %+v, %v", bound, err)
	}
}

// TestTheNextReleaseReplacesAnEndedProof ends the proof a customer's server
// was claimed on. The release of that server wipes it again, and the next
// customer is bound on the new wipe.
func TestTheNextReleaseReplacesAnEndedProof(t *testing.T) {
	env, device := wiped(t)
	second, err := env.allocator.Allocate(env.ctx, env.request(2))
	if err != nil {
		t.Fatal(err)
	}
	state := env.custody(device.Name)
	if proof := state.Spec.WipeProof; proof == nil || proof.Wipe != second.Spec.CleanHandoff.Wipe || proof.Fence != second.Spec.CleanHandoff.Fence || len(proof.DriveSerials) != 1 {
		t.Fatalf("custody records %+v for %+v", state.Spec.WipeProof, second.Spec.CleanHandoff)
	}
	state.Spec.WipeProof.Ended = "a drive moved"
	if err := env.admin.Update(env.ctx, state); err != nil {
		t.Fatal(err)
	}
	env.release(second, machine(2))
	third, err := env.allocator.Allocate(env.ctx, env.request(3))
	if err != nil || third.Spec.CleanHandoff.Wipe == second.Spec.CleanHandoff.Wipe {
		t.Fatalf("the next customer's request = %+v, %v", third, err)
	}
	if proof := env.custody(device.Name).Spec.WipeProof; proof.Ended != "" || proof.Wipe != third.Spec.CleanHandoff.Wipe {
		t.Fatalf("custody records %+v", proof)
	}
}

// TestAPhysicalImageRefusalSaysWhetherAnotherImageHelps tells an image the
// server cannot take from a server that has no HTTPS install target.
func TestAPhysicalImageRefusalSaysWhetherAnotherImageHelps(t *testing.T) {
	target := &ops.HTTPSInstallInput{BootMACAddress: "02:00:00:00:00:01"}
	artifacts := &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}
	for name, test := range map[string]struct {
		target    *ops.HTTPSInstallInput
		artifacts *fleetv1.HTTPSInstallArtifacts
		firmware  string
		image     bool
	}{
		"the server has no target":       {nil, artifacts, fleetv1.FirmwareUEFI, false},
		"the image has no HTTPS files":   {target, nil, fleetv1.FirmwareUEFI, true},
		"the image does not boot UEFI":   {target, artifacts, "BIOS", true},
		"the image's download is broken": {target, &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw"}, fleetv1.FirmwareUEFI, true},
	} {
		request := Installation{Image: image()}
		request.Image.Definition.HTTPSInstall = test.artifacts
		spec := &ops.DeviceInstallationSpec{Image: ops.ImageInput{FirmwareModes: []string{test.firmware}}}
		err := physicalImage(fleetv1.MachineAllocationSpec{HTTPSInstall: test.target}, request, spec)
		if !errors.Is(err, ErrPhysicalInputs) || errors.Is(err, ErrImageUnusable) != test.image {
			t.Errorf("%s: %v, want an image at fault: %t", name, err, test.image)
		}
	}
}
