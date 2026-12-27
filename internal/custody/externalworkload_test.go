package custody

import (
	"fmt"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// externalWorkload records the next state of a workload on the Device, and
// the discovery that follows the change.
func (e *env) externalWorkload(name, key string, state inventory.ExternalWorkloadState) {
	e.t.Helper()
	device := &inventory.Device{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: name}, device); err != nil {
		e.t.Fatal(err)
	}
	revision := int32(1)
	if device.Spec.ExternalWorkload != nil {
		revision = device.Spec.ExternalWorkload.Revision + 1
	}
	device.Spec.ExternalWorkload = &inventory.ExternalWorkload{State: state, Revision: revision, Reason: "synthetic"}
	if err := e.admin.Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	e.discover(device, key, e.clock.Now())
}

// TestStaffOperationsAreRefusedWhileAnExternalWorkloadRuns marks a free
// Device that has no capacity. A staff operation is refused with nothing
// admitted and custody unchanged, and a staff
// operation is admitted once the workload is recorded as ended.
func TestStaffOperationsAreRefusedWhileAnExternalWorkloadRuns(t *testing.T) {
	e := startEnv(t)
	key := fmt.Sprintf("%064x", 1)
	device := e.verified("server-example-001", uid(1), key)
	fence := e.custody(device.Name).Spec.Fence

	e.externalWorkload(device.Name, key, inventory.ExternalWorkloadRunning)
	e.settle(device.Name)
	e.requireUntouched(device.Name, fence)
	refused := e.staffOp(device, "while it runs")
	e.settle(device.Name)
	if status := e.requirePhase(refused, ops.PhaseFailed, ReasonExternalWorkload); status.Admission != nil {
		t.Fatalf("the refused operation was admitted: %+v", status)
	}
	e.requireUntouched(device.Name, fence)

	e.externalWorkload(device.Name, key, inventory.ExternalWorkloadEnded)
	admitted := e.staffOp(device, "after it ended")
	e.settle(device.Name)
	e.requirePhase(admitted, ops.PhaseAdmitted, "")
}

// TestAnotherRecordOfTheServerCarriesItsExternalWorkload refuses staff work
// on a second record of a marked server, even once the marked one is retired.
func TestAnotherRecordOfTheServerCarriesItsExternalWorkload(t *testing.T) {
	e := startEnv(t)
	marked := e.verified("server-example-001", uid(1), fmt.Sprintf("%064x", 1))
	e.externalWorkload(marked.Name, fmt.Sprintf("%064x", 1), inventory.ExternalWorkloadRunning)
	for _, lifecycle := range []inventory.DeviceLifecycle{inventory.DeviceDecommissioning, inventory.DeviceRetired} {
		device := &inventory.Device{}
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(marked), device); err != nil {
			t.Fatal(err)
		}
		device.Spec.Lifecycle = lifecycle
		if err := e.admin.Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
	}
	second := e.verified("server-example-002", uid(1), fmt.Sprintf("%064x", 2))
	refused := e.staffOp(second, "second record")
	e.settle(second.Name)
	if status := e.requirePhase(refused, ops.PhaseFailed, ReasonExternalWorkload); status.Admission != nil {
		t.Fatalf("the refused operation was admitted: %+v", status)
	}
}

// TestOnlyARealIdentityMakesTwoRecordsOneServer keeps one server's mark from
// spreading to every server with the same placeholder serial number.
func TestOnlyARealIdentityMakesTwoRecordsOneServer(t *testing.T) {
	record := func(serial, uuid string) *inventory.Device {
		return &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Model: "example", Serial: serial, SystemUUID: uuid}}}
	}
	for name, test := range map[string]struct {
		a, b *inventory.Device
		same bool
	}{
		"same serial":        {record("SYNTH-1", uid(1)), record(" synth-1", uid(2)), true},
		"same system UUID":   {record("SYNTH-1", uid(1)), record("SYNTH-2", uid(1)), true},
		"different servers":  {record("SYNTH-1", uid(1)), record("SYNTH-2", uid(2)), false},
		"placeholder serial": {record("To Be Filled By O.E.M.", uid(1)), record("To Be Filled By O.E.M.", uid(2)), false},
		"nothing recorded":   {record("", ""), record("", ""), false},
	} {
		if got := sameChassis(test.a, test.b); got != test.same {
			t.Errorf("%s: same = %v, want %v", name, got, test.same)
		}
	}
}

// TestTheExternalWorkloadFenceCoversEveryStaffRowThatReachesTheHost keeps a
// new staff or service row from skipping the fence: only kinds that touch
// nothing but the BMC are exempt.
func TestTheExternalWorkloadFenceCoversEveryStaffRowThatReachesTheHost(t *testing.T) {
	registry, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, rule := range registry.rules {
		if rule.Creator != CreatorStaff && rule.Authority != AuthorityService {
			continue
		}
		seen++
		kind := registry.kinds[rule.Kind]
		if kind == nil {
			t.Fatalf("no kind for row %+v", rule)
		}
		if kind.BMCOnly && rule.Kind != "DeviceBMCReset" {
			t.Errorf("%s skips the external workload fence", rule.Kind)
		}
	}
	if seen == 0 {
		t.Fatal("no staff row was checked")
	}
}
