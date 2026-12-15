package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/projectdiscovery"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
)

// TestAManagerStartsBeforeAKindIsInstalled runs the production wiring
// against a project that does not serve a kind this release added. The
// manager must stay up and ready, serve Machines, and serve the new kind
// once it is installed, with no restart. The lease is tried both ways,
// because a free one starts the watches as each project engages and a held
// one starts them all together when it lapses.
func TestAManagerStartsBeforeAKindIsInstalled(t *testing.T) {
	for name, held := range map[string]bool{"the lease is free": false, "an earlier pod holds the lease": true} {
		t.Run(name, func(t *testing.T) { testManagerBeforeKind(t, held) })
	}
}

func testManagerBeforeKind(t *testing.T, held bool) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; see docs/development/README.md")
	}
	scheme := fleetScheme(t)
	milo := newSyntheticMilo(t, scheme, "east")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rootClient, err := client.New(milo.root, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join("..", "..", "config", "components", "service-catalog", "service.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var service servicesv1alpha1.Service
	if err := yaml.Unmarshal(data, &service); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	slow := func(description string, condition func() bool) {
		t.Helper()
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if condition() {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	must(rootClient.Create(ctx, &service))
	for _, name := range []string{"east"} {
		must(rootClient.Create(ctx, &resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: resourcemanagerv1alpha1.ProjectSpec{OwnerRef: resourcemanagerv1alpha1.OwnerReference{Kind: "Organization", Name: "synthetic-org"}}}))
		sc := &servicesv1alpha1.ServiceConsumer{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sc-" + name}}
		sc.Spec.ServiceRef.Name = service.Name
		sc.Spec.ConsumerProjectRef.Name = name
		must(rootClient.Create(ctx, sc))
	}
	setConsumerPhase(t, rootClient, "sc-east", servicesv1alpha1.ConsumerPhaseActive)
	for name, cores := range map[string]int64{"east": 8} {
		c := milo.projects[name]
		must(c.Create(ctx, mcProfile("general", 0, cores, "32Gi")))
		m := mcMachine("m", "", "general")
		must(c.Create(ctx, m))
	}

	east := milo.projects["east"]
	definition := &unstructured.Unstructured{}
	definition.SetAPIVersion("apiextensions.k8s.io/v1")
	definition.SetKind("CustomResourceDefinition")
	must(east.Get(ctx, client.ObjectKey{Name: "machinemanagementsessions.metal.datumapis.com"}, definition))
	must(east.Delete(ctx, definition.DeepCopy()))
	missing := func() bool {
		return apiMeta.IsNoMatchError(east.List(ctx, &fleetv1.MachineManagementSessionList{})) || apierrors.IsNotFound(east.List(ctx, &fleetv1.MachineManagementSessionList{}))
	}
	slow("the kind to be gone", missing)
	if held {
		now := metav1.NowMicro()
		leases, err := client.New(milo.root, client.Options{})
		must(err)
		must(leases.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "fleet-manager-test"},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("earlier-pod"), LeaseDurationSeconds: ptr.To(int32(15)), AcquireTime: &now, RenewTime: &now}}))
	}
	miloConfig := &rest.Config{Host: milo.url}
	discovery, err := projectdiscovery.NewConsumerDiscovery(miloConfig, miloConfig, projectdiscovery.ConsumerScopedProjectionConfig{ProviderProject: "datum-cloud", ServiceNames: []string{projectdiscovery.MetalServiceName}}, scheme, func(o *ctrlmanager.Options) {
		o.Controller.SkipNameValidation = ptr.To(true)
	})
	if err != nil {
		t.Fatal(err)
	}
	identities := &rootMilo{Client: rootClient}
	projects := NewProjects(identities.resolver(), identities.verifierFor)
	mgr, tracker, err := projectdiscovery.NewManager(milo.root, discovery.Provider, ctrlmanager.Options{
		Scheme:                  scheme,
		Cache:                   ProjectCacheOptions(),
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		LeaderElection:          true,
		LeaderElectionID:        "fleet-manager-test",
		LeaderElectionNamespace: "default",
		Controller:              config.Controller{SkipNameValidation: ptr.To(true)},
	}, projects.Aware)
	if err != nil {
		t.Fatal(err)
	}
	var served sync.Map
	must(Setup(ctx, mgr, projects, SetupOptions{HandlersFor: func(binding ProjectBinding) (Handlers, error) {
		handlers, err := DefaultHandlers(binding)
		handlers.Session = HandlerFunc(func(_ context.Context, request ProjectRequest) Outcome {
			served.Store(request.Name, true)
			return Outcome{}
		})
		return handlers, err
	}}))
	exited := make(chan error, 1)
	go func() { _ = discovery.ProviderManager.Start(ctx) }()
	go func() { exited <- mgr.Start(ctx) }()
	running := func() {
		t.Helper()
		select {
		case err := <-exited:
			t.Fatalf("the manager exited: %v", err)
		default:
		}
	}
	ready := func() bool {
		running()
		return probeCheck(projectdiscovery.DiscoverySyncedCheck(discovery)) == nil && probeCheck(projectdiscovery.ProjectsEngagedCheck(discovery, tracker)) == nil && probeCheck(projectdiscovery.EngagedCachesSyncedCheck(tracker)) == nil
	}
	slow("the Machine to be served without the new kind", func() bool {
		running()
		var machine fleetv1.Machine
		must(east.Get(ctx, client.ObjectKey{Namespace: "default", Name: "m"}, &machine))
		return machine.Status.RequestedHardware != nil
	})
	slow("the manager to be ready without the new kind", ready)

	installed := &unstructured.Unstructured{Object: map[string]any{"spec": definition.Object["spec"]}}
	installed.SetGroupVersionKind(definition.GroupVersionKind())
	installed.SetName(definition.GetName())
	installed.SetAnnotations(definition.GetAnnotations())
	must(east.Create(ctx, installed))
	session := &fleetv1.MachineManagementSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "late"}, Spec: fleetv1.MachineManagementSessionSpec{
		MachineRef: fleetv1.MachineReference{Name: "m"}, Profile: "Observe", ClientPublicKey: "ed25519:" + strings.Repeat("A", 43) + "=",
	}}
	slow("a session to be created", func() bool { running(); return east.Create(ctx, session.DeepCopyObject().(client.Object)) == nil })
	slow("the session to be served with no restart", func() bool { running(); _, ok := served.Load("late"); return ok })
	slow("the manager to stay ready", ready)
}
