package staging

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"go.datum.net/fleet/internal/allocation"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/tenancy"
)

// projectAPI is a consumer project's API with Machines as well as its catalog.
func projectAPI(t *testing.T) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(catalogScheme(t)).WithStatusSubresource(&fleetv1.Machine{}, &fleetv1.MachineClass{}, &fleetv1.MachineProfile{}).Build()
}

// acquireFor runs the handler's acquisition check for a new Machine and
// returns what it admitted and the Machine's Accepted condition.
func acquireFor(t *testing.T, provider, consumer client.Client, project controller.ProjectIdentity, class, profile string) (*acceptedRequest, *metav1.Condition) {
	t.Helper()
	ctx := context.Background()
	claim := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: class + "-" + profile, UID: "machine-" + "uid"}, Spec: fleetv1.MachineSpec{
		MachineClassRef: fleetv1.LocalReference{Name: class}, MachineProfileRef: fleetv1.LocalReference{Name: profile}, LocationRef: fleetv1.LocalReference{Name: "us-central-1"},
	}}
	if err := consumer.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	h := Handler{Public: consumer, Provider: provider, Allocator: &allocation.Allocator{Provider: provider, Namespace: "fleet-provider"}, Project: project, ProviderProject: catalogProvider}
	accepted, _ := h.acquire(ctx, claim)
	var got fleetv1.Machine
	if err := consumer.Get(ctx, client.ObjectKeyFromObject(claim), &got); err != nil {
		t.Fatal(err)
	}
	return accepted, apiMeta.FindStatusCondition(got.Status.Conditions, "Accepted")
}

// createWithStatus creates an object and then writes the status it carries,
// as a client holding the status permission would.
func createWithStatus(t *testing.T, c client.Client, object client.Object) {
	t.Helper()
	status := object.DeepCopyObject().(client.Object)
	if err := c.Create(context.Background(), object); err != nil {
		t.Fatal(err)
	}
	status.SetResourceVersion(object.GetResourceVersion())
	if err := c.Status().Update(context.Background(), status); err != nil {
		t.Fatal(err)
	}
}

func rejectedWith(t *testing.T, accepted *acceptedRequest, condition *metav1.Condition, reason string) {
	t.Helper()
	if accepted != nil || condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != reason {
		t.Fatalf("accepted = %+v, condition = %+v, want rejected %s", accepted, condition, reason)
	}
}

// A copy of a published profile under another name, even with the copy's
// provenance, is not the publisher's copy and is never acquired.
func TestAPublishedProfileUnderAnotherNameIsNotAcquired(t *testing.T) {
	provider := providerCatalog(t, entitled("default", "standard", nil))
	consumer := projectAPI(t)
	publishFor(t, provider, consumer, consumerA)
	if accepted, condition := acquireFor(t, provider, consumer, consumerA, "standard", "small"); accepted == nil {
		t.Fatalf("the published profile was not acquired: %+v", condition)
	}
	var published fleetv1.MachineProfile
	if err := consumer.Get(context.Background(), client.ObjectKey{Name: "small"}, &published); err != nil {
		t.Fatal(err)
	}
	renamed := &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "renamed", Annotations: published.Annotations}, Spec: published.Spec, Status: published.Status}
	createWithStatus(t, consumer, renamed)
	accepted, condition := acquireFor(t, provider, consumer, consumerA, "standard", "renamed")
	rejectedWith(t, accepted, condition, "PublicationDrift")
}

// A customer object that carries forged publication provenance grants no
// access: acquisition still requires an Active assignment for the offering
// and profile. Because the provenance claims the object for the publisher,
// the publisher's next prune treats it as its own copy that no grant needs,
// and deletes it.
func TestForgedPublicationProvenanceGrantsNothing(t *testing.T) {
	provider := providerCatalog(t, entitled("default", "standard", []string{"small"}))
	consumer := projectAPI(t)
	publishFor(t, provider, consumer, consumerB)
	ctx := context.Background()
	offered := catalogOffering("premium", false, "gpu")
	forge := func(source client.Object) map[string]string {
		return map[string]string{publicationManagedByAnnotation: publicationManager, publicationProviderUIDAnnotation: string(catalogProvider.UID), publicationSourceUIDAnnotation: string(source.GetUID()), publicationSourceNameAnnotation: source.GetName()}
	}
	resolved := fleetv1.ResolvedClass{Access: offered.Spec.Access}
	resolved.ProfilePolicy.AllowedProfiles = []fleetv1.LocalReference{{Name: "gpu"}}
	revision, err := publicationRevision(catalogProvider, offered, resolved)
	if err != nil {
		t.Fatal(err)
	}
	createWithStatus(t, consumer, &fleetv1.MachineClass{
		ObjectMeta: metav1.ObjectMeta{Name: "premium", Annotations: forge(offered), Generation: 1},
		Spec:       fleetv1.MachineClassSpec{Source: fleetv1.ClassSource{PublisherRef: tenancy.Project(catalogProvider.RouteName), MachineOfferingRef: fleetv1.LocalReference{Name: "premium"}}},
		Status:     fleetv1.MachineClassStatus{EvaluatedRevision: revision, ResolvedClass: &resolved, Conditions: []metav1.Condition{publicationCondition("SourceResolved", metav1.ConditionTrue, 1, "AuthorizedSource", "forged")}},
	})
	gpu := sourceProfile("gpu", 64)
	createWithStatus(t, consumer, &fleetv1.MachineProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu", Annotations: forge(gpu), Generation: 1},
		Spec:       gpu.Spec,
		Status:     fleetv1.ConditionedStatus{Conditions: []metav1.Condition{publicationCondition("Published", metav1.ConditionTrue, 1, "SourceCopied", "forged")}},
	})

	accepted, condition := acquireFor(t, provider, consumer, consumerB, "premium", "gpu")
	rejectedWith(t, accepted, condition, "AccessNotGranted")
	accepted, condition = acquireFor(t, provider, consumer, consumerB, "standard", "gpu")
	rejectedWith(t, accepted, condition, "AccessNotGranted")

	publishFor(t, provider, consumer, consumerB)
	for _, object := range []client.Object{&fleetv1.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: "premium"}}, &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}}} {
		if err := consumer.Get(ctx, client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
			t.Fatalf("forged %T %s survived the prune: %v", object, object.GetName(), err)
		}
	}
	if got := catalogOf(t, consumer); len(got.classes) != 1 || got.classes["standard"][0] != "small" {
		t.Fatalf("catalog after the prune = %+v", got)
	}
}

// An offering deleted and recreated under the same name is a new offering.
// The publisher replaces its own class for the old one rather than leaving it
// to conflict, and the new class admits acquisition.
func TestARecreatedOfferingReplacesThePublishersOwnClass(t *testing.T) {
	provider := providerCatalog(t, entitled("default", "standard", nil))
	consumer := projectAPI(t)
	publishFor(t, provider, consumer, consumerA)
	ctx := context.Background()
	if err := provider.Delete(ctx, &providerv1.MachineOffering{ObjectMeta: metav1.ObjectMeta{Name: "standard"}}); err != nil {
		t.Fatal(err)
	}
	recreated := catalogOffering("standard", true, "small", "large")
	recreated.UID = "offering-standard-recreated"
	if err := provider.Create(ctx, recreated); err != nil {
		t.Fatal(err)
	}
	// Until the publisher runs, the old class is drift, not access.
	accepted, condition := acquireFor(t, provider, consumer, consumerA, "standard", "small")
	rejectedWith(t, accepted, condition, "PublicationDrift")

	publishFor(t, provider, consumer, consumerA)
	var class fleetv1.MachineClass
	if err := consumer.Get(ctx, client.ObjectKey{Name: "standard"}, &class); err != nil {
		t.Fatal(err)
	}
	if !ownedCopy(&class, catalogProvider, recreated) || !sourceResolved(&class) {
		t.Fatalf("class after recreation = %#v", class)
	}
	if err := consumer.Delete(ctx, &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "standard-small"}}); err != nil {
		t.Fatal(err)
	}
	if accepted, condition := acquireFor(t, provider, consumer, consumerA, "standard", "small"); accepted == nil || accepted.offering.UID != recreated.UID {
		t.Fatalf("acquisition through the replaced class = %+v, %+v", accepted, condition)
	}
	// A customer's class holding the name is still never replaced.
	customer := projectAPI(t)
	if err := customer.Create(ctx, &fleetv1.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}, Spec: fleetv1.MachineClassSpec{Source: fleetv1.ClassSource{PublisherRef: tenancy.Project("elsewhere"), MachineOfferingRef: fleetv1.LocalReference{Name: "standard"}}}}); err != nil {
		t.Fatal(err)
	}
	publishFor(t, provider, customer, consumerB)
	if err := customer.Get(ctx, client.ObjectKey{Name: "standard"}, &class); err != nil || claimsPublication(&class) {
		t.Fatalf("customer class = %#v, %v", class, err)
	}
}

// A Machine that names a profile nobody serves says what its owner can do.
func TestAMissingProfileSaysWhatTheCustomerCanDo(t *testing.T) {
	provider := providerCatalog(t, entitled("default", "standard", nil))
	consumer := projectAPI(t)
	publishFor(t, provider, consumer, consumerA)
	says := func(profile, reason, want string) {
		t.Helper()
		accepted, _ := acquireFor(t, provider, consumer, consumerA, "standard", profile)
		var got fleetv1.Machine
		if err := consumer.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "standard-" + profile}, &got); err != nil {
			t.Fatal(err)
		}
		if bound := apiMeta.FindStatusCondition(got.Status.Conditions, "Bound"); accepted != nil || bound == nil || bound.Reason != reason || bound.Message != want {
			t.Errorf("accepted = %+v, Bound = %+v, want %s %q", accepted, bound, reason, want)
		}
	}
	says("absent", "MachineProfilePending", `MachineProfile "absent" does not exist in this project. Create it if the class allows custom profiles, or create a Machine that names an existing profile.`)
	if err := provider.Delete(context.Background(), &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "small"}}); err != nil {
		t.Fatal(err)
	}
	says("small", "SourceMachineProfilePending", `The provider does not offer MachineProfile "small" now. Create a Machine that names another profile, or ask the provider for this one.`)
}
