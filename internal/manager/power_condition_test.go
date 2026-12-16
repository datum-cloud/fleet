package manager

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/tenancy"
)

// bench is a bound Machine, its Device and its custody on fake API servers,
// and the projector that serves its power, at a clock the test moves.
type bench struct {
	t                  *testing.T
	consumer, provider client.Client
	owner              allocation.Machine
	allocator          *allocation.Allocator
	now                time.Time
	writes             int
	deny               error
}

const benchDevice = "server-example-001"

func startBench(t *testing.T, spec fleetv1.MachineSpec, power string) *bench {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{fleetv1.AddToScheme, inventory.AddToScheme, ops.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	b := &bench{t: t, now: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC),
		owner: allocation.Machine{Consumer: tenancy.Project("consumer-example"), ConsumerUID: "00000000-0000-4000-8000-000000000501", Namespace: "default", Name: "machine-example", UID: "00000000-0000-4000-8000-000000000601"}}
	machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: b.owner.Name, Namespace: b.owner.Namespace, UID: b.owner.UID, Generation: 1}, Spec: spec}
	b.consumer = fake.NewClientBuilder().WithScheme(s).WithObjects(machine).WithStatusSubresource(machine).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, options ...client.SubResourceUpdateOption) error {
			b.writes++
			return c.SubResource(name).Update(ctx, object, options...)
		}}).Build()
	const deviceUID = "00000000-0000-4000-8000-000000000101"
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: benchDevice, Namespace: namespace, UID: deviceUID, Generation: 1},
		Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: "00000000-0000-4000-8000-000000000201"}},
		Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: metav1.NewTime(b.now),
			Systems: []inventory.ObservedSystem{{ID: "s", UUID: "00000000-0000-4000-8000-000000000201", PowerState: power}}}}}}
	held := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: benchDevice, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: deviceUID}}, Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: benchDevice},
		Holder: ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: allocation.Name(b.owner)}}}}
	active := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: allocation.Name(b.owner), Namespace: namespace, Labels: map[string]string{
		fleetv1.LabelMachineUID: string(b.owner.UID), fleetv1.LabelConsumerUID: string(b.owner.ConsumerUID), fleetv1.LabelDeviceUID: deviceUID}}, Spec: fleetv1.MachineAllocationSpec{
		ConsumerRef: b.owner.Consumer, MachineRef: fleetv1.AllocatedMachineReference{Namespace: b.owner.Namespace, Name: b.owner.Name},
		DeviceRef: fleetv1.AllocatedDeviceReference{Name: benchDevice}, MachineGeneration: 1}, Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive}}
	b.provider = fake.NewClientBuilder().WithScheme(s).WithObjects(device, held, active).WithStatusSubresource(active).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if b.deny != nil {
				return b.deny
			}
			return c.Create(ctx, object, options...)
		}}).Build()
	b.allocator = &allocation.Allocator{Provider: b.provider, ProviderCreator: ops.Creator{Username: providerUser, UID: uid(801)}, Namespace: namespace}
	return b
}

func (b *bench) event() {
	b.t.Helper()
	project := controller.ProjectIdentity{AuthorityID: "authority-example", RouteName: b.owner.Consumer.Name, UID: b.owner.ConsumerUID}
	projector := PowerProjector{Client: b.consumer, Project: project, Provider: b.provider, Namespace: namespace, Requests: b.allocator, Now: func() time.Time { return b.now }}
	if outcome := projector.ReconcileEvent(context.Background(), ProjectRequest{AuthorityID: project.AuthorityID, ProjectUID: project.UID, Namespace: b.owner.Namespace, Name: b.owner.Name, UID: b.owner.UID}); outcome.RetryError != nil {
		b.t.Fatal(outcome.RetryError)
	}
}

func (b *bench) machine() *fleetv1.Machine {
	b.t.Helper()
	out := &fleetv1.Machine{}
	if err := b.consumer.Get(context.Background(), client.ObjectKey{Namespace: b.owner.Namespace, Name: b.owner.Name}, out); err != nil {
		b.t.Fatal(err)
	}
	return out
}

func (b *bench) ask(change func(*fleetv1.MachineSpec)) {
	b.t.Helper()
	machine := b.machine()
	change(&machine.Spec)
	machine.Generation++
	if err := b.consumer.Update(context.Background(), machine); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) device(change func(*inventory.Device)) {
	b.t.Helper()
	device := &inventory.Device{}
	if err := b.provider.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: benchDevice}, device); err != nil {
		b.t.Fatal(err)
	}
	change(device)
	if err := b.provider.Update(context.Background(), device); err != nil {
		b.t.Fatal(err)
	}
}

// read is a discovery read of the server now.
func (b *bench) read(power string) {
	b.t.Helper()
	b.device(func(d *inventory.Device) {
		d.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(b.now)
		d.Status.Discovery.Inventory.Systems[0].PowerState = power
		d.Status.Conditions = nil
	})
}

// fault is the Discovered condition a failed discovery read writes.
func (b *bench) fault(status metav1.ConditionStatus, reason string) {
	b.t.Helper()
	b.device(func(d *inventory.Device) {
		apimeta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: status, Reason: reason, Message: "https://192.0.2.10/redfish/v1 " + benchDevice, ObservedGeneration: d.Generation})
	})
}

func (b *bench) operations() []ops.DevicePowerOperation {
	b.t.Helper()
	var list ops.DevicePowerOperationList
	if err := b.provider.List(context.Background(), &list); err != nil {
		b.t.Fatal(err)
	}
	return list.Items
}

// mark writes the operation of the Machine's generation as the coordinator
// does. An ended one that was admitted is custody's last result too.
func (b *bench) mark(phase ops.Phase, reason string, evidence *ops.PowerEvidence) {
	b.t.Helper()
	ctx := context.Background()
	operation := &ops.DevicePowerOperation{}
	if err := b.provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: custody.PowerName(allocation.Name(b.owner), b.machine().Generation)}, operation); err != nil {
		b.t.Fatal(err)
	}
	operation.Status = ops.OperationStatus{Phase: phase, Reason: reason, Message: "internal: https://192.0.2.10 " + operation.Name + " staff@example.com"}
	if err := b.provider.Update(ctx, operation); err != nil {
		b.t.Fatal(err)
	}
	if !phase.Ended() {
		return
	}
	state := &ops.DeviceCustody{}
	if err := b.provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: benchDevice}, state); err != nil {
		b.t.Fatal(err)
	}
	result := &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DevicePowerOperation", Name: operation.Name}, Phase: phase, Reason: reason, FinishedAt: metav1.NewTime(b.now)}
	if evidence != nil {
		raw, err := json.Marshal(evidence)
		if err != nil {
			b.t.Fatal(err)
		}
		result.Evidence = &runtime.RawExtension{Raw: raw}
	}
	state.Spec.LastResult = result
	if err := b.provider.Update(ctx, state); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) proved(state ops.ObservedPowerState) *ops.PowerEvidence {
	return &ops.PowerEvidence{Power: &ops.PowerObservations{After: &ops.PowerObservation{State: state, ObservedAt: metav1.NewTime(b.now)}}}
}

func (b *bench) require(power string, status metav1.ConditionStatus, reason string) {
	b.t.Helper()
	b.event()
	machine := b.machine()
	if machine.Status.Power == nil || machine.Status.Power.State != power {
		b.t.Fatalf("power = %+v, want %s", machine.Status.Power, power)
	}
	got := apimeta.FindStatusCondition(machine.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled)
	if status == "" {
		if got != nil {
			b.t.Fatalf("condition = %+v, want none", got)
		}
		return
	}
	if got == nil || got.Status != status || got.Reason != reason || got.ObservedGeneration != machine.Generation {
		b.t.Fatalf("condition = %+v, want %s %s at generation %d", got, status, reason, machine.Generation)
	}
	for _, private := range []string{"192.0.2", benchDevice, "alloc-", "@", "redfish"} {
		if strings.Contains(got.Message, private) {
			b.t.Fatalf("the customer's message carries %q: %s", private, got.Message)
		}
	}
	writes := b.writes
	b.now = b.now.Add(time.Minute)
	b.event()
	if b.writes != writes {
		b.t.Fatalf("an event that changed nothing wrote the Machine %d times", b.writes-writes)
	}
}

func (b *bench) requireOperations(want int) {
	b.t.Helper()
	if got := b.operations(); len(got) != want {
		b.t.Fatalf("%d power operations, want %d: %+v", len(got), want, got)
	}
}

// TestPowerRequestConditionFollowsTheRequest walks one request through every
// phase, and then the requests that replace and withdraw it.
func TestPowerRequestConditionFollowsTheRequest(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	b.require("On", "", "")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.requireOperations(0)

	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhasePending, custody.ReasonOperationInProgress, nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForOtherWork)
	b.mark(ops.PhasePending, custody.ReasonSharedPublicKey, nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForProvider)
	b.mark(ops.PhaseDispatched, "", nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOff))
	b.require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)

	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerChangedSince)
	b.requireOperations(1)

	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "" })
	b.require("On", "", "")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(2)
}

// TestAWithdrawnRequestKeepsItsConditionOnAnEarlierAdoptedAllocation withdraws
// a request that still runs on an adopted allocation stored by an earlier
// build, whose first power read Fleet has not recorded.
func TestAWithdrawnRequestKeepsItsConditionOnAnEarlierAdoptedAllocation(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	held := &fleetv1.MachineAllocation{}
	key := client.ObjectKey{Namespace: namespace, Name: allocation.Name(b.owner)}
	if err := b.provider.Get(context.Background(), key, held); err != nil {
		t.Fatal(err)
	}
	held.Spec.MachineGeneration, held.Spec.Adoption = 0, &fleetv1.MachineAdoption{}
	if err := b.provider.Update(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	if !allocation.AwaitsFirstPowerRead(held) {
		t.Fatalf("allocation = %+v, want one that awaits its first power read", held)
	}

	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	if err := b.provider.Get(context.Background(), key, held); err != nil {
		t.Fatal(err)
	}
	if held.Status.FirstSeenPowerState == nil || *held.Status.FirstSeenPowerState != "" {
		t.Fatalf("first seen = %v, want it recorded empty", held.Status.FirstSeenPowerState)
	}
	b.requireOperations(1)
}

// TestPowerRequestConditionShowsARefusal covers a refusal that only the
// manager's log carried, one the coordinator or the site raised, and an
// allocation Fleet does not power.
func TestPowerRequestConditionShowsARefusal(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.deny = apierrors.NewForbidden(schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicepoweroperations"}, "staff@example.com", nil)
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerRefused)
	b.deny = nil
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhaseFailed, custody.ReasonResetTypeNotOffered, nil)
	b.now = b.now.Add(time.Minute)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerNotSupported)
	b.mark(ops.PhaseFailed, custody.ReasonCredentialMissing, nil)
	b.now = b.now.Add(time.Minute)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerRefused)

	b = startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	held := &fleetv1.MachineAllocation{}
	if err := b.provider.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: allocation.Name(b.owner)}, held); err != nil {
		t.Fatal(err)
	}
	held.Spec.AllocationOnly = true
	if err := b.provider.Update(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerNotSupported)
	b.requireOperations(0)
}

// TestAFailedPowerRequestSaysSoAndIsNotRepeated leaves power Unknown until
// discovery reads the server, as #720 describes, and creates nothing.
func TestAFailedPowerRequestSaysSoAndIsNotRepeated(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhaseFailed, custody.ReasonStepFailed, nil)
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerResultUnknown)

	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.requireOperations(1)

	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(2)
	b.mark(ops.PhaseFailed, custody.ReasonStepFailed, nil)
	b.now = b.now.Add(time.Minute)
	b.read("On")
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerFailed)
	b.requireOperations(2)
	b.now = b.now.Add(time.Minute)
	b.read("Off")
	b.require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
}

// TestAStalePowerReadingIsUnknownAndStartsNothing ages the reading past the
// limit, from discovery and from an operation's proof, with each fault
// discovery writes.
func TestAStalePowerReadingIsUnknownAndStartsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		status metav1.ConditionStatus
		fault  string
		want   string
	}{
		"discovery stopped":        {"", "", fleetv1.ReasonPowerWaitingForReading},
		"the System is unanswered": {metav1.ConditionUnknown, custody.ReasonBMCSystemUnanswered, fleetv1.ReasonPowerServerNotResponding},
		"Redfish is stuck":         {metav1.ConditionFalse, custody.ReasonBMCRedfishStuck, fleetv1.ReasonPowerServerNotResponding},
	} {
		t.Run(name, func(t *testing.T) {
			b := startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "On")
			if c.fault != "" {
				b.fault(c.status, c.fault)
			}
			b.now = b.now.Add(custody.DefaultDiscoveryMaxAge)
			b.event()
			if got := b.machine().Status.Power.State; got != "On" {
				t.Fatalf("power at the limit = %s", got)
			}
			b.now = b.now.Add(time.Second)
			b.require("Unknown", metav1.ConditionUnknown, c.want)
			b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
			b.require("Unknown", metav1.ConditionUnknown, c.want)
			b.requireOperations(0)
			b.read("On")
			b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
			b.requireOperations(1)
		})
	}

	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOff))
	b.require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.now = b.now.Add(custody.DefaultDiscoveryMaxAge)
	b.require("Unknown", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.requireOperations(1)
}

// TestAnUnknownReadingStillReplacesAPendingOppositeRequest keeps an owner who
// changed their mind while the server could not be read from the older
// request. It creates one replacement, and none for a restart.
func TestAnUnknownReadingStillReplacesAPendingOppositeRequest(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{PowerState: "Off"}, "On")
	b.event()
	b.mark(ops.PhasePending, custody.ReasonDiscoveryNotCurrent, nil)
	b.now = b.now.Add(custody.DefaultDiscoveryMaxAge + time.Second)
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.requireOperations(1)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	b.event()
	b.event()
	operations := b.operations()
	if len(operations) != 2 || !slices.ContainsFunc(operations, func(o ops.DevicePowerOperation) bool {
		return o.Spec.Action == ops.PowerOn && o.Spec.MachineGeneration == b.machine().Generation
	}) {
		t.Fatalf("operations = %+v", operations)
	}

	b = startBench(t, fleetv1.MachineSpec{PowerState: "On"}, "On")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	b.event()
	b.mark(ops.PhasePending, custody.ReasonDiscoveryNotCurrent, nil)
	b.now = b.now.Add(custody.DefaultDiscoveryMaxAge + time.Second)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "" })
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	b.requireOperations(1)
}

func TestPowerRequestConditionFollowsARestart(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhaseFailed, custody.ReasonStepFailed, nil)
	b.require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerResultUnknown)
	b.read("On")
	b.require("On", metav1.ConditionUnknown, fleetv1.ReasonPowerResultUnknown)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-2" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.mark(ops.PhaseSucceeded, "", b.proved(ops.PowerStateOn))
	b.require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	b.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	b.require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	b.requireOperations(3)
}

// TestEveryPowerReasonHasACustomerAnswer fails when a reason is added that a
// power operation may carry and a customer is told nothing about.
func TestEveryPowerReasonHasACustomerAnswer(t *testing.T) {
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	declared := registry.Reasons("DevicePowerOperation")
	if !slices.Contains(declared, custody.ReasonStepFailed) || !slices.Contains(declared, custody.ReasonResetTypeNotOffered) {
		t.Fatalf("reasons = %v", declared)
	}
	for _, reason := range declared {
		if _, ok := endedPower[reason]; !ok {
			t.Errorf("reason %s has no answer for the customer", reason)
		}
	}
	for reason, answer := range endedPower {
		if !slices.Contains(declared, reason) {
			t.Errorf("%s is no power reason", reason)
		}
		if len(answer.message) == 0 || len(answer.message) > 256 {
			t.Errorf("%s has a message of %d characters", reason, len(answer.message))
		}
	}
}

func TestPowerExpiryAnnouncesEachStaleReadingOnce(t *testing.T) {
	b := startBench(t, fleetv1.MachineSpec{}, "On")
	expiry := NewPowerExpiry()
	expiry.Now = func() time.Time { return b.now }
	pass := func() int {
		t.Helper()
		var devices inventory.DeviceList
		var custodies ops.DeviceCustodyList
		for _, list := range []client.ObjectList{&devices, &custodies} {
			if err := b.provider.List(context.Background(), list); err != nil {
				t.Fatal(err)
			}
		}
		expiry.Expire(devices.Items, custodies.Items)
		count := len(expiry.events)
		for range count {
			if announced := <-expiry.events; announced.Object.GetName() != benchDevice || announced.Object.GetUID() == "" {
				t.Fatalf("announced %+v", announced.Object)
			}
		}
		return count
	}
	for _, step := range []struct {
		name  string
		after time.Duration
		read  bool
		want  int
	}{
		{"a fresh reading", 0, false, 0},
		{"a reading at the limit", custody.DefaultDiscoveryMaxAge, false, 0},
		{"a reading past the limit", time.Second, false, 1},
		{"the same reading later", time.Hour, false, 0},
		{"a new reading", 0, true, 0},
		{"the new reading past the limit", custody.DefaultDiscoveryMaxAge + time.Second, false, 1},
	} {
		b.now = b.now.Add(step.after)
		if step.read {
			b.read("On")
		}
		if got := pass(); got != step.want {
			t.Fatalf("%s: %d announcements, want %d", step.name, got, step.want)
		}
	}
}
