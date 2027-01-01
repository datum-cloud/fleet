package staging

import (
	"context"
	"errors"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// number records host addresses on the Device, as the importer does. The
// spec change moves the Device's generation, but discovery does not read the
// BMC again: an edit to spec.addresses alone leaves its evidence current.
func (s *stack) number(name string, addresses ...inventory.DeviceAddress) {
	s.t.Helper()
	s.editDevice(name, func(device *inventory.Device) { device.Spec.Addresses = addresses })
}

// editDevice updates the Device's spec and fails unless its generation moved.
func (s *stack) editDevice(name string, edit func(*inventory.Device)) {
	s.t.Helper()
	device := &inventory.Device{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: name}, device); err != nil {
		s.t.Fatal(err)
	}
	before := device.Generation
	edit(device)
	if err := s.admin.Update(s.ctx, device); err != nil {
		s.t.Fatal(err)
	}
	if device.Generation == before {
		s.t.Fatalf("the edit left generation %d", before)
	}
}

var (
	numbered = []inventory.DeviceAddress{
		{Address: "2001:db8::10/64", Family: inventory.AddressFamilyIPv6, Interface: "bond0", Primary: true},
		{Address: "198.51.100.7/24", Family: inventory.AddressFamilyIPv4, Interface: "bond0.100"},
		{Address: "203.0.113.10/24", Family: inventory.AddressFamilyIPv4, Interface: "bond0", Primary: true},
	}
	numberedMachine = []fleetv1.MachineAddress{
		{Address: "203.0.113.10", PrefixLength: 24, Family: "IPv4", Primary: true},
		{Address: "2001:db8::10", PrefixLength: 64, Family: "IPv6", Primary: true},
		{Address: "198.51.100.7", PrefixLength: 24, Family: "IPv4"},
	}
)

func assertAddresses(t *testing.T, claim *fleetv1.Machine, want []fleetv1.MachineAddress) {
	t.Helper()
	if !reflect.DeepEqual(claim.Status.Addresses, want) {
		t.Fatalf("addresses = %+v, want %+v", claim.Status.Addresses, want)
	}
}

// TestAMachineShowsItsServersAddressesUntilRelease binds a Machine to a
// server whose inventory record holds addresses. The Machine shows them,
// follows a renumbering of the Device, is not written again while they are
// unchanged, and stops showing them once its release starts.
func TestAMachineShowsItsServersAddressesUntilRelease(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	s.number(device.Name, numbered...)
	claim := s.claim("numbered")
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	got := s.get(claim)
	assertPhase(t, got, "Ready")
	assertAddresses(t, got, numberedMachine)
	if got.Status.Network != nil {
		t.Fatalf("status.network = %+v; it is the network owner's", got.Status.Network)
	}

	// Unchanged addresses write nothing.
	writes := 0
	handler := s.handlerFor(countingStatus(s.public, &writes), consumerProject)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	if writes != 0 {
		t.Fatalf("status was written %d times with unchanged addresses", writes)
	}

	// A Device that cannot be read changes nothing the Machine shows, and
	// the pass is retried.
	unread := s.handler()
	unread.Provider = unreadable{s.admin}
	if out := unread.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); !errors.Is(out.RetryError, errUnread) {
		t.Fatalf("an unread Device returned %v, want a retry", out.RetryError)
	}
	got = s.get(claim)
	assertPhase(t, got, "Ready")
	assertAddresses(t, got, numberedMachine)

	// The importer renumbers the server: the Device event's pass shows it.
	s.number(device.Name, inventory.DeviceAddress{Address: "203.0.113.20/24", Family: inventory.AddressFamilyIPv4, Primary: true})
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertAddresses(t, s.get(claim), []fleetv1.MachineAddress{{Address: "203.0.113.20", PrefixLength: 24, Family: "IPv4", Primary: true}})
	if writes != 1 {
		t.Fatalf("status was written %d times for one renumbering, want 1", writes)
	}

	// The release keeps the Machine while the wipe fails, and the Machine
	// no longer shows the server's addresses.
	s.kinds["DeviceWipe"] = failingWipe{s.kinds["DeviceWipe"]}
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	got = s.get(claim)
	assertCondition(t, got, "Ready", metav1.ConditionFalse, ReasonReleasing)
	assertAddresses(t, got, nil)
}

// TestAReleaseThatEndsInOnePassClearsTheAddresses deletes a Machine whose
// allocation is already released, so the first pass finishes the release.
// Another owner's finalizer keeps the Machine, which shows no addresses.
func TestAReleaseThatEndsInOnePassClearsTheAddresses(t *testing.T) {
	s := startStack(t)
	s.number(s.server(1).Name, numbered...)
	claim, _ := s.bind(s.handler(), "one-pass")
	const hold = "example.com/hold"
	held := s.get(claim)
	held.Finalizers = append(held.Finalizers, hold)
	if err := s.public.Update(s.ctx, held); err != nil {
		t.Fatal(err)
	}
	if err := s.public.Delete(s.ctx, held); err != nil {
		t.Fatal(err)
	}
	s.until("the allocation is released", func() bool {
		released, err := s.allocator.ReleaseMachine(s.ctx, machineIdentity(consumerProject, claim))
		return err == nil && released
	})
	assertAddresses(t, s.get(claim), numberedMachine)

	drive(t, s.ctx, s.handler(), consumerProject, claim, 1)
	got := s.get(claim)
	if !reflect.DeepEqual(got.Finalizers, []string{hold}) {
		t.Fatalf("finalizers = %v; the release did not finish in one pass", got.Finalizers)
	}
	assertAddresses(t, got, nil)
}

// TestAReleaseThatFailsClearsTheAddresses deletes a Machine whose release
// fails before it can say anything: the allocation cannot be read.
func TestAReleaseThatFailsClearsTheAddresses(t *testing.T) {
	s := startStack(t)
	s.number(s.server(1).Name, numbered...)
	claim, _ := s.bind(s.handler(), "failing")
	assertAddresses(t, s.get(claim), numberedMachine)
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	provider := s.allocator.Provider
	s.allocator.Provider = unreadable{provider}
	out := s.handler().ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	s.allocator.Provider = provider
	if !errors.Is(out.RetryError, errUnread) {
		t.Fatalf("release = %v, want %v", out.RetryError, errUnread)
	}
	got := s.get(claim)
	assertAddresses(t, got, nil)
	if !contains(got.Finalizers, allocation.MachineFinalizer) {
		t.Fatalf("finalizers = %v; a failed release keeps its own", got.Finalizers)
	}
}

// TestAFailedAddressClearDoesNotHoldTheRelease deletes a Machine whose status
// cannot be written. Its release runs to the end all the same, and the
// finalizer stays until the addresses are gone.
func TestAFailedAddressClearDoesNotHoldTheRelease(t *testing.T) {
	s := startStack(t)
	s.number(s.server(1).Name, numbered...)
	claim, _ := s.bind(s.handler(), "unwritable")
	const hold = "example.com/hold"
	held := s.get(claim)
	held.Finalizers = append(held.Finalizers, hold)
	if err := s.public.Update(s.ctx, held); err != nil {
		t.Fatal(err)
	}
	if err := s.public.Delete(s.ctx, held); err != nil {
		t.Fatal(err)
	}
	errStatus := errors.New("synthetic status outage")
	refusing := interceptor.NewClient(s.public.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if _, ok := object.(*fleetv1.Machine); ok {
			return errStatus
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}})
	handler := s.handlerFor(refusing, consumerProject)
	pass := func() {
		t.Helper()
		if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); !errors.Is(out.RetryError, errStatus) {
			t.Fatalf("release = %+v, want a retry for %v", out, errStatus)
		}
	}
	s.until("the allocation is released", func() bool {
		pass()
		record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
		return err == nil && record != nil && record.Status.Phase == fleetv1.AllocationReleased
	})
	pass()
	got := s.get(claim)
	assertAddresses(t, got, numberedMachine)
	if !contains(got.Finalizers, allocation.MachineFinalizer) {
		t.Fatalf("finalizers = %v; the addresses still show", got.Finalizers)
	}

	drive(t, s.ctx, s.handler(), consumerProject, claim, 1)
	got = s.get(claim)
	assertAddresses(t, got, nil)
	if !reflect.DeepEqual(got.Finalizers, []string{hold}) {
		t.Fatalf("finalizers = %v once the addresses are gone, want only %s", got.Finalizers, hold)
	}
}

// TestAnAdoptedMachineShowsItsServersAddresses: Fleet attaches no network
// to an adopted server, but its addresses are the provider's record and
// show all the same.
func TestAnAdoptedMachineShowsItsServersAddresses(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	s.number(device.Name, numbered...)
	s.publish(s.public, consumerProject)
	claim := dedicatedClaim("adopted")
	s.createIn(s.public, claim)
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	if record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim)); err != nil || record == nil || !record.Spec.Adopted() {
		t.Fatalf("allocation = %+v, %v", record, err)
	}
	assertAddresses(t, got, numberedMachine)

	// Removing them in the source removes them from the Machine.
	s.number(device.Name)
	drive(t, s.ctx, s.handler(), consumerProject, claim, 1)
	assertAddresses(t, s.get(claim), nil)
}
