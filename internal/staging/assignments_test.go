package staging

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
)

func checkReconcileError(t *testing.T, got error, expected []error) {
	t.Helper()
	var want error
	if len(expected) != 0 {
		want = expected[0]
	}
	if !errors.Is(got, want) {
		t.Fatalf("reconcile error = %v, want %v", got, want)
	}
}

func reconcileAssignment(t *testing.T, provider client.Client, projects lookup, name string, expected ...error) *providerv1.MachineOfferingAssignment {
	t.Helper()
	_, err := (AssignmentStatus{Projects: projects, Provider: provider, ProviderProject: catalogProvider}).Reconcile(context.Background(), AssignmentRequest{Name: name})
	checkReconcileError(t, err, expected)
	var current providerv1.MachineOfferingAssignment
	if err := provider.Get(context.Background(), client.ObjectKey{Name: name}, &current); err != nil {
		t.Fatal(err)
	}
	return &current
}

func assertAssignment(t *testing.T, a *providerv1.MachineOfferingAssignment, kind string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	got := apiMeta.FindStatusCondition(a.Status.Conditions, kind)
	if got == nil || got.Status != status || got.Reason != reason {
		t.Fatalf("%s %s = %#v, want %s %s", a.Name, kind, got, status, reason)
	}
}

// Published reports delivery to every engaged project in the audience; the
// provider project never counts, and an empty audience is
// NoEligibleProjects.
func TestAssignmentStatusReportsDeliveryToItsAudience(t *testing.T) {
	provider := providerCatalog(t, entitled("default", "standard", []string{"small"}), assigned("absent", "standard", "consumer-c", nil))
	a, aClient := engaged(t, consumerA)
	b, bClient := engaged(t, consumerB)
	p, _ := engaged(t, catalogProvider)
	projects := lookup{"consumer-a": a, "consumer-b": b, multicluster.ClusterName(catalogProvider.RouteName): p}

	pending := reconcileAssignment(t, provider, projects, "default")
	assertAssignment(t, pending, providerv1.ConditionAccepted, metav1.ConditionTrue, "Valid")
	assertAssignment(t, pending, providerv1.ConditionRevoked, metav1.ConditionFalse, "Active")
	assertAssignment(t, pending, providerv1.ConditionPublished, metav1.ConditionFalse, "PublicationPending")
	if pending.Status.Delivery == nil || pending.Status.Delivery.EligibleProjects != 2 || pending.Status.Delivery.PublishedProjects != 0 {
		t.Fatalf("delivery = %+v", pending.Status.Delivery)
	}

	publishFor(t, provider, aClient, consumerA)
	publishFor(t, provider, bClient, consumerB)
	done := reconcileAssignment(t, provider, projects, "default")
	assertAssignment(t, done, providerv1.ConditionPublished, metav1.ConditionTrue, "Published")
	if done.Status.Delivery.EligibleProjects != 2 || done.Status.Delivery.PublishedProjects != 2 || done.Status.ObservedGeneration != done.Generation {
		t.Fatalf("status = %+v", done.Status)
	}

	empty := reconcileAssignment(t, provider, projects, "absent")
	assertAssignment(t, empty, providerv1.ConditionPublished, metav1.ConditionFalse, providerv1.ReasonNoEligibleProjects)
	if empty.Status.Delivery.EligibleProjects != 0 {
		t.Fatalf("delivery = %+v", empty.Status.Delivery)
	}
}

func TestDeliveryStatusRequiresCurrentConsumerIdentity(t *testing.T) {
	provider := reservedCatalog(t, consumerA.RouteName, entitled("default", "standard", []string{"small"}))
	runtime, consumer := engaged(t, consumerA)
	projects := lookup{"consumer-a": runtime}
	publishFor(t, provider, consumer, consumerA)
	assertAssignment(t, reconcileAssignment(t, provider, projects, "default"), providerv1.ConditionPublished, metav1.ConditionTrue, "Published")
	if grants := reconcileOffering(t, provider, projects, "dedicated").Status.Reservations; len(grants) != 1 || grants[0].Published != metav1.ConditionTrue {
		t.Fatalf("initial reservations = %+v", grants)
	}
	runtime.Binding.Client = interceptor.NewClient(consumer.(client.WithWatch), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		t.Fatal("read catalog before consumer identity verification")
		return nil
	}})
	for _, scenario := range []string{"missing verifier", "replacement UID"} {
		t.Run(scenario, func(t *testing.T) {
			runtime.Verifier = nil
			if scenario == "replacement UID" {
				replacement := consumerA
				replacement.UID = "replacement"
				runtime.Verifier = accept(replacement)
			}
			wantErr := manager.ErrEventWiringUnavailable
			if scenario == "replacement UID" {
				wantErr = manager.ErrProjectIdentityUnavailable
			}
			for range 2 {
				assignment := reconcileAssignment(t, provider, projects, "default", wantErr)
				assertAssignment(t, assignment, providerv1.ConditionPublished, metav1.ConditionUnknown, "DeliveryUnknown")
				if assignment.Status.Delivery.PublishedProjects != 0 {
					t.Fatalf("delivery = %+v", assignment.Status.Delivery)
				}
				if grants := reconcileOffering(t, provider, projects, "dedicated", wantErr).Status.Reservations; len(grants) != 1 || grants[0].Published != metav1.ConditionUnknown || grants[0].Reason != reasonDeliveryUnknown {
					t.Fatalf("reservations = %+v", grants)
				}
			}
		})
	}
	runtime.Binding.Client = consumer
	runtime.Verifier = accept(consumerA)
	assertAssignment(t, reconcileAssignment(t, provider, projects, "default"), providerv1.ConditionPublished, metav1.ConditionTrue, "Published")
	if grants := reconcileOffering(t, provider, projects, "dedicated").Status.Reservations; len(grants) != 1 || grants[0].Published != metav1.ConditionTrue {
		t.Fatalf("recovered reservations = %+v", grants)
	}
}

// Suspension and a missing offering revoke; profiles the offering does not
// support are not Accepted; a conflicting customer object is reported.
func TestAssignmentStatusReportsRevocationValidityAndConflicts(t *testing.T) {
	provider := providerCatalog(t,
		assigned("paused", "standard", consumerA.RouteName, nil),
		assigned("missing", "retired", consumerA.RouteName, nil),
		assigned("unsupported", "standard", consumerA.RouteName, []string{"gpu"}),
		assigned("partly", "standard", consumerA.RouteName, []string{"gpu", "small"}),
	)
	setState(t, provider, "paused", providerv1.AssignmentSuspended)
	a, aClient := engaged(t, consumerA, &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "small", UID: "customer-small"}})
	projects := lookup{"consumer-a": a}
	publishFor(t, provider, aClient, consumerA)

	paused := reconcileAssignment(t, provider, projects, "paused")
	assertAssignment(t, paused, providerv1.ConditionRevoked, metav1.ConditionTrue, "Suspended")
	assertAssignment(t, paused, providerv1.ConditionPublished, metav1.ConditionFalse, "Revoked")

	missing := reconcileAssignment(t, provider, projects, "missing")
	assertAssignment(t, missing, providerv1.ConditionAccepted, metav1.ConditionFalse, "OfferingNotFound")
	assertAssignment(t, missing, providerv1.ConditionRevoked, metav1.ConditionTrue, "OfferingNotFound")

	unsupported := reconcileAssignment(t, provider, projects, "unsupported")
	assertAssignment(t, unsupported, providerv1.ConditionAccepted, metav1.ConditionFalse, "ProfileNotOffered")
	assertAssignment(t, unsupported, providerv1.ConditionRevoked, metav1.ConditionTrue, "NoPermittedProfiles")

	partly := reconcileAssignment(t, provider, projects, "partly")
	assertAssignment(t, partly, providerv1.ConditionAccepted, metav1.ConditionFalse, "ProfileNotOffered")
	assertAssignment(t, partly, providerv1.ConditionRevoked, metav1.ConditionFalse, "Active")
	assertAssignment(t, partly, providerv1.ConditionPublished, metav1.ConditionFalse, "PublicationConflict")
}

// Evidence that cannot be read is Unknown, never a guess.
func TestAssignmentStatusIsUnknownWithoutEvidence(t *testing.T) {
	base := providerCatalog(t, assigned("one", "standard", consumerA.RouteName, nil))
	unreadable := errors.New("offering read refused")
	provider := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*providerv1.MachineOffering); ok {
			return unreadable
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	a, _ := engaged(t, consumerA)
	got := reconcileAssignment(t, provider, lookup{"consumer-a": a}, "one", unreadable)
	for _, kind := range []string{providerv1.ConditionAccepted, providerv1.ConditionRevoked, providerv1.ConditionPublished} {
		assertAssignment(t, got, kind, metav1.ConditionUnknown, "OfferingUnreadable")
	}

	refused := fake.NewClientBuilder().WithScheme(catalogScheme(t)).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return unreadable
	}}).Build()
	a.Binding.Client = refused
	got = reconcileAssignment(t, base, lookup{"consumer-a": a}, "one", unreadable)
	assertAssignment(t, got, providerv1.ConditionPublished, metav1.ConditionUnknown, "DeliveryUnknown")
}

// An event whose assignments cannot be listed is not dropped: it becomes one
// Fanout request, whose reconcile lists again and returns the error, so the
// workqueue retries it with backoff until the list succeeds.
func TestAssignmentListFailureRetriesThroughTheQueue(t *testing.T) {
	base := providerCatalog(t, entitled("default", "standard", nil), assigned("other", "premium", consumerA.RouteName, nil))
	listErr := errors.New("assignment list refused")
	failing := true
	provider := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*providerv1.MachineOfferingAssignmentList); ok && failing {
			return listErr
		}
		return c.List(ctx, list, opts...)
	}})
	requests := assignmentRequests(context.Background(), provider, "standard")
	if len(requests) != 1 || !requests[0].Fanout || requests[0].Offering != "standard" {
		t.Fatalf("requests on a list failure = %+v", requests)
	}
	a, _ := engaged(t, consumerA)
	status := AssignmentStatus{Projects: lookup{"consumer-a": a}, Provider: provider, ProviderProject: catalogProvider}
	if _, err := status.Reconcile(context.Background(), requests[0]); !errors.Is(err, listErr) {
		t.Fatalf("fanout reconcile err = %v, want the list error returned for retry", err)
	}
	failing = false
	if _, err := status.Reconcile(context.Background(), requests[0]); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"default": true, "other": false} {
		var current providerv1.MachineOfferingAssignment
		if err := base.Get(context.Background(), client.ObjectKey{Name: name}, &current); err != nil {
			t.Fatal(err)
		}
		if got := len(current.Status.Conditions) > 0; got != want {
			t.Fatalf("%s reconciled = %v, want %v", name, got, want)
		}
	}
	if got := assignmentRequests(context.Background(), provider, ""); len(got) != 2 || got[0].Fanout {
		t.Fatalf("requests after recovery = %+v", got)
	}
}

// The Namespace watches only replay engagement: creations pass, nothing else.
func TestNamespaceWatchesAdmitOnlyCreations(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	if !namespaceReplay.Create(event.CreateEvent{Object: ns}) || namespaceReplay.Update(event.UpdateEvent{ObjectOld: ns, ObjectNew: ns}) || namespaceReplay.Delete(event.DeleteEvent{Object: ns}) || namespaceReplay.Generic(event.GenericEvent{Object: ns}) {
		t.Fatal("the Namespace predicate admits more than creations")
	}
}
