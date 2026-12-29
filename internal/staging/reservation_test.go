package staging

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/tenancy"
)

// reserve dedicates the Device's capacity to a project, as the provider does.
func (s *stack) reserve(device, project string) {
	s.t.Helper()
	capacity := s.capacity(device)
	reference := tenancy.Project(project)
	capacity.Spec.ReservedFor = &reference
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		s.t.Fatal(err)
	}
}

// TestAReservedServerIsBoundAndGivenBackWithoutHardwareWork follows one
// server that is bound allocation-only. Its capacity is reserved for another
// project, then for the Machine's project; the Machine binds it and is not
// Ready, because Fleet does no work on the server; deleting the Machine
// returns the server with no wipe.
func TestAReservedServerIsBoundAndGivenBackWithoutHardwareWork(t *testing.T) {
	s := startStack(t)
	s.allocator.AllocationOnly = func(string) bool { return true }
	device := s.server(1)
	handler := s.handler()
	claim := s.claim("dedicated")

	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	s.reserve(device.Name, "consumer-other")
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionFalse, "InsufficientCapacity")

	s.reserve(device.Name, consumerProject.RouteName)
	fence := s.custody(device.Name).Spec.Fence
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertPhase(t, got, "Pending")
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	assertCondition(t, got, "Ready", metav1.ConditionFalse, "AllocationOnly")
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil || !record.Spec.AllocationOnly || record.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("allocation = %+v, %v", record, err)
	}
	// An allocation-only Machine pins no drive manifest, so it lists no drives.
	if got.Status.Storage != nil || got.Status.AllocatedHardware == nil {
		t.Fatalf("allocation-only Machine storage = %+v, hardware %+v", got.Status.Storage, got.Status.AllocatedHardware)
	}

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
	if err := s.admin.List(s.ctx, &wipes, client.InNamespace(providerNamespace)); err != nil || len(wipes.Items) != 0 {
		t.Fatalf("wipes = %d, %v; the release creates none", len(wipes.Items), err)
	}
	if state := s.custody(device.Name); state.Spec.Fence != fence || state.Spec.ActiveOperation != nil {
		t.Fatalf("custody = %+v (fence was %d); no operation was admitted", state.Spec, fence)
	}
}

// TestAMachineWhoseServerRanAnOperationKeepsItAndSaysWhy deletes a Machine
// bound allocation-only after an operation was admitted under its
// allocation. The Machine keeps its finalizer and its server, and reports
// why.
func TestAMachineWhoseServerRanAnOperationKeepsItAndSaysWhy(t *testing.T) {
	s := startStack(t)
	s.allocator.AllocationOnly = func(string) bool { return true }
	device := s.server(1)
	s.reserve(device.Name, consumerProject.RouteName)
	handler := s.handler()
	claim := s.claim("dedicated")
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}
	power := &ops.DevicePowerOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "power-example", Namespace: providerNamespace, Labels: map[string]string{ops.LabelDeviceUID: record.Labels[fleetv1.LabelDeviceUID]}},
		Spec: ops.DevicePowerOperationSpec{OperationEnvelope: ops.OperationEnvelope{Creator: s.allocator.ProviderCreator, DeviceRef: ops.DeviceReference{Name: device.Name},
			Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: record.Name}}}, Action: ops.PowerOn, MachineGeneration: 1},
	}
	s.create(power)
	power.Status.Admission = &ops.OperationAdmission{Fence: s.custody(device.Name).Spec.Fence + 1}
	if err := s.admin.Status().Update(s.ctx, power); err != nil {
		t.Fatal(err)
	}
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError != nil || out.WakeAfter != releaseRecheck {
		t.Fatalf("release = %+v, want a refusal that is tried again after %s", out, releaseRecheck)
	}
	got := s.get(claim)
	assertCondition(t, got, "Ready", metav1.ConditionFalse, "ReleaseUnproven")
	if reason := s.stopReason(record); reason != custody.ReasonReleaseUnproven {
		t.Fatalf("the allocation says %q, want why its release was refused", reason)
	}
	// A failure to read custody does not show that the refusal is resolved.
	if err := handler.reportRelease(s.ctx, got, machineIdentity(consumerProject, claim), errUnread); err != nil {
		t.Fatal(err)
	}
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionFalse, "ReleaseUnproven")
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	if holder := s.custody(device.Name).Spec.Holder; len(got.Finalizers) == 0 || holder.Type != ops.HolderAllocation || holder.AllocationRef.Name != record.Name {
		t.Fatalf("finalizers = %v, holder = %+v; the Machine keeps its server", got.Finalizers, holder)
	}
}

// TestAReservationServesOnlyItsProjectAmongConsumers keeps a server reserved
// for one of two consumer projects away from the other, while both hold the
// same grant.
func TestAReservationServesOnlyItsProjectAmongConsumers(t *testing.T) {
	s := startStack(t)
	s.allocator.AllocationOnly = func(string) bool { return true }
	device := s.server(1)
	s.reserve(device.Name, otherConsumer.RouteName)
	other := s.consumer(otherConsumer)

	mine := s.claim("dedicated")
	drive(t, s.ctx, s.handler(), consumerProject, mine, 2)
	assertCondition(t, s.get(mine), "Bound", metav1.ConditionFalse, "InsufficientCapacity")

	theirs := s.claimIn(other, "dedicated", profileName)
	drive(t, s.ctx, s.handlerFor(other, otherConsumer), otherConsumer, theirs, 2)
	got := s.getIn(other, theirs)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	assertCondition(t, got, "Ready", metav1.ConditionFalse, "AllocationOnly")
	if record, err := s.allocator.Get(s.ctx, machineIdentity(otherConsumer, theirs)); err != nil || record == nil || record.Spec.DeviceRef.Name != device.Name || !record.Spec.AllocationOnly {
		t.Fatalf("reserved allocation = %+v, %v", record, err)
	}
	drive(t, s.ctx, s.handler(), consumerProject, mine, 1)
	assertCondition(t, s.get(mine), "Bound", metav1.ConditionFalse, "InsufficientCapacity")
}
