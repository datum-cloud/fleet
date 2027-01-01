package serverstatus

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	api "go.datum.net/fleet/internal/api"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

const (
	deviceName   = "example-server-1"
	capacityName = "example-capacity-1"
	namespace    = "default"
	endpoint     = "https://192.0.2.10:443"
)

func cond(kind string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: kind, Status: status, Reason: reason, Message: message, ObservedGeneration: 1}
}

// A Device BMC discovery read ten minutes ago, every condition True.
func newDevice(mods ...func(*inventory.Device)) *inventory.Device {
	d := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespace, UID: types.UID("example-uid-1"), Generation: 1}}
	d.Spec.DisplayName = "srv1.rk01.example"
	d.Spec.Identity = inventory.DeviceIdentity{Model: "example-model", Serial: "EXAMPLE-SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}
	d.Spec.BMC = &inventory.BMC{Endpoint: endpoint}
	for _, kind := range discoveryOrder {
		d.Status.Conditions = append(d.Status.Conditions, cond(kind, metav1.ConditionTrue, "Observed", ""))
	}
	read := metav1.NewTime(now.Add(-10 * time.Minute))
	d.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: read, Endpoint: endpoint, Systems: []inventory.ObservedSystem{{UUID: d.Spec.Identity.SystemUUID}}}, TLS: &inventory.ObservedTLS{Endpoint: endpoint, PublicKeySHA256: "example-digest"}}
	for _, mod := range mods {
		mod(d)
	}
	return d
}

func undiscovered(d *inventory.Device) { d.Status = inventory.DeviceStatus{} }

func racked(d *inventory.Device) {
	position := 12.0
	d.Spec.ReportedPlacement = &inventory.ReportedPlacement{FacilityRef: &inventory.LocalReference{Name: "example-facility"}, RackRef: &inventory.LocalReference{Name: "example-rack"}, Position: &position}
}

func failing(kind, reason string) func(*inventory.Device) {
	return func(d *inventory.Device) {
		apiMeta.SetStatusCondition(&d.Status.Conditions, cond(kind, metav1.ConditionFalse, reason, ""))
	}
}

var (
	preparedTrue  = cond(custody.ConditionPrepared, metav1.ConditionTrue, "Commissioned", "")
	healthyTrue   = cond(custody.ConditionHealthy, metav1.ConditionTrue, "EvidenceCurrent", "")
	availableTrue = cond(custody.ConditionAvailable, metav1.ConditionTrue, "Available", "")
	notPrepared   = cond(custody.ConditionHealthy, metav1.ConditionFalse, "NotPrepared", "")
	notHealthy    = cond(custody.ConditionAvailable, metav1.ConditionFalse, "NotHealthy", "")
)

func prep(reason string) metav1.Condition {
	return cond(custody.ConditionPrepared, metav1.ConditionFalse, reason, "")
}
func health(reason string) metav1.Condition {
	return cond(custody.ConditionHealthy, metav1.ConditionFalse, reason, "")
}
func avail(reason string) metav1.Condition {
	return cond(custody.ConditionAvailable, metav1.ConditionFalse, reason, "")
}
func held(holder ops.HolderType) metav1.Condition {
	return cond(custody.ConditionAvailable, metav1.ConditionFalse, "Held", "the holder is "+string(holder))
}

func newCapacity(conditions ...metav1.Condition) metal.MachineCapacity {
	c := metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: capacityName, Namespace: namespace, Labels: map[string]string{PoolLabel: "example-pool"}}}
	c.Spec = metal.MachineCapacitySpec{DeviceRef: &metal.LocalReference{Name: deviceName}, AllocationPolicy: "Enabled", LocationRef: &metal.LocalReference{Name: "example-location"},
		CleaningPolicyRef: metal.LocalReference{Name: "example-cleaning"}}
	c.Status.Conditions = conditions
	return c
}

func ready() metal.MachineCapacity { return newCapacity(preparedTrue, healthyTrue, availableTrue) }

func newAllocation(phase string, conditions ...metav1.Condition) metal.MachineAllocation {
	a := metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "example-allocation", Namespace: namespace, Labels: map[string]string{deviceUIDLabel: "example-uid-1"}}}
	a.Spec.ConsumerRef = api.TypedReference{APIGroup: ProjectGroup, Kind: "Project", Name: "example-project"}
	a.Spec.MachineRef = metal.AllocatedMachineReference{Namespace: "default", Name: "example-machine"}
	a.Spec.MachineCapacityRef = metal.NamespacedReference{Namespace: namespace, Name: capacityName}
	a.Spec.DeviceRef = metal.AllocatedDeviceReference{Name: deviceName}
	a.Status.Phase = phase
	a.Status.Conditions = conditions
	return a
}

func holding(holder ops.HolderType) *ops.DeviceCustodySpec {
	spec := &ops.DeviceCustodySpec{Holder: ops.Holder{Type: holder}}
	if holder == ops.HolderRelease {
		// A release that is not clean yet, as custody starts one.
		spec.Holder.OpenGates = []ops.ReleaseGate{ops.GateCleaning}
	}
	return spec
}

// releasingExample is holding(ops.HolderRelease) for newAllocation's allocation,
// which custody names.
func releasingExample() *ops.DeviceCustodySpec {
	spec := holding(ops.HolderRelease)
	spec.Holder.AllocationRef = &ops.LocalReference{Name: "example-allocation"}
	return spec
}

func inputs(device *inventory.Device, capacities ...metal.MachineCapacity) Inputs {
	return Inputs{Name: deviceName, Device: device, Capacities: capacities, Custody: holding(ops.HolderNone), Now: now}
}

type want struct {
	stage  ops.ServerStage
	health ops.ServerHealth
	reason string
	next   string
	held   ops.ServerHolderType
}

func check(t *testing.T, got ops.ServerStatusStatus, w want) {
	t.Helper()
	if got.Stage != w.stage {
		t.Errorf("stage = %s, want %s", got.Stage, w.stage)
	}
	if got.Health != w.health {
		t.Errorf("health = %s, want %s", got.Health, w.health)
	}
	if len(got.Reasons) == 0 || got.Reasons[0].Reason != w.reason {
		t.Errorf("reasons = %+v, want first %s", got.Reasons, w.reason)
	}
	if w.next != "" && got.Next != w.next {
		t.Errorf("next = %q, want %q", got.Next, w.next)
	}
	if w.held != "" && got.HeldBy.Type != w.held {
		t.Errorf("heldBy = %+v, want %s", got.HeldBy, w.held)
	}
	if got.Summary == "" || got.ComputedAt.Time != now {
		t.Errorf("summary %q computedAt %v", got.Summary, got.ComputedAt)
	}
}

// emitted collects every reason code a case produced, so the coverage test
// can prove each code has a case.
var emitted = map[string]bool{}

// stages collects every stage a case reached.
var stages = map[ops.ServerStage]bool{}

func run(t *testing.T, name string, in Inputs, w want) ops.ServerStatusStatus {
	t.Helper()
	var got ops.ServerStatusStatus
	t.Run(name, func(t *testing.T) {
		got = Derive(in)
		for _, r := range got.Reasons {
			emitted[r.Reason] = true
		}
		stages[got.Stage] = true
		check(t, got, w)
	})
	return got
}

func TestEveryStage(t *testing.T) {
	unidentified := newDevice(undiscovered, func(d *inventory.Device) {
		d.Spec.Identity = inventory.DeviceIdentity{Model: "example-model", Unidentified: true, UnidentifiedReason: "not read yet"}
	})
	run(t, "Planned: no hardware identity", inputs(unidentified), want{stage: ops.StagePlanned, health: ops.HealthNeedsAction, reason: "DeviceUnidentified"})
	orphan := inputs(nil, ready())
	got := run(t, "Planned: a sale record with no Device", orphan, want{stage: ops.StagePlanned, health: ops.HealthNeedsAction, reason: "Available", next: "Record the Device in inventory"})
	if got.Reasons[1].Reason != "NoInventoryRecord" || got.DeviceRef != nil || got.DisplayName != deviceName {
		t.Errorf("orphan capacity = %+v", got)
	}
	run(t, "Received", inputs(newDevice(undiscovered)), want{stage: ops.StageReceived, health: ops.HealthOK, reason: "DiscoveryPending", next: "Wait for discovery, or retry it"})
	got = run(t, "Racked", inputs(newDevice(undiscovered, racked)), want{stage: ops.StageRacked, health: ops.HealthOK, reason: "DiscoveryPending"})
	if got.Placement == nil || got.Placement.Rack != "example-rack" || got.Placement.Facility != "example-facility" || *got.Placement.Position != 12 {
		t.Errorf("placement = %+v", got.Placement)
	}
	run(t, "Reachable", inputs(newDevice(racked)), want{stage: ops.StageReachable, health: ops.HealthOK, reason: "NotRegistered", next: "Qualify the server", held: ops.HeldByNoOne})
	run(t, "Reachable: registered, not qualified", inputs(newDevice(), newCapacity(prep("NotCommissioned"), notPrepared, notHealthy)), want{stage: ops.StageReachable, health: ops.HealthNeedsAction, reason: "NotCommissioned", next: "Qualify the server"})
	run(t, "Qualified: not for sale", inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, avail("AllocationDisabled"))), want{stage: ops.StageQualified, health: ops.HealthOK, reason: "AllocationDisabled", next: "Put up for sale"})
	got = run(t, "Offered", inputs(newDevice(), ready()), want{stage: ops.StageOffered, health: ops.HealthOK, reason: "Available", held: ops.HeldByNoOne})
	if !got.ForSale || got.Location != "example-location" || got.Pool != "example-pool" || got.MachineCapacityRef.Name != capacityName || got.DisplayName != "srv1.rk01.example" {
		t.Errorf("offered = %+v", got)
	}
	reserved := inputs(newDevice(), ready())
	reserved.Reservation = &Reservation{Consumer: api.TypedReference{APIGroup: ProjectGroup, Kind: "Project", Name: "example-project"}, Source: "MachineCapacity"}
	got = run(t, "Offered: reserved", reserved, want{stage: ops.StageOffered, health: ops.HealthOK, reason: "Reserved"})
	if got.ReservedFor == nil || got.ReservedFor.Name != "example-project" || got.ReservationSource != "MachineCapacity" || got.Summary != "Only example-project can use this server." {
		t.Errorf("reserved = %+v", got)
	}
	inUse := inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderAllocation)))
	inUse.Custody, inUse.Allocations = holding(ops.HolderAllocation), []metal.MachineAllocation{newAllocation(metal.AllocationActive)}
	got = run(t, "InUse", inUse, want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse", held: ops.HeldByCustomer})
	if got.HeldBy.Project != "example-project" || got.HeldBy.Summary != "example-project" || got.HeldBy.Machine.Name != "example-machine" || got.HeldBy.AllocationPhase != metal.AllocationActive {
		t.Errorf("held by = %+v", got.HeldBy)
	}
	releasing := inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease)))
	releasing.Custody, releasing.Allocations = holding(ops.HolderRelease), []metal.MachineAllocation{newAllocation(metal.AllocationReleasing)}
	run(t, "Releasing", releasing, want{stage: ops.StageReleasing, health: ops.HealthOK, reason: "Releasing", held: ops.HeldByRelease})
	retired := inputs(newDevice(func(d *inventory.Device) { d.Spec.Lifecycle = inventory.DeviceRetired }), newCapacity(preparedTrue, healthyTrue, avail("DeviceNotActive")))
	run(t, "Retired", retired, want{stage: ops.StageRetired, health: ops.HealthOK, reason: "DeviceNotActive"})

	// Every stage has a case above.
	for _, stage := range ops.ServerStages {
		if !stages[stage] {
			t.Errorf("no case reaches stage %s", stage)
		}
	}
	if len(ops.ServerStages) != 9 {
		t.Fatalf("%d stages, want nine", len(ops.ServerStages))
	}
}

func TestEveryHealthReason(t *testing.T) {
	d := newDevice
	// Prepared False.
	for reason, next := range map[string]string{
		"DeviceUnidentified": "Record its serial number and system UUID", "DeviceReplaced": "Register the new Device", "NotCommissioned": "Qualify the server",
		"CommissioningFailed": "Check the qualification result, then qualify again", "NoCurrentPlan": "Approve a qualification plan for it",
		"PlanAmbiguous": "Leave one plan that applies", "PlanChanged": "Qualify the server again",
	} {
		run(t, "Prepared "+reason, inputs(d(), newCapacity(prep(reason), notPrepared, notHealthy)), want{stage: ops.StageReachable, health: ops.HealthNeedsAction, reason: reason, next: next})
	}
	// Adopted capacity keeps out of every sale stage until a commissioning passes after the adoption.
	run(t, "Prepared Adopted", inputs(d(), newCapacity(prep("Adopted"), notPrepared, notHealthy)), want{stage: ops.StageReachable, health: ops.HealthOK, reason: "Adopted", next: "Qualify the server"})
	run(t, "Prepared AllocationsUnreadable", inputs(d(), newCapacity(prep("AllocationsUnreadable"), notPrepared, notHealthy)), want{stage: ops.StageReachable, health: ops.HealthUnknown, reason: "AllocationsUnreadable"})
	run(t, "Prepared unworded", inputs(d(), newCapacity(prep(""), notPrepared, notHealthy)), want{stage: ops.StageReachable, health: ops.HealthNeedsAction, reason: "NotPrepared"})
	// Healthy False.
	run(t, "Healthy IdentityChanged", inputs(d(), newCapacity(preparedTrue, health("IdentityChanged"), notHealthy)), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: "IdentityChanged", next: "Check the hardware, then qualify again"})
	run(t, "Healthy DiscoveryNotCurrent without a Device", inputs(nil, newCapacity(preparedTrue, health("DiscoveryNotCurrent"), notHealthy)), want{stage: ops.StagePlanned, health: ops.HealthNeedsAction, reason: "DiscoveryNotCurrent", next: "Retry discovery"})
	run(t, "Healthy unworded", inputs(d(), newCapacity(preparedTrue, health(""), notHealthy)), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: "NotHealthy"})
	// Stale discovery explained from the Device, as discoveryCause does.
	stale := func(mods ...func(*inventory.Device)) Inputs {
		return inputs(newDevice(mods...), newCapacity(preparedTrue, health("DiscoveryNotCurrent"), notHealthy))
	}
	for reason, mod := range map[string]func(*inventory.Device){
		"BMCUnreachable":    failing(inventory.ConditionReachable, "ConnectFailed"),
		"BMCKeyNotApproved": failing(inventory.ConditionAuthenticated, "PinNotApproved"),
		"BMCKeyChanged":     failing(inventory.ConditionAuthenticated, "PinMismatch"),
		"BMCAuthFailed":     failing(inventory.ConditionAuthenticated, "Unauthorized"),
		"BMCNotRead":        failing(inventory.ConditionDiscovered, "ReadFailed"),
		"IdentityMismatch":  failing(inventory.ConditionIdentityMatched, "SerialDiffers"),
		"BMCKeyShared":      failing(inventory.ConditionPublicKeyUnique, "Shared"),
		"BMCNotRecorded":    func(d *inventory.Device) { d.Spec.BMC = nil },
		"IdentityNotChecked": func(d *inventory.Device) {
			d.Generation = 2
		},
		"DiscoveryStale": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(now.Add(-3 * time.Hour))
		},
		"BMCKeyNotRecorded": func(d *inventory.Device) { d.Status.Discovery.TLS = nil },
		"CheckPending":      func(*inventory.Device) {},
	} {
		run(t, "Discovery "+reason, stale(mod), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: reason})
	}
	got := run(t, "Discovery not read", stale(func(d *inventory.Device) { d.Status.Discovery.Inventory = nil }), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: "BMCNotRead", next: "Retry discovery"})
	if got.Summary != "Fleet has no hardware read from the management controller." {
		t.Errorf("summary = %q", got.Summary)
	}
	// The BMC answers for itself but not for the server. The fault comes last
	// and never replaces another problem or its next step.
	unread := func(status metav1.ConditionStatus, reason string) func(*inventory.Device) {
		return func(d *inventory.Device) {
			apiMeta.SetStatusCondition(&d.Status.Conditions, cond(inventory.ConditionAuthenticated, metav1.ConditionUnknown, "ReadFailed", ""))
			apiMeta.SetStatusCondition(&d.Status.Conditions, cond(inventory.ConditionDiscovered, status, reason, ""))
		}
	}
	hung := unread(metav1.ConditionUnknown, custody.ReasonBMCSystemUnanswered)
	threeHours := func(d *inventory.Device) {
		d.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(now.Add(-3 * time.Hour))
	}
	reset := "Reset the BMC"
	reasonsOf := func(got ops.ServerStatusStatus) (out []string) {
		for _, r := range got.Reasons {
			out = append(out, r.Reason)
		}
		return out
	}
	onHung := func(name string, in Inputs, w want, reasons ...string) ops.ServerStatusStatus {
		t.Helper()
		w.health, w.reason = ops.HealthNeedsAction, reasons[0]
		got := run(t, "BMC hung, "+name, in, w)
		if !slices.Equal(reasonsOf(got), reasons) || got.Next != w.next {
			t.Errorf("BMC hung, %s: next %q, reasons %v, want %q, %v", name, got.Next, reasonsOf(got), w.next, reasons)
		}
		return got
	}
	heldBy := func(in Inputs, spec *ops.DeviceCustodySpec, allocations ...metal.MachineAllocation) Inputs {
		in.Custody, in.Allocations = spec, allocations
		return in
	}
	fault := "BMCSystemUnanswered"
	got = onHung("for sale", inputs(newDevice(hung), ready()), want{stage: ops.StageOffered, next: reset}, "Available", fault)
	if got.Summary != "Free for any project with an offering for its pool; the management controller answers, but not for the server itself." {
		t.Errorf("summary = %q", got.Summary)
	}
	onHung("evidence too old", stale(hung, threeHours), want{stage: ops.StageQualified, next: reset}, fault)
	onHung("not for sale", inputs(newDevice(hung), newCapacity(preparedTrue, healthyTrue, avail("AllocationDisabled"))), want{stage: ops.StageQualified, next: reset}, "AllocationDisabled", fault)
	onHung("needs a wipe", inputs(newDevice(hung), newCapacity(preparedTrue, healthyTrue, avail("WipeRequired"))), want{stage: ops.StageQualified, next: "Wipe the server"}, "WipeRequired", fault)
	onHung("unregistered", inputs(newDevice(hung)), want{stage: ops.StageReceived, next: reset}, "NotRegistered", fault)
	onHung("unregistered, too old", inputs(newDevice(hung, threeHours)), want{stage: ops.StageReceived, next: reset}, fault)
	for reason, next := range map[string]string{"DeviceReplaced": "Register the new Device", "CommissioningFailed": "Check the qualification result, then qualify again", "NotCommissioned": "Qualify the server"} {
		got = onHung(reason, inputs(newDevice(hung), newCapacity(prep(reason), notPrepared, notHealthy)), want{stage: ops.StageReceived, next: next}, reason, fault)
		if got.Summary != prepared[reason].message {
			t.Errorf("summary = %q", got.Summary)
		}
	}
	onHung("IdentityChanged", inputs(newDevice(hung), newCapacity(preparedTrue, health("IdentityChanged"), notHealthy)), want{stage: ops.StageQualified, next: "Check the hardware, then qualify again"}, "IdentityChanged", fault)
	// Fleet refuses the reset while the identity or the key is in doubt.
	for _, test := range []struct{ kind, reason, next string }{
		{inventory.ConditionIdentityMatched, "IdentityMismatch", "Correct the record or check the hardware"},
		{inventory.ConditionPublicKeyUnique, "BMCKeyShared", "Resolve the duplicate BMC key"},
	} {
		onHung(test.reason, stale(hung, threeHours, failing(test.kind, "Differs")), want{stage: ops.StageQualified, next: test.next}, test.reason, fault)
		onHung(test.reason+", unregistered", inputs(newDevice(hung, failing(test.kind, "Differs"))), want{stage: ops.StageReceived, next: test.next}, test.reason, fault)
	}
	twin := inputs(newDevice(hung), newCapacity(preparedTrue, healthyTrue, avail("IdentityConflict")))
	twin.Duplicate = true
	onHung("IdentityConflict", twin, want{stage: ops.StageQualified, next: "Resolve the duplicate Device"}, "IdentityConflict", fault)
	twin = stale(hung, threeHours)
	twin.Duplicate = true
	onHung("a duplicate, evidence too old", twin, want{stage: ops.StageQualified, next: "Retry discovery"}, "DiscoveryStale", fault)
	onHung("adopted, then released", inputs(newDevice(hung), newCapacity(prep("Adopted"), notPrepared, notHealthy)), want{stage: ops.StageReceived, next: reset}, "Adopted", fault)
	recovering := inputs(newDevice(hung), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease)))
	recovering.Custody = holding(ops.HolderRelease)
	recovering.Recoveries = []ops.DeviceReleaseRecovery{{ObjectMeta: metav1.ObjectMeta{Name: "example-recovery"}, Status: ops.DeviceReleaseRecoveryStatus{Phase: ops.RecoveryPending}}}
	// A reset can cut off a wipe, so while Fleet works on the server no step is to
	// reset the BMC now.
	wait := "Wait until Fleet's work on the server has ended, then reset the BMC"
	onHung("recovering", recovering, want{stage: ops.StageReleasing, next: "Watch recovery example-recovery"}, "Recovering", "Releasing", fault)
	// A queued wipe is admitted only after a fresh read, which the fault prevents.
	// With a current read it can be admitted at any moment.
	checked := "Check that no wipe or erase still runs on the BMC, then reset the BMC"
	queuedStep := map[string]string{"current": wait, "old": checked}
	recoveryStep := map[string]string{"current": "Watch recovery example-recovery", "old": checked}
	working := func(holder ops.HolderType, kind string) *ops.DeviceCustodySpec {
		spec := holding(holder)
		spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: kind, Name: "example-operation"}, Phase: ops.PhaseDispatched, AdmittedAt: metav1.NewTime(now)}
		return spec
	}
	waitFor := func(kind string) string {
		return "Wait until " + kind + " example-operation has ended, then reset the BMC"
	}
	betweenWipes := newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionUnknown, "Wiping", ""))
	stoppedWipe := newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionFalse, custody.ReasonWipeFailed, ""))
	noStep := newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionFalse, "", ""))
	for age, base := range map[string]Inputs{
		"current": inputs(newDevice(hung), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease))),
		"old":     stale(hung, threeHours),
	} {
		onHung("wipe admitted, "+age, heldBy(base, working(ops.HolderRelease, "DeviceWipe"), betweenWipes), want{stage: ops.StageReleasing, next: waitFor("DeviceWipe")}, "Releasing", fault)
		onHung("between two wipes, "+age, heldBy(base, holding(ops.HolderRelease), betweenWipes), want{stage: ops.StageReleasing, next: queuedStep[age]}, "Releasing", fault)
		queuedRecovery := heldBy(base, holding(ops.HolderRelease))
		queuedRecovery.Recoveries = recovering.Recoveries
		reasons := map[string][]string{"current": {"Recovering", "Releasing", fault}, "old": {"Recovering", fault}}[age]
		onHung("recovery queued, "+age, queuedRecovery, want{stage: ops.StageReleasing, next: recoveryStep[age]}, reasons...)
		queuedRecovery.Custody = working(ops.HolderRelease, "DeviceWipe")
		onHung("recovery wiping, "+age, queuedRecovery, want{stage: ops.StageReleasing, next: "Watch recovery example-recovery"}, reasons...)
		onHung("operation in use, "+age, heldBy(base, working(ops.HolderAllocation, "DeviceInstallation"), newAllocation(metal.AllocationActive)), want{stage: ops.StageInUse, next: waitFor("DeviceInstallation")}, "InUse", fault)
		onHung("release stopped with a step, "+age, heldBy(base, releasingExample(), stoppedWipe), want{stage: ops.StageReleasing, next: recoverNext}, custody.ReasonWipeFailed, fault)
		onHung("release stopped without a step, "+age, heldBy(base, releasingExample(), noStep), want{stage: ops.StageReleasing, next: reset}, "CleaningStopped", fault)
		wipingExample := working(ops.HolderRelease, "DeviceWipe")
		wipingExample.Holder.AllocationRef = &ops.LocalReference{Name: "example-allocation"}
		onHung("release stopped, a wipe still admitted, "+age, heldBy(base, wipingExample, noStep), want{stage: ops.StageReleasing, next: waitFor("DeviceWipe")}, "CleaningStopped", fault)
		onHung("in use, custody unreadable, "+age, heldBy(base, nil, newAllocation(metal.AllocationActive)), want{stage: ops.StageInUse, next: wait}, "InUse", fault)
	}
	onHung("for sale, custody unreadable", heldBy(inputs(newDevice(hung), ready()), nil), want{stage: ops.StageOffered, next: wait}, "Available", fault)
	onHung("evidence too old, custody unreadable", heldBy(stale(hung, threeHours), nil), want{stage: ops.StageQualified, next: wait}, fault)
	onHung("commissioning, unregistered", heldBy(inputs(newDevice(hung)), working(ops.HolderNone, "DeviceCommissioning")), want{stage: ops.StageReceived, next: "Qualify the server"}, "NotRegistered", fault)
	onHung("commissioning, evidence too old", heldBy(stale(hung, threeHours), working(ops.HolderNone, "DeviceCommissioning")), want{stage: ops.StageQualified, next: waitFor("DeviceCommissioning")}, fault)
	failedRecovery := recovering
	failedRecovery.Custody = holding(ops.HolderRelease)
	failedRecovery.Custody.Holder.Recovery = &ops.LocalReference{Name: "example-recovery"}
	failedRecovery.Recoveries = []ops.DeviceReleaseRecovery{{ObjectMeta: metav1.ObjectMeta{Name: "example-recovery"}, Status: ops.DeviceReleaseRecoveryStatus{Phase: ops.RecoveryFailed}}}
	if work, doing := workOn(binding{}, failedRecovery); doing != idle {
		t.Errorf("a failed recovery reads as running: %q", work)
	}
	// Fleet refuses the reset of a BMC it never read the server on, or whose key
	// is shared, so the step that works stays.
	neverRead := func(d *inventory.Device) {
		d.Status.Discovery.Inventory = nil
		apiMeta.RemoveStatusCondition(&d.Status.Conditions, inventory.ConditionIdentityMatched)
	}
	onHung("never read, unregistered", inputs(newDevice(hung, neverRead)), want{stage: ops.StageReceived, next: "Retry discovery"}, "IdentityNotChecked", fault)
	onHung("never read, external workload", inputs(newDevice(hung, neverRead, func(d *inventory.Device) {
		d.Spec.ExternalWorkload = &inventory.ExternalWorkload{State: inventory.ExternalWorkloadRunning, Revision: 1, Reason: "synthetic"}
	})), want{stage: ops.StageReceived, next: "Retry discovery"}, custody.ReasonExternalWorkload, "IdentityNotChecked", fault)
	otherSystem := func(d *inventory.Device) {
		d.Status.Discovery.Inventory.Systems[0].UUID = "00000000-0000-4000-8000-000000000002"
	}
	onHung("the server not among those read", inputs(newDevice(hung, otherSystem)), want{stage: ops.StageReceived, next: "Qualify the server"}, "NotRegistered", fault)
	sharedKey := failing(inventory.ConditionPublicKeyUnique, "Shared")
	onHung("key shared, not for sale", inputs(newDevice(hung, sharedKey), newCapacity(preparedTrue, healthyTrue, avail("AllocationDisabled"))), want{stage: ops.StageQualified, next: "Put up for sale"}, "AllocationDisabled", fault)
	onHung("key shared, for sale", inputs(newDevice(hung, sharedKey), ready()), want{stage: ops.StageOffered, next: "Resolve the duplicate BMC key"}, "Available", fault)
	// A retired server is left alone.
	for name, test := range map[string]struct {
		lifecycle inventory.DeviceLifecycle
		holder    ops.HolderType
		reason    string
	}{
		"Retired holder":  {inventory.DeviceActive, ops.HolderRetired, "Retired"},
		"Retired":         {inventory.DeviceRetired, ops.HolderNone, "DeviceNotActive"},
		"Decommissioning": {inventory.DeviceDecommissioning, ops.HolderNone, "DeviceNotActive"},
	} {
		available := avail("DeviceNotActive")
		if test.holder == ops.HolderRetired {
			available = held(test.holder)
		}
		in := inputs(newDevice(hung, func(d *inventory.Device) { d.Spec.Lifecycle = test.lifecycle }), newCapacity(preparedTrue, healthyTrue, available))
		in.Custody = holding(test.holder)
		if got := run(t, "BMC hung, "+name, in, want{stage: ops.StageRetired, health: ops.HealthOK, reason: test.reason}); len(got.Reasons) != 1 || got.Next != "" {
			t.Errorf("%s: next %q, reasons %v", name, got.Next, reasonsOf(got))
		}
	}
	// A held server, with current and with old evidence.
	for age, base := range map[string]Inputs{
		"current": inputs(newDevice(hung), newCapacity(preparedTrue, healthyTrue, held(ops.HolderAllocation))),
		"old":     stale(hung, threeHours),
	} {
		onHung("in use, "+age, heldBy(base, holding(ops.HolderAllocation), newAllocation(metal.AllocationActive)), want{stage: ops.StageInUse, next: reset}, "InUse", fault)
		reclaimed := newAllocation(metal.AllocationActive, cond("Reclaimed", metav1.ConditionTrue, "Releasing", ""))
		onHung("reclaiming, "+age, heldBy(base, holding(ops.HolderAllocation), reclaimed), want{stage: ops.StageReleasing, next: queuedStep[age]}, "Reclaiming", fault)
		orphaned := heldBy(base, holding(ops.HolderRelease), newAllocation(metal.AllocationReleasing))
		orphaned.Gone = map[string]bool{"example-project": true}
		onHung("releasing, project gone, "+age, orphaned, want{stage: ops.StageReleasing, next: "Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server"}, "NotACustomer", fault)
		failedWipe := cond(custody.ConditionCleaning, metav1.ConditionFalse, custody.ReasonWipeFailed, "")
		onHung("release stopped, "+age, heldBy(base, releasingExample(), newAllocation(metal.AllocationReleasing, failedWipe)), want{stage: ops.StageReleasing, next: recoverNext}, custody.ReasonWipeFailed, fault)
		// Verdicts that return before the evidence is read.
		over := holding(ops.HolderAllocation)
		over.Holder.AllocationRef = &ops.LocalReference{Name: "example-allocation"}
		onHung("holder ended, "+age, heldBy(base, over), want{stage: ops.StageReleasing, next: recoverMaybeNext}, "HolderEnded", fault)
		other := newAllocation(metal.AllocationActive)
		other.Name = "example-allocation-2"
		onHung("two allocations, "+age, heldBy(base, holding(ops.HolderNone), newAllocation(metal.AllocationActive), other), want{stage: ops.StageQualified, next: reset}, "AllocationsAmbiguous", fault)
	}
	freeing := inputs(newDevice(hung), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease)))
	freeing = heldBy(freeing, holding(ops.HolderRelease), newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionFalse, custody.ReasonWipeFailed, "")))
	freeing.Custody.Holder.AllocationRef = &ops.LocalReference{Name: "example-allocation"}
	freeing.Allocations[0].Labels[deviceUIDLabel] = "example-uid-0"
	onHung("a release of another incarnation stopped", freeing, want{stage: ops.StageReleasing, next: recoverNext}, custody.ReasonWipeFailed, fault)
	records := inputs(newDevice(hung), ready(), ready())
	records.Capacities[1].Name = "example-capacity-2"
	onHung("two sale records", records, want{stage: ops.StageReceived, next: "Delete all but one sale record"}, "CapacityAmbiguous", fault)
	// A Redfish service that refuses everything also refuses Fleet's own reset.
	stuckRedfish, outOfBand := unread(metav1.ConditionFalse, custody.ReasonBMCRedfishStuck), "Reset the BMC out of band, for example with an IPMI cold reset"
	for name, test := range map[string]struct {
		in      Inputs
		want    want
		reasons []string
	}{
		"for sale":         {inputs(newDevice(stuckRedfish), ready()), want{stage: ops.StageOffered, next: outOfBand}, []string{"Available", "BMCRedfishStuck"}},
		"evidence too old": {stale(stuckRedfish, threeHours), want{stage: ops.StageQualified, next: outOfBand}, []string{"BMCRedfishStuck"}},
		"never read":       {inputs(newDevice(stuckRedfish, neverRead)), want{stage: ops.StageReceived, next: outOfBand}, []string{"BMCRedfishStuck"}},
		"no hardware read": {stale(stuckRedfish, func(d *inventory.Device) { d.Status.Discovery.Inventory = nil }), want{stage: ops.StageQualified, next: outOfBand}, []string{"BMCRedfishStuck"}},
		"not for sale":     {inputs(newDevice(stuckRedfish), newCapacity(preparedTrue, healthyTrue, avail("AllocationDisabled"))), want{stage: ops.StageQualified, next: outOfBand}, []string{"AllocationDisabled", "BMCRedfishStuck"}},
		"not qualified":    {inputs(newDevice(stuckRedfish), newCapacity(prep("NotCommissioned"), notPrepared, notHealthy)), want{stage: ops.StageReceived, next: "Qualify the server"}, []string{"NotCommissioned", "BMCRedfishStuck"}},
		"fresh, no record": {inputs(newDevice(stuckRedfish)), want{stage: ops.StageReceived, next: outOfBand}, []string{"NotRegistered", "BMCRedfishStuck"}},
		"unregistered":     {inputs(newDevice(stuckRedfish, threeHours)), want{stage: ops.StageReceived, next: outOfBand}, []string{"BMCRedfishStuck"}},
		"key shared":       {stale(stuckRedfish, threeHours, failing(inventory.ConditionPublicKeyUnique, "Shared")), want{stage: ops.StageQualified, next: "Resolve the duplicate BMC key"}, []string{"BMCKeyShared", "BMCRedfishStuck"}},
		"other identity":   {stale(stuckRedfish, failing(inventory.ConditionIdentityMatched, "SerialDiffers")), want{stage: ops.StageQualified, next: "Correct the record or check the hardware"}, []string{"IdentityMismatch", "BMCRedfishStuck"}},
	} {
		test.want.health, test.want.reason = ops.HealthNeedsAction, test.reasons[0]
		if got := run(t, "Redfish stuck, "+name, test.in, test.want); !slices.Equal(reasonsOf(got), test.reasons) || got.Next != test.want.next {
			t.Errorf("Redfish stuck, %s: next %q, reasons %v", name, got.Next, reasonsOf(got))
		}
	}
	onStuck := heldBy(inputs(newDevice(stuckRedfish), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease))), working(ops.HolderRelease, "DeviceWipe"), betweenWipes)
	run(t, "Redfish stuck, wipe admitted", onStuck, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "Releasing", next: waitFor("DeviceWipe") + " out of band, for example with an IPMI cold reset"})
	onStuck = heldBy(stale(stuckRedfish, threeHours), holding(ops.HolderRelease), betweenWipes)
	run(t, "Redfish stuck, wipe queued", onStuck, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "Releasing", next: checked + " out of band, for example with an IPMI cold reset"})
	// Fleet refuses the reset here, so the step is what lets it read the server.
	onHung("wipe queued, the server never read", heldBy(stale(hung, neverRead), holding(ops.HolderRelease), betweenWipes), want{stage: ops.StageReleasing, next: "Retry discovery"}, "Releasing", "IdentityNotChecked", fault)
	// Nobody can qualify a server that is being released, so a queued wipe's reset
	// comes before those steps, and before no other.
	releasingWith := func(status inventory.Device, conditions ...metav1.Condition) Inputs {
		return heldBy(inputs(&status, newCapacity(conditions...)), holding(ops.HolderRelease), betweenWipes)
	}
	for reason, next := range map[string]string{"NotCommissioned": "Qualify the server", "CommissioningFailed": "Check the qualification result, then qualify again", "NoCurrentPlan": "Approve a qualification plan for it", "PlanAmbiguous": "Leave one plan that applies", "PlanChanged": "Qualify the server again"} {
		onHung("wipe queued, "+reason, releasingWith(*newDevice(hung, threeHours), prep(reason), notPrepared, notHealthy), want{stage: ops.StageReleasing, next: checked}, "Releasing", reason, fault)
		onHung("wipe not queued, "+reason, releasingWith(*newDevice(hung), prep(reason), notPrepared, notHealthy), want{stage: ops.StageReleasing, next: next}, "Releasing", reason, fault)
	}
	onHung("wipe queued, DeviceReplaced", releasingWith(*newDevice(hung, threeHours), prep("DeviceReplaced"), notPrepared, notHealthy), want{stage: ops.StageReleasing, next: "Register the new Device"}, "Releasing", "DeviceReplaced", fault)
	onHung("wipe queued, IdentityMismatch", releasingWith(*newDevice(hung, threeHours, failing(inventory.ConditionIdentityMatched, "SerialDiffers")), preparedTrue, health("DiscoveryNotCurrent"), notHealthy), want{stage: ops.StageReleasing, next: "Correct the record or check the hardware"}, "Releasing", "IdentityMismatch", fault)
	onHung("wipe queued, BMCKeyShared", releasingWith(*newDevice(hung, threeHours, sharedKey), preparedTrue, health("DiscoveryNotCurrent"), notHealthy), want{stage: ops.StageReleasing, next: "Resolve the duplicate BMC key"}, "Releasing", "BMCKeyShared", fault)
	left := releasingWith(*newDevice(hung, threeHours), prep("PlanChanged"), notPrepared, notHealthy)
	left.Gone = map[string]bool{"example-project": true}
	onHung("wipe queued, plan changed, project gone", left, want{stage: ops.StageReleasing, next: "Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server"}, "NotACustomer", "PlanChanged", fault)
	// A stuck BMC is reset from outside Fleet, so there only the reasons decide.
	stuckRelease := releasingWith(*newDevice(stuckRedfish, threeHours, failing(inventory.ConditionIdentityMatched, "SerialDiffers")), preparedTrue, health("DiscoveryNotCurrent"), notHealthy)
	run(t, "Redfish stuck, wipe queued, IdentityMismatch", stuckRelease, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "Releasing", next: "Correct the record or check the hardware"})
	// A failed connection is no such fault, a good read ends it, and a fault
	// read for an older version of the record does not count.
	for name, mod := range map[string]func(*inventory.Device){
		"the network failed":       unread(metav1.ConditionUnknown, "Unreachable"),
		"the read was cut off":     unread(metav1.ConditionUnknown, "ReadFailed"),
		"the server answers again": func(d *inventory.Device) { hung(d); unread(metav1.ConditionTrue, "InventoryRead")(d) },
		"the record changed since": func(d *inventory.Device) { hung(d); d.Generation = 2 },
	} {
		if got := run(t, "BMC not hung: "+name, inputs(newDevice(mod), ready()), want{stage: ops.StageOffered, health: ops.HealthOK, reason: "Available"}); len(got.Reasons) != 1 {
			t.Errorf("%s: reasons = %+v", name, got.Reasons)
		}
	}
	// The same causes on a Device with no sale record.
	run(t, "Unregistered BMC key not approved", inputs(newDevice(failing(inventory.ConditionAuthenticated, "PinNotApproved"))), want{stage: ops.StageReceived, health: ops.HealthNeedsAction, reason: "BMCKeyNotApproved", next: "Approve the BMC key"})
	run(t, "Unregistered stale", inputs(newDevice(racked, func(d *inventory.Device) { d.Status.Discovery.TLS = nil })), want{stage: ops.StageRacked, health: ops.HealthNeedsAction, reason: "BMCKeyNotRecorded"})
	dup := inputs(newDevice())
	dup.Duplicate = true
	run(t, "Unregistered duplicate", dup, want{stage: ops.StageReachable, health: ops.HealthNeedsAction, reason: "IdentityConflict"})
	run(t, "Unregistered decommissioning", inputs(newDevice(func(d *inventory.Device) { d.Spec.Lifecycle = inventory.DeviceDecommissioning })), want{stage: ops.StageRetired, health: ops.HealthOK, reason: "DeviceNotActive"})
	workload := func(state inventory.ExternalWorkloadState) func(*inventory.Device) {
		return func(d *inventory.Device) {
			d.Spec.ExternalWorkload = &inventory.ExternalWorkload{State: state, Revision: 1, Reason: "synthetic"}
		}
	}
	running := workload(inventory.ExternalWorkloadRunning)
	ended := "Record that the workload ended once the server has left it"
	run(t, "Unregistered external workload", inputs(newDevice(running)), want{stage: ops.StageReachable, health: ops.HealthOK, reason: custody.ReasonExternalWorkload, next: ended})
	run(t, "External workload not qualified", inputs(newDevice(running), newCapacity(metav1.Condition{Type: custody.ConditionPrepared, Status: metav1.ConditionFalse, Reason: "NotCommissioned"})), want{stage: ops.StageReachable, health: ops.HealthOK, reason: custody.ReasonExternalWorkload, next: ended})
	adopting := newCapacity(metav1.Condition{Type: custody.ConditionPrepared, Status: metav1.ConditionFalse, Reason: "NotCommissioned"})
	adopting.Spec.Adoption = &metal.MachineAdoption{}
	run(t, "External workload waiting for its adoption", inputs(newDevice(running), adopting), want{stage: ops.StageReachable, health: ops.HealthOK, reason: custody.ReasonExternalWorkload, next: "Create the Machine that adopts the server"})
	run(t, "External workload after its adoption was released", func() Inputs {
		in := inputs(newDevice(running), adopting)
		released := newAllocation(metal.AllocationReleased)
		released.Spec.Adoption = &metal.MachineAdoption{}
		released.Labels = map[string]string{metal.LabelDeviceUID: string(in.Device.UID)}
		in.Allocations = []metal.MachineAllocation{released}
		return in
	}(), want{stage: ops.StageReachable, health: ops.HealthOK, reason: custody.ReasonExternalWorkload, next: ended})
	run(t, "External workload held for staff work", func() Inputs {
		in := inputs(newDevice(running), newCapacity(metav1.Condition{Type: custody.ConditionPrepared, Status: metav1.ConditionFalse, Reason: "NotCommissioned"}))
		in.Custody = holding(ops.HolderService)
		return in
	}(), want{stage: ops.StageReachable, health: ops.HealthNeedsAction, reason: "NotCommissioned"})
	copied := inputs(newDevice(running))
	copied.Duplicate = true
	if got := run(t, "External workload with a second record", copied, want{stage: ops.StageReachable, health: ops.HealthNeedsAction, reason: custody.ReasonExternalWorkload, next: "Resolve the duplicate Device"}); len(got.Reasons) != 2 || got.Reasons[1].Reason != "IdentityConflict" {
		t.Errorf("reasons = %+v", got.Reasons)
	}
	run(t, "External workload with an unapproved key", inputs(newDevice(running, failing(inventory.ConditionAuthenticated, "PinNotApproved")), newCapacity(preparedTrue, healthyTrue, avail(custody.ReasonExternalWorkload))), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: custody.ReasonExternalWorkload, next: "Approve the BMC key"})
	for age, mod := range map[string]func(*inventory.Device){"current": func(*inventory.Device) {}, "old": threeHours} {
		onHung("external workload, "+age, inputs(newDevice(running, hung, mod), newCapacity(prep("NotCommissioned"), notPrepared, notHealthy)), want{stage: ops.StageReceived, next: reset}, custody.ReasonExternalWorkload, fault)
	}
	run(t, "External workload ended", inputs(newDevice(workload(inventory.ExternalWorkloadEnded)), newCapacity(preparedTrue, healthyTrue, avail("AllocationDisabled"))), want{stage: ops.StageQualified, health: ops.HealthOK, reason: "AllocationDisabled", next: "Put up for sale"})
	run(t, "External workload decommissioned", inputs(newDevice(running, func(d *inventory.Device) { d.Spec.Lifecycle = inventory.DeviceDecommissioning }), newCapacity(preparedTrue, healthyTrue, avail("DeviceNotActive"))), want{stage: ops.StageRetired, health: ops.HealthOK, reason: "DeviceNotActive"})

	// Available False.
	for reason, w := range map[string]want{
		"WipeProofEnded":           {stage: ops.StageQualified, health: ops.HealthNeedsAction, next: "Wipe the server"},
		"CustodyMissing":           {stage: ops.StageQualified, health: ops.HealthNeedsAction},
		"IdentityConflict":         {stage: ops.StageQualified, health: ops.HealthNeedsAction, next: "Resolve the duplicate Device"},
		"CleaningPolicyUnresolved": {stage: ops.StageQualified, health: ops.HealthNeedsAction, next: "Set a cleaning policy that exists"},
		"DeviceNotActive":          {stage: ops.StageQualified, health: ops.HealthOK},
	} {
		w.reason = reason
		run(t, "Available "+reason, inputs(d(), newCapacity(preparedTrue, healthyTrue, avail(reason))), w)
	}
	run(t, "Available CleaningPolicyUnknown", inputs(d(), newCapacity(preparedTrue, healthyTrue, cond(custody.ConditionAvailable, metav1.ConditionUnknown, "CleaningPolicyUnknown", ""))), want{stage: ops.StageQualified, health: ops.HealthUnknown, reason: "CleaningPolicyUnknown"})
	run(t, "Available EarlierWorkUnknown", inputs(d(), newCapacity(preparedTrue, healthyTrue, cond(custody.ConditionAvailable, metav1.ConditionUnknown, custody.ReasonEarlierWorkUnknown, ""))), want{stage: ops.StageQualified, health: ops.HealthUnknown, reason: custody.ReasonEarlierWorkUnknown})
	run(t, "Available NotHealthy with healthy evidence", inputs(d(), newCapacity(preparedTrue, healthyTrue, notHealthy)), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: "NotHealthy"})
	run(t, "Available unworded", inputs(d(), newCapacity(preparedTrue, healthyTrue, avail("SomethingNew"))), want{stage: ops.StageQualified, health: ops.HealthUnknown, reason: "NotAllocatable"})
	run(t, "Available unreported", inputs(d(), newCapacity(preparedTrue, healthyTrue)), want{stage: ops.StageQualified, health: ops.HealthUnknown, reason: "AvailabilityUnknown"})
	noLocation := ready()
	noLocation.Spec.LocationRef = nil
	run(t, "No Location", inputs(d(), noLocation), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: "NoLocation", next: "Set its Location"})
	deleting := ready()
	deleting.DeletionTimestamp = &metav1.Time{Time: now}
	run(t, "Sale record deleting", inputs(d(), deleting), want{stage: ops.StageQualified, health: ops.HealthOK, reason: "CapacityDeleting"})
	disabled := ready()
	disabled.Spec.AllocationPolicy = "Disabled"
	run(t, "Available True but not for sale", inputs(d(), disabled), want{stage: ops.StageQualified, health: ops.HealthOK, reason: "AllocationDisabled", next: "Put up for sale"})

	// Holders without an allocation record.
	for holder, w := range map[ops.HolderType]want{
		ops.HolderRelease:    {stage: ops.StageReleasing, health: ops.HealthOK, reason: "Releasing", held: ops.HeldByRelease},
		ops.HolderService:    {stage: ops.StageQualified, health: ops.HealthOK, reason: "InService", held: ops.HeldByService},
		ops.HolderRetired:    {stage: ops.StageRetired, health: ops.HealthOK, reason: "Retired", held: ops.HeldByRetired},
		ops.HolderNone:       {stage: ops.StageQualified, health: ops.HealthOK, reason: "OperationRunning", held: ops.HeldByNoOne},
		ops.HolderAllocation: {stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse", held: ops.HeldByCustomer},
		"Somethingelse":      {stage: ops.StageQualified, health: ops.HealthOK, reason: "Held", held: ops.HeldByNoOne},
	} {
		in := inputs(d(), newCapacity(preparedTrue, healthyTrue, held(holder)))
		in.Custody = holding(holder)
		run(t, "Held by "+string(holder), in, w)
	}
	// Without custody, the holder comes from the projector's message.
	noCustody := inputs(d(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderService)))
	noCustody.Custody = nil
	run(t, "Held, read from the message", noCustody, want{stage: ops.StageQualified, health: ops.HealthOK, reason: "InService", held: ops.HeldByNoOne})
	operation := inputs(d(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderNone)))
	operation.Custody = &ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderNone}, ActiveOperation: &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DevicePowerOperation", Name: "example-power"}, Phase: "Running", AdmittedAt: metav1.NewTime(now)}}
	got = run(t, "Operation running", operation, want{stage: ops.StageQualified, health: ops.HealthOK, reason: "OperationRunning"})
	if got.Operation == nil || got.Operation.Name != "example-power" || got.Operation.Deadline != nil {
		t.Errorf("operation = %+v", got.Operation)
	}

	// Allocations.
	bound := func(allocations ...metal.MachineAllocation) Inputs {
		in := inputs(d(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderAllocation)))
		in.Custody, in.Allocations = holding(ops.HolderAllocation), allocations
		return in
	}
	run(t, "Allocating", bound(newAllocation("")), want{stage: ops.StageInUse, health: ops.HealthOK, reason: "Allocating", held: ops.HeldByCustomer})
	run(t, "Allocation phase unknown", bound(newAllocation("Strange")), want{stage: ops.StageInUse, health: ops.HealthUnknown, reason: "AllocationPhaseUnknown"})
	got = run(t, "Release refused", bound(newAllocation(metal.AllocationActive, cond(custody.ConditionCleaning, metav1.ConditionFalse, custody.ReasonReleaseUnproven, "operation power-example"))), want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "InUse"})
	if got.Reasons[1].Reason != "ReclaimRefused" {
		t.Errorf("reasons = %+v", got.Reasons)
	}
	run(t, "Reclaiming", bound(newAllocation(metal.AllocationActive, cond("Reclaimed", metav1.ConditionTrue, "Releasing", ""))), want{stage: ops.StageReleasing, health: ops.HealthOK, reason: "Reclaiming", held: ops.HeldByRelease})
	got = run(t, "Reclaim refused", bound(newAllocation(metal.AllocationActive, cond("Reclaimed", metav1.ConditionFalse, "ReleaseUnproven", ""))), want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "InUse"})
	if got.Reasons[1].Reason != "ReclaimRefused" {
		t.Errorf("reasons = %+v", got.Reasons)
	}
	second := newAllocation(metal.AllocationActive)
	second.Name = "example-allocation-2"
	run(t, "Two allocations, custody holds", bound(newAllocation(metal.AllocationActive), second), want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse"})
	ambiguous := bound(newAllocation(metal.AllocationActive), second)
	ambiguous.Capacities[0].Status.Conditions[2] = availableTrue
	ambiguous.Custody = holding(ops.HolderNone)
	run(t, "Two allocations", ambiguous, want{stage: ops.StageQualified, health: ops.HealthUnknown, reason: "AllocationsAmbiguous"})
	released := bound(newAllocation(metal.AllocationReleased))
	released.Capacities[0].Status.Conditions[2] = availableTrue
	released.Custody = holding(ops.HolderNone)
	run(t, "A Released allocation is history", released, want{stage: ops.StageOffered, health: ops.HealthOK, reason: "Available", held: ops.HeldByNoOne})
	// Every server sees the namespace's allocations; one for another
	// server's sale record or Device never touches this one.
	elsewhere := newAllocation(metal.AllocationActive)
	elsewhere.Spec.MachineCapacityRef.Name, elsewhere.Spec.DeviceRef.Name = "example-capacity-2", "example-server-2"
	sameCapacityOtherDevice := newAllocation(metal.AllocationActive)
	sameCapacityOtherDevice.Spec.DeviceRef.Name = "example-server-2"
	otherServers := inputs(d(), ready())
	sameDeviceOtherCapacity := newAllocation(metal.AllocationActive)
	sameDeviceOtherCapacity.Spec.MachineCapacityRef.Name = "example-capacity-2"
	otherServers.Allocations = []metal.MachineAllocation{elsewhere, sameCapacityOtherDevice, sameDeviceOtherCapacity}
	run(t, "Another server's allocations", otherServers, want{stage: ops.StageOffered, health: ops.HealthOK, reason: "Available", held: ops.HeldByNoOne})
	otherIncarnation := newAllocation(metal.AllocationActive)
	otherIncarnation.Labels[deviceUIDLabel] = "example-uid-0"
	run(t, "An allocation for another incarnation", bound(otherIncarnation), want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse", held: ops.HeldByCustomer})
	// In use with stale evidence: keeps its stage, needs action.
	stalled := bound(newAllocation(metal.AllocationActive))
	stalled.Capacities[0].Status.Conditions[1] = health("DiscoveryNotCurrent")
	stalled.Device = newDevice(failing(inventory.ConditionReachable, "ConnectFailed"))
	got = run(t, "In use, BMC unreachable", stalled, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "InUse", next: "Check the BMC address and its network"})
	if got.Reasons[1].Reason != "BMCUnreachable" || got.Summary != "Used by example-machine in example-project; Fleet cannot reach the server's management controller." {
		t.Errorf("stale in use = %+v", got)
	}
	// Nobody can qualify an adopted server while an allocation holds it, so only
	// another problem needs action. The conditions are the projector's own.
	adoptedAt := now.Add(-time.Hour)
	adoptedServer := func(device *inventory.Device, spec *ops.DeviceCustodySpec, allocations ...metal.MachineAllocation) Inputs {
		projected := custody.ProjectCapacity(custody.CapacityInputs{Generation: 1, DeviceUID: string(device.UID), DeviceActive: true, Discovery: custody.DiscoveryInput{Current: true}, Custody: spec, AllocationPolicyEnabled: true, Cleaning: custody.CleaningResolved, AdoptedAt: &adoptedAt})
		return heldBy(inputs(device, newCapacity(projected.Conditions...)), spec, allocations...)
	}
	otherOne := newAllocation(metal.AllocationActive)
	otherOne.Name = "example-allocation-2"
	for name, allocations := range map[string][]metal.MachineAllocation{"active": {newAllocation(metal.AllocationActive)}, "named by two allocations": {newAllocation(metal.AllocationActive), otherOne}} {
		inUse := holding(ops.HolderAllocation)
		inUse.Holder.AllocationRef = &ops.LocalReference{Name: "example-allocation"}
		for device, mod := range map[string]func(*inventory.Device){"plain": func(*inventory.Device) {}, "never read": undiscovered, "with a workload mark": running} {
			if got := run(t, "Adopted, "+name+", "+device, adoptedServer(newDevice(mod), inUse, allocations...), want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse", held: ops.HeldByCustomer}); len(got.Reasons) != 1 || got.Next != "" {
				t.Errorf("adopted %s, %s: next %q, reasons %v", name, device, got.Next, reasonsOf(got))
			}
		}
		noBMC := func(d *inventory.Device) { d.Spec.BMC = nil }
		for problem, test := range map[string]struct {
			mods      []func(*inventory.Device)
			duplicate bool
			reason    string
			next      string
		}{
			"unreachable":        {mods: []func(*inventory.Device){failing(inventory.ConditionReachable, "ConnectFailed")}, reason: "BMCUnreachable", next: "Check the BMC address and its network"},
			"hung":               {mods: []func(*inventory.Device){hung}, reason: fault, next: reset},
			"read long ago":      {mods: []func(*inventory.Device){threeHours}, reason: "DiscoveryStale", next: "Retry discovery"},
			"duplicate":          {duplicate: true, reason: "IdentityConflict", next: "Resolve the duplicate Device"},
			"no BMC":             {mods: []func(*inventory.Device){noBMC}, reason: "BMCNotRecorded", next: "Record its BMC endpoint and system UUID"},
			"no BMC, never read": {mods: []func(*inventory.Device){undiscovered, noBMC}, reason: "BMCNotRecorded", next: "Record its BMC endpoint and system UUID"},
		} {
			in := adoptedServer(newDevice(test.mods...), inUse, allocations...)
			in.Duplicate = test.duplicate
			if got := run(t, "Adopted, "+name+", "+problem, in, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "InUse", next: test.next}); !slices.Equal(reasonsOf(got), []string{"InUse", test.reason}) {
				t.Errorf("adopted %s, %s: reasons = %v", name, problem, reasonsOf(got))
			}
		}
	}
	run(t, "Adopted, then released", adoptedServer(newDevice(), holding(ops.HolderNone), newAllocation(metal.AllocationReleased)), want{stage: ops.StageReachable, health: ops.HealthOK, reason: "Adopted", next: "Qualify the server"})
	unqualified := bound(newAllocation(metal.AllocationActive))
	unqualified.Capacities[0].Status.Conditions = []metav1.Condition{prep("PlanChanged"), notPrepared, notHealthy}
	run(t, "In use, plan changed", unqualified, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "InUse", next: "Qualify the server again"})
	namespaced := newAllocation(metal.AllocationActive)
	namespaced.Spec.ConsumerRef = api.TypedReference{Kind: "Namespace", Name: "example-tenant"}
	got = run(t, "Namespace consumer", bound(namespaced), want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse", held: ops.HeldByCustomer})
	if got.HeldBy.Project != "" || got.HeldBy.Summary != "Namespace example-tenant" {
		t.Errorf("held by = %+v", got.HeldBy)
	}

	// A release that cannot go on says so, with the cause and the next step.
	stoppedAt := func(reason, detail string, age time.Duration) metav1.Condition {
		c := cond(custody.ConditionCleaning, metav1.ConditionFalse, reason, detail)
		c.LastTransitionTime = metav1.NewTime(now.Add(-age))
		return c
	}
	for reason, stop := range stops {
		for detail, shown := range map[string]string{"the detail.": " (the detail).", "": "."} {
			stopped := bound(newAllocation(metal.AllocationReleasing, stoppedAt(reason, detail, custody.DefaultCleaningGrace)))
			stopped.Custody = releasingExample()
			stopped.Capacities[0].Status.Conditions[1] = health("IdentityChanged")
			got = run(t, "Release stopped "+reason+detail, stopped, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: reason, next: stop.next, held: ops.HeldByRelease})
			if got.Summary != "Taking the server back from example-machine in example-project has stopped: "+stop.message+shown || got.Reasons[1].Reason != "IdentityChanged" || stop.next == "" {
				t.Errorf("stopped release = %+v", got)
			}
		}
	}
	unworded := bound(newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionFalse, "", "")))
	unworded.Custody = releasingExample()
	run(t, "Release stopped, no reason", unworded, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "CleaningStopped"})
	for _, reason := range []string{custody.ReasonDriveMissing, custody.ReasonDriveUncovered} {
		waiting := bound(newAllocation(metal.AllocationReleasing, stoppedAt(reason, "drive disk-0 cannot be cleaned", custody.DefaultCleaningGrace-time.Second)))
		waiting.Custody = releasingExample()
		got = run(t, "Release waits, "+reason, waiting, want{stage: ops.StageReleasing, health: ops.HealthOK, reason: "WaitingForDrive"})
		if got.Summary != "Taking the server back from example-machine in example-project waits up to 10 min for a drive that cannot be wiped now (drive disk-0 cannot be cleaned)." || strandedStates[got.Reasons[0].Reason] != "" {
			t.Errorf("waiting release = %+v", got)
		}
	}
	releasing := bound(newAllocation(metal.AllocationReleasing))
	releasing.Custody = releasingExample()
	got = run(t, "Releasing", releasing, want{stage: ops.StageReleasing, health: ops.HealthOK, reason: "Releasing", held: ops.HeldByRelease})
	// The release holds the server, and the project it comes from is still named.
	if got.Summary != "Released by example-project, wiping after example-machine was deleted." || got.HeldBy.Summary != "Release" || got.HeldBy.Project != "example-project" || got.HeldBy.ConsumerRef.Name != "example-project" || got.HeldBy.Machine.Name != "example-machine" {
		t.Errorf("releasing = %+v", got)
	}
	// A server a customer still holds never reads as released.
	for name, allocation := range map[string]metal.MachineAllocation{
		"allocating":      newAllocation(""),
		"in use":          newAllocation(metal.AllocationActive),
		"reclaim refused": newAllocation(metal.AllocationActive, cond("Reclaimed", metav1.ConditionFalse, "ReleaseUnproven", "")),
	} {
		got = run(t, "Held, "+name, bound(allocation), want{stage: ops.StageInUse, health: map[bool]ops.ServerHealth{true: ops.HealthNeedsAction, false: ops.HealthOK}[name == "reclaim refused"], reason: map[bool]string{true: "Allocating", false: "InUse"}[name == "allocating"], held: ops.HeldByCustomer})
		if strings.Contains(got.Summary, "Released") || got.HeldBy.Summary != "example-project" {
			t.Errorf("%s = %+v", name, got)
		}
	}
	holder := func(kind ops.HolderType, allocation string) *ops.DeviceCustodySpec {
		spec := holding(kind)
		spec.Holder.AllocationRef = &ops.LocalReference{Name: allocation}
		return spec
	}
	for name, spec := range map[string]*ops.DeviceCustodySpec{"no one": holding(ops.HolderNone), "another allocation": holder(ops.HolderAllocation, "example-allocation-2")} {
		lost := bound(newAllocation(metal.AllocationActive))
		lost.Custody = spec
		got = run(t, "Custody names "+name, lost, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "CustodyLost", next: "Leave it in use; Fleet normally takes the record back by itself", held: ops.HeldByCustomer})
		if got.Summary != "Used by example-machine in example-project, but Fleet's custody record no longer says so." {
			t.Errorf("summary = %q", got.Summary)
		}
	}
	// Only a release writes the condition, so its Machine is being deleted.
	abandoned := bound(newAllocation(metal.AllocationActive, stoppedAt(custody.ReasonCustodyLost, "", time.Hour)))
	abandoned.Custody = holding(ops.HolderNone)
	run(t, "Custody lost, and the Machine is deleted", abandoned, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "CustodyLost", next: recoverNext})
	current := bound(newAllocation(metal.AllocationActive))
	current.Custody = holder(ops.HolderAllocation, "example-allocation")
	run(t, "Custody names the allocation", current, want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse"})
	// An undo that did not happen leaves a holder that is over.
	// Whether a server whose allocation is gone was bound allocation-only
	// is the site's configuration, so the step says when a recovery is
	// refused.
	for name, test := range map[string]struct {
		allocations []metal.MachineAllocation
		next        string
	}{"no longer exists": {nil, recoverMaybeNext}, "is Released": {[]metal.MachineAllocation{newAllocation(metal.AllocationReleased)}, recoverNext}} {
		ended := bound(test.allocations...)
		ended.Custody = holder(ops.HolderAllocation, "example-allocation")
		got = run(t, "The holder "+name, ended, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "HolderEnded", next: test.next, held: ops.HeldByRelease})
		if got.Summary != "Held for allocation example-allocation, which "+name+", so no release will free the server." {
			t.Errorf("summary = %q", got.Summary)
		}
	}
	// A recovery is refused for an allocation no wipe cleans, and for a
	// capacity whose cleaning policy it cannot pin, so the step is not to
	// create one.
	allocationOnly := func(phase string, conditions ...metav1.Condition) metal.MachineAllocation {
		a := newAllocation(phase, conditions...)
		a.Spec.AllocationOnly = true
		return a
	}
	adopted := allocationOnly(metal.AllocationReleased)
	adopted.Spec.Adoption = &metal.MachineAdoption{}
	for name, test := range map[string]struct {
		in   Inputs
		next string
	}{
		"its allocation was allocation-only": {bound(allocationOnly(metal.AllocationReleased)), unwipeableNext},
		"its allocation was adopted":         {bound(adopted), recoverNext},
		"its capacity names no cleaning policy": {func() Inputs {
			in := bound()
			in.Capacities[0].Spec.CleaningPolicyRef.Name = ""
			return in
		}(), noPolicyNext},
		"its cleaning policy does not exist": {func() Inputs {
			in := bound()
			in.Capacities[0].Status.Conditions[2] = avail("CleaningPolicyUnresolved")
			return in
		}(), noPolicyNext},
		"its capacity is adopted": {func() Inputs {
			in := bound()
			in.Capacities[0].Spec.Adoption = &metal.MachineAdoption{}
			return in
		}(), recoverNext},
	} {
		test.in.Custody = holder(ops.HolderAllocation, "example-allocation")
		run(t, "The holder is over and "+name, test.in, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "HolderEnded", next: test.next, held: ops.HeldByRelease})
	}
	unwipeable := bound(allocationOnly(metal.AllocationActive, stoppedAt(custody.ReasonCustodyLost, "", time.Hour)))
	unwipeable.Custody = holding(ops.HolderNone)
	run(t, "Custody lost of an allocation-only allocation", unwipeable, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "CustodyLost", next: unwipeableNext})
	// The Device was recorded again, so the allocation is another
	// incarnation's, and custody still names it.
	replaced := newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionFalse, custody.ReasonDeviceRecreated, "the Device was recorded again"))
	replaced.Labels[deviceUIDLabel] = "example-uid-0"
	again := bound(replaced)
	again.Capacities[0].Status.Conditions[2] = held(ops.HolderRelease)
	again.Custody = holder(ops.HolderRelease, "example-allocation")
	run(t, "A release stopped at another incarnation", again, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "DeviceRecreated"})
	// Leaving the customer set releases nothing. Not knowing the set says
	// nothing, as in every case above.
	gone := bound(newAllocation(metal.AllocationActive))
	gone.Gone = map[string]bool{"example-project": true}
	got = run(t, "The project is no customer", gone, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "InUse", next: "Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server"})
	if got.Reasons[1].Reason != "NotACustomer" || got.Summary != "Used by example-machine in example-project. Its project is gone or is no longer a customer." {
		t.Errorf("no customer = %+v", got)
	}
	// An allocation a staff recovery took needs no project.
	recovered := bound(newAllocation(metal.AllocationActive, cond("Recovered", metav1.ConditionTrue, "StaffRecovery", "recovery example-recovery holds the server")))
	recovered.Gone = map[string]bool{"example-project": true}
	if got = run(t, "A recovered allocation of a project that is no customer", recovered, want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse"}); len(got.Reasons) != 1 {
		t.Errorf("recovered = %+v", got.Reasons)
	}
	// A claim whose fence has not moved, with nothing running, is undone
	// by Fleet: no recovery is asked for.
	fence := int64(4)
	undone := bound()
	undone.Custody = holder(ops.HolderAllocation, "example-allocation")
	undone.Custody.Fence, undone.Custody.Holder.ClaimFence = fence, &fence
	if got = run(t, "The holder is over and nothing ran since the claim", undone, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "HolderEnded"}); got.Next != "" {
		t.Errorf("next = %q, want none", got.Next)
	}
	moved := fence + 1
	undone.Custody.Fence = moved
	run(t, "The holder is over and the fence moved since the claim", undone, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "HolderEnded", next: recoverMaybeNext})
	// No recovery wipes a drive behind a RAID controller that the allocation's
	// policy has no method for. It does once the host reaches the drive.
	for _, test := range []struct {
		reason     string
		protocol   string
		controller bool
		next       string
	}{
		{custody.ReasonWipeFailed, "NVMe", true, moveDriveRecoverNext},
		{custody.ReasonWipeFailed, "NVMe", false, recoverNext},
		{custody.ReasonDriveUncovered, "NVMe", true, moveDriveNext},
		// No bay makes this one erasable: the policy has no rule for it.
		{custody.ReasonDriveUncovered, "SAS", true, stops[custody.ReasonDriveUncovered].next},
	} {
		uncovered := newAllocation(metal.AllocationReleasing, stoppedAt(test.reason, "", time.Hour))
		uncovered.Spec.CleaningPolicy.Spec = ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD}, Methods: []ops.CleaningMethod{ops.MethodOverwrite}}}}
		in := bound(uncovered)
		device := in.Device.DeepCopyObject().(*inventory.Device)
		device.Status.Discovery.Inventory.Systems = []inventory.ObservedSystem{{UUID: device.Spec.Identity.SystemUUID, Storage: &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{
			{ID: "disk-0", SerialNumber: "SN-EXAMPLE", Protocol: test.protocol, MediaType: "SSD", CapacityBytes: 1 << 30, BehindRAIDController: test.controller}}}}}
		in.Device, in.Custody = device, releasingExample()
		if got := Derive(in); got.Next != test.next || got.Health != ops.HealthNeedsAction {
			t.Errorf("%s, %s behind a controller %v: next %q, want %q", test.reason, test.protocol, test.controller, got.Next, test.next)
		}
		// So is a recovery that takes over from one that failed or was deleted.
		if test.controller && test.reason == custody.ReasonWipeFailed {
			in.Custody = holder(ops.HolderRelease, "example-allocation")
			in.Custody.Holder.Recovery = &ops.LocalReference{Name: "example-recovery"}
			for _, recoveries := range [][]ops.DeviceReleaseRecovery{nil, {{ObjectMeta: metav1.ObjectMeta{Name: "example-recovery"}, Status: ops.DeviceReleaseRecoveryStatus{Phase: ops.RecoveryFailed}}}, {{ObjectMeta: metav1.ObjectMeta{Name: "example-recovery-2"}, Status: ops.DeviceReleaseRecoveryStatus{Phase: ops.RecoveryFailed}}}} {
				in.Recoveries = recoveries
				in.Replaceable = nil
				if got := Derive(in); got.Next != moveDriveRecoverNext || got.Reasons[0].Reason != "RecoveryFailed" {
					t.Errorf("recoveries %+v: next %q, want %q", recoveries, got.Next, moveDriveRecoverNext)
				}
				in.Replaceable = map[string]bool{"example-allocation": true}
				if got := Derive(in); got.Next == moveDriveRecoverNext || !strings.Contains(strings.ToLower(got.Next), "create a") {
					t.Errorf("recoveries %+v, and the capacity's policy qualifies: next %q, want a new recovery", recoveries, got.Next)
				}
			}
			in.Recoveries, in.Replaceable = nil, nil
		}
		// A recovery is refused for an ended allocation's policy too, but not
		// for that of an allocation of an earlier incarnation of the Device.
		if test.reason != custody.ReasonWipeFailed {
			continue
		}
		in.Allocations[0].Status = metal.MachineAllocationStatus{Phase: metal.AllocationReleased}
		in.Custody = holder(ops.HolderAllocation, "example-allocation")
		if got := Derive(in); got.Next != test.next || got.Reasons[0].Reason != "HolderEnded" {
			t.Errorf("released, behind a controller %v: next %q, want %q", test.controller, got.Next, test.next)
		}
		in.Allocations[0].Labels[deviceUIDLabel] = "example-uid-0"
		if got := Derive(in); got.Next != recoverNext {
			t.Errorf("another incarnation: next %q, want %q", got.Next, recoverNext)
		}
	}
	// A staff recovery that runs comes first and replaces the step to create
	// one; one that failed is added while the server stays out of use.
	recovery := func(name string, phase ops.RecoveryPhase, age time.Duration) ops.DeviceReleaseRecovery {
		r := ops.DeviceReleaseRecovery{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, CreationTimestamp: metav1.NewTime(now.Add(-age))}}
		r.Spec.DeviceRef.Name = deviceName
		r.Status = ops.DeviceReleaseRecoveryStatus{Phase: phase, Reason: "Synthetic", Message: "synthetic failure"}
		return r
	}
	wiping := bound(newAllocation(metal.AllocationReleasing, stoppedAt(custody.ReasonWipeFailed, "", time.Hour)))
	wiping.Custody = releasingExample()
	wiping.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryFailed, time.Hour), recovery("example-recovery-2", ops.RecoveryWiping, time.Minute)}
	got = run(t, "A staff recovery wipes the server", wiping, want{stage: ops.StageReleasing, health: ops.HealthOK, reason: "Recovering", next: "Watch recovery example-recovery-2"})
	if got.Summary != "Staff recovery example-recovery-2 is wiping and releasing the server." || got.Reasons[1].Reason != custody.ReasonWipeFailed {
		t.Errorf("recovering = %+v", got)
	}
	wiping.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryPending, time.Minute)}
	if got = run(t, "A staff recovery waits", wiping, want{stage: ops.StageReleasing, health: ops.HealthOK, reason: "Recovering"}); got.Summary != "Staff recovery example-recovery-1 waits: synthetic failure." {
		t.Errorf("waiting recovery = %q", got.Summary)
	}
	wiping.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryFailed, time.Minute), recovery("example-recovery-0", ops.RecoverySucceeded, time.Hour)}
	got = run(t, "A staff recovery failed", wiping, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: custody.ReasonWipeFailed, next: recoverNext})
	if last := got.Reasons[len(got.Reasons)-1]; last.Reason != "RecoveryFailed" || last.Message != "Staff recovery example-recovery-1 failed: synthetic failure." {
		t.Errorf("failed recovery = %+v", got.Reasons)
	}
	// One that still holds the server stops its release, even when the
	// allocation does not say so.
	kept := bound(newAllocation(metal.AllocationReleasing))
	kept.Custody = releasingExample()
	kept.Custody.Holder.Recovery = &ops.LocalReference{Name: "example-recovery-1"}
	kept.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryFailed, time.Minute)}
	if got = run(t, "A failed staff recovery holds the server", kept, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "RecoveryFailed", next: "Read why recovery example-recovery-1 failed, then create a new one"}); len(got.Reasons) != 1 || got.Summary != "Taking the server back from example-machine in example-project has stopped: staff recovery example-recovery-1 failed: synthetic failure." {
		t.Errorf("held by a failed recovery = %+v", got.Reasons)
	}
	// One that was deleted holds it for nobody either, whatever other recoveries
	// say and whatever else is wrong with the server.
	kept.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-0", ops.RecoveryCancelled, time.Hour)}
	kept.Capacities[0].Status.Conditions[1] = health("IdentityChanged")
	if got = run(t, "A deleted staff recovery holds the server", kept, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "RecoveryFailed", next: recoverNext}); got.Summary != "Taking the server back from example-machine in example-project has stopped: staff recovery example-recovery-1 was deleted before the server was clean." {
		t.Errorf("held by a deleted recovery = %+v", got)
	}
	// So does one that holds the server for an allocation that is over.
	over := bound()
	over.Custody = holder(ops.HolderRelease, "example-allocation")
	over.Custody.Holder.Recovery = &ops.LocalReference{Name: "example-recovery-1"}
	if got = run(t, "A deleted staff recovery of an allocation that is over", over, want{stage: ops.StageReleasing, health: ops.HealthNeedsAction, reason: "HolderEnded", next: recoverMaybeNext}); got.Reasons[len(got.Reasons)-1].Reason != "RecoveryFailed" {
		t.Errorf("held by a deleted recovery = %+v", got.Reasons)
	}
	// One that runs is watched, also when a later one was refused.
	kept.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryWiping, time.Hour), recovery("example-recovery-2", ops.RecoveryFailed, time.Minute)}
	run(t, "A later recovery was refused", kept, want{stage: ops.StageReleasing, health: ops.HealthOK, reason: "Recovering", next: "Watch recovery example-recovery-1"})
	// A failed recovery of a server in use says nothing.
	inUse := bound(newAllocation(metal.AllocationActive))
	inUse.Custody = holder(ops.HolderAllocation, "example-allocation")
	inUse.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryFailed, time.Minute)}
	if got = run(t, "A refused recovery of a server in use", inUse, want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse"}); len(got.Reasons) != 1 {
		t.Errorf("in use = %+v", got.Reasons)
	}
	// A reclaim that is under way or due needs no project. The release of a
	// deleted Machine does, also on a server that a reclaim could take back.
	consumer := newAllocation("").Spec.ConsumerRef
	other := consumer
	other.Name = "example-project-2"
	marked := cond("Reclaimed", metav1.ConditionTrue, "ReservationReleased", "")
	unproven := cond("Reclaimed", metav1.ConditionFalse, "ReleaseUnproven", "")
	const ask, remove = "Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server", "Make the project a customer again, remove the reservation, which takes the server from its Machine for good, or create a DeviceReleaseRecovery"
	for name, test := range map[string]struct {
		allocation metal.MachineAllocation
		reserved   *api.TypedReference
		policy     string
		next       string
	}{
		"releasing, its Machine deleted":               {newAllocation(metal.AllocationReleasing), &consumer, metal.ReservationReleaseReclaim, ask},
		"releasing, its Machine deleted, unreserved":   {newAllocation(metal.AllocationReleasing), nil, metal.ReservationReleaseReclaim, ask},
		"releasing, reclaimed":                         {newAllocation(metal.AllocationReleasing, marked), nil, metal.ReservationReleaseReclaim, ""},
		"releasing, reclaimed after a refusal":         {newAllocation(metal.AllocationReleasing, unproven), nil, metal.ReservationReleaseReclaim, ""},
		"active, reserved":                             {newAllocation(metal.AllocationActive), &consumer, metal.ReservationReleaseReclaim, remove},
		"active, reserved, kept":                       {newAllocation(metal.AllocationActive), &consumer, metal.ReservationReleaseRetain, ask},
		"active, no longer reserved":                   {newAllocation(metal.AllocationActive), nil, metal.ReservationReleaseReclaim, ""},
		"active, reserved for another":                 {newAllocation(metal.AllocationActive), &other, metal.ReservationReleaseReclaim, ""},
		"active, no longer reserved, kept":             {newAllocation(metal.AllocationActive), nil, metal.ReservationReleaseRetain, ask},
		"active, reclaim marked, its reservation back": {newAllocation(metal.AllocationActive, marked), &consumer, metal.ReservationReleaseReclaim, remove},
		"pending": {newAllocation(""), &consumer, metal.ReservationReleaseReclaim, ""},
	} {
		test.allocation.Spec.ReservedOnly = true
		in := bound(test.allocation)
		in.Gone = gone.Gone
		in.Capacities[0].Spec.ReservedFor, in.Capacities[0].Spec.ReservationReleasePolicy = test.reserved, test.policy
		got := Derive(in)
		reported := slices.ContainsFunc(got.Reasons, func(r ops.ServerHealthReason) bool { return r.Reason == "NotACustomer" })
		if reported != (test.next != "") || (reported && (got.Next != test.next || got.Health != ops.HealthNeedsAction)) {
			t.Errorf("%s: health %s, next %q, reasons %+v, want next %q", name, got.Health, got.Next, got.Reasons, test.next)
		}
	}
	// No recovery wipes an allocation-only allocation.
	for name, test := range map[string]struct {
		reserved *api.TypedReference
		next     string
	}{
		"unreserved": {nil, "Make the project a customer again"},
		"reserved":   {&consumer, "Make the project a customer again, or remove the reservation, which takes the server from its Machine for good"},
	} {
		in := bound(allocationOnly(metal.AllocationActive))
		in.Allocations[0].Spec.ReservedOnly = test.reserved != nil
		in.Gone = gone.Gone
		in.Capacities[0].Spec.ReservedFor, in.Capacities[0].Spec.ReservationReleasePolicy = test.reserved, metal.ReservationReleaseReclaim
		if got := Derive(in); got.Next != test.next || got.Reasons[1].Reason != "NotACustomer" {
			t.Errorf("allocation-only, %s: next %q, reasons %+v, want next %q", name, got.Next, got.Reasons, test.next)
		}
	}
	shared := bound(newAllocation(metal.AllocationActive))
	shared.Gone = gone.Gone
	shared.Capacities[0].Spec.ReservationReleasePolicy = metal.ReservationReleaseReclaim
	run(t, "Nothing reclaims a server sold without a reservation", shared, want{stage: ops.StageInUse, health: ops.HealthNeedsAction, reason: "InUse", next: ask})
	gone.Gone = map[string]bool{"example-project-2": true}
	if got = run(t, "The project is a customer", gone, want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse"}); len(got.Reasons) != 1 {
		t.Errorf("reasons = %+v", got.Reasons)
	}
	tenant := newAllocation(metal.AllocationActive)
	tenant.Spec.ConsumerRef = api.TypedReference{Kind: "Namespace", Name: "example-tenant"}
	gone.Allocations = []metal.MachineAllocation{tenant}
	run(t, "A namespace is no project", gone, want{stage: ops.StageInUse, health: ops.HealthOK, reason: "InUse"})
	refused := cond(custody.ConditionAvailable, metav1.ConditionFalse, custody.ReasonDrivesNotErasable, custody.DrivesNotErasablePrefix+"drive disk-1 (serial SN-1) is SATA, and the site erases only NVMe drives")
	named := run(t, "The drive the site would refuse is named", inputs(d(), newCapacity(preparedTrue, healthyTrue, refused)), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: custody.ReasonDrivesNotErasable})
	if message := "Its site wipes released servers but would refuse this one's drives, so nobody is given it: drive disk-1 (serial SN-1) is SATA, and the site erases only NVMe drives."; len(named.Reasons) == 0 || named.Reasons[0].Message != message {
		t.Errorf("reasons = %+v, want the first to say %q", named.Reasons, message)
	}
	earlier := cond(custody.ConditionAvailable, metav1.ConditionFalse, custody.ReasonOperationInProgress, "DeviceWipe example may still run there until 2000-01-02T00:00:00Z")
	waits := run(t, "Earlier work may still run", inputs(d(), newCapacity(preparedTrue, healthyTrue, earlier)), want{stage: ops.StageQualified, health: ops.HealthOK, reason: custody.ReasonOperationInProgress})
	if message := "Earlier work on this server may still run, so nobody is given it: DeviceWipe example may still run there until 2000-01-02T00:00:00Z."; len(waits.Reasons) == 0 || waits.Reasons[0].Message != message {
		t.Errorf("reasons = %+v, want the first to say %q", waits.Reasons, message)
	}
	for _, reason := range []string{"StillAllocated", "WipeRequired", "NoReleaseWipe", "DrivesNotErasable"} {
		run(t, reason, inputs(d(), newCapacity(preparedTrue, healthyTrue, avail(reason))), want{stage: ops.StageQualified, health: ops.HealthNeedsAction, reason: reason})
	}

	// Unreported conditions are never OK.
	run(t, "Not checked", inputs(d(), newCapacity()), want{stage: ops.StageReachable, health: ops.HealthUnknown, reason: "NotChecked"})
	run(t, "Check incomplete", inputs(d(), newCapacity(preparedTrue, cond(custody.ConditionHealthy, metav1.ConditionUnknown, "", ""), availableTrue)), want{stage: ops.StageQualified, health: ops.HealthUnknown, reason: "CheckIncomplete"})
	two := inputs(d(), ready(), ready())
	two.Capacities[1].Name = "example-capacity-2"
	run(t, "Two sale records", two, want{stage: ops.StageReachable, health: ops.HealthUnknown, reason: "CapacityAmbiguous", next: "Delete all but one sale record"})
	run(t, "No records", Inputs{Name: deviceName, Now: now}, want{stage: ops.StagePlanned, health: ops.HealthUnknown, reason: "NoRecords"})
}

// TestReasonCoverage runs every case and fails when a reason code Derive can
// write has none.
func TestReasonCoverage(t *testing.T) {
	TestEveryStage(t)
	TestEveryHealthReason(t)
	source, err := os.ReadFile("verdict.go")
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, pattern := range []string{`reason: "(\w+)"`, `f\.reason, f\.message, f\.next = "(\w+)"`, `stale\("(\w+)"`, `withCode\(\w+, "(\w+)"\)`, `^\t"(\w+)": +\{state:`} {
		for _, match := range regexp.MustCompile("(?m)"+pattern).FindAllStringSubmatch(string(source), -1) {
			codes[match[1]] = true
		}
	}
	var missing []string
	for code := range codes {
		if !emitted[code] {
			missing = append(missing, code)
		}
	}
	sort.Strings(missing)
	if len(codes) < 40 || len(missing) > 0 {
		t.Errorf("%d codes; no case emits %v", len(codes), missing)
	}
}

// The verdict has wording for every reason the capacity projector writes, read
// from its source so a new reason fails here until it has words.
func TestWordingForEveryProjectorReason(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "custody", "capacity.go"))
	if err != nil {
		t.Fatal(err)
	}
	known := KnownReasons()
	written := map[string][]string{}
	for _, match := range regexp.MustCompile(`(?:no|condition)\((Condition\w+), (?:metav1\.Condition\w+, )?("?\w+"?)`).FindAllStringSubmatch(string(source), -1) {
		kind := map[string]string{"ConditionPrepared": custody.ConditionPrepared, "ConditionHealthy": custody.ConditionHealthy, "ConditionAvailable": custody.ConditionAvailable}[match[1]]
		reason := match[2]
		switch reason {
		case "ReasonPlanAmbiguous":
			reason = custody.ReasonPlanAmbiguous
		case "ReasonNoCurrentPlan":
			reason = custody.ReasonNoCurrentPlan
		case "ReasonPlanChanged":
			reason = custody.ReasonPlanChanged
		case "ReasonIdentityChanged":
			reason = custody.ReasonIdentityChanged
		case "ReasonAdopted":
			reason = custody.ReasonAdopted
		case "ReasonAllocationsUnreadable":
			reason = custody.ReasonAllocationsUnreadable
		case "ReasonExternalWorkload":
			reason = custody.ReasonExternalWorkload
		case "ReasonNoReleaseWipe":
			reason = custody.ReasonNoReleaseWipe
		case "ReasonReleaseWipeUnknown":
			reason = custody.ReasonReleaseWipeUnknown
		case "ReasonEarlierWorkUnknown":
			reason = custody.ReasonEarlierWorkUnknown
		case "ReasonOperationInProgress":
			reason = custody.ReasonOperationInProgress
		case "ReasonDrivesNotErasable":
			reason = custody.ReasonDrivesNotErasable
		case "ReasonNoDevice":
			// Planned capacity has no Device and is never a server: it gets no ServerStatus.
			continue
		}
		written[kind] = append(written[kind], regexp.MustCompile(`"`).ReplaceAllString(reason, ""))
	}
	if len(written) != 3 {
		t.Fatalf("read %v from capacity.go", written)
	}
	for kind, reasons := range written {
		for _, reason := range reasons {
			if !slices.Contains(known[kind], reason) {
				t.Errorf("%s reason %s has no wording", kind, reason)
			}
		}
	}
}

// TestARecoveryDecidesWhetherItsReleaseIsBlocked reads a release that a staff
// recovery holds, while the allocation keeps each stop that a recovery does not
// remove. Only the recovery's outcome counts. With no recovery the stop counts,
// until the server is clean.
func TestARecoveryDecidesWhetherItsReleaseIsBlocked(t *testing.T) {
	release := func(recovery string, gates ...ops.ReleaseGate) ops.Holder {
		out := ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: "example-allocation"}, OpenGates: gates}
		if recovery != "" {
			out.Recovery = &ops.LocalReference{Name: recovery}
		}
		return out
	}
	const name = "example-recovery"
	for _, stop := range []string{"", custody.ReasonNoWipeMethod, custody.ReasonNoDriveToWipe, custody.ReasonDriveMissing, custody.ReasonDriveUncovered} {
		for state, test := range map[string]struct {
			holder ops.Holder
			phase  ops.RecoveryPhase
			want   string // the first reason
		}{
			"running":         {release(name, ops.GateCleaning, ops.GateQuota), ops.RecoveryWiping, reasonRecovering},
			"finished":        {release(name, ops.GateQuota), ops.RecoveryReleasing, reasonRecovering},
			"succeeded":       {release(name, ops.GateQuota), ops.RecoverySucceeded, "Releasing"},
			"failed":          {release(name, ops.GateCleaning, ops.GateQuota), ops.RecoveryFailed, reasonRecoveryFailed},
			"deleted":         {release(name, ops.GateCleaning, ops.GateQuota), "", reasonRecoveryFailed},
			"deleted, clean":  {release(name, ops.GateQuota), "", "Releasing"},
			"none, clean":     {release("", ops.GateQuota), "", "Releasing"},
			"none, not clean": {release("", ops.GateCleaning, ops.GateQuota), "", orDefault(stop, "Releasing")},
			"freed":           {ops.Holder{Type: ops.HolderNone}, "", "Releasing"},
		} {
			t.Run(stop+"/"+state, func(t *testing.T) {
				allocation := newAllocation(metal.AllocationReleasing)
				if stop != "" {
					allocation = newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionFalse, stop, ""))
				}
				in := inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease)))
				in.Custody, in.Allocations = &ops.DeviceCustodySpec{Holder: test.holder}, []metal.MachineAllocation{allocation}
				if test.phase != "" {
					in.Recoveries = []ops.DeviceReleaseRecovery{{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: ops.DeviceReleaseRecoveryStatus{Phase: test.phase}}}
				}
				got := Derive(in)
				blocked := test.want == reasonRecoveryFailed || test.want == stop && stop != ""
				if got.Reasons[0].Reason != test.want || (got.Health == ops.HealthNeedsAction) != blocked || blocked && got.Next == "" {
					t.Errorf("got %+v, want %s first and blocked %v", got, test.want, blocked)
				}
				if _, doing := workOn(binding{allocation: &allocation, phase: metal.AllocationReleasing}, in); (doing == idle) != blocked {
					t.Errorf("activity = %v, want idle %v", doing, blocked)
				}
			})
		}
	}
}

// TestHowAReleaseStands reads a release by what custody, its recoveries, the
// allocation and the project say. unusable custody is being deleted or is for
// another incarnation: it still says how the release stands.
func TestHowAReleaseStands(t *testing.T) {
	recovery := func(name string, phase ops.RecoveryPhase, age time.Duration) ops.DeviceReleaseRecovery {
		return ops.DeviceReleaseRecovery{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(now.Add(-age))}, Status: ops.DeviceReleaseRecoveryStatus{Phase: phase, Message: "synthetic failure."}}
	}
	release := func(recovery string, operation bool, gates ...ops.ReleaseGate) *ops.DeviceCustodySpec {
		spec := &ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: "example-allocation"}, OpenGates: gates}}
		if recovery != "" {
			spec.Holder.Recovery = &ops.LocalReference{Name: recovery}
		}
		if operation {
			spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: "example-wipe"}, Phase: ops.PhaseDispatched}
		}
		return spec
	}
	claimed := &ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "example-allocation"}}}
	stop := cond(custody.ConditionCleaning, metav1.ConditionFalse, custody.ReasonNoWipeMethod, "")
	waits := cond(custody.ConditionCleaning, metav1.ConditionFalse, custody.ReasonDriveMissing, "")
	waits.LastTransitionTime = metav1.NewTime(now)
	reclaimed := cond("Reclaimed", metav1.ConditionTrue, "ReservationReleased", "")
	recovered := cond("Recovered", metav1.ConditionTrue, "StaffRecovery", "")
	const (
		prefix   = "Taking the server back from example-machine in example-project has stopped: "
		deleted  = prefix + "staff recovery example-recovery-1 was deleted before the server was clean."
		noBoot   = prefix + "its site cannot boot the wipe."
		departed = prefix + "its project is gone or is no longer a customer, so nothing releases the server."
		ask      = "Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server"
		finished = "Released by example-project, finishing the release after example-machine was deleted."
		giveBoot = "Give the site network boot; the release then goes on"
	)
	open := ops.GateCleaning
	for name, test := range map[string]struct {
		custody, unusable *ops.DeviceCustodySpec
		conditions        []metav1.Condition
		recoveries        []ops.DeviceReleaseRecovery
		gone, problem     bool
		reasons           []string
		summary, next     string
	}{
		"recovery deleted, a later one failed": {custody: release("example-recovery-1", false, open), recoveries: []ops.DeviceReleaseRecovery{recovery("example-recovery-2", ops.RecoveryFailed, time.Minute)},
			reasons: []string{"RecoveryFailed"}, summary: deleted + " The latest recovery example-recovery-2 failed: synthetic failure.", next: "Read why recovery example-recovery-2 failed, then create a new one"},
		"recovery deleted, a later one is deciding": {custody: release("example-recovery-1", false, open), recoveries: []ops.DeviceReleaseRecovery{recovery("example-recovery-2", ops.RecoveryAccepted, time.Minute)},
			reasons: []string{"Recovering", "RecoveryFailed"}, summary: "Staff recovery example-recovery-2 is wiping and releasing the server.", next: "Watch recovery example-recovery-2"},

		"wiping":                       {custody: release("", false, open), reasons: []string{"Releasing"}, summary: "Released by example-project, wiping after example-machine was deleted."},
		"clean":                        {custody: release("", false, ops.GateQuota), reasons: []string{"Releasing"}, summary: finished},
		"custody returned":             {custody: &ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderNone}}, reasons: []string{"Releasing"}, summary: finished},
		"not begun in custody":         {custody: claimed, reasons: []string{"Releasing"}, summary: "Released by example-project after example-machine was deleted."},
		"taken by a recovery":          {custody: release("", false, open), conditions: []metav1.Condition{recovered}, reasons: []string{"Releasing"}, summary: "Released by example-project, wiping."},
		"reclaimed after a refusal":    {custody: release("", false, open), conditions: []metav1.Condition{cond("Reclaimed", metav1.ConditionFalse, "ReleaseUnproven", "")}, reasons: []string{"Releasing", "ReclaimRefused"}, summary: "Released by example-project, wiping. Taking it back was refused: Fleet cannot show that nothing ran on it."},
		"recovered, project gone":      {custody: release("", false, open), conditions: []metav1.Condition{recovered}, gone: true, reasons: []string{"Releasing"}, summary: "Released by example-project, wiping."},
		"project gone":                 {custody: release("", false, open), gone: true, reasons: []string{"NotACustomer"}, summary: departed, next: ask},
		"project gone, and a problem":  {custody: release("", false, open), gone: true, problem: true, reasons: []string{"NotACustomer", "IdentityChanged"}, summary: departed, next: ask},
		"project gone, and a stop":     {custody: release("", false, open), conditions: []metav1.Condition{stop}, gone: true, problem: true, reasons: []string{"NoWipeMethod", "NotACustomer", "IdentityChanged"}, summary: noBoot, next: giveBoot},
		"project gone, and a drive":    {custody: release("", false, open), conditions: []metav1.Condition{waits}, gone: true, reasons: []string{"NotACustomer", "WaitingForDrive"}, summary: departed, next: "Make the project a customer again"},
		"a reclaim that has stopped":   {custody: release("", false, open), conditions: []metav1.Condition{stop, reclaimed}, reasons: []string{"NoWipeMethod", "Reclaiming"}, summary: noBoot, next: giveBoot},
		"a reclaim waits for a drive":  {custody: release("", false, open), conditions: []metav1.Condition{waits, reclaimed}, reasons: []string{"WaitingForDrive", "Reclaiming"}},
		"no custody, an old stop":      {conditions: []metav1.Condition{stop}, reasons: []string{"Releasing"}, summary: "Released by example-project after example-machine was deleted."},
		"unusable custody, stopped":    {unusable: release("", false, open), conditions: []metav1.Condition{stop}, reasons: []string{"NoWipeMethod"}, summary: noBoot, next: giveBoot},
		"unusable custody, not clean":  {unusable: release("", false, open), reasons: []string{"Releasing"}, summary: "Released by example-project after example-machine was deleted."},
		"project gone, a wipe runs":    {custody: release("", true, open), gone: true, reasons: []string{"NotACustomer"}, summary: departed, next: "Wait until DeviceWipe example-wipe has ended, then " + lowerFirst(ask)},
		"unusable custody, clean":      {unusable: release("", false, ops.GateQuota), conditions: []metav1.Condition{stop}, reasons: []string{"Releasing"}, summary: finished},
		"unusable custody, recovering": {unusable: release("example-recovery-1", false, open), conditions: []metav1.Condition{stop}, recoveries: []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryWiping, time.Hour)}, reasons: []string{"Recovering", "Releasing"}, next: "Watch recovery example-recovery-1"},
		"unusable custody, returned":   {unusable: &ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderNone}}, conditions: []metav1.Condition{stop}, reasons: []string{"Releasing"}, summary: finished},

		"recovery deleted, its wipe runs": {custody: release("example-recovery-1", true, open), reasons: []string{"RecoveryFailed"}, summary: deleted,
			next: "Wait until DeviceWipe example-wipe has ended, then create a DeviceReleaseRecovery to wipe and release it"},
		"recovery deleted, a later one failed, a wipe runs": {custody: release("example-recovery-1", true, open), recoveries: []ops.DeviceReleaseRecovery{recovery("example-recovery-2", ops.RecoveryFailed, time.Minute)}, reasons: []string{"RecoveryFailed"},
			next: "Wait until DeviceWipe example-wipe has ended, then read why recovery example-recovery-2 failed, then create a new one"},
	} {
		t.Run(name, func(t *testing.T) {
			in := inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease)))
			if test.problem {
				in.Capacities[0].Status.Conditions[1] = health("IdentityChanged")
			}
			in.Custody, in.UnusableCustody, in.Recoveries = test.custody, test.unusable, test.recoveries
			in.Allocations = []metal.MachineAllocation{newAllocation(metal.AllocationReleasing, test.conditions...)}
			in.Gone = map[string]bool{"example-project": test.gone}
			got := Derive(in)
			var reasons []string
			for _, r := range got.Reasons {
				reasons = append(reasons, r.Reason)
			}
			if !slices.Equal(reasons, test.reasons) || test.summary != "" && got.Summary != test.summary || got.Next != test.next {
				t.Errorf("got %v, %q, next %q", reasons, got.Summary, got.Next)
			}
		})
	}
	// A reclaim whose custody is lost still says that it is one.
	lost := inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderNone)))
	lost.Allocations = []metal.MachineAllocation{newAllocation(metal.AllocationActive, reclaimed)}
	if got := Derive(lost); got.Reasons[0].Reason != custody.ReasonCustodyLost || got.Reasons[1].Reason != "Reclaiming" {
		t.Errorf("a reclaim with lost custody: %+v", got.Reasons)
	}
	// Custody of an earlier incarnation, which a failed recovery holds, says nothing
	// of this one.
	again := inputs(newDevice(), ready())
	again.Custody, again.UnusableCustody = nil, release("example-recovery-1", false, open)
	again.Recoveries = []ops.DeviceReleaseRecovery{recovery("example-recovery-1", ops.RecoveryFailed, time.Hour)}
	if got := Derive(again); len(got.Reasons) != 1 || got.Reasons[0].Reason != "Available" || got.Health != ops.HealthOK {
		t.Errorf("a failed recovery of an earlier incarnation: %s, %+v", got.Health, got.Reasons)
	}
	// The same for a recovery that held the server for an allocation that is over.
	over := inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease)))
	over.Custody = release("example-recovery-1", true, open)
	if got := Derive(over); got.Reasons[0].Reason != "HolderEnded" || got.Next != "Wait until DeviceWipe example-wipe has ended, then "+lowerFirst(recoverMaybeNext) {
		t.Errorf("an ended allocation: %+v, next %q", got.Reasons, got.Next)
	}
}
