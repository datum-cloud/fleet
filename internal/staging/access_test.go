package staging

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
)

var (
	otherConsumer = controller.ProjectIdentity{AuthorityID: "staging", RouteName: "consumer-other", UID: types.UID(uid(14))}
)

const secondProfile = "general-purpose-24c-128g-b"

func (s *stack) setAssignmentState(name, state string) {
	s.t.Helper()
	var assignment providerv1.MachineOfferingAssignment
	if err := s.admin.Get(s.ctx, client.ObjectKey{Name: name}, &assignment); err != nil {
		s.t.Fatal(err)
	}
	assignment.Spec.State = state
	if err := s.admin.Update(s.ctx, &assignment); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stack) allocated(project controller.ProjectIdentity, claim *fleetv1.Machine) *fleetv1.MachineAllocation {
	s.t.Helper()
	record, err := s.allocator.Get(s.ctx, machineIdentity(project, claim))
	if err != nil {
		s.t.Fatal(err)
	}
	return record
}

// Once the suspension is observed, it blocks new allocations, before the
// catalog is pruned and after; a Machine already allocated keeps working and
// is released normally. (The test reads assignments directly, so it observes
// the suspension at once; through the watch cache it can lag briefly.)
func TestSuspendingAccessBlocksOnlyNewAllocations(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	s.server(2)
	handler := s.handler()
	existing := s.claim("existing")
	drive(t, s.ctx, handler, consumerProject, existing, 2)
	assertPhase(t, s.get(existing), "Ready")
	record := s.allocated(consumerProject, existing)
	if record == nil || record.Spec.Accepted.MachineOfferingRef.Name != className || record.Spec.Accepted.MachineOfferingRef.Generation != s.currentOffering().Generation || record.Spec.Accepted.MachineOfferingRef.Digest == "" {
		t.Fatalf("allocation accepted contract = %+v", record)
	}

	s.setAssignmentState("everyone", providerv1.AssignmentSuspended)
	// The published class is still there, but the grant is gone.
	stale := s.claim("stale-catalog")
	drive(t, s.ctx, handler, consumerProject, stale, 1)
	assertCondition(t, s.get(stale), "Accepted", metav1.ConditionFalse, "AccessNotGranted")
	if s.allocated(consumerProject, stale) != nil {
		t.Fatal("a suspended assignment admitted a new allocation")
	}
	// The publisher removes the copies; a new Machine has no class to use.
	s.publish(s.public, consumerProject)
	if err := s.public.Get(s.ctx, client.ObjectKey{Name: className}, &fleetv1.MachineClass{}); !apierrors.IsNotFound(err) {
		t.Fatalf("published class after suspension: %v", err)
	}
	pruned := s.claim("pruned-catalog")
	drive(t, s.ctx, handler, consumerProject, pruned, 1)
	if got := s.get(pruned); got.Status.Phase == "Ready" || s.allocated(consumerProject, pruned) != nil {
		t.Fatalf("a Machine without a published class was allocated: %#v", got.Status)
	}

	// The existing Machine is unaffected and releases normally.
	drive(t, s.ctx, handler, consumerProject, existing, 1)
	assertPhase(t, s.get(existing), "Ready")
	if err := s.public.Delete(s.ctx, s.get(existing)); err != nil {
		t.Fatal(err)
	}
	s.until("the existing Machine is released", func() bool {
		if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, existing)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(existing), &fleetv1.Machine{}))
	})
	if holder := s.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("holder after release = %+v", holder)
	}
	wipe := &ops.DeviceWipe{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: custody.WipeName(record.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("wipe = %+v, %v", wipe.Status, err)
	}
}

func (s *stack) currentOffering() *providerv1.MachineOffering {
	s.t.Helper()
	var current providerv1.MachineOffering
	if err := s.admin.Get(s.ctx, client.ObjectKey{Name: className}, &current); err != nil {
		s.t.Fatal(err)
	}
	return &current
}

// Each consumer acquires only what its own assignments grant. The entitled
// default is Selected, so it never admits a custom profile; consumer-example
// also holds an AllSupported grant, which admits the offering's second
// profile and custom profiles because the offering permits them.
func TestAcquisitionFollowsEachProjectsGrants(t *testing.T) {
	s := startStack(t)
	s.server(1)
	s.server(2)
	offered := s.currentOffering()
	offered.Spec.ProfilePolicy.AllowedProfiles = append(offered.Spec.ProfilePolicy.AllowedProfiles, fleetv1.LocalReference{Name: secondProfile})
	offered.Spec.ProfilePolicy.CustomProfiles.Enabled = true
	if err := s.admin.Update(s.ctx, offered); err != nil {
		t.Fatal(err)
	}
	s.create(&fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: secondProfile}, Spec: s.profile.Spec})
	s.setAssignmentState("everyone", providerv1.AssignmentSuspended)
	s.create(entitled("default", className, []string{profileName}))
	s.create(assigned("all-for-one", className, consumerProject.RouteName, nil))
	s.publish(s.public, consumerProject)
	other := s.consumer(otherConsumer)
	custom := func(c client.Client) {
		if err := c.Create(s.ctx, &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "custom-24c"}, Spec: s.profile.Spec}); err != nil {
			t.Fatal(err)
		}
	}
	custom(s.public)
	custom(other)

	// The other consumer: Selected default only.
	otherHandler := s.handlerFor(other, otherConsumer)
	rejectedCustom := s.claimIn(other, "custom", "custom-24c")
	drive(t, s.ctx, otherHandler, otherConsumer, rejectedCustom, 1)
	assertCondition(t, s.getIn(other, rejectedCustom), "Accepted", metav1.ConditionFalse, "AccessNotGranted")
	ungranted := s.claimIn(other, "second", secondProfile)
	drive(t, s.ctx, otherHandler, otherConsumer, ungranted, 1)
	if got := s.getIn(other, ungranted); got.Status.Phase == "Ready" || s.allocated(otherConsumer, ungranted) != nil {
		t.Fatalf("a profile no grant gives was allocated: %#v", got.Status)
	}
	for _, claim := range []*fleetv1.Machine{rejectedCustom, ungranted} {
		if s.allocated(otherConsumer, claim) != nil {
			t.Fatalf("%s was allocated without a grant", claim.Name)
		}
	}

	// consumer-example: the AllSupported grant admits the second profile and
	// a custom profile.
	for _, profile := range []string{secondProfile, "custom-24c"} {
		claim := s.claimIn(s.public, "with-"+profile, profile)
		drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
		assertPhase(t, s.get(claim), "Ready")
		if record := s.allocated(consumerProject, claim); record == nil || record.Spec.Accepted.MachineOfferingRef.Name != className {
			t.Fatalf("%s allocation = %+v", profile, record)
		}
	}
}
