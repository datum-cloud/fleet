package manager

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
)

// allocateAdopted adopts a simulated server that is on, as a server
// running a workload is, for the consumer of Machine n. The Machine asks
// for the power state and restart request given when it is created and
// bound, through a reserved-only offering.
func (e *env) allocateAdopted(n int, state, restart string) *powered {
	e.t.Helper()
	device := e.server(n)
	key := namespace + "/" + device.Name
	server, err := simwork.ReadServer(e.store, key)
	if err != nil {
		e.t.Fatal(err)
	}
	server.Power = "On"
	if err := simwork.WriteServer(e.store, key, server); err != nil {
		e.t.Fatal(err)
	}
	consumer := machine(n).Consumer
	capacity := &fleetv1.MachineCapacity{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: "capacity-" + device.Name}, capacity); err != nil {
		e.t.Fatal(err)
	}
	capacity.Spec.AllocationPolicy, capacity.Spec.ReservedFor = "Disabled", &consumer
	capacity.Spec.Adoption = &fleetv1.MachineAdoption{Hardware: fleetv1.Hardware{Firmware: &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI},
		CPU: fleetv1.HardwareCPU{Architecture: "amd64", Cores: 2}, Memory: fleetv1.HardwareMemory{Capacity: "2Gi"}}}
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		e.t.Fatal(err)
	}
	object := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("machine-%d", n), Namespace: "default"}, Spec: fleetv1.MachineSpec{
		MachineClassRef: fleetv1.LocalReference{Name: e.class.Name}, MachineProfileRef: fleetv1.LocalReference{Name: e.profile.Name},
		LocationRef: fleetv1.LocalReference{Name: "location-example"}, PowerState: state, RestartRequest: restart,
	}}
	e.create(object)
	owner := machine(n)
	owner.Name, owner.UID = object.Name, object.UID
	request := e.request(n)
	request.Machine = owner
	offered := e.offering.DeepCopyObject().(*providerv1.MachineOffering)
	offered.Spec.Capacity.ReservedOnly = true
	request.Offering = offered
	request.MachineGeneration, request.RestartRequest, request.PowerState = object.Generation, object.Spec.RestartRequest, object.Spec.PowerState
	if request.Installations, err = allocation.ListInstallations(e.ctx, e.admin, object.Namespace, object.Name); err != nil {
		e.t.Fatal(err)
	}
	bound, err := e.allocator.Allocate(e.ctx, request)
	if err != nil {
		e.t.Fatal(err)
	}
	if !bound.Spec.Adopted() || bound.Spec.DeviceRef.Name != device.Name {
		e.t.Fatalf("allocation = %+v", bound.Spec)
	}
	p := &powered{e: e, n: n, device: device.Name, deviceUID: string(device.UID), allocation: bound, machine: object, owner: owner}
	time.Sleep(1100 * time.Millisecond)
	e.discover(p.device)
	p.project()
	return p
}

// event runs the power projector for the Machine, with the allocator that
// makes power requests, as the manager does on every Machine, custody,
// allocation and Device event.
func (p *powered) event() {
	p.e.t.Helper()
	project := controller.ProjectIdentity{AuthorityID: "authority-example", RouteName: p.owner.Consumer.Name, UID: p.owner.ConsumerUID}
	request := ProjectRequest{AuthorityID: project.AuthorityID, ProjectUID: project.UID, Namespace: p.machine.Namespace, Name: p.machine.Name, UID: p.machine.UID}
	projector := PowerProjector{Client: p.e.admin, Live: p.e.admin, Project: project, Provider: p.e.admin, Namespace: namespace, Requests: p.e.allocator}
	if outcome := projector.ReconcileEvent(p.e.ctx, request); outcome.RetryError != nil {
		p.e.t.Fatal(outcome.RetryError)
	}
}

// operations returns the allocation's power operations by name.
func (p *powered) operations() map[string]*ops.DevicePowerOperation {
	p.e.t.Helper()
	var list ops.DevicePowerOperationList
	if err := p.e.admin.List(p.e.ctx, &list, client.InNamespace(namespace)); err != nil {
		p.e.t.Fatal(err)
	}
	out := map[string]*ops.DevicePowerOperation{}
	for index := range list.Items {
		if reference := list.Items[index].Spec.Authority.AllocationRef; reference != nil && reference.Name == p.allocation.Name {
			out[list.Items[index].Name] = &list.Items[index]
		}
	}
	return out
}

// newest returns the allocation's power operation created last.
func (p *powered) newest() *ops.DevicePowerOperation {
	p.e.t.Helper()
	var newest *ops.DevicePowerOperation
	for _, operation := range p.operations() {
		if newest == nil || newest.CreationTimestamp.Before(&operation.CreationTimestamp) ||
			newest.CreationTimestamp.Equal(&operation.CreationTimestamp) && newest.Name < operation.Name {
			newest = operation
		}
	}
	return newest
}

// setting is the name of the operation that applies the Machine's
// powerState on the reading it reports now.
func (p *powered) setting() string {
	p.e.t.Helper()
	if err := p.e.admin.Get(p.e.ctx, client.ObjectKeyFromObject(p.machine), p.machine); err != nil {
		p.e.t.Fatal(err)
	}
	power := p.machine.Status.Power
	if power == nil || power.ObservedAt == nil {
		p.e.t.Fatalf("power = %+v, want a reading", power)
	}
	return custody.PowerSettingName(p.allocation.Name, p.machine.Generation, power.ObservedAt.Time)
}

// ask changes the Machine's spec, which raises its generation.
func (p *powered) ask(change func(*fleetv1.MachineSpec)) {
	p.e.t.Helper()
	if err := p.e.admin.Get(p.e.ctx, client.ObjectKeyFromObject(p.machine), p.machine); err != nil {
		p.e.t.Fatal(err)
	}
	change(&p.machine.Spec)
	if err := p.e.admin.Update(p.e.ctx, p.machine); err != nil {
		p.e.t.Fatal(err)
	}
}

// settle runs events and coordinator passes, so anything Fleet would start
// on its own has the chance to.
func (p *powered) settle() {
	p.e.t.Helper()
	for range 3 {
		p.event()
		if err := p.e.loop.Pass(p.e.ctx); err != nil {
			p.e.t.Logf("pass: %v", err)
		}
	}
}

// requireOperations checks the allocation has exactly the named power
// operations.
func (p *powered) requireOperations(names ...string) {
	p.e.t.Helper()
	got := p.operations()
	if len(got) != len(names) {
		p.e.t.Fatalf("power operations = %v, want %v", keys(got), names)
	}
	for _, name := range names {
		if got[name] == nil {
			p.e.t.Fatalf("power operations = %v, want %v", keys(got), names)
		}
	}
}

func keys(operations map[string]*ops.DevicePowerOperation) []string {
	var out []string
	for name := range operations {
		out = append(out, name)
	}
	return out
}

// TestAdoptedMachinePower binds a server that is on and runs a workload to
// a Machine created asking for Off and carrying a restart request. Binding
// changes nothing on the server: no operation of any kind, however many
// events and passes run. After the bind the customer's power changes and a
// restart each run once. A reinstall is refused, because staff declared no
// install target for the server. Attaching the network is still refused,
// and the release wipes the server.
func TestAdoptedMachinePower(t *testing.T) {
	e := startEnv(t)
	p := e.allocateAdopted(61, "Off", "restart-at-create")
	fence := e.custody(p.device).Spec.Fence
	if observed := p.project(); observed != "On" {
		t.Fatalf("observed power = %q", observed)
	}
	p.settle()
	p.requireOperations()
	if state := e.custody(p.device); state.Spec.Fence != fence || state.Spec.ActiveOperation != nil {
		t.Fatalf("custody after the bind = %+v (fence was %d)", state.Spec, fence)
	}
	if simwork.State(p.server()) != ops.PowerStateOn {
		t.Fatalf("server after the bind = %+v", p.server())
	}
	var installations ops.DeviceInstallationList
	if err := e.admin.List(e.ctx, &installations, client.InNamespace(namespace)); err != nil || len(installations.Items) != 0 {
		t.Fatalf("installations after the bind = %d, %v", len(installations.Items), err)
	}

	// The customer asks for On, which the server already is: nothing is
	// due. Then Off, then On: one operation each.
	p.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	p.settle()
	p.requireOperations()
	p.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	p.event()
	off := p.setting()
	p.requireOperations(off)
	if operation := p.operations()[off]; operation.Spec.Action != ops.PowerForceOff || e.ended(operation) != ops.PhaseSucceeded {
		t.Fatalf("off = %+v %+v", operation.Spec, operation.Status)
	}
	p.settle()
	p.requireOperations(off)
	if simwork.State(p.server()) != ops.PowerStateOff {
		t.Fatalf("server = %+v", p.server())
	}
	p.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	p.event()
	// The operation is named from the reading that showed the server off,
	// the proof of the power-off before it.
	on := p.newest().Name
	p.requireOperations(off, on)
	if operation := p.operations()[on]; operation.Spec.Action != ops.PowerOn || e.ended(operation) != ops.PhaseSucceeded {
		t.Fatalf("on = %+v %+v", operation.Spec, operation.Status)
	}
	p.settle()
	p.requireOperations(off, on)

	// A restart request: one restart, never repeated, by more events or
	// by an allocator that starts again.
	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	p.event()
	restart := custody.PowerName(p.allocation.Name, p.machine.Generation)
	p.requireOperations(off, on, restart)
	operation := p.operations()[restart]
	if operation.Spec.Action != ops.PowerGracefulRestart || operation.Spec.RestartRequest != "restart-1" || e.ended(operation) != ops.PhaseSucceeded {
		t.Fatalf("restart = %+v %+v", operation.Spec, operation.Status)
	}
	// A restart succeeds only with proof of the reset.
	if p.server().LastReset == nil || simwork.State(p.server()) != ops.PowerStateOn {
		t.Fatalf("server after the restart = %+v", p.server())
	}
	p.settle()
	restarted := *e.allocator
	if again, err := restarted.Power(e.ctx, p.allocation, p.owner, p.machine); err != nil || again != nil {
		t.Fatalf("a restarted allocator = %v, %v", again, err)
	}
	p.requireOperations(off, on, restart)
	// Clearing it and setting the same value again asks for nothing.
	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "" })
	p.settle()
	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	p.settle()
	p.requireOperations(off, on, restart)

	// An unset powerState and no restart request ask for nothing.
	p.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState, spec.RestartRequest = "", "" })
	p.setServer(func(s *simwork.Server) { s.Power = "Off" })
	time.Sleep(1100 * time.Millisecond)
	e.discover(p.device)
	p.settle()
	p.requireOperations(off, on, restart)

	// The customer asks to reinstall. No install target was declared for
	// this server, so Fleet refuses and writes to no disk.
	if _, err := e.allocator.Install(e.ctx, p.allocation, e.installation(61, "debian-12", "")); !errors.Is(err, allocation.ErrAdoptedNoTarget) {
		t.Fatalf("install = %v, want %v", err, allocation.ErrAdoptedNoTarget)
	}

	// Fleet still does not attach the adopted server's network.
	withInterfaces := p.machine.DeepCopyObject().(*fleetv1.Machine)
	withInterfaces.Spec.NetworkInterfaces = []fleetv1.NetworkInterfaceRequest{{Name: "primary", Network: fleetv1.NamespacedReference{Name: "network-example"}}}
	e.allocator.Network = refusingNetwork{}
	if _, _, err := e.allocator.Attach(e.ctx, p.allocation, withInterfaces); !errors.Is(err, allocation.ErrAdopted) {
		t.Fatalf("attach = %v, want %v", err, allocation.ErrAdopted)
	}
	e.allocator.Network = nil

	// The release wipes the server, after the power and the installation.
	e.release(p.allocation, p.owner)
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(p.allocation.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("release wipe = %+v, %v", wipe.Status, err)
	}
}

// TestARestartNeverTurnsTheBindTimePowerStateIntoARequest binds a server that
// is on to a Machine created asking for Off. A restart is refused while the
// setting is Off, and no power-off operation is ever created, however many
// events follow: the Off was carried at the bind, and nobody asked for it
// afterwards.
func TestARestartNeverTurnsTheBindTimePowerStateIntoARequest(t *testing.T) {
	e := startEnv(t)
	p := e.allocateAdopted(64, "Off", "")
	p.settle()
	p.requireOperations()

	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(p.machine), p.machine); err != nil {
		t.Fatal(err)
	}
	p.machine.Spec.RestartRequest = "restart-1"
	if err := e.admin.Update(e.ctx, p.machine); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "Power is set to Off. Power on first.") {
		t.Fatalf("a restart while the setting is Off = %v", err)
	}
	p.settle()
	p.requireOperations()
	if simwork.State(p.server()) != ops.PowerStateOn {
		t.Fatalf("server = %+v", p.server())
	}
}

// refusingNetwork is a network owner that is never asked: Fleet refuses to
// attach an adopted server before it calls the owner.
type refusingNetwork struct{ allocation.Networks }

// TestCustomerRestart restarts a Machine bound the ordinary way: one
// operation per restart request, the graceful restart the simulated BMC
// offers, none for the request it carried when it was bound, and a restart
// of a server that is off fails at the site and is not repeated.
func TestCustomerRestart(t *testing.T) {
	e := startEnv(t)
	p := e.allocateWithPower(62, "")
	p.setServer(func(s *simwork.Server) { s.Power = "On" })
	time.Sleep(1100 * time.Millisecond)
	e.discover(p.device)
	p.project()
	p.settle()
	p.requireOperations()

	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	p.event()
	restart := custody.PowerName(p.allocation.Name, p.machine.Generation)
	p.requireOperations(restart)
	if operation := p.operations()[restart]; operation.Spec.Action != ops.PowerGracefulRestart || e.ended(operation) != ops.PhaseSucceeded {
		t.Fatalf("restart = %+v %+v", operation.Spec, operation.Status)
	}
	p.settle()
	p.requireOperations(restart)

	// A restart of a server that is off is refused by the site and ends
	// Failed, and it is not asked again.
	p.setServer(func(s *simwork.Server) { s.Power = "Off" })
	time.Sleep(1100 * time.Millisecond)
	e.discover(p.device)
	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-2" })
	p.event()
	refused := custody.PowerName(p.allocation.Name, p.machine.Generation)
	p.requireOperations(restart, refused)
	if operation := p.operations()[refused]; e.ended(operation) != ops.PhaseFailed || operation.Status.Reason != custody.ReasonNotPoweredOn {
		t.Fatalf("restart of a server that is off = %+v", operation.Status)
	}
	p.settle()
	p.requireOperations(restart, refused)

	// A restart request and a power change in one update are refused, so the
	// power change is never dropped. Asked separately, each runs.
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(p.machine), p.machine); err != nil {
		t.Fatal(err)
	}
	p.machine.Spec.PowerState, p.machine.Spec.RestartRequest = "On", "restart-3"
	if err := e.admin.Update(e.ctx, p.machine); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "separate updates") {
		t.Fatalf("a restart request with a power change = %v", err)
	}
	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-3" })
	p.event()
	third := custody.PowerName(p.allocation.Name, p.machine.Generation)
	p.requireOperations(restart, refused, third)
	if operation := p.operations()[third]; operation.Spec.RestartRequest != "restart-3" {
		t.Fatalf("operation = %+v", operation.Spec)
	}
	p.settle()
	p.requireOperations(restart, refused, third)

	// A Machine bound with a restart request: that request asks for
	// nothing.
	q := e.allocateWithPower(63, "")
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(q.machine), q.machine); err != nil {
		t.Fatal(err)
	}
	q.allocation.Spec.InitialRestartRequest = "restart-at-create"
	q.machine.Spec.RestartRequest = "restart-at-create"
	if operation, err := e.allocator.Power(e.ctx, q.allocation, q.owner, q.machine); err != nil || operation != nil {
		t.Fatalf("the restart request carried at the bind = %v, %v", operation, err)
	}
}

// TestARestartTokenIsServedOnceWhateverBecomesOfItsOperation deletes the
// operations of a Machine's restarts, as any later cleanup would, and runs
// the projector again. The allocation's status records the token last
// served, so the Machine's current token does not look new. A new token
// still restarts.
func TestARestartTokenIsServedOnceWhateverBecomesOfItsOperation(t *testing.T) {
	e := startEnv(t)
	p := e.allocateWithPower(64, "")
	p.setServer(func(s *simwork.Server) { s.Power = "On" })
	time.Sleep(1100 * time.Millisecond)
	e.discover(p.device)
	p.project()
	p.settle()

	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-1" })
	p.event()
	restart := custody.PowerName(p.allocation.Name, p.machine.Generation)
	p.requireOperations(restart)
	stored := &fleetv1.MachineAllocation{}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(p.allocation), stored); err != nil || stored.Status.LastRestartRequest != "restart-1" {
		t.Fatalf("the allocation records %q, %v", stored.Status.LastRestartRequest, err)
	}

	for name, operation := range p.operations() {
		p.e.until("the operation "+name+" is deleted", func() bool {
			if err := e.admin.Patch(e.ctx, operation, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
			if err := e.admin.Delete(e.ctx, operation); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
			return apierrors.IsNotFound(e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), &ops.DevicePowerOperation{}))
		})
	}
	p.event()
	p.settle()
	p.requireOperations()

	p.ask(func(spec *fleetv1.MachineSpec) { spec.RestartRequest = "restart-2" })
	p.event()
	p.requireOperations(custody.PowerName(p.allocation.Name, p.machine.Generation))
}

// legacy replaces the bound allocation with one as an earlier build stored it:
// no Machine generation and no bind-time power state. The Machine's Ready
// condition is False with the given reason. An earlier build wrote Adopted;
// the current handler may already have rewritten it before the first event.
func (p *powered) legacy(reason string) {
	p.e.t.Helper()
	ctx, admin := p.e.ctx, p.e.admin
	stored := &fleetv1.MachineAllocation{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(p.allocation), stored); err != nil {
		p.e.t.Fatal(err)
	}
	status := stored.Status
	if err := admin.Patch(ctx, stored, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
		p.e.t.Fatal(err)
	}
	if err := admin.Delete(ctx, stored); err != nil {
		p.e.t.Fatal(err)
	}
	old := stored.DeepCopyObject().(*fleetv1.MachineAllocation)
	old.ResourceVersion, old.UID, old.Finalizers, old.DeletionTimestamp, old.Status = "", "", nil, nil, fleetv1.MachineAllocationStatus{}
	old.Spec.MachineGeneration, old.Spec.InitialPowerState, old.Spec.InitialRestartRequest, old.Spec.InstallationsAtBind = 0, "", "", nil
	p.e.until("the allocation is gone", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKeyFromObject(old), &fleetv1.MachineAllocation{}))
	})
	if err := admin.Create(ctx, old); err != nil {
		p.e.t.Fatal(err)
	}
	old.Status = status
	old.Status.FirstSeenPowerState, old.Status.PowerStateChanged = nil, false
	if err := admin.Status().Update(ctx, old); err != nil {
		p.e.t.Fatal(err)
	}
	p.allocation = old
	if err := admin.Get(ctx, client.ObjectKeyFromObject(p.machine), p.machine); err != nil {
		p.e.t.Fatal(err)
	}
	apimeta.SetStatusCondition(&p.machine.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, ObservedGeneration: p.machine.Generation})
	if err := admin.Status().Update(ctx, p.machine); err != nil {
		p.e.t.Fatal(err)
	}
}

// TestAnEarlierAdoptedAllocationRecordsItsFirstEmptyReadThroughTheProjector
// runs the power projector, the only production caller of the allocator's
// Power, on an adopted allocation stored by an earlier build. The first event
// finds the Machine stating nothing and records that; the owner's Off for a
// server that is on is then a request and runs once.
func TestAnEarlierAdoptedAllocationRecordsItsFirstEmptyReadThroughTheProjector(t *testing.T) {
	for n, reason := range map[int]string{65: "Adopted", 66: "AdoptedNetworkNotAttached"} {
		t.Run(reason, func(t *testing.T) { earlierAdoptedFirstRead(t, n, reason) })
	}
}

func earlierAdoptedFirstRead(t *testing.T, n int, reason string) {
	e := startEnv(t)
	p := e.allocateAdopted(n, "", "")
	p.legacy(reason)

	p.event()
	held := &fleetv1.MachineAllocation{}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(p.allocation), held); err != nil {
		t.Fatal(err)
	}
	if held.Status.FirstSeenPowerState == nil || *held.Status.FirstSeenPowerState != "" {
		t.Fatalf("first seen after an empty first event = %v", held.Status.FirstSeenPowerState)
	}
	p.requireOperations()

	p.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	p.settle()
	operations := p.operations()
	if len(operations) != 1 {
		t.Fatalf("power operations = %v, want exactly one ForceOff", keys(operations))
	}
	for _, operation := range operations {
		if operation.Spec.Action != ops.PowerForceOff {
			t.Fatalf("operation = %+v", operation.Spec)
		}
	}
}

// TestThePowerRequestConditionReportsWhatCustodyDecides reads the condition
// after each decision of the real coordinator and simulator site: a wait for
// stale discovery behind a hung BMC, a success, and a server that ignores the
// command.
func TestThePowerRequestConditionReportsWhatCustodyDecides(t *testing.T) {
	e := startEnv(t)
	p := e.allocateWithPower(67, "Off")
	require := func(power string, status metav1.ConditionStatus, reason string) {
		t.Helper()
		p.event()
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(p.machine), p.machine); err != nil {
			t.Fatal(err)
		}
		got := apimeta.FindStatusCondition(p.machine.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled)
		if got == nil || got.Status != status || got.Reason != reason || got.ObservedGeneration != p.machine.Generation || p.machine.Status.Power.State != power {
			t.Fatalf("power %+v, condition %+v, want %s, %s %s", p.machine.Status.Power, got, power, status, reason)
		}
		if strings.Contains(got.Message, p.device) || strings.Contains(got.Message, p.allocation.Name) {
			t.Fatalf("the customer's message names the server or the operation: %s", got.Message)
		}
	}
	only := func(count int) *ops.DevicePowerOperation {
		t.Helper()
		operations := p.operations()
		if len(operations) != count {
			t.Fatalf("power operations = %v, want %d", keys(operations), count)
		}
		return p.newest()
	}
	require("Off", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)
	p.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "On" })
	require("Off", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	operation := only(1)

	lapsed := fixture.Enrollment{namespace + "/" + p.device: e.enrollment[namespace+"/"+p.device]}
	if err := fixture.DiscoverPower(e.ctx, e.admin, lapsed, time.Now().Add(-3*time.Hour), simwork.Observe(e.store)); err != nil {
		t.Fatal(err)
	}
	device := &inventory.Device{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: p.device}, device); err != nil {
		t.Fatal(err)
	}
	apimeta.SetStatusCondition(&device.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: metav1.ConditionUnknown, Reason: custody.ReasonBMCSystemUnanswered, Message: "the System did not answer", ObservedGeneration: device.Generation})
	device.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(time.Now().Add(-3 * time.Hour))
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	e.until("the request waits for discovery", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			t.Fatal(err)
		}
		return operation.Status.Phase == ops.PhasePending && operation.Status.Reason == custody.ReasonDiscoveryNotCurrent
	})
	// The reading is stale: it keeps its value, and nothing is decided on it.
	require("Off", metav1.ConditionUnknown, fleetv1.ReasonPowerServerNotResponding)
	version := p.machine.ResourceVersion
	p.settle()
	require("Off", metav1.ConditionUnknown, fleetv1.ReasonPowerServerNotResponding)
	if p.machine.ResourceVersion != version {
		t.Fatal("waiting wrote the Machine again with nothing changed")
	}
	only(1)

	e.discover(p.device)
	if phase := e.ended(operation); phase != ops.PhaseSucceeded {
		t.Fatalf("power ended %s %s", phase, operation.Status.Reason)
	}
	require("On", metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled)

	p.setServer(func(s *simwork.Server) { s.Unresponsive = true })
	p.ask(func(spec *fleetv1.MachineSpec) { spec.PowerState = "Off" })
	require("On", metav1.ConditionFalse, fleetv1.ReasonPowerInProgress)
	if phase := e.ended(only(2)); phase != ops.PhaseFailed {
		t.Fatalf("power ended %s, want Failed", phase)
	}
	// The failed attempt may have changed the power, so there is no
	// reading until the server is read again.
	require("Unknown", metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading)
	p.settle()
	only(2)
	// A reading within a minute of the failure waits for the retry.
	time.Sleep(1100 * time.Millisecond)
	e.discover(p.device)
	require("On", metav1.ConditionFalse, fleetv1.ReasonPowerRetrying)
	only(2)
}
