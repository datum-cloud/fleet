package custody

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (e *env) delete(object client.Object) {
	e.t.Helper()
	if err := e.admin.Delete(e.ctx, object); err != nil && !apierrors.IsNotFound(err) {
		e.t.Fatal(err)
	}
}

// used gives the server to an allocation, installs on it, and then frees it
// with no wipe, as staff with write access to custody could.
func (e *env) used(device *inventory.Device, name string) (*metal.MachineAllocation, *ops.DeviceInstallation) {
	e.t.Helper()
	allocation := e.allocation(device, name, metal.AllocationActive)
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, name); err != nil {
		e.t.Fatal(err)
	}
	installation := e.installation(device, name, "request-"+name)
	e.settle(device.Name)
	e.requirePhase(installation, ops.PhaseAdmitted, "")
	if err := e.result(device.Name, ops.PhaseSucceeded, `{"steps":[{"name":"Installer","completedAt":"2026-01-02T03:04:05Z"}]}`); err != nil {
		e.t.Fatal(err)
	}
	e.settle(device.Name)
	e.free(allocation)
	return allocation, installation
}

func (e *env) free(allocation *metal.MachineAllocation) {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil {
		e.t.Fatal(err)
	}
	allocation.Status.Phase = metal.AllocationReleased
	if err := e.admin.Status().Update(e.ctx, allocation); err != nil {
		e.t.Fatal(err)
	}
	custody := e.custody(allocation.Spec.DeviceRef.Name)
	custody.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	if err := e.admin.Update(e.ctx, custody); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) retire(device *inventory.Device) {
	e.t.Helper()
	for _, lifecycle := range []inventory.DeviceLifecycle{inventory.DeviceDecommissioning, inventory.DeviceRetired} {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
			e.t.Fatal(err)
		}
		device.Spec.Lifecycle = lifecycle
		if err := e.admin.Update(e.ctx, device); err != nil {
			e.t.Fatal(err)
		}
	}
	e.settle(device.Name)
	e.delete(device)
	e.settle(device.Name)
}

// forget takes custody back to what a manager from before the mark wrote.
func (e *env) forget(name string) {
	e.t.Helper()
	custody := e.custody(name)
	custody.Spec.Held = nil
	if err := e.admin.Update(e.ctx, custody); err != nil {
		e.t.Fatal(err)
	}
	e.coord = e.coordinator(e.admin)
}

func (e *env) requireRefusedWithoutAWipe(device *inventory.Device) {
	e.t.Helper()
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		e.t.Fatalf("holder = %+v, so the claim tests nothing", holder)
	}
	if err := e.coord.ClaimNeverHeld(e.ctx, device.Name, device.UID, "alloc-next-customer"); !errors.Is(err, ErrUnavailable) {
		e.t.Fatalf("a customer's claim of a used server with no wipe = %v", err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		e.t.Fatalf("the refused claim took the server: %+v", holder)
	}
}

// TestAUsedServerIsRememberedWhenItsRecordsAreDeleted deletes every record of
// the allocation that used a server, and then registers the server again in
// each way it can be.
func TestAUsedServerIsRememberedWhenItsRecordsAreDeleted(t *testing.T) {
	shared := startEnv(t)
	for index, test := range []struct {
		name  string
		again func(e *env, old *inventory.Device, n int) *inventory.Device
	}{
		{"the Device stays", func(e *env, old *inventory.Device, _ int) *inventory.Device { return old }},
		{"registered again under the same name", func(e *env, old *inventory.Device, n int) *inventory.Device {
			e.retire(old)
			return e.verified(old.Name, old.Spec.Identity.SystemUUID, fmt.Sprintf("%064x", n))
		}},
		{"registered again under another name", func(e *env, old *inventory.Device, n int) *inventory.Device {
			e.retire(old)
			return e.verified(fmt.Sprintf("server-example-again-%d", n), old.Spec.Identity.SystemUUID, fmt.Sprintf("%064x", n))
		}},
		{"custody deleted by hand, then registered again", func(e *env, old *inventory.Device, n int) *inventory.Device {
			e.retire(old)
			e.delete(e.custody(old.Name))
			e.settle(old.Name)
			return e.verified(fmt.Sprintf("server-example-again-%d", n), old.Spec.Identity.SystemUUID, fmt.Sprintf("%064x", n))
		}},
		{"custody deleted by hand, then registered again under the same name", func(e *env, old *inventory.Device, n int) *inventory.Device {
			e.retire(old)
			e.delete(e.custody(old.Name))
			e.settle(old.Name)
			return e.verified(old.Name, old.Spec.Identity.SystemUUID, fmt.Sprintf("%064x", n))
		}},
		{"a drive moved to a server nobody had", func(e *env, old *inventory.Device, n int) *inventory.Device {
			e.retire(old)
			other := e.verified(fmt.Sprintf("server-example-again-%d", n), uid(7000+n), fmt.Sprintf("%064x", n))
			other.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = "EXAMPLE-SN-" + old.Name
			if err := e.admin.Status().Update(e.ctx, other); err != nil {
				e.t.Fatal(err)
			}
			return other
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e, n := shared.sub(t), 600+index
			device := e.verified(fmt.Sprintf("server-example-%d", n), uid(n), fmt.Sprintf("%064x", n))
			allocation, installation := e.used(device, fmt.Sprintf("alloc-used-%d", n))
			e.delete(allocation)
			e.delete(installation)
			e.requireRefusedWithoutAWipe(test.again(e, device, n))
		})
	}
}

// TestTheClaimItselfMarksTheServer reads custody after the claim and before
// any reconcile, so a manager that stops there leaves the mark.
func TestTheClaimItselfMarksTheServer(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-631", uid(631), testKeyA)
	if held := e.custody(device.Name).Spec.Held; held != nil {
		t.Fatalf("a server nobody held is marked %+v", held)
	}
	if err := e.coord.ClaimNeverHeld(e.ctx, device.Name, device.UID, "alloc-first"); err != nil {
		t.Fatal(err)
	}
	held := e.custody(device.Name).Spec.Held
	if held == nil || held.Allocation != "alloc-first" || !slices.Equal(held.SystemUUIDs, []string{uid(631)}) ||
		!slices.Equal(held.SerialNumbers, []string{"serial-server-example-631"}) || !slices.Equal(held.DriveSerials, []string{"example-sn-server-example-631"}) {
		t.Fatalf("mark = %+v", held)
	}

	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		t.Fatal(err)
	}
	device.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = "EXAMPLE-SWAPPED"
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	e.settle(device.Name)
	if drives := e.custody(device.Name).Spec.Held.DriveSerials; !slices.Equal(drives, []string{"example-sn-server-example-631", "example-swapped"}) {
		t.Fatalf("drives after a swap while it was held = %v", drives)
	}
}

// TestAnUpgradeMarksServersThatWereUsedBefore starts from custody with no
// mark, as an earlier manager wrote it, and then deletes the records the mark
// was made from.
func TestAnUpgradeMarksServersThatWereUsedBefore(t *testing.T) {
	shared := startEnv(t)
	for index, test := range []struct {
		name  string
		setup func(e *env, device *inventory.Device, allocation string) []client.Object
	}{
		{"a server freed after use", func(e *env, device *inventory.Device, name string) []client.Object {
			allocation, installation := e.used(device, name)
			return []client.Object{allocation, installation}
		}},
		{"a server whose allocation record is already gone", func(e *env, device *inventory.Device, name string) []client.Object {
			allocation, installation := e.used(device, name)
			e.delete(allocation)
			return []client.Object{installation}
		}},
		{"a server an allocation holds", func(e *env, device *inventory.Device, name string) []client.Object {
			allocation := e.allocation(device, name, metal.AllocationActive)
			if err := e.coord.Claim(e.ctx, device.Name, device.UID, name); err != nil {
				e.t.Fatal(err)
			}
			return []client.Object{allocation}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e, n := shared.sub(t), 640+index
			device := e.verified(fmt.Sprintf("server-example-%d", n), uid(n), fmt.Sprintf("%064x", n))
			name := fmt.Sprintf("alloc-before-%d", n)
			records := test.setup(e, device, name)
			e.forget(device.Name)
			e.settle(device.Name)
			custody := e.custody(device.Name)
			if held := custody.Spec.Held; held == nil || held.Allocation != name || len(held.SystemUUIDs) != 1 || len(held.DriveSerials) != 1 {
				t.Fatalf("mark after the upgrade = %+v", held)
			}
			for _, record := range records {
				if allocation, ok := record.(*metal.MachineAllocation); ok && custody.Spec.Holder.Type != ops.HolderNone {
					e.free(allocation)
				}
				e.delete(record)
			}
			e.requireRefusedWithoutAWipe(device)
		})
	}

	t.Run("a server an allocation only asked for", func(t *testing.T) {
		e := shared.sub(t)
		device := e.verified("server-example-650", uid(650), fmt.Sprintf("%064x", 650))
		e.allocation(device, "alloc-asked", metal.AllocationPending)
		e.forget(device.Name)
		e.settle(device.Name)
		if held := e.custody(device.Name).Spec.Held; held != nil {
			t.Fatalf("a server nobody held is marked %+v", held)
		}
		if err := e.coord.ClaimNeverHeld(e.ctx, device.Name, device.UID, "alloc-asked"); err != nil {
			t.Fatalf("the first customer's claim = %v", err)
		}
	})

	t.Run("custody of a Device that is gone", func(t *testing.T) {
		e := shared.sub(t)
		device := e.verified("server-example-651", uid(651), fmt.Sprintf("%064x", 651))
		allocation, installation := e.used(device, "alloc-before-651")
		e.forget(device.Name)
		e.delete(device)
		e.settle(device.Name)
		e.delete(allocation)
		e.delete(installation)
		e.requireRefusedWithoutAWipe(e.verified("server-example-again-651", uid(651), fmt.Sprintf("%064x", 651)))
	})
}

type pruning struct {
	client.Client
	keepsHeld bool
}

func (p pruning) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	if asked, ok := object.(*unstructured.Unstructured); ok && asked.GetKind() == "DeviceCustody" {
		unstructured.RemoveNestedField(asked.Object, "spec", "wipeProof")
		if !p.keepsHeld {
			unstructured.RemoveNestedField(asked.Object, "spec", "held")
		}
	}
	custody, ok := object.(*ops.DeviceCustody)
	if !ok {
		return p.Client.Update(ctx, object, options...)
	}
	held := custody.Spec.Held
	custody.Spec.Held, custody.Spec.WipeProof = nil, nil
	err := p.Client.Update(ctx, custody, options...)
	custody.Spec.Held = held
	return err
}

// TestAnOlderDefinitionThatDropsTheMarkIsReported uses a client that loses
// spec.held, as an API server with an older definition does.
func TestAnOlderDefinitionThatDropsTheMarkIsReported(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-661", uid(661), testKeyA)
	e.coord = e.coordinator(pruning{Client: e.admin})
	if err := e.coord.ClaimNeverHeld(e.ctx, device.Name, device.UID, "alloc-661"); !errors.Is(err, ErrHeldMarkDropped) {
		t.Fatalf("a claim with no wipe while marks are dropped = %v", err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the refused claim took the server: %+v", holder)
	}
	e.allocation(device, "alloc-661", metal.AllocationActive)
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-661"); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		outcome, err := e.coord.Reconcile(e.ctx, device.Name)
		if errors.Is(err, ErrHeldMarkDropped) {
			return
		}
		if err != nil || !outcome.Changed {
			t.Fatalf("reconcile = %+v, %v", outcome, err)
		}
	}
	t.Fatal("the dropped mark was never reported")
}

// TestAServerThatIsNotIdentifiedIsNeverTakenAsNew covers a Device that does
// not show which server it is, so no record of it can be looked up.
func TestAServerThatIsNotIdentifiedIsNeverTakenAsNew(t *testing.T) {
	identified := func() *inventory.Device {
		device := &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(1), Serial: "SERIAL-1"}}}
		device.Name = "server-example-001"
		device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{UUID: uid(1), Storage: harnessStorage(device)}}}}
		return device
	}
	if holder, err := EarlierHolder(context.Background(), records{}, identified(), ""); err != nil || holder != "" {
		t.Fatalf("a new server = %q, %v", holder, err)
	}
	for name, change := range map[string]func(*inventory.Device){
		"no system UUID":              func(d *inventory.Device) { d.Spec.Identity.SystemUUID = "" },
		"no serial number":            func(d *inventory.Device) { d.Spec.Identity.Serial = " " },
		"never discovered":            func(d *inventory.Device) { d.Status.Discovery = nil },
		"storage not read":            func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems[0].Storage = nil },
		"no drives":                   func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems[0].Storage.Drives = nil },
		"a placeholder system UUID":   func(d *inventory.Device) { d.Spec.Identity.SystemUUID = "ffffffff-ffff-ffff-ffff-ffffffffffff" },
		"a placeholder serial number": func(d *inventory.Device) { d.Spec.Identity.Serial = "To Be Filled By O.E.M." },
		"a placeholder drive serial": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = "0000_0000_0000_0000."
		},
		"a drive with no serial number": func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = "" },
	} {
		t.Run(name, func(t *testing.T) {
			device := identified()
			change(device)
			if holder, err := EarlierHolder(context.Background(), records{}, device, ""); !errors.Is(err, ErrServerUnknown) || holder != "" {
				t.Fatalf("earlier holder = %q, %v", holder, err)
			}
			if refusal := checkCleanHandoff(context.Background(), &Admission{Reader: records{}, Device: device, UnverifiedHandoff: true}, &metal.MachineAllocation{}); refusal == nil {
				t.Fatal("its installation was admitted")
			}
		})
	}

	e := startEnv(t)
	device := e.verified("server-example-671", uid(671), testKeyA)
	device.Status.Discovery.Inventory.Systems[0].Storage = nil
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	e.requireRefusedWithoutAWipe(device)
}

// TestAMarkedServersNameStaysUsable deletes the custody of a used server by
// hand. It is kept for its mark, and the server goes on serving allocations
// under the same name.
func TestAMarkedServersNameStaysUsable(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-681", uid(681), testKeyA)
	e.used(device, "alloc-used-681")
	e.retire(device)
	e.delete(e.custody(device.Name))
	e.settle(device.Name)
	again := e.verified(device.Name, uid(681), testKeyA)
	e.requireRefusedWithoutAWipe(again)
	if custody := e.custody(device.Name); custody.DeletionTimestamp.IsZero() || custody.Spec.Held == nil {
		t.Fatalf("custody = %+v, so nothing is tested", custody)
	}
	if err := e.coord.Claim(e.ctx, again.Name, again.UID, "alloc-next-681"); err != nil {
		t.Fatalf("a claim that needs no earlier holder checked = %v", err)
	}

	fresh := e.verified("server-example-682", uid(682), fmt.Sprintf("%064x", 682))
	e.delete(e.custody(fresh.Name))
	if err := e.coord.Claim(e.ctx, fresh.Name, fresh.UID, "alloc-682"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "custody is being deleted") {
		t.Fatalf("a claim of custody that is about to go = %v", err)
	}
}

// TestAServerIsLookedUpAgainOnceItsDrivesAreRead reads the drives of a server
// after custody was first looked at. One of them served an allocation.
func TestAServerIsLookedUpAgainOnceItsDrivesAreRead(t *testing.T) {
	e := startEnv(t)
	used := e.verified("server-example-691", uid(691), testKeyA)
	e.used(used, "alloc-used-691")
	device := e.verified("server-example-692", uid(692), fmt.Sprintf("%064x", 692))
	storage := harnessStorage(device)
	read := func(storage *inventory.ObservedStorage) {
		t.Helper()
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		device.Status.Discovery.Inventory.Systems[0].Storage = storage
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
	}
	e.coord = e.coordinator(e.admin)
	read(nil)
	if held := e.custody(device.Name).Spec.Held; held != nil {
		t.Fatalf("mark before the drives were read = %+v", held)
	}
	storage.Drives[0].SerialNumber = "EXAMPLE-SN-" + used.Name
	read(storage)
	if held := e.custody(device.Name).Spec.Held; held == nil || held.Allocation != "alloc-used-691" {
		t.Fatalf("mark once a used drive was read = %+v", held)
	}
}

func TestAPlaceholderSerialNumberMatchesNoOtherServer(t *testing.T) {
	for _, serial := range []string{"0000000000000000", "0000_0000_0000_0000.", " Unknown ", "N/A", "Default string", "To Be Filled By O.E.M.", "FFFFFFFF", "----", "0", "0123456789", "123456789", "Not Present", "INVALID", "03000200-0400-0500-0006-000700080009"} {
		if key := identityKey(serial); key != "" {
			t.Errorf("%q counts as the identity %q", serial, key)
		}
	}
	for _, serial := range []string{"S5XXNA0R123456", "0000000000000001", "1"} {
		if identityKey(serial) == "" {
			t.Errorf("%q counts as a placeholder", serial)
		}
	}
	zero := ops.HeldServer{DriveSerials: addIdentity(nil, "0000000000000000")}
	if sameServer(zero, zero) {
		t.Error("two servers match by a placeholder serial number")
	}
}
