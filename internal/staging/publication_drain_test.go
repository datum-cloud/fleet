package staging

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/multiclustertest"
	"go.datum.net/fleet/internal/projectdiscovery"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
)

func TestProjectDepartureWaitsForAPublicationInFlight(t *testing.T) {
	const authority = "staging"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	scheme := stagingScheme(t)

	started, release := make(chan struct{}), make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var departed bool
	var mu sync.Mutex
	var writesAfterDeparture int
	hold := func(object client.Object) {
		switch object.(type) {
		case *fleetv1.MachineClass, *fleetv1.MachineProfile:
			startOnce.Do(func() { close(started) })
			<-release
			mu.Lock()
			if departed {
				writesAfterDeparture++
			}
			mu.Unlock()
		}
	}
	consumer := multiclustertest.NewProject(t, "consumer-a", multiclustertest.ProjectOptions{
		Scheme:             scheme,
		Objects:            []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "consumer-a-ns"}}},
		StatusSubresources: []client.Object{&fleetv1.MachineClass{}, &fleetv1.MachineProfile{}},
		Funcs: interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			hold(object)
			return c.Create(ctx, object, opts...)
		}},
	})
	offered := exampleOffering()
	offered.UID, offered.Generation = "offering-uid", 1
	assignment := entitled("everyone", className, []string{profileName})
	assignment.UID, assignment.Generation = "assignment-uid", 1
	source := &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: profileName, UID: "source-profile-uid", Generation: 1}, Spec: fleetv1.MachineProfileSpec{CPU: fleetv1.CPURequirement{Architecture: "amd64", Cores: 24}, Memory: fleetv1.MemoryRequirement{Capacity: "128Gi"}}}
	provider := multiclustertest.NewProject(t, "provider-example", multiclustertest.ProjectOptions{
		Scheme:             scheme,
		Objects:            []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "provider-ns"}}, offered, assignment, source},
		StatusSubresources: []client.Object{&fleetv1.MachineProfile{}, &providerv1.MachineOfferingAssignment{}},
	})
	root := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: "provider-example", UID: "00000000-0000-4000-8000-000000000021"}},
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: "consumer-a", UID: "00000000-0000-4000-8000-000000000022"}},
	).Build()
	verifierFor := func(expected controller.ProjectIdentity) manager.ProjectVerifier {
		return manager.ProjectVerifierFunc(func(ctx context.Context, project controller.ProjectIdentity) error {
			if current, err := manager.ResolveProjectIdentity(ctx, root, authority, expected.RouteName); err != nil || current != expected || project != expected {
				return manager.ErrProjectIdentityUnavailable
			}
			return nil
		})
	}
	providerIdentity, err := manager.ResolveProjectIdentity(ctx, root, authority, "provider-example")
	if err != nil {
		t.Fatal(err)
	}
	discovery := multiclustertest.NewProvider()
	projects := manager.NewProjects(func(ctx context.Context, name multicluster.ClusterName) (controller.ProjectIdentity, error) {
		return manager.ResolveProjectIdentity(ctx, root, authority, string(name))
	}, verifierFor)
	mgr, _, err := projectdiscovery.NewManager(&rest.Config{Host: "https://host.example.test"}, discovery, ctrlmanager.Options{
		Scheme: scheme, Cache: manager.ProjectCacheOptions(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	}, projects.Aware)
	if err != nil {
		t.Fatal(err)
	}
	providerCluster := provider.NewCluster()
	if err := SetupPublisher(mgr, projects, providerCluster, PublisherOptions{ProviderProject: providerIdentity, ProviderVerifier: verifierFor(providerIdentity)}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.GetLocalManager().Add(providerCluster); err != nil {
		t.Fatal(err)
	}
	if err := manager.Setup(ctx, mgr, projects, manager.SetupOptions{HandlersFor: manager.DefaultHandlers}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		unblock()
		cancel()
		<-done
	})

	discovery.Engage(t, ctx, consumer)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the publication never reached the consumer")
	}
	runtime := projects.Get("consumer-a")
	if runtime == nil {
		t.Fatal("the consumer is not engaged")
	}

	discovery.Disengage("consumer-a")
	multiclustertest.Consistently(t, "the project stays engaged while its publication is in flight", func() bool {
		return projects.Get("consumer-a") == runtime
	})

	unblock()
	multiclustertest.Eventually(t, "the project departs once its publication finishes", func() bool {
		return projects.Get("consumer-a") == nil
	})
	mu.Lock()
	departed = true
	mu.Unlock()
	multiclustertest.Consistently(t, "nothing is written into the consumer after it departs", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return writesAfterDeparture == 0
	})
}
