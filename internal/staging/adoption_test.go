package staging

import (
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/tenancy"
)

// adopt marks the Device's capacity adopted for the project, as staff do
// for a server already running its workload: Disabled, reserved, and the
// declared hardware.
func (s *stack) adopt(device, project string) {
	s.t.Helper()
	capacity := s.capacity(device)
	reference := tenancy.Project(project)
	capacity.Spec.AllocationPolicy, capacity.Spec.ReservedFor = "Disabled", &reference
	capacity.Spec.Adoption = &fleetv1.MachineAdoption{Hardware: fleetv1.Hardware{Firmware: &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI},
		CPU: fleetv1.HardwareCPU{Architecture: "amd64", Cores: 24}, Memory: fleetv1.HardwareMemory{Capacity: "128Gi"}}}
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		s.t.Fatal(err)
	}
}

// TestAReservedMachineBindsAnAdoptedServerAndReportsAdopted adopts a server
// for a project, as the reserve flow then delivers a Machine of the
// reserved-only class. The Machine is Bound and Ready with reason Adopted,
// with the declared hardware, and nothing ran on the server. A Machine that
// requests interfaces would report them not attached, and not be Ready.
// Deleting the Machine wipes the server before it is free.
func TestAReservedMachineBindsAnAdoptedServerAndReportsAdopted(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	before := s.operationNames(device.Name)
	s.publish(s.public, consumerProject)

	handler := s.handler()
	claim := dedicatedClaim("adopted")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	assertCondition(t, got, "NetworkReady", metav1.ConditionTrue, "NoAttachmentsRequired")
	assertCondition(t, got, "Ready", metav1.ConditionTrue, ReasonAdopted)
	if got.Status.Phase != "Ready" {
		t.Fatalf("phase = %q", got.Status.Phase)
	}
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil || !record.Spec.Adopted() || record.Spec.DeviceRef.Name != device.Name || record.Spec.MachineGeneration != claim.Generation {
		t.Fatalf("allocation = %+v, %v", record, err)
	}
	if hardware := got.Status.AllocatedHardware; hardware == nil || hardware.Hardware.CPU.Cores != 24 || hardware.Hardware.Memory.Capacity != "128Gi" {
		t.Fatalf("allocated hardware = %+v", hardware)
	}
	s.requireNoNewOperations(device.Name, before)

	// The same Machine with interfaces: Fleet does not attach them.
	withInterfaces := got.DeepCopyObject().(*fleetv1.Machine)
	withInterfaces.Spec.NetworkInterfaces = []fleetv1.NetworkInterfaceRequest{{Name: "primary", Network: fleetv1.NamespacedReference{Name: "network-example"}}}
	if out := handler.adopted(s.ctx, withInterfaces, record, time.Now()); out.RetryError != nil {
		t.Fatal(out.RetryError)
	}
	assertCondition(t, withInterfaces, "NetworkReady", metav1.ConditionFalse, ReasonAdoptedNetwork)
	assertCondition(t, withInterfaces, "Ready", metav1.ConditionFalse, ReasonAdoptedNetwork)
	got = s.get(claim)

	if err := s.public.Delete(s.ctx, got); err != nil {
		t.Fatal(err)
	}
	s.until("the Machine is released", func() bool {
		if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}))
	})
	s.until("custody has no holder", func() bool { return s.custody(device.Name).Spec.Holder.Type == ops.HolderNone })
	var wipes ops.DeviceWipeList
	if err := s.admin.List(s.ctx, &wipes, client.InNamespace(providerNamespace)); err != nil || len(wipes.Items) == 0 || wipes.Items[0].Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("wipes = %+v, %v; the release wipes the adopted server", wipes.Items, err)
	}
}

// TestAMachineWaitsForItsAdoptedServerAndSaysWhy blocks the adopted server
// for now by holding its custody. The Machine stays pending with the
// reason in its condition message, and takes no other server.
func TestAMachineWaitsForItsAdoptedServerAndSaysWhy(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	other := s.server(2)
	s.adopt(device.Name, consumerProject.RouteName)
	reference := tenancy.Project(consumerProject.RouteName)
	reserved := s.capacity(other.Name)
	reserved.Spec.ReservedFor = &reference
	if err := s.admin.Update(s.ctx, reserved); err != nil {
		t.Fatal(err)
	}
	if err := s.allocator.Custody.Claim(s.ctx, device.Name, device.UID, "squatter"); err != nil {
		t.Fatal(err)
	}
	s.publish(s.public, consumerProject)

	handler := s.handler()
	claim := dedicatedClaim("waiting")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	if message := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound").Message; !strings.Contains(message, "adopted for this project") || !strings.Contains(message, "custody is not free") || strings.Contains(message, "capacity-") {
		t.Fatalf("message = %q", message)
	}
	if holder := s.custody(other.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the Machine bound the other server: %+v", holder)
	}
}

// operationNames returns the kind and name of every operation that names
// the Device.
func (s *stack) operationNames(device string) map[string]bool {
	s.t.Helper()
	names := map[string]bool{}
	for kind, list := range map[string]client.ObjectList{"DeviceCommissioning": &ops.DeviceCommissioningList{}, "DevicePowerOperation": &ops.DevicePowerOperationList{},
		"DeviceWipe": &ops.DeviceWipeList{}, "DeviceInstallation": &ops.DeviceInstallationList{}, "DeviceDiskWipe": &ops.DeviceDiskWipeList{}} {
		if err := s.admin.List(s.ctx, list, client.InNamespace(providerNamespace)); err != nil {
			s.t.Fatal(err)
		}
		items, err := apiMeta.ExtractList(list)
		if err != nil {
			s.t.Fatal(err)
		}
		for _, item := range items {
			if operation := item.(ops.Operation); operation.Envelope().DeviceRef.Name == device {
				names[kind+"/"+operation.GetName()] = true
			}
		}
	}
	return names
}

// requireNoNewOperations checks that no operation names the Device beyond
// those it had before the adoption.
func (s *stack) requireNoNewOperations(device string, before map[string]bool) {
	s.t.Helper()
	for name := range s.operationNames(device) {
		if !before[name] {
			s.t.Fatalf("operation %s runs on the adopted server", name)
		}
	}
}

// TestAnAdoptedMachineIsNotReinstalledWithoutADeclaredTarget binds an
// adopted server and finds nothing ran on it. Its customer asks for an
// Installation. Staff declared no install target for the server, so the
// Installation is refused with that reason and nothing is created.
func TestAnAdoptedMachineIsNotReinstalledWithoutADeclaredTarget(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	before := s.operationNames(device.Name)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := dedicatedClaim("adopted")
	s.createIn(i.public, machine)
	drive(t, s.ctx, s.handlerFor(i.public, consumerProject), consumerProject, machine, 2)
	bound := s.getIn(i.public, machine)
	assertCondition(t, bound, "Ready", metav1.ConditionTrue, ReasonAdopted)
	for range 3 {
		if err := s.loop.Pass(s.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
	}
	s.requireNoNewOperations(device.Name, before)

	installation := i.ask(bound, imageName, "")
	i.reconcile(installation)
	got := i.current(installation)
	assertInstallation(t, got, InstallationFailed, "UnsupportedInstallation", "UnsupportedInstallation", metav1.ConditionFalse)
	if condition := apiMeta.FindStatusCondition(got.Status.Conditions, "Accepted"); !strings.Contains(condition.Message, "no install target is declared") {
		t.Fatalf("the refusal does not say why: %q", condition.Message)
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("operations = %d, want none", len(created))
	}
	s.requireNoNewOperations(device.Name, before)
}

// TestAnAdoptedMachineIsReadyOnlyWhileItsServerIsObserved reports Ready True
// with reason Adopted while BMC discovery of the server is current and
// matched its identity, and Ready Unknown with reason AdoptedUnobserved, with
// the Machine retried, once discovery is old or no longer matches.
func TestAnAdoptedMachineIsReadyOnlyWhileItsServerIsObserved(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	handler := s.handler()
	claim := dedicatedClaim("adopted")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)

	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}
	machine := s.get(claim)
	for name, now := range map[string]time.Time{"discovery is old": time.Now().Add(3 * custody.DefaultDiscoveryMaxAge)} {
		outcome := handler.adopted(s.ctx, machine, record, now)
		var waiting manager.InProgressError
		if !errors.As(outcome.RetryError, &waiting) {
			t.Fatalf("%s: retry = %v", name, outcome.RetryError)
		}
		got := s.get(claim)
		assertCondition(t, got, "Ready", metav1.ConditionUnknown, ReasonAdoptedUnobserved)
		assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
		if got.Status.Phase != "Pending" {
			t.Fatalf("%s: phase = %q", name, got.Status.Phase)
		}
	}

	// The identity condition no longer holds at the Device's generation.
	current := &inventory.Device{}
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(device), current); err != nil {
		t.Fatal(err)
	}
	apiMeta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionFalse, Reason: "Mismatch", ObservedGeneration: current.Generation})
	if err := s.admin.Status().Update(s.ctx, current); err != nil {
		t.Fatal(err)
	}
	if outcome := handler.adopted(s.ctx, s.get(claim), record, time.Now()); outcome.RetryError == nil {
		t.Fatal("a Device whose identity did not match is observed")
	}
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionUnknown, ReasonAdoptedUnobserved)

	// The condition returns and the Machine is Ready again.
	apiMeta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, Reason: "Match", ObservedGeneration: current.Generation})
	if err := s.admin.Status().Update(s.ctx, current); err != nil {
		t.Fatal(err)
	}
	if outcome := handler.adopted(s.ctx, s.get(claim), record, time.Now()); outcome.RetryError != nil {
		t.Fatal(outcome.RetryError)
	}
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)
}

// TestAnAdoptedMachineIsLookedAtAgainWhenDiscoveryGoesStale asks for a new
// look at the Machine when the read of its server stops being current, which
// no event announces, and finds Ready Unknown with reason AdoptedUnobserved
// when it is looked at then.
func TestAnAdoptedMachineIsLookedAtAgainWhenDiscoveryGoesStale(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	handler := s.handler()
	claim := dedicatedClaim("adopted")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}

	now := time.Now()
	outcome := handler.adopted(s.ctx, s.get(claim), record, now)
	if outcome.RetryError != nil || outcome.RequeueAfter <= 0 || outcome.RequeueAfter > custody.DefaultDiscoveryMaxAge+2*time.Second {
		t.Fatalf("a Machine that is Ready = %+v", outcome)
	}
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)

	// Looked at again when it asked to be, discovery is no longer current.
	outcome = handler.adopted(s.ctx, s.get(claim), record, now.Add(outcome.RequeueAfter))
	var waiting manager.InProgressError
	if !errors.As(outcome.RetryError, &waiting) {
		t.Fatalf("after the requeue delay = %+v", outcome)
	}
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionUnknown, ReasonAdoptedUnobserved)
}
