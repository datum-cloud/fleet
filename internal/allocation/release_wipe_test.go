package allocation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/serverstatus"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
)

// unwiping is a site that does not report that it runs release wipes.
type unwiping struct{ custody.Sites }

func (unwiping) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return custody.WipeCapability{}, nil
}

// wiping is a site that reports that it overwrites any drive.
type wiping struct{ custody.Sites }

func (wiping) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return site.OverwriteWipe, nil
}

// nvmeOnly is a site that erases NVMe drives only, as an HTTPS site does.
type nvmeOnly struct{ custody.Sites }

func (nvmeOnly) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return custody.WipeCapability{Protocols: []ops.DriveProtocol{ops.ProtocolNVMe}, Methods: []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase}, MaxDrives: httpsboot.MaxEraseDisks}, nil
}

// canarySite is an HTTPS site that also checks a block erase by Canary
// samples, as a hardware site from the build that runs them does.
type canarySite struct{ custody.Sites }

func (canarySite) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return custody.WipeCapability{Protocols: []ops.DriveProtocol{ops.ProtocolNVMe}, Methods: []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase},
		CanaryMethods: []ops.CleaningMethod{ops.MethodBlockErase}, MaxDrives: httpsboot.MaxEraseDisks}, nil
}

// canaryPolicy swaps the fixture policy for one that block erases the
// simulated NVMe drives and checks them by 64 Canary samples.
func (e *env) canaryPolicy() {
	e.t.Helper()
	if err := e.admin.Delete(e.ctx, e.policy()); err != nil {
		e.t.Fatal(err)
	}
	canary := examplePolicy(namespace)
	canary.Spec.Rules[0].Methods = []ops.CleaningMethod{ops.MethodBlockErase}
	canary.Spec.Rules[0].Verify = ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64}
	canary.Spec.Qualified = []ops.QualifiedModel{{Model: fixture.SimulatedModel, Firmware: []string{"sim"}, Methods: []ops.CleaningMethod{ops.MethodBlockErase}}}
	e.create(canary)
}

// TestAServerPlannedForACanaryCheckIsNotBoundAtASiteWithoutOne refuses a
// server whose drives a Canary rule covers at a site that reports only full
// read-backs, as a site from before Canary checks does, and binds it once the
// site reports that it runs them.
func TestAServerPlannedForACanaryCheckIsNotBoundAtASiteWithoutOne(t *testing.T) {
	e := startEnv(t)
	server := e.server(1)
	e.canaryPolicy()
	sites := e.allocator.Sites
	e.allocator.Sites = nvmeOnly{sites}
	_, err := e.allocator.Allocate(e.ctx, e.request(1))
	if !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrDrivesNotErasable) || !strings.Contains(err.Error(), "has no method in its cleaning plan that the site runs with a Canary check") {
		t.Fatalf("allocate = %v, want insufficient capacity naming the Canary check", err)
	}
	if holder := e.custody(server.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("a server its site cannot check was bound: %+v", holder)
	}
	e.allocator.Sites = canarySite{sites}
	if allocation, err := e.allocator.Allocate(e.ctx, e.request(1)); err != nil || allocation.Spec.DeviceRef.Name != server.Name {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// sataDrive makes discovery report a SATA drive beside the server's NVMe
// one, and swaps the fixture policy for one that cleans both, so only the
// site's capability refuses it.
func (e *env) sataDrive(name string) {
	e.t.Helper()
	policy := e.policy()
	if err := e.admin.Delete(e.ctx, policy); err != nil {
		e.t.Fatal(err)
	}
	both := examplePolicy(namespace)
	both.Spec.Rules = append(both.Spec.Rules, ops.CleaningRule{Name: "sata-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolSATA, MediaType: ops.MediaSSD},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}})
	e.create(both)
	device := e.device(name)
	storage := device.Status.Discovery.Inventory.Systems[0].Storage
	storage.Drives = append(storage.Drives, inventory.ObservedDrive{ID: "sata-0", SerialNumber: "SATA-EXAMPLE-0", Model: "example-sata", Firmware: "1", Protocol: "SATA", MediaType: "SSD", CapacityBytes: 1 << 30})
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// TestAServerWithADriveItsSiteCannotEraseIsNotBound skips a matching server
// with a SATA drive at a site that erases only NVMe drives, names the drive,
// shows why in its ServerStatus, and binds it once its site erases SATA.
func TestAServerWithADriveItsSiteCannotEraseIsNotBound(t *testing.T) {
	e := startEnv(t)
	server := e.server(1)
	e.sataDrive(server.Name)
	sites := e.allocator.Sites
	e.allocator.Sites = nvmeOnly{sites}
	_, err := e.allocator.Allocate(e.ctx, e.request(1))
	if !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrDrivesNotErasable) || errors.Is(err, ErrNoReleaseWipe) || !strings.Contains(err.Error(), "(serial SATA-EXAMPLE-0) is SATA, and the site erases only NVMe drives") {
		t.Fatalf("allocate = %v, want insufficient capacity naming the SATA drive", err)
	}
	if holder := e.custody(server.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("a server its site cannot erase was bound: %+v", holder)
	}

	// The capacity reads unavailable for that reason, and the server's
	// status says which drive and why.
	held := &fleetv1.MachineCapacity{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: "capacity-" + server.Name}, held); err != nil {
		t.Fatal(err)
	}
	projector := &capacity.Projector{Reader: e.admin, Namespace: namespace, Cleaning: capacity.Policies(e.admin, namespace), Sites: nvmeOnly{sites}}
	projection, err := projector.Evaluate(e.ctx, held)
	if err != nil {
		t.Fatal(err)
	}
	held.Status.Conditions = projection.Conditions
	status := serverstatus.Derive(serverstatus.Inputs{Name: server.Name, Device: e.device(server.Name), Capacities: []fleetv1.MachineCapacity{*held}, Custody: &e.custody(server.Name).Spec, Now: time.Now()})
	if len(status.Reasons) == 0 || status.Reasons[0].Reason != custody.ReasonDrivesNotErasable || !strings.Contains(status.Reasons[0].Message, "drive disk-1 (serial SATA-EXAMPLE-0) is SATA") {
		t.Fatalf("server status = %+v", status)
	}

	e.allocator.Sites = wiping{sites}
	if allocation, err := e.allocator.Allocate(e.ctx, e.request(1)); err != nil || allocation.Spec.DeviceRef.Name != server.Name {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// TestAServerItsSiteCannotWipeIsNotBound skips a matching server whose site
// does not report that it wipes released servers, or has not reported yet, says why, and binds the
// same server once the site reports that it does.
func TestAServerItsSiteCannotWipeIsNotBound(t *testing.T) {
	e := startEnv(t)
	server := e.server(1)
	wipes := e.allocator.Sites
	for _, sites := range []custody.Sites{unwiping{wipes}, unreporting{wipes}} {
		e.allocator.Sites = sites
		if _, err := e.allocator.Allocate(e.ctx, e.request(1)); !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrNoReleaseWipe) {
			t.Fatalf("allocate = %v, want insufficient capacity naming the missing release wipe", err)
		}
	}
	if holder := e.custody(server.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("a server its site cannot wipe was bound: %+v", holder)
	}
	e.allocator.Sites = wipes
	if allocation, err := e.allocator.Allocate(e.ctx, e.request(1)); err != nil || allocation.Spec.DeviceRef.Name != server.Name {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// TestAnAllocationOnlyServerNeedsNoReleaseWipe binds a server whose release
// runs no wipe at a site that does not wipe.
func TestAnAllocationOnlyServerNeedsNoReleaseWipe(t *testing.T) {
	e := startEnv(t)
	e.allocationOnly()
	server := e.server(1)
	owner := e.request(1)
	e.reserve(server.Name, &owner.Machine.Consumer)
	e.allocator.Sites = unwiping{e.allocator.Sites}
	if allocation, err := e.allocator.Allocate(e.ctx, owner); err != nil || allocation.Spec.DeviceRef.Name != server.Name || !allocation.Spec.AllocationOnly {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// TestAnAdoptedServerWaitsForItsSiteToWipe keeps the adopted server's
// Machine waiting, with the reason, while its site does not wipe released
// servers: an adopted server's release always wipes it.
func TestAnAdoptedServerWaitsForItsSiteToWipe(t *testing.T) {
	e := startEnv(t)
	adopted := e.inUse(1)
	owner := e.reservedOnly(1)
	e.adopt(adopted.Name, owner.Machine.Consumer)
	wipes := e.allocator.Sites
	e.allocator.Sites = unwiping{wipes}
	_, err := e.allocator.Allocate(e.ctx, owner)
	if !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrAdoptionBlocked) {
		t.Fatalf("allocate = %v, want insufficient capacity naming the blocked adoption", err)
	}
	if waits := AdoptionWaits(err); len(waits) != 1 || waits[0] != "its site cannot yet wipe a server when it is released" {
		t.Fatalf("waits = %q", waits)
	}
	if holder := e.custody(adopted.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the adopted server was bound: %+v", holder)
	}
	e.allocator.Sites = wipes
	if allocation, err := e.allocator.Allocate(e.ctx, owner); err != nil || allocation.Spec.DeviceRef.Name != adopted.Name {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// TestAnAdoptedServerWaitsForItsSiteToEraseItsDrives keeps the adopted
// server's Machine waiting, naming the drive, while its site would refuse
// one of its drives, and binds it once the site erases them.
func TestAnAdoptedServerWaitsForItsSiteToEraseItsDrives(t *testing.T) {
	e := startEnv(t)
	adopted := e.inUse(1)
	owner := e.reservedOnly(1)
	e.adopt(adopted.Name, owner.Machine.Consumer)
	e.sataDrive(adopted.Name)
	sites := e.allocator.Sites
	e.allocator.Sites = nvmeOnly{sites}
	_, err := e.allocator.Allocate(e.ctx, owner)
	if !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrAdoptionBlocked) {
		t.Fatalf("allocate = %v, want insufficient capacity naming the blocked adoption", err)
	}
	want := "its site cannot yet erase its drives when it is released: drive disk-1 (serial SATA-EXAMPLE-0) is SATA, and the site erases only NVMe drives"
	if waits := AdoptionWaits(err); len(waits) != 1 || waits[0] != want {
		t.Fatalf("waits = %q, want %q", waits, want)
	}
	if holder := e.custody(adopted.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the adopted server was bound: %+v", holder)
	}
	e.allocator.Sites = wiping{sites}
	if allocation, err := e.allocator.Allocate(e.ctx, owner); err != nil || allocation.Spec.DeviceRef.Name != adopted.Name {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// blockErasing is a site that erases NVMe drives by block erase only, so it
// refuses a plan that overwrites them. fail makes it unreadable.
type blockErasing struct {
	custody.Sites
	fail bool
}

func (b blockErasing) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	if b.fail {
		return custody.WipeCapability{}, errors.New("synthetic: the site does not answer")
	}
	return custody.WipeCapability{Protocols: []ops.DriveProtocol{ops.ProtocolNVMe}, Methods: []ops.CleaningMethod{ops.MethodBlockErase},
		CanaryMethods: []ops.CleaningMethod{ops.MethodBlockErase}, MaxDrives: httpsboot.MaxEraseDisks}, nil
}

// unreporting is a site that has not reported on the Device yet, as right
// after the Device moved to its cell.
type unreporting struct{ custody.Sites }

func (unreporting) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return custody.WipeCapability{}, custody.ErrReleaseWipeNotReported
}

// unplacing is a manager that has not read the Device's placement yet.
type unplacing struct{ custody.Sites }

func (unplacing) Serving(*inventory.Device) []string     { return nil }
func (unplacing) Unplaced(device *inventory.Device) bool { return true }

// TestARecoveryItsSiteCannotWipeIsRefused refuses a recovery at a site that
// wipes nothing, and at one that would refuse the drives as the allocation's
// pin plans them, though it takes the plan the capacity's policy gives now.
// It waits while the site cannot be read or has not reported, and is accepted once the site wipes.
func TestARecoveryItsSiteCannotWipeIsRefused(t *testing.T) {
	e, device, held := failingRelease(t)
	sites := e.allocator.Sites
	e.canaryPolicy()
	e.allocator.Sites = unwiping{sites}
	e.requireRefused(e.newRecovery("recovery-no-wipe", device, held.Name), nil, custody.ReasonNoReleaseWipe)
	e.allocator.Sites = blockErasing{Sites: sites}
	if err := e.allocator.releaseErasable(e.ctx, e.capacity(device.Name), device); err != nil {
		t.Fatalf("the site refuses the capacity's plan too: %v", err)
	}
	e.requireRefused(e.newRecovery("recovery-refused-drives", device, held.Name), nil, custody.ReasonDrivesNotErasable)
	recovery := e.newRecovery("recovery-waits", device, held.Name)
	e.create(recovery)
	for _, unread := range []custody.Sites{blockErasing{Sites: sites, fail: true}, unreporting{sites}, unplacing{sites}} {
		e.allocator.Sites = unread
		result, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(recovery), nil)
		if got := e.readRecovery(recovery.Name); err != nil || result.RequeueAfter <= 0 || got.Status.Phase != ops.RecoveryPending || got.Status.Reason != RecoveryUndecided {
			t.Fatalf("recovery = %+v, %+v, %v, want Pending", got.Status, result, err)
		}
	}
	e.allocator.Sites = sites
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryAccepted)
}

// TestAWipeRequestItsSiteCannotWipeIsRefused refuses, waits and accepts a free
// server's wipe request as a recovery is.
func TestAWipeRequestItsSiteCannotWipeIsRefused(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	sites := e.allocator.Sites
	e.allocator.Sites = unwiping{sites}
	e.refuseWipeRequest(newWipeRequest("wipe-no-wipe", device), custody.ReasonNoReleaseWipe)
	e.allocator.Sites = blockErasing{Sites: sites}
	e.refuseWipeRequest(newWipeRequest("wipe-refused-drives", device), custody.ReasonDrivesNotErasable)
	request := newWipeRequest("wipe-waits", device)
	e.create(request)
	for _, unread := range []custody.Sites{blockErasing{Sites: sites, fail: true}, unreporting{sites}, unplacing{sites}} {
		e.allocator.Sites = unread
		if got := e.wipeFree(request.Name, 1); got.Status.Phase != ops.WipeRequestPending || got.Status.Reason != RecoveryUndecided {
			t.Fatalf("request = %+v, want Pending", got.Status)
		}
	}
	e.allocator.Sites = sites
	if got := e.wipeFree(request.Name, 1); got.Status.Phase != ops.WipeRequestWiping {
		t.Fatalf("request = %+v", got.Status)
	}
}
