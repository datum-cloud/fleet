package staging

import (
	"context"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/multiclustertest"
	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/tenancy"
	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
)

func stagingScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, fleetv1.AddToScheme, inventory.AddToScheme, providerv1.AddToScheme, networkingv1.AddToScheme, locationsv1alpha1.AddToScheme, quotav1alpha1.AddToScheme, resourcemanagerv1alpha1.AddToScheme, servicesv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func indexes(t *testing.T, register func(context.Context, client.FieldIndexer) error) []multiclustertest.Index {
	t.Helper()
	collector := &multiclustertest.IndexCollector{}
	if err := register(context.Background(), collector); err != nil {
		t.Fatal(err)
	}
	return collector.Indexes
}

func stagingProject(t *testing.T, name string, objects ...client.Object) *multiclustertest.Project {
	t.Helper()
	return multiclustertest.NewProject(t, name, multiclustertest.ProjectOptions{
		Scheme:             stagingScheme(t),
		Objects:            objects,
		StatusSubresources: []client.Object{&fleetv1.Machine{}, &fleetv1.Installation{}, &fleetv1.MachineClass{}, &fleetv1.MachineProfile{}, &fleetv1.MachineCapacity{}},
		Indexes:            indexes(t, manager.RegisterProjectIndexes),
	})
}

// TestStagingServesEveryEngagedConsumerButTheProvider runs synthetic
// cross-project staging through the multi-project manager: discovery engages
// two consumer projects and the provider project, each with an identically
// named Machine. The publisher writes each consumer's catalog from the
// provider's assignment, each consumer's Machine is allocated on custody
// under its own identity, and the provider project gets requested-hardware
// resolution and nothing else.
func TestStagingServesEveryEngagedConsumerButTheProvider(t *testing.T) {
	testStagingCatalog(t, true)
}

func TestPhysicalCatalogPublishesWithoutCustomerAdmission(t *testing.T) {
	testStagingCatalog(t, false)
}

func testStagingCatalog(t *testing.T, synthetic bool) {
	// Custody and allocations live on a real API server; the provider
	// project's fake cluster carries the offering, the assignment, the
	// source profile, and a capacity whose events the provider watch sees.
	var runtime *stack
	first, second := "physical-example", ""
	if synthetic {
		runtime = startStack(t)
		first, second = runtime.server(1).Name, runtime.server(2).Name
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	scheme := stagingScheme(t)
	const authority = "staging"
	sourceProfile := &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: profileName, UID: "source-profile-uid", Generation: 1}, Spec: fleetv1.MachineProfileSpec{CPU: fleetv1.CPURequirement{Architecture: "amd64", Cores: 24}, Memory: fleetv1.MemoryRequirement{Capacity: "128Gi"}}}
	offered := exampleOffering()
	offered.UID, offered.Generation = "offering-uid", 1
	assignment := entitled("everyone", className, []string{profileName})
	assignment.UID, assignment.Generation = "assignment-uid", 1
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: providerNamespace, Name: "capacity-" + first, UID: "capacity-uid", Labels: map[string]string{"pool": "example"}}, Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: first}, DeviceRef: &fleetv1.LocalReference{Name: first}, LocationRef: &fleetv1.LocalReference{Name: locationName}, AllocationPolicy: "Enabled", CleaningPolicyRef: fleetv1.LocalReference{Name: "example-cleaning"}, ReclaimPolicy: "Retain"}}
	claim := func(n int) *fleetv1.Machine {
		return &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "m", UID: types.UID(uid(900 + n)), Generation: 1}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profileName}, LocationRef: fleetv1.LocalReference{Name: locationName}}}
	}
	// The provider project is also an Active metal consumer with its own
	// Machine of the same name; it must engage with requested hardware only.
	var capacityStatusWrites atomic.Int64
	countCapacity := func(object client.Object) {
		if _, ok := object.(*fleetv1.MachineCapacity); ok {
			capacityStatusWrites.Add(1)
		}
	}
	provider := multiclustertest.NewProject(t, "provider-example", multiclustertest.ProjectOptions{
		Scheme:             stagingScheme(t),
		Objects:            []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "provider-ns"}}, offered, assignment, sourceProfile, capacity, claim(0)},
		StatusSubresources: []client.Object{&fleetv1.Machine{}, &fleetv1.Installation{}, &fleetv1.MachineClass{}, &fleetv1.MachineProfile{}, &fleetv1.MachineCapacity{}, &providerv1.MachineOfferingAssignment{}},
		Indexes:            indexes(t, manager.RegisterProjectIndexes),
		Funcs: interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
				countCapacity(o)
				return c.SubResource(sub).Update(ctx, o, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				countCapacity(o)
				return c.SubResource(sub).Patch(ctx, o, p, opts...)
			},
		},
	})
	consumerA := stagingProject(t, "consumer-a", &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "consumer-a-ns"}}, claim(1))
	consumerB := stagingProject(t, "consumer-b", &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "consumer-b-ns"}}, claim(2))
	root := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: "provider-example", UID: "00000000-0000-4000-8000-000000000021"}},
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: "consumer-a", UID: "00000000-0000-4000-8000-000000000022"}},
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: "consumer-b", UID: "00000000-0000-4000-8000-000000000023"}},
	).Build()
	identity := func(name string) controller.ProjectIdentity {
		project, err := manager.ResolveProjectIdentity(ctx, root, authority, name)
		if err != nil {
			t.Fatal(err)
		}
		return project
	}
	verifierFor := func(expected controller.ProjectIdentity) manager.ProjectVerifier {
		return manager.ProjectVerifierFunc(func(ctx context.Context, project controller.ProjectIdentity) error {
			if current, err := manager.ResolveProjectIdentity(ctx, root, authority, expected.RouteName); err != nil || current != expected || project != expected {
				return manager.ErrProjectIdentityUnavailable
			}
			return nil
		})
	}
	providerIdentity := identity("provider-example")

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
	options := manager.SetupOptions{HandlersFor: manager.DefaultHandlers}
	if synthetic {
		template := Handler{Allocator: runtime.allocator, Provider: providerCluster.GetClient(), ProviderProject: providerIdentity, Now: time.Now}
		options.HandlersFor = ConsumerHandlers(manager.DefaultHandlers, template)
		options.ProviderProject, options.ProviderCluster, options.ProviderVerifier = providerIdentity, providerCluster, verifierFor(providerIdentity)
	} else if err := mgr.GetLocalManager().Add(providerCluster); err != nil {
		t.Fatal(err)
	}
	if err := manager.Setup(ctx, mgr, projects, options); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	discovery.Engage(t, ctx, consumerA)
	discovery.Engage(t, ctx, provider)
	discovery.Engage(t, ctx, consumerB)

	get := func(p *multiclustertest.Project) *fleetv1.Machine {
		var m fleetv1.Machine
		if err := p.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "m"}, &m); err != nil {
			t.Fatal(err)
		}
		return &m
	}
	for _, consumer := range []*multiclustertest.Project{consumerA, consumerB} {
		if synthetic {
			multiclustertest.Eventually(t, string(consumer.Name)+"'s Machine is allocated", func() bool { return get(consumer).Status.Phase == "Ready" })
		} else {
			multiclustertest.Eventually(t, "requested hardware resolves from published profile", func() bool { return get(consumer).Status.RequestedHardware != nil })
		}
		if hw := get(consumer).Status.RequestedHardware; hw == nil || hw.CPU.Cores != 24 {
			t.Fatalf("%s requested hardware = %#v", consumer.Name, hw)
		}
	}
	multiclustertest.Eventually(t, "the assignment reports both consumers published", func() bool {
		var current providerv1.MachineOfferingAssignment
		if err := provider.Client.Get(ctx, client.ObjectKey{Name: assignment.Name}, &current); err != nil || current.Status.Delivery == nil {
			return false
		}
		published := apiMeta.FindStatusCondition(current.Status.Conditions, providerv1.ConditionPublished)
		return current.Status.Delivery.EligibleProjects == 2 && current.Status.Delivery.PublishedProjects == 2 && published != nil && published.Status == metav1.ConditionTrue
	})
	multiclustertest.Eventually(t, "the provider project resolves requested hardware", func() bool {
		hw := get(provider).Status.RequestedHardware
		return hw != nil && hw.CPU.Cores == 24
	})
	// The provider project gets no catalog and no lifecycle; only the
	// capacity projector writes capacity status, never the handler.
	multiclustertest.Consistently(t, "the provider project gets nothing but requested hardware", func() bool {
		m := get(provider)
		var classes fleetv1.MachineClassList
		if err := provider.Client.List(ctx, &classes); err != nil {
			return false
		}
		for _, consumer := range []*multiclustertest.Project{consumerA, consumerB} {
			claim := get(consumer)
			if synthetic && claim.Status.Phase != "Ready" || !synthetic && (claim.Status.Phase != "" || claim.Status.Power != nil || len(claim.Finalizers) != 0 || len(claim.Status.Conditions) != 1) {
				return false
			}
		}
		return m.Status.Phase == "" && len(m.Finalizers) == 0 && len(m.Status.Conditions) == 1 && len(classes.Items) == 0 && capacityStatusWrites.Load() == 0
	})
	if !synthetic {
		followsTheReservedServer(t, ctx, provider, consumerA, identity("consumer-a"))
		return
	}
	// Each consumer's Machine holds one provider server, under its own
	// project identity, and the power projector reports for each.
	var allocations fleetv1.MachineAllocationList
	if err := runtime.admin.List(ctx, &allocations, client.InNamespace(providerNamespace)); err != nil {
		t.Fatal(err)
	}
	holders := map[string]string{}
	for _, record := range allocations.Items {
		holders[record.Labels[fleetv1.LabelConsumerUID]] = record.Spec.DeviceRef.Name
		if record.Spec.Accepted.MachineOfferingRef.Name != className || record.Spec.Accepted.MachineOfferingRef.Generation != 1 || record.Spec.Accepted.MachineOfferingRef.Digest == "" {
			t.Fatalf("accepted offering = %+v", record.Spec.Accepted.MachineOfferingRef)
		}
	}
	devices := []string{holders[string(identity("consumer-a").UID)], holders[string(identity("consumer-b").UID)]}
	sort.Strings(devices)
	if len(allocations.Items) != 2 || devices[0] != first || devices[1] != second {
		t.Fatalf("allocations by consumer = %v, want one server each", holders)
	}
	for _, consumer := range []*multiclustertest.Project{consumerA, consumerB} {
		multiclustertest.Eventually(t, string(consumer.Name)+"'s power is projected from custody", func() bool { return get(consumer).Status.Power != nil })
	}
	if get(provider).Status.Power != nil {
		t.Fatal("power was projected for the provider project")
	}
}

// followsTheReservedServer reserves a server for the consumer and checks,
// through the manager's own watches, that its reserved-only class is
// withdrawn when the server is taken off sale, returns with it, stays while
// a Machine holds the server, and goes once that Machine's allocation is
// Released.
func followsTheReservedServer(t *testing.T, ctx context.Context, provider, consumer *multiclustertest.Project, project controller.ProjectIdentity) {
	t.Helper()
	offered := exampleOffering()
	offered.Name, offered.UID, offered.Generation, offered.Spec.Capacity.ReservedOnly = dedicatedClass, "dedicated-uid", 1, true
	reference := tenancy.Project(string(consumer.Name))
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: providerNamespace, Name: "capacity-reserved", Labels: map[string]string{"pool": "example"}},
		Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: "reserved"}, DeviceRef: &fleetv1.LocalReference{Name: "reserved"}, AllocationPolicy: "Enabled", ReservedFor: &reference}}
	for _, object := range []client.Object{offered, capacity} {
		if err := provider.Client.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	listed := func() bool {
		return consumer.Client.Get(ctx, client.ObjectKey{Name: dedicatedClass}, &fleetv1.MachineClass{}) == nil
	}
	sell := func(policy string) {
		t.Helper()
		capacity.Spec.AllocationPolicy = policy
		if err := provider.Client.Update(ctx, capacity); err != nil {
			t.Fatal(err)
		}
	}
	multiclustertest.Eventually(t, "the reservation publishes the class", listed)
	sell("Disabled")
	multiclustertest.Eventually(t, "taking the server off sale withdraws the class", func() bool { return !listed() })
	sell("Enabled")
	multiclustertest.Eventually(t, "putting it back on sale publishes the class", listed)

	held := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: providerNamespace, Name: "allocation-reserved", Labels: map[string]string{fleetv1.LabelConsumerUID: string(project.UID)}}, Spec: fleetv1.MachineAllocationSpec{
		ConsumerRef: reference, MachineCapacityRef: fleetv1.NamespacedReference{Namespace: providerNamespace, Name: capacity.Name}, ReservedOnly: true,
		Accepted: fleetv1.AcceptedContract{MachineOfferingRef: fleetv1.ContentReference{Name: dedicatedClass}},
	}, Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive}}
	sell("Disabled")
	multiclustertest.Eventually(t, "the class is withdrawn again", func() bool { return !listed() })
	if err := provider.Client.Create(ctx, held); err != nil {
		t.Fatal(err)
	}
	multiclustertest.Eventually(t, "a Machine on the server keeps the class", listed)
	held.Status.Phase = fleetv1.AllocationReleased
	if err := provider.Client.Update(ctx, held); err != nil {
		t.Fatal(err)
	}
	multiclustertest.Eventually(t, "the class goes once the Machine is released", func() bool { return !listed() })
}

// TestOfferingStatusFollowsTheMachineThatHoldsItsServer runs the offering
// status reconciler alone, with no publisher that could wake it. An offering
// whose only reserved server is off sale lists no project. An allocation made
// through it lists its project, and the allocation's Release drops it.
func TestOfferingStatusFollowsTheMachineThatHoldsItsServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	scheme := stagingScheme(t)
	verify := manager.ProjectVerifierFunc(func(context.Context, controller.ProjectIdentity) error { return nil })
	projects := manager.NewProjects(func(_ context.Context, name multicluster.ClusterName) (controller.ProjectIdentity, error) {
		return controller.ProjectIdentity{AuthorityID: consumerA.AuthorityID, RouteName: string(name), UID: types.UID(string(name) + "-uid")}, nil
	}, func(controller.ProjectIdentity) manager.ProjectVerifier { return verify })
	discovery := multiclustertest.NewProvider()
	mgr, _, err := projectdiscovery.NewManager(&rest.Config{Host: "https://host.example.test"}, discovery, ctrlmanager.Options{
		Scheme: scheme, Cache: manager.ProjectCacheOptions(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	}, projects.Aware)
	if err != nil {
		t.Fatal(err)
	}
	dedicated := catalogOffering("dedicated", false, "small")
	dedicated.Spec.Capacity.ReservedOnly = true
	dedicated.Spec.Capacity.MachineCapacities.Selector = metav1.LabelSelector{MatchLabels: map[string]string{"pool": "dedicated"}}
	capacity := poolCapacity("capacity-1", "dedicated", consumerA.RouteName)
	provider := multiclustertest.NewProject(t, catalogProvider.RouteName, multiclustertest.ProjectOptions{
		Scheme: scheme, Objects: []client.Object{dedicated, sourceProfile("small", 8), capacity},
		StatusSubresources: []client.Object{&providerv1.MachineOffering{}},
	})
	consumer := stagingProject(t, consumerA.RouteName, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "consumer-a-ns"}})
	providerCluster := provider.NewCluster()
	if err := setupOfferingStatus(mgr, projects, providerCluster, PublisherOptions{ProviderProject: catalogProvider, ProviderVerifier: verify}); err != nil {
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
		cancel()
		<-done
	})
	discovery.Engage(t, ctx, consumer)
	listed := func(want ...string) func() bool {
		return func() bool {
			current := &providerv1.MachineOffering{}
			if err := provider.Client.Get(ctx, client.ObjectKey{Name: "dedicated"}, current); err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, grant := range current.Status.Reservations {
				names = append(names, grant.Project)
			}
			return equalStrings(names, want)
		}
	}
	multiclustertest.Eventually(t, "the reservation lists its project", listed(consumerA.RouteName))
	capacity.Spec.AllocationPolicy = "Disabled"
	if err := provider.Client.Update(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	multiclustertest.Eventually(t, "the server off sale lists nobody", listed())

	held := dedicatedHold("allocation-1", consumerA)
	if err := provider.Client.Create(ctx, held); err != nil {
		t.Fatal(err)
	}
	multiclustertest.Eventually(t, "the Machine's allocation lists its project", listed(consumerA.RouteName))
	held.Status.Phase = fleetv1.AllocationReleased
	if err := provider.Client.Update(ctx, held); err != nil {
		t.Fatal(err)
	}
	multiclustertest.Eventually(t, "the Released allocation lists nobody", listed())
}
