package staging

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/tenancy"
)

var (
	catalogProvider = controller.ProjectIdentity{AuthorityID: "staging", RouteName: "provider-example", UID: "provider-uid"}
	consumerA       = controller.ProjectIdentity{AuthorityID: "staging", RouteName: "consumer-a", UID: "consumer-a-uid"}
	consumerB       = controller.ProjectIdentity{AuthorityID: "staging", RouteName: "consumer-b", UID: "consumer-b-uid"}
)

func catalogScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, fleetv1.AddToScheme, providerv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func sourceProfile(name string, cores int64) *fleetv1.MachineProfile {
	return &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("source-" + name)}, Spec: fleetv1.MachineProfileSpec{CPU: fleetv1.CPURequirement{Architecture: "amd64", Cores: cores}, Memory: fleetv1.MemoryRequirement{Capacity: "64Gi"}}}
}

func catalogOffering(name string, custom bool, profiles ...string) *providerv1.MachineOffering {
	o := &providerv1.MachineOffering{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("offering-" + name), Generation: 1}, Spec: providerv1.MachineOfferingSpec{
		Access:   fleetv1.AccessPolicy{PowerControl: true},
		Capacity: providerv1.CapacityPolicy{MachineCapacities: providerv1.MachineSelector{Namespace: "fleet-provider"}},
	}}
	for _, p := range profiles {
		o.Spec.ProfilePolicy.AllowedProfiles = append(o.Spec.ProfilePolicy.AllowedProfiles, fleetv1.LocalReference{Name: p})
	}
	o.Spec.ProfilePolicy.CustomProfiles.Enabled = custom
	return o
}

// providerCatalog is a provider project with two offerings and three
// profiles: standard (small, large, custom permitted) and premium (gpu).
func providerCatalog(t *testing.T, assignments ...*providerv1.MachineOfferingAssignment) client.Client {
	t.Helper()
	objects := []client.Object{
		catalogOffering("standard", true, "small", "large"), catalogOffering("premium", false, "gpu"),
		sourceProfile("small", 8), sourceProfile("large", 32), sourceProfile("gpu", 64),
	}
	for _, a := range assignments {
		objects = append(objects, a)
	}
	return fake.NewClientBuilder().WithScheme(catalogScheme(t)).WithObjects(objects...).WithStatusSubresource(&providerv1.MachineOfferingAssignment{}).Build()
}

func consumerCatalog(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(catalogScheme(t)).WithObjects(objects...).WithStatusSubresource(&fleetv1.MachineClass{}, &fleetv1.MachineProfile{}).Build()
}

func publishFor(t *testing.T, provider, consumer client.Client, project controller.ProjectIdentity) {
	t.Helper()
	if err := (&Publisher{Consumer: consumer, Provider: provider, ProviderProject: catalogProvider, Project: project}).Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// catalogOf is a consumer's catalog: class name to its listed profiles and
// custom permission, and the set of profile names present.
type catalogView struct {
	classes  map[string][]string
	custom   map[string]bool
	profiles []string
}

func catalogOf(t *testing.T, c client.Client) catalogView {
	t.Helper()
	view := catalogView{classes: map[string][]string{}, custom: map[string]bool{}}
	var classes fleetv1.MachineClassList
	if err := c.List(context.Background(), &classes); err != nil {
		t.Fatal(err)
	}
	for _, class := range classes.Items {
		var listed []string
		if class.Status.ResolvedClass != nil {
			for _, p := range class.Status.ResolvedClass.ProfilePolicy.AllowedProfiles {
				listed = append(listed, p.Name)
			}
			view.custom[class.Name] = class.Status.ResolvedClass.ProfilePolicy.CustomProfiles.Enabled
		}
		view.classes[class.Name] = listed
	}
	var profiles fleetv1.MachineProfileList
	if err := c.List(context.Background(), &profiles); err != nil {
		t.Fatal(err)
	}
	for _, p := range profiles.Items {
		view.profiles = append(view.profiles, p.Name)
	}
	return view
}

func setState(t *testing.T, provider client.Client, name, state string) {
	t.Helper()
	var a providerv1.MachineOfferingAssignment
	if err := provider.Get(context.Background(), client.ObjectKey{Name: name}, &a); err != nil {
		t.Fatal(err)
	}
	a.Spec.State = state
	if err := provider.Update(context.Background(), &a); err != nil {
		t.Fatal(err)
	}
}

// Two consumers each get exactly what their assignments grant: an entitled
// default of one standard profile for everyone, plus an extra standard
// profile and the premium offering for consumer-a alone.
func TestPublisherGivesEachConsumerOnlyWhatItsAssignmentsGrant(t *testing.T) {
	provider := providerCatalog(t,
		entitled("default", "standard", []string{"small"}),
		assigned("extra", "standard", consumerA.RouteName, []string{"large", "small"}),
		assigned("premium-a", "premium", consumerA.RouteName, nil),
	)
	a, b := consumerCatalog(t), consumerCatalog(t)
	publishFor(t, provider, a, consumerA)
	publishFor(t, provider, b, consumerB)

	gotA, gotB := catalogOf(t, a), catalogOf(t, b)
	if want := map[string][]string{"standard": {"large", "small"}, "premium": {"gpu"}}; !reflect.DeepEqual(gotA.classes, want) || !reflect.DeepEqual(gotA.profiles, []string{"gpu", "large", "small"}) {
		t.Fatalf("consumer-a catalog = %+v", gotA)
	}
	if want := map[string][]string{"standard": {"small"}}; !reflect.DeepEqual(gotB.classes, want) || !reflect.DeepEqual(gotB.profiles, []string{"small"}) {
		t.Fatalf("consumer-b catalog = %+v", gotB)
	}
	// Selected grants never allow custom profiles; AllSupported of an
	// offering that does not permit them does not either.
	if gotA.custom["standard"] || gotA.custom["premium"] || gotB.custom["standard"] {
		t.Fatalf("custom profiles granted: %+v %+v", gotA.custom, gotB.custom)
	}

	var class fleetv1.MachineClass
	if err := a.Get(context.Background(), client.ObjectKey{Name: "standard"}, &class); err != nil {
		t.Fatal(err)
	}
	want := fleetv1.ClassSource{PublisherRef: tenancy.Project(catalogProvider.RouteName), MachineOfferingRef: fleetv1.LocalReference{Name: "standard"}}
	if class.Spec.Source != want || !sourceResolved(&class) || class.Annotations[publicationSourceUIDAnnotation] != "offering-standard" || !class.Status.ResolvedClass.Access.PowerControl {
		t.Fatalf("published class = %#v", class)
	}
	var profile fleetv1.MachineProfile
	if err := a.Get(context.Background(), client.ObjectKey{Name: "large"}, &profile); err != nil {
		t.Fatal(err)
	}
	if !ownedCopy(&profile, catalogProvider, sourceProfile("large", 32)) || profile.Spec.CPU.Cores != 32 || !profilePublished(&profile) {
		t.Fatalf("published profile = %#v", profile)
	}
	before := catalogOf(t, a)
	publishFor(t, provider, a, consumerA)
	if !reflect.DeepEqual(before, catalogOf(t, a)) {
		t.Fatal("a second reconcile changed the catalog")
	}
}

// AllSupported follows the offering, custom profiles included; Selected for
// the same offering lists only its profiles and never permits custom ones.
func TestPublisherSelectedVersusAllSupported(t *testing.T) {
	provider := providerCatalog(t, assigned("all", "standard", consumerA.RouteName, nil), assigned("one", "standard", consumerB.RouteName, []string{"large"}))
	a, b := consumerCatalog(t), consumerCatalog(t)
	publishFor(t, provider, a, consumerA)
	publishFor(t, provider, b, consumerB)
	gotA, gotB := catalogOf(t, a), catalogOf(t, b)
	if !reflect.DeepEqual(gotA.classes["standard"], []string{"large", "small"}) || !gotA.custom["standard"] {
		t.Fatalf("AllSupported catalog = %+v", gotA)
	}
	if !reflect.DeepEqual(gotB.classes["standard"], []string{"large"}) || gotB.custom["standard"] || !reflect.DeepEqual(gotB.profiles, []string{"large"}) {
		t.Fatalf("Selected catalog = %+v", gotB)
	}
}

// Suspending or deleting an assignment removes the copies no remaining grant
// needs, and only the publisher's own copies.
func TestPublisherRemovesCopiesWhenAGrantIsSuspendedOrDeleted(t *testing.T) {
	provider := providerCatalog(t,
		entitled("default", "standard", []string{"small"}),
		assigned("extra", "standard", consumerA.RouteName, []string{"large"}),
		assigned("premium-a", "premium", consumerA.RouteName, nil),
	)
	own := &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "my-custom", UID: "custom-uid"}, Spec: sourceProfile("x", 4).Spec}
	a := consumerCatalog(t, own)
	publishFor(t, provider, a, consumerA)

	setState(t, provider, "extra", providerv1.AssignmentSuspended)
	publishFor(t, provider, a, consumerA)
	if got := catalogOf(t, a); !reflect.DeepEqual(got.classes, map[string][]string{"standard": {"small"}, "premium": {"gpu"}}) || !reflect.DeepEqual(got.profiles, []string{"gpu", "my-custom", "small"}) {
		t.Fatalf("after suspension = %+v", got)
	}
	if err := provider.Delete(context.Background(), &providerv1.MachineOfferingAssignment{ObjectMeta: metav1.ObjectMeta{Name: "premium-a"}}); err != nil {
		t.Fatal(err)
	}
	publishFor(t, provider, a, consumerA)
	if got := catalogOf(t, a); !reflect.DeepEqual(got.classes, map[string][]string{"standard": {"small"}}) || !reflect.DeepEqual(got.profiles, []string{"my-custom", "small"}) {
		t.Fatalf("after deletion = %+v", got)
	}
	setState(t, provider, "default", providerv1.AssignmentSuspended)
	publishFor(t, provider, a, consumerA)
	if got := catalogOf(t, a); len(got.classes) != 0 || !reflect.DeepEqual(got.profiles, []string{"my-custom"}) {
		t.Fatalf("after every grant is gone = %+v", got)
	}
}

// A customer-owned object holding a published name is never adopted,
// overwritten or deleted. The class does not list a profile it holds, and a
// class name it holds is not published.
func TestPublisherDoesNotAdoptConflictingConsumerObjects(t *testing.T) {
	provider := providerCatalog(t, assigned("all", "standard", consumerA.RouteName, nil), assigned("premium-a", "premium", consumerA.RouteName, nil))
	profile := &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "small", UID: "customer-small"}, Spec: sourceProfile("small", 8).Spec}
	class := &fleetv1.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: "premium", UID: "customer-premium"}, Spec: fleetv1.MachineClassSpec{Source: fleetv1.ClassSource{PublisherRef: tenancy.Project("elsewhere"), MachineOfferingRef: fleetv1.LocalReference{Name: "premium"}}}}
	a := consumerCatalog(t, profile, class)
	publishFor(t, provider, a, consumerA)
	publishFor(t, provider, a, consumerA)

	var gotProfile fleetv1.MachineProfile
	if err := a.Get(context.Background(), client.ObjectKey{Name: "small"}, &gotProfile); err != nil || gotProfile.UID != profile.UID || claimsPublication(&gotProfile) {
		t.Fatalf("customer profile = %#v, %v", gotProfile, err)
	}
	var gotClass fleetv1.MachineClass
	if err := a.Get(context.Background(), client.ObjectKey{Name: "premium"}, &gotClass); err != nil || gotClass.UID != class.UID || claimsPublication(&gotClass) || gotClass.Status.ResolvedClass != nil {
		t.Fatalf("customer class = %#v, %v", gotClass, err)
	}
	got := catalogOf(t, a)
	if !reflect.DeepEqual(got.classes["standard"], []string{"large"}) || !got.custom["standard"] {
		t.Fatalf("standard lists a profile a customer object holds: %+v", got)
	}
	// Removing every grant still leaves the customer's objects alone.
	for _, name := range []string{"all", "premium-a"} {
		setState(t, provider, name, providerv1.AssignmentSuspended)
	}
	publishFor(t, provider, a, consumerA)
	for _, object := range []client.Object{&fleetv1.MachineProfile{}, &fleetv1.MachineClass{}} {
		name := "small"
		if _, ok := object.(*fleetv1.MachineClass); ok {
			name = "premium"
		}
		if err := a.Get(context.Background(), client.ObjectKey{Name: name}, object); apierrors.IsNotFound(err) {
			t.Fatalf("customer %T %s was deleted", object, name)
		}
	}
}

// The provider project is never a publication consumer.
func TestPublisherNeverPublishesIntoTheProvider(t *testing.T) {
	provider := providerCatalog(t, entitled("default", "standard", nil))
	for _, project := range []controller.ProjectIdentity{catalogProvider, {AuthorityID: "staging", RouteName: catalogProvider.RouteName, UID: "other-uid"}} {
		err := (&Publisher{Consumer: provider, Provider: provider, ProviderProject: catalogProvider, Project: project}).Reconcile(context.Background())
		if err == nil {
			t.Fatalf("publisher accepted the provider project %+v as a consumer", project)
		}
	}
	var classes fleetv1.MachineClassList
	if err := provider.List(context.Background(), &classes); err != nil || len(classes.Items) != 0 {
		t.Fatalf("classes in the provider = %d, %v", len(classes.Items), err)
	}
}
