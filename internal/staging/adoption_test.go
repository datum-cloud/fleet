package staging

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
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
	// An adopted allocation pins the manifest but no install target here, so
	// its drives are listed and none is the boot drive.
	if storage := got.Status.Storage; storage == nil || !reflect.DeepEqual(storage, allocation.Storage(record.Spec)) || len(storage.Drives) != len(record.Spec.Drives) || slices.ContainsFunc(storage.Drives, func(d fleetv1.MachineDrive) bool { return d.Boot }) != (len(record.Spec.TargetDisks) == 1) {
		t.Fatalf("adopted storage = %+v, targets %v", got.Status.Storage, record.Spec.TargetDisks)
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

	// Custody is free again, but an allocation still names the server. Only
	// the log names that allocation, and once.
	const occupant = "allocation-of-another-customer"
	state := s.custody(device.Name)
	state.Spec.Holder, state.Spec.Fence = ops.Holder{Type: ops.HolderNone}, state.Spec.Fence+1
	if err := s.admin.Update(s.ctx, state); err != nil {
		t.Fatal(err)
	}
	record := fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: occupant, Namespace: providerNamespace, Labels: map[string]string{fleetv1.LabelDeviceUID: string(device.UID)}}, Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive}}
	record.Spec.DeviceRef.Name = device.Name
	s.allocator.Provider = withAllocation{s.admin, record}
	logged := s.logs()
	drive(t, s.ctx, handler, consumerProject, claim, 3)
	got = s.get(claim)
	assertCondition(t, got, "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	for _, condition := range got.Status.Conditions {
		if strings.Contains(condition.Message, occupant) {
			t.Errorf("the customer reads another allocation's name in %q", condition.Message)
		}
	}
	if message := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound").Message; !strings.Contains(message, "its last use has not been closed yet") {
		t.Errorf("message = %q", message)
	}
	if said := strings.Count(logged.String(), occupant); said != 1 {
		t.Errorf("the log names the allocation %d times, want once: %s", said, logged)
	}

	// The customer's sentence stays the same for another allocation and after
	// a restart. The log says both.
	const next = "allocation-of-a-third-customer"
	before := got.ResourceVersion
	record.Name = next
	s.allocator.Provider = withAllocation{s.admin, record}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	if said := strings.Count(logged.String(), next); said != 2 {
		t.Errorf("the log names the next allocation %d times, want once for each manager: %s", said, logged)
	}
	if after := s.get(claim).ResourceVersion; after != before {
		t.Errorf("the Machine was written again: %s, then %s", before, after)
	}

	// What was logged is forgotten once the server is bound.
	if _, kept := handler.waits.Load(claim.UID); !kept {
		t.Error("the wait was not recorded")
	}
	s.allocator.Provider = s.admin
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	if _, kept := handler.waits.Load(claim.UID); kept {
		t.Error("the wait is still recorded after the bind")
	}
	handler.waits.Store(claim.UID, "seeded")
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	if _, kept := handler.waits.Load(claim.UID); kept {
		t.Error("the wait is still recorded after the Machine was deleted")
	}
}

// withAllocation is a provider API that lists one more allocation.
type withAllocation struct {
	client.Client
	allocation fleetv1.MachineAllocation
}

func (c withAllocation) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := c.Client.List(ctx, list, opts...)
	if allocations, ok := list.(*fleetv1.MachineAllocationList); ok && err == nil {
		allocations.Items = append(allocations.Items, c.allocation)
	}
	return err
}

// operationNames returns the kind and name of every operation that names
// the Device.
func (s *stack) operationNames(device string) map[string]bool {
	s.t.Helper()
	names := map[string]bool{}
	for kind, list := range map[string]client.ObjectList{"DeviceCommissioning": &ops.DeviceCommissioningList{}, "DevicePowerOperation": &ops.DevicePowerOperationList{},
		"DeviceWipe": &ops.DeviceWipeList{}, "DeviceInstallation": &ops.DeviceInstallationList{}, "DeviceDiskWipe": &ops.DeviceDiskWipeList{}, "DeviceBMCReset": &ops.DeviceBMCResetList{}} {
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
	if condition := apiMeta.FindStatusCondition(got.Status.Conditions, "Accepted"); !strings.Contains(condition.Message, "Ask the provider to choose the disk") || strings.Contains(condition.Message, "unsupported request") {
		t.Fatalf("the refusal does not say why: %q", condition.Message)
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("operations = %d, want none", len(created))
	}
	s.requireNoNewOperations(device.Name, before)
}

// TestAnAdoptedMachineIsReadyOnlyWhileItsServerIsObserved reports Ready True
// with reason Adopted while the latest BMC discovery attempt succeeded and
// matched the server's identity, and Ready Unknown with reason
// AdoptedUnobserved once it no longer matches.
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
	// The identity condition no longer holds at the Device's generation.
	current := &inventory.Device{}
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(device), current); err != nil {
		t.Fatal(err)
	}
	apiMeta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionFalse, Reason: "Mismatch", ObservedGeneration: current.Generation})
	if err := s.admin.Status().Update(s.ctx, current); err != nil {
		t.Fatal(err)
	}
	if outcome := handler.adopted(s.ctx, s.get(claim), record, time.Now()); outcome.RetryError != nil {
		t.Fatal(outcome.RetryError)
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
