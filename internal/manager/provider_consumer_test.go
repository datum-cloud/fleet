package manager

import (
	"context"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/multiclustertest"
	"go.datum.net/fleet/internal/projectdiscovery"
)

// providerProject is a provider project that is also an Active metal
// consumer, with its own Machine and one MachineCapacity.
func providerProject(t *testing.T, capacityStatusWrites *atomic.Int64) *multiclustertest.Project {
	t.Helper()
	countCapacity := func(object client.Object) {
		if _, ok := object.(*fleetv1.MachineCapacity); ok {
			capacityStatusWrites.Add(1)
		}
	}
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "metal-01", UID: "capacity-uid", Labels: map[string]string{"pool": "central"}}, Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: "metal-01"}, DeviceRef: &fleetv1.LocalReference{Name: "metal-01"}, AllocationPolicy: "Enabled", CleaningPolicyRef: fleetv1.LocalReference{Name: "reuse"}, ReclaimPolicy: "Retain"}}
	offering := &providerv1.MachineOffering{ObjectMeta: metav1.ObjectMeta{Name: "standard", UID: "offering-uid"}, Spec: providerv1.MachineOfferingSpec{Capacity: providerv1.CapacityPolicy{MachineCapacities: providerv1.MachineSelector{Namespace: "default"}}}}
	return multiclustertest.NewProject(t, "provider", multiclustertest.ProjectOptions{
		Scheme:             fleetScheme(t),
		Objects:            []client.Object{mcNamespace("provider-ns"), offering, capacity, mcMachine("m", "shared-uid", "general"), mcProfile("general", 1, 8, "32Gi")},
		StatusSubresources: []client.Object{&fleetv1.Machine{}, &fleetv1.MachineCapacity{}},
		Indexes:            collect(t, RegisterProjectIndexes),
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
}

// A project that is both the synthetic provider and a metal consumer engages
// like any other consumer: requested hardware only, no lifecycle effect, no
// MachineCapacity status write. Readiness passes with it engaged.
func TestProviderProjectEngagesAsAnOrdinaryConsumer(t *testing.T) {
	var capacityStatusWrites atomic.Int64
	provider := providerProject(t, &capacityStatusWrites)
	consumer := newConsumer(t, "consumer", mcNamespace("consumer-ns"), mcMachine("m", "shared-uid", "general"), mcProfile("general", 1, 16, "64Gi"))
	root := newMilo(t, map[string]types.UID{"provider": "provider-project", "consumer": "consumer-project"})
	providerIdentity := root.identity(t, "provider")

	discovery := multiclustertest.NewProvider()
	providerCluster := provider.NewCluster()
	f := startFleet(t, discovery, root, SetupOptions{
		ProviderProject:  providerIdentity,
		ProviderCluster:  providerCluster,
		ProviderVerifier: root.verifierFor(providerIdentity),
	})
	discovery.Engage(t, context.Background(), consumer)
	if _, err := discovery.TryEngage(t, context.Background(), provider); err != nil {
		t.Fatalf("the provider project could not engage as a consumer: %v", err)
	}

	eventually(t, "the provider project pins its own Machine", pinnedWith(t, provider, "m", 8))
	eventually(t, "the consumer pins its own Machine", pinnedWith(t, consumer, "m", 16))
	if err := probeCheck(projectdiscovery.ProjectsEngagedCheck(projectdiscovery.StaticDiscovery{"consumer", "provider"}, f.tracker)); err != nil {
		t.Fatalf("readiness with the provider among the consumers: %v", err)
	}
	providerRuntime := f.projects.Get("provider")
	if providerRuntime == nil || !providerRuntime.Binding.Project.SameLifetime(providerIdentity) {
		t.Fatal("the provider project is not engaged under its own identity")
	}

	// Capacity events reach the provider-cluster watch; nothing writes
	// capacity status or lifecycle state in the provider project.
	informer, err := providerCluster.FakeCache.InformerFor(fleetv1.GroupVersion.WithKind("MachineCapacity"))
	if err != nil {
		t.Fatal(err)
	}
	current := getCapacity(t, provider)
	informer.EmitUpdate(current, current)
	consistently(t, "no lifecycle effect in the provider project", func() bool {
		m := getMachine(t, provider, "m")
		return capacityStatusWrites.Load() == 0 && len(m.Finalizers) == 0 && len(m.Status.Conditions) == 1 && m.Status.Phase == "" && len(getCapacity(t, provider).Status.Conditions) == 0
	})
}

// A provider event wakes the Machines of every engaged consumer project,
// each through its own runtime, and never the provider project's own.
func TestProviderEventsWakeEveryEngagedConsumerButTheProvider(t *testing.T) {
	var capacityStatusWrites atomic.Int64
	provider := providerProject(t, &capacityStatusWrites)
	first := newConsumer(t, "consumer-a", mcNamespace("consumer-a-ns"), mcMachine("m", "a-uid", "general"), mcProfile("general", 1, 16, "64Gi"))
	second := newConsumer(t, "consumer-b", mcNamespace("consumer-b-ns"), mcMachine("m", "b-uid", "general"), mcProfile("general", 1, 16, "64Gi"))
	root := newMilo(t, map[string]types.UID{"provider": "provider-project", "consumer-a": "consumer-a-project", "consumer-b": "consumer-b-project"})
	providerIdentity := root.identity(t, "provider")
	recorded := newRecordingHandlers()
	discovery := multiclustertest.NewProvider()
	providerCluster := provider.NewCluster()
	expiry := NewPowerExpiry()
	startFleet(t, discovery, root, SetupOptions{
		PowerExpiry:      expiry,
		HandlersFor:      recorded.factory,
		ProviderProject:  providerIdentity,
		ProviderCluster:  providerCluster,
		ProviderVerifier: root.verifierFor(providerIdentity),
	})
	for _, project := range []*multiclustertest.Project{first, second, provider} {
		discovery.Engage(t, context.Background(), project)
	}
	for _, name := range []string{"consumer-a", "consumer-b", "provider"} {
		eventually(t, name+" replays its Machine", func() bool { return recorded.count(multicluster.ClusterName(name)) > 0 })
	}
	// The provider project's own Machine and dependency replay legitimately
	// reaches its runtime at any time; only wakes a provider event fanned out
	// are counted here, and the provider project must never receive one.
	before := map[string]int{}
	for _, name := range []string{"consumer-a", "consumer-b"} {
		before[name] = recorded.providerEvents(multicluster.ClusterName(name))
	}
	gvks := map[string]schema.GroupVersionKind{"MachineCapacity": fleetv1.GroupVersion.WithKind("MachineCapacity"), "MachineOffering": providerv1.GroupVersion.WithKind("MachineOffering"), "DevicePowerOperation": ops.GroupVersion.WithKind("DevicePowerOperation")}
	for kind, object := range map[string]client.Object{"MachineCapacity": getCapacity(t, provider), "MachineOffering": getOffering(t, provider),
		"DevicePowerOperation": &ops.DevicePowerOperation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "power", UID: "power-uid"}}} {
		informer, err := providerCluster.FakeCache.InformerFor(gvks[kind])
		if err != nil {
			t.Fatal(err)
		}
		informer.EmitAdd(object)
		for _, name := range []string{"consumer-a", "consumer-b"} {
			eventually(t, kind+" event wakes "+name, func() bool { return recorded.providerEvents(multicluster.ClusterName(name)) > before[name] })
			before[name] = recorded.providerEvents(multicluster.ClusterName(name))
		}
	}
	stale := inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "metal-01", UID: "device-uid"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: "system-uuid"}},
		Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{UUID: "system-uuid", PowerState: "On"}}}}}}
	expiry.Expire([]inventory.Device{stale}, []ops.DeviceCustody{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "metal-01"}}})
	for _, name := range []string{"consumer-a", "consumer-b"} {
		eventually(t, "a stale power reading wakes "+name, func() bool { return recorded.providerEvents(multicluster.ClusterName(name)) > before[name] })
	}
	consistently(t, "the provider project is never woken by provider events", func() bool {
		return recorded.providerEvents("provider") == 0
	})
	for _, name := range []string{"consumer-a", "consumer-b"} {
		identity := root.identity(t, name)
		for _, request := range recorded.all(multicluster.ClusterName(name)) {
			if request.ClusterName != multicluster.ClusterName(name) || !request.SameProject(identity.AuthorityID, identity.UID) {
				t.Fatalf("%s handled a request for another project: %#v", name, request)
			}
		}
	}
}

func getCapacity(t *testing.T, p *multiclustertest.Project) *fleetv1.MachineCapacity {
	t.Helper()
	var capacity fleetv1.MachineCapacity
	if err := p.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "metal-01"}, &capacity); err != nil {
		t.Fatal(err)
	}
	return &capacity
}

func getOffering(t *testing.T, p *multiclustertest.Project) *providerv1.MachineOffering {
	t.Helper()
	var offering providerv1.MachineOffering
	if err := p.Client.Get(context.Background(), client.ObjectKey{Name: "standard"}, &offering); err != nil {
		t.Fatal(err)
	}
	return &offering
}
