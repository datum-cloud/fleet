package manager

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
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
	// statusErr fails the Machine's status writes while set.
	statusErr error
	// events stands in for Milo's Events API, which keeps every copy of a
	// name. The projector reads it live.
	milo *miloEvents
}

// miloEvents stands in for Milo's Events API, which does not refuse a second
// Event of one name: every create stores a copy. A read by name finds any.
type miloEvents struct {
	stored map[string][]corev1.Event
	// readErr, while set, fails every read by name.
	readErr error
}

func (m *miloEvents) create(ctx context.Context, under client.WithWatch, object client.Object, options ...client.CreateOption) error {
	event, ok := object.(*corev1.Event)
	if !ok {
		return under.Create(ctx, object, options...)
	}
	m.stored[event.Name] = append(m.stored[event.Name], *event.DeepCopy())
	return nil
}

func (m *miloEvents) get(ctx context.Context, under client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, ok := object.(*corev1.Event); !ok {
		return under.Get(ctx, key, object, options...)
	}
	if m.readErr != nil {
		return m.readErr
	}
	if copies := m.stored[key.Name]; len(copies) > 0 {
		copies[0].DeepCopyInto(object.(*corev1.Event))
		return nil
	}
	return apierrors.NewNotFound(schema.GroupResource{Resource: "events"}, key.Name)
}

const benchDevice = "server-example-001"

func startBench(t *testing.T, spec fleetv1.MachineSpec, power string) *bench {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{fleetv1.AddToScheme, inventory.AddToScheme, ops.AddToScheme, corev1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	b := &bench{t: t, now: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC),
		owner: allocation.Machine{Consumer: tenancy.Project("consumer-example"), ConsumerUID: "00000000-0000-4000-8000-000000000501", Namespace: "default", Name: "machine-example", UID: "00000000-0000-4000-8000-000000000601"}}
	machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: b.owner.Name, Namespace: b.owner.Namespace, UID: b.owner.UID, Generation: 1}, Spec: spec}
	b.milo = &miloEvents{stored: map[string][]corev1.Event{}}
	b.consumer = fake.NewClientBuilder().WithScheme(s).WithObjects(machine).WithStatusSubresource(machine).WithInterceptorFuncs(interceptor.Funcs{
		Create: b.milo.create, Get: b.milo.get,
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, options ...client.SubResourceUpdateOption) error {
			if b.statusErr != nil {
				return b.statusErr
			}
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
	b.allocator = &allocation.Allocator{Provider: b.provider, ProviderCreator: ops.Creator{Username: providerUser, UID: uid(801)}, Namespace: namespace, Now: func() time.Time { return b.now }}
	return b
}

// event runs one pass of a projector made for it, as a restarted manager
// would: the projector keeps nothing between passes.
func (b *bench) event() Outcome {
	b.t.Helper()
	outcome := b.pass()
	if outcome.RetryError != nil {
		b.t.Fatal(outcome.RetryError)
	}
	return outcome
}

func (b *bench) pass() Outcome {
	project := controller.ProjectIdentity{AuthorityID: "authority-example", RouteName: b.owner.Consumer.Name, UID: b.owner.ConsumerUID}
	projector := PowerProjector{Client: b.consumer, Live: b.consumer, Project: project, Provider: b.provider, Namespace: namespace, Requests: b.allocator, Now: func() time.Time { return b.now }}
	return projector.ReconcileEvent(context.Background(), ProjectRequest{AuthorityID: project.AuthorityID, ProjectUID: project.UID, Namespace: b.owner.Namespace, Name: b.owner.Name, UID: b.owner.UID})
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

// mark writes the operation custody has not ended as the coordinator does.
// An ended one that was admitted is custody's last result too, and custody
// holds the server no longer.
func (b *bench) mark(phase ops.Phase, reason string, evidence *ops.PowerEvidence) {
	b.t.Helper()
	ctx := context.Background()
	var operation *ops.DevicePowerOperation
	for _, candidate := range b.operations() {
		if !candidate.Status.Phase.Ended() {
			operation = candidate.DeepCopyObject().(*ops.DevicePowerOperation)
		}
	}
	if operation == nil {
		b.t.Fatal("no power operation is running")
	}
	finished := metav1.NewTime(b.now)
	operation.Status = ops.OperationStatus{Phase: phase, Reason: reason, Message: "internal: https://192.0.2.10 " + operation.Name + " staff@example.com"}
	if phase.Ended() {
		operation.Status.FinishedAt = &finished
	}
	if err := b.provider.Update(ctx, operation); err != nil {
		b.t.Fatal(err)
	}
	if !phase.Ended() {
		return
	}
	result := &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DevicePowerOperation", Name: operation.Name}, Phase: phase, Reason: reason, FinishedAt: finished}
	if evidence != nil {
		raw, err := json.Marshal(evidence)
		if err != nil {
			b.t.Fatal(err)
		}
		result.Evidence = &runtime.RawExtension{Raw: raw}
	}
	b.custody(func(state *ops.DeviceCustody) { state.Spec.LastResult, state.Spec.ActiveOperation = result, nil })
}

func (b *bench) custody(change func(*ops.DeviceCustody)) {
	b.t.Helper()
	state := &ops.DeviceCustody{}
	if err := b.provider.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: benchDevice}, state); err != nil {
		b.t.Fatal(err)
	}
	change(state)
	if err := b.provider.Update(context.Background(), state); err != nil {
		b.t.Fatal(err)
	}
}

// events returns the reasons of the Events recorded on the Machine, with
// the setting each PowerReapplied restores.
func (b *bench) events() []string {
	b.t.Helper()
	var out []string
	for _, copies := range b.milo.stored {
		for _, event := range copies {
			if event.InvolvedObject.UID != b.owner.UID || event.InvolvedObject.Kind != "Machine" {
				b.t.Fatalf("an Event names %+v", event.InvolvedObject)
			}
			if event.UID == "" {
				b.t.Fatalf("Event %s carries no UID", event.Name)
			}
			reason := event.Reason
			if power := event.Annotations[AnnotationPower]; power != "" {
				reason += ":" + power
			}
			out = append(out, reason)
		}
	}
	slices.Sort(out)
	return out
}

func (b *bench) requireEvents(want ...string) {
	b.t.Helper()
	slices.Sort(want)
	if got := b.events(); !slices.Equal(got, want) {
		b.t.Fatalf("events = %v, want %v", got, want)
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
