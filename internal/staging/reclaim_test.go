package staging

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
)

// startReclaimer runs the reclaimer as the manager wires it: a
// controller-runtime manager watching the provider project through its own
// cache.
func (s *stack) startReclaimer() {
	s.t.Helper()
	mgr, err := ctrl.NewManager(s.config, ctrl.Options{Scheme: stackScheme(s.t), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		s.t.Fatal(err)
	}
	provider, err := ctrlcluster.New(s.config, func(options *ctrlcluster.Options) { options.Scheme = stackScheme(s.t) })
	if err != nil {
		s.t.Fatal(err)
	}
	if err := mgr.Add(provider); err != nil {
		s.t.Fatal(err)
	}
	if err := SetupReclaim(s.ctx, mgr, provider, s.allocator); err != nil {
		s.t.Fatal(err)
	}
	// Cleanups run last-registered first, so this one stops the manager
	// itself before it waits for it.
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	s.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			s.t.Errorf("reclaimer manager: %v", err)
		}
	})
}

// releasePolicy writes the capacity's reservation and release policy in one
// update, as the portal does.
func (s *stack) releasePolicy(device string, project *fleetv1.TypedReference, policy string) {
	s.t.Helper()
	capacity := s.capacity(device)
	capacity.Spec.ReservedFor, capacity.Spec.ReservationReleasePolicy = project, policy
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		s.t.Fatal(err)
	}
}

// assertReclaimedMachine fails unless the Machine reports, on Bound and
// Ready, that the provider took its server back, and holds no hardware and
// none of the server's addresses.
func assertReclaimedMachine(t *testing.T, claim *fleetv1.Machine) {
	t.Helper()
	assertCondition(t, claim, "Accepted", metav1.ConditionTrue, admissionReason)
	for _, kind := range []string{"Bound", "Ready"} {
		assertCondition(t, claim, kind, metav1.ConditionFalse, allocation.ReasonReclaimedByProvider)
		if got := apiMeta.FindStatusCondition(claim.Status.Conditions, kind); got.Message != reclaimedMessage {
			t.Fatalf("%s message = %q", kind, got.Message)
		}
	}
	if claim.Status.AllocatedHardware != nil || claim.Status.Phase != "Pending" {
		t.Fatalf("reclaimed Machine status = %s, hardware %+v", claim.Status.Phase, claim.Status.AllocatedHardware)
	}
	assertAddresses(t, claim, nil)
}

// TestARemovedReservationUnderReclaimTakesTheServerFromTheMachine binds a
// Machine through a reserved-only offering, then staff set the Reclaim policy
// and clear the reservation in one update. The reclaimer, driven only by
// provider events, releases the allocation. The customer's Machine stays,
// reports that the provider reclaimed its server, and is never bound again:
// not once its class is pruned, and not when the server is reserved for its
// project again. Deleting it then completes at once.
func TestARemovedReservationUnderReclaimTakesTheServerFromTheMachine(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.number(device.Name, numbered...)
	s.reserve(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	handler := s.handler()
	claim := dedicatedClaim("dedicated")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	assertAddresses(t, s.get(claim), numberedMachine)
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}
	s.startReclaimer()

	s.releasePolicy(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	s.until("the reclaimer releases the allocation", func() bool {
		current := &fleetv1.MachineAllocation{}
		return s.admin.Get(s.ctx, client.ObjectKeyFromObject(record), current) == nil && current.Status.Phase == fleetv1.AllocationReleased && allocation.Reclaimed(current)
	})
	s.until("custody has no holder", func() bool { return s.custody(device.Name).Spec.Holder.Type == ops.HolderNone })

	drive(t, s.ctx, handler, consumerProject, claim, 1)
	reclaimed := s.get(claim)
	assertReclaimedMachine(t, reclaimed)
	if !contains(reclaimed.Finalizers, allocation.MachineFinalizer) || !reclaimed.DeletionTimestamp.IsZero() {
		t.Fatal("the reclaim deleted the Machine or dropped its finalizer")
	}

	// The class is pruned; the Machine still says why it is unbound.
	s.publish(s.public, consumerProject)
	if _, listed := catalogOf(t, s.public).classes[dedicatedClass]; listed {
		t.Fatal("the reserved-only class outlived the reservation")
	}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertReclaimedMachine(t, s.get(claim))

	// Reserved for the project again, the class returns, and the reclaimed
	// Machine still does not bind.
	project := tenancy.Project(consumerProject.RouteName)
	s.releasePolicy(device.Name, &project, fleetv1.ReservationReleaseReclaim)
	s.publish(s.public, consumerProject)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertReclaimedMachine(t, s.get(claim))
	if holder := s.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the reclaimed Machine bound the server again: %+v", holder)
	}

	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	if err := s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the reclaimed Machine was not deleted: %v", err)
	}
}

// TestARemovedReservationUnderRetainKeepsTheMachineBound runs the reclaimer
// while a reservation is cleared with the default policy. The Machine stays
// bound and its allocation is never marked.
func TestARemovedReservationUnderRetainKeepsTheMachineBound(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.reserve(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	handler := s.handler()
	claim := dedicatedClaim("dedicated")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	s.startReclaimer()

	s.releasePolicy(device.Name, nil, fleetv1.ReservationReleaseRetain)
	// Run reclaim directly as well, so the check does not depend on the
	// controller having seen the change yet.
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}
	if result, err := (Reclaimer{Allocator: s.allocator}).Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(record)}); err != nil || result.RequeueAfter != 0 {
		t.Fatalf("reconcile = %+v, %v", result, err)
	}
	drive(t, s.ctx, handler, consumerProject, claim, 1)
	assertCondition(t, s.get(claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	current, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || current.Status.Phase != fleetv1.AllocationActive || apiMeta.FindStatusCondition(current.Status.Conditions, allocation.ConditionReclaimed) != nil {
		t.Fatalf("allocation = %+v, %v", current.Status, err)
	}
}
