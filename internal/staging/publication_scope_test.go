package staging

import (
	"context"
	"errors"
	"sort"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	"go.datum.net/fleet/internal/allocation"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
)

type lookup map[multicluster.ClusterName]*manager.ProjectRuntime

func (l lookup) Get(name multicluster.ClusterName) *manager.ProjectRuntime { return l[name] }

func (l lookup) List() []*manager.ProjectRuntime {
	names := make([]string, 0, len(l))
	for name := range l {
		names = append(names, string(name))
	}
	sort.Strings(names)
	out := make([]*manager.ProjectRuntime, 0, len(l))
	for _, name := range names {
		out = append(out, l[multicluster.ClusterName(name)])
	}
	return out
}

// accept verifies exactly the expected project lifetime.
func accept(expected controller.ProjectIdentity) manager.ProjectVerifier {
	return manager.ProjectVerifierFunc(func(_ context.Context, project controller.ProjectIdentity) error {
		if project != expected {
			return manager.ErrProjectIdentityUnavailable
		}
		return nil
	})
}

func engaged(t *testing.T, project controller.ProjectIdentity, objects ...client.Object) (*manager.ProjectRuntime, client.Client) {
	t.Helper()
	c := consumerCatalog(t, objects...)
	return &manager.ProjectRuntime{Binding: manager.ProjectBinding{ClusterName: multicluster.ClusterName(project.RouteName), Project: project, Client: c}, Verifier: accept(project)}, c
}

func published(t *testing.T, c client.Client) int {
	t.Helper()
	view := catalogOf(t, c)
	return len(view.classes) + len(view.profiles)
}

func request(cluster string) mcreconcile.Request {
	return catalogRequestFor(multicluster.ClusterName(cluster))
}

func clusters(requests []mcreconcile.Request) []string {
	var out []string
	for _, r := range requests {
		out = append(out, string(r.ClusterName))
	}
	sort.Strings(out)
	return out
}

// Catalog events in an engaged consumer request that consumer's catalog;
// the provider project's own events request nothing.
func TestConsumerEventsRequestOnlyTheirOwnCatalog(t *testing.T) {
	named := func(object client.Object, name string) client.Object { object.SetName(name); return object }
	cases := []struct {
		name    string
		cluster string
		object  client.Object
		want    []string
	}{
		{"class", "consumer-a", named(&fleetv1.MachineClass{}, "standard"), []string{"consumer-a"}},
		{"profile", "consumer-b", named(&fleetv1.MachineProfile{}, "small"), []string{"consumer-b"}},
		{"namespace replay on engagement", "consumer-b", named(&corev1.Namespace{}, "default"), []string{"consumer-b"}},
		{"the provider's own class", catalogProvider.RouteName, named(&fleetv1.MachineClass{}, "standard"), nil},
		{"unrelated kind", "consumer-a", named(&fleetv1.Machine{}, "standard"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clusters(consumerPublicationRequests(catalogProvider, multicluster.ClusterName(tc.cluster), tc.object)); !equalStrings(got, tc.want) {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
		})
	}
}

// Provider events request every engaged consumer's catalog, a projectRef
// assignment only its project's, and never the provider's.
func TestProviderEventsRequestEveryEngagedConsumerButTheProvider(t *testing.T) {
	a, _ := engaged(t, consumerA)
	b, _ := engaged(t, consumerB)
	p, _ := engaged(t, catalogProvider)
	projects := lookup{"consumer-a": a, "consumer-b": b, multicluster.ClusterName(catalogProvider.RouteName): p}
	for _, tc := range []struct {
		name   string
		object client.Object
		want   []string
	}{
		{"offering", catalogOffering("standard", false), []string{"consumer-a", "consumer-b"}},
		{"profile", sourceProfile("small", 8), []string{"consumer-a", "consumer-b"}},
		{"entitled assignment", entitled("default", "standard", nil), []string{"consumer-a", "consumer-b"}},
		{"project assignment", assigned("extra", "standard", "consumer-b", nil), []string{"consumer-b"}},
		{"assignment for the provider", assigned("self", "standard", catalogProvider.RouteName, nil), nil},
		{"unrelated kind", &fleetv1.MachineCapacity{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := clusters(providerPublicationRequests(projects, catalogProvider, tc.object)); !equalStrings(got, tc.want) {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
		})
	}
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// A consumer that engages after its assignment exists gets its catalog on
// engagement: until then its request waits, and nothing is written.
func TestAConsumerEngagingAfterItsAssignmentGetsItsCatalog(t *testing.T) {
	provider := providerCatalog(t, assigned("late", "standard", consumerB.RouteName, []string{"small"}))
	publisher := EngagedPublisher{Projects: lookup{}, Provider: provider, Options: PublisherOptions{ProviderProject: catalogProvider}}
	if _, err := publisher.Reconcile(context.Background(), request("consumer-b")); err != nil {
		t.Fatalf("an unengaged consumer waits for engagement: %v", err)
	}
	b, bClient := engaged(t, consumerB, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	publisher.Projects = lookup{"consumer-b": b}
	// Engagement replays the project's Namespaces, which request its catalog.
	for _, r := range consumerPublicationRequests(catalogProvider, "consumer-b", &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}) {
		if _, err := publisher.Reconcile(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	if got := catalogOf(t, bClient); len(got.classes["standard"]) != 1 || got.classes["standard"][0] != "small" {
		t.Fatalf("late consumer catalog = %+v", got)
	}
}

// A request for another engaged project publishes only there, the provider
// project is never written, and a replaced project lifetime is refused.
func TestEngagedPublisherScopesWritesToTheVerifiedProject(t *testing.T) {
	provider := providerCatalog(t, entitled("default", "standard", nil))
	a, aClient := engaged(t, consumerA)
	p, pClient := engaged(t, catalogProvider)
	replaced, replacedClient := engaged(t, consumerB)
	replaced.Verifier = accept(controller.ProjectIdentity{AuthorityID: "staging", RouteName: consumerB.RouteName, UID: "replacement-uid"})
	publisher := EngagedPublisher{Projects: lookup{"consumer-a": a, multicluster.ClusterName(catalogProvider.RouteName): p, "consumer-b": replaced}, Provider: provider, Options: PublisherOptions{ProviderProject: catalogProvider}}

	if _, err := publisher.Reconcile(context.Background(), request(catalogProvider.RouteName)); err != nil || published(t, pClient) != 0 {
		t.Fatalf("the provider project was published into: %v", err)
	}
	if _, err := publisher.Reconcile(context.Background(), request("consumer-a")); err != nil || published(t, aClient) == 0 || published(t, pClient) != 0 {
		t.Fatalf("publication did not land only in consumer-a: %v", err)
	}
	if _, err := publisher.Reconcile(context.Background(), request("consumer-b")); !errors.Is(err, manager.ErrProjectIdentityUnavailable) || published(t, replacedClient) != 0 {
		t.Fatalf("a replaced consumer lifetime was written: %v", err)
	}
	if _, err := publisher.Reconcile(context.Background(), mcreconcile.Request{ClusterName: "consumer-a", Request: reconcile.Request{}}); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogPublicationStopsWhenProviderLifetimeChanges(t *testing.T) {
	consumer, local := engaged(t, consumerA)
	current := catalogProvider
	options := PublisherOptions{ProviderProject: catalogProvider, ProviderVerifier: manager.ProjectVerifierFunc(func(ctx context.Context, expected controller.ProjectIdentity) error {
		return accept(current).VerifyProject(ctx, expected)
	})}
	publish := verifiedPublication(options, EngagedPublisher{Projects: lookup{"consumer-a": consumer}, Provider: providerCatalog(t, entitled("default", "standard", nil)), Options: options})
	current.UID = "replacement-uid"
	if _, err := publish.Reconcile(context.Background(), request("consumer-a")); !errors.Is(err, manager.ErrProjectIdentityUnavailable) || published(t, local) != 0 {
		t.Fatalf("published from a replaced provider: %v", err)
	}
}

// The staging handler serves every engaged consumer under its own identity
// and client, and never the provider project.
func TestConsumerHandlersServeEveryConsumerButTheProvider(t *testing.T) {
	isStaging := func(h manager.Handlers) (Handler, bool) { handler, ok := h.Machine.(Handler); return handler, ok }
	c := consumerCatalog(t)
	template := Handler{Allocator: &allocation.Allocator{Provider: c, Namespace: providerNamespace}, Provider: c, ProviderProject: catalogProvider}
	factory := ConsumerHandlers(manager.DefaultHandlers, template)
	for _, project := range []controller.ProjectIdentity{consumerA, consumerB} {
		own := consumerCatalog(t)
		handlers, err := factory(manager.ProjectBinding{ClusterName: multicluster.ClusterName(project.RouteName), Project: project, Client: own})
		handler, ok := isStaging(handlers)
		if err != nil || !ok || handler.Project != project || handler.Public != own {
			t.Fatalf("%s handlers = %#v, %v", project.RouteName, handlers.Machine, err)
		}
	}
	for _, project := range []controller.ProjectIdentity{catalogProvider, {AuthorityID: "staging", RouteName: "renamed", UID: catalogProvider.UID}} {
		handlers, err := factory(manager.ProjectBinding{ClusterName: multicluster.ClusterName(project.RouteName), Project: project, Client: c})
		if _, ok := isStaging(handlers); err != nil || ok {
			t.Fatalf("the provider project got the staging handler: %#v, %v", handlers.Machine, err)
		}
	}
	if _, err := ConsumerHandlers(manager.DefaultHandlers, Handler{})(manager.ProjectBinding{ClusterName: "consumer-a", Project: consumerA, Client: c}); !errors.Is(err, manager.ErrEventWiringUnavailable) {
		t.Fatalf("missing provider wiring err = %v", err)
	}
}
