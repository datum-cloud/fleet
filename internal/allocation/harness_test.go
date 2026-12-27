package allocation

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/capacity"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
	"go.datum.net/fleet/internal/site/siteapi"
	"go.datum.net/fleet/internal/tenancy"
)

const (
	namespace    = "fleet-provider"
	providerUser = "system:serviceaccount:fleet-system:metal-provider"
	releaseUser  = "system:serviceaccount:fleet-system:release-controller"
	siteName     = "site-example-a"
	// locationName is the Location every fixture capacity and Machine is in.
	locationName  = "us-central-1"
	siteToken     = "synthetic-site-token"
	keyDigest     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imageName     = "debian-12"
	imageDigest   = "sha256:9f4ad8d8b8a6f6fc64d2cf2c7e70b9184b74f089adf8c36d84f4fcb99892f3cb"
	fixtureDigest = "sha256:0c2b77e1d9a4000000000000000000000000000000000000000000000000cafe"
)

func uid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// env is a real API server with the metal, inventory and custody CRDs, one
// simulator site behind its HTTP API, and the coordinator loop.
type env struct {
	// disks are the disks the site enrolls for each new server; empty means
	// disk-0.
	disks      []string
	t          *testing.T
	ctx        context.Context
	admin      client.Client
	allocator  *Allocator
	loop       *delivery.Loop
	store      *site.Store
	runner     *site.Runner
	enrollment fixture.Enrollment
	site       *sweepingSite
	class      *fleetv1.MachineClass
	offering   *providerv1.MachineOffering
	profile    *fleetv1.MachineProfile
	projector  *capacity.Projector
	plan       *ops.DeviceCommissioningPlan
}

func scheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, inventory.AddToScheme, fleetv1.AddToScheme, providerv1.AddToScheme, ops.AddToScheme, networkingv1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func startEnv(t *testing.T) *env {
	t.Helper()
	return startEnvWith(t)
}

// startEnvWith starts the environment with extra CRDs, such as NSO's.
func startEnvWith(t *testing.T, crds ...*apiextensionsv1.CustomResourceDefinition) *env {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	root := filepath.Join("..", "..")
	environment := &envtest.Environment{CRDDirectoryPaths: []string{
		filepath.Join(root, "config", "base", "crd"),
		filepath.Join(root, "config", "components", "inventory", "crds"),
		filepath.Join(root, "config", "components", "device-operations", "crds"),
		filepath.Join(root, "internal", "bootaddress", "testdata"),
	}, CRDs: crds, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	admin, err := client.New(config, client.Options{Scheme: scheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e := &env{t: t, ctx: ctx, admin: admin, enrollment: fixture.Enrollment{}}
	e.create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})

	e.store = site.NewStore(nil)
	runner := &site.Runner{Begun: &site.ProcessBeginnings{}, Site: siteName, Store: e.store, Results: site.NewResults(e.store), Access: fixture.Access{Enrollment: e.enrollment},
		Kinds: map[string]site.Kind{"DeviceInstallation": simwork.Installation{}, "DeviceWipe": simwork.Wipe{}, "DeviceCommissioning": simwork.Commissioning{}}, Payloads: site.StorePayloads{Store: e.store}, Poll: 20 * time.Millisecond}
	e.runner = runner
	dispatcher := &siteapi.Dispatcher{Runner: runner, Context: ctx}
	server := httptest.NewServer(siteapi.Handler(dispatcher, e.store, runner.Results, custody.NetworkBootOnly, "", func() (string, error) { return siteToken, nil }))
	t.Cleanup(func() { cancel(); server.Close(); dispatcher.Wait() })
	remote, err := siteapi.NewClient(server.URL, func() (string, error) { return siteToken, nil }, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	e.site = &sweepingSite{Client: remote}
	sites := &delivery.Sites{Sites: map[string]delivery.Site{siteName: e.site}, Devices: map[string]string{}}
	coordinator := &custody.Coordinator{Client: admin, Registry: registry, Sites: sites, Config: custody.Config{Namespace: namespace, Principals: custody.Principals{
		custody.CreatorMetalProvider: {{Username: providerUser}}, custody.CreatorReleaseController: {{Username: releaseUser}},
	}}}
	e.projector = &capacity.Projector{Reader: admin, Writer: admin, Namespace: namespace, Cleaning: capacity.Policies(admin, namespace)}
	e.loop = &delivery.Loop{Client: admin, Coordinator: coordinator, Namespace: namespace, Capacity: e.projector,
		Courier: &delivery.Courier{Client: admin, Registry: registry, Coordinator: coordinator, Sites: sites, Namespace: namespace}}
	e.allocator = &Allocator{
		Provider: admin, ProviderCreator: ops.Creator{Username: providerUser, UID: uid(801)},
		Releaser: admin, ReleaseCreator: ops.Creator{Username: releaseUser, UID: uid(802)},
		Custody: coordinator, Namespace: namespace,
		Capacity:      e.projector,
		BootInterface: "primary", TargetDisks: []string{"disk-0"},
		Sites: sites,
	}
	// One qualified plan covers every fixture server: one person writes it
	// and another approves it.
	e.plan = &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "example-plan", Namespace: namespace}, Spec: ops.DeviceCommissioningPlanSpec{
		Creator:        ops.Creator{Username: "plan-author@example.com", UID: uid(803)},
		DeviceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"fleet.datumapis.com/hardware-model": "example"}},
		Content: ops.CommissioningPlanContent{
			Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 2}, Memory: ops.InspectionValue{Capacity: "2Gi"},
				Disks: ops.InspectionDisks{Count: 1, MinCapacity: "2Gi"}, Interfaces: ops.InspectionCount{Count: 1}},
			BurnIn: ops.CommissioningBurnIn{Image: ops.ImageInput{Name: "burn-in", Digest: fixtureDigest}, Duration: metav1.Duration{Duration: time.Minute}},
		},
	}}
	e.create(e.plan)
	approval, err := custody.NewApproval(e.plan, ops.Creator{Username: "plan-approver@example.com", UID: uid(804)})
	if err != nil {
		t.Fatal(err)
	}
	e.create(approval)
	e.offering = exampleOffering(namespace)
	e.create(e.offering)
	e.class = exampleClass(e.offering)
	e.create(e.class)
	e.create(examplePolicy(namespace))
	e.profile = &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile-example"}, Spec: fleetv1.MachineProfileSpec{CPU: fleetv1.CPURequirement{Architecture: "amd64", Cores: 2}, Memory: fleetv1.MemoryRequirement{Capacity: "2Gi"}}}
	e.create(e.profile)
	return e
}

// exampleOffering offers profile-example on the capacity labeled pool
// example.
func exampleOffering(namespace string) *providerv1.MachineOffering {
	return &providerv1.MachineOffering{ObjectMeta: metav1.ObjectMeta{Name: "offering-example"}, Spec: providerv1.MachineOfferingSpec{
		ProfilePolicy: fleetv1.ProfilePolicy{AllowedProfiles: []fleetv1.LocalReference{{Name: "profile-example"}}},
		Capacity:      providerv1.CapacityPolicy{MachineCapacities: providerv1.MachineSelector{Namespace: namespace, Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "example"}}}},
	}}
}

// exampleClass is a consumer's view of the offering.
func exampleClass(offering *providerv1.MachineOffering) *fleetv1.MachineClass {
	return &fleetv1.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: "class-example"}, Spec: fleetv1.MachineClassSpec{Source: fleetv1.ClassSource{PublisherRef: tenancy.Project("provider-example"), MachineOfferingRef: fleetv1.LocalReference{Name: offering.Name}}}}
}

// serverPerCase starts one environment for the cases of a test. Each call gives
// a case its own server there, the only one offered: a new one, or with used
// one that a release wiped, as usedServer does. When the case ends, so does
// whatever still runs on its server.
func serverPerCase(t *testing.T) func(t *testing.T, used bool) (*env, *inventory.Device) {
	t.Helper()
	shared, n := startEnv(t), 0
	return func(t *testing.T, used bool) (*env, *inventory.Device) {
		t.Helper()
		n++
		copied := *shared
		e := &copied
		e.t = t
		e.loop.Courier.Sites.Sites[siteName] = e.site
		e.allocator.PhysicalHTTPS, e.projector.PhysicalHTTPS = false, false
		device := e.server(n)
		t.Cleanup(func() {
			coordinator := e.loop.Coordinator
			coordinator.Client = e.admin
			coordinator.Now = func() time.Time { return time.Now().Add(1000 * time.Hour) }
			err := e.loop.Settle(e.ctx, device.Name)
			coordinator.Now = nil
			capacity := e.capacity(device.Name)
			capacity.Spec.AllocationPolicy = "Disabled"
			if err := errors.Join(err, e.admin.Update(e.ctx, capacity)); err != nil {
				t.Errorf("end the case of %s: %v", device.Name, err)
			}
		})
		if used {
			device = e.useServer(device, 50+n)
		}
		return e, device
	}
}

func (e *env) create(object client.Object) {
	e.t.Helper()
	if err := e.admin.Create(e.ctx, object); err != nil {
		e.t.Fatal(err)
	}
}

// server adds a synthetic Device, its enrollment at the site, its capacity
// and fixture discovery.
func (e *env) server(n int) *inventory.Device {
	e.t.Helper()
	name := fmt.Sprintf("server-example-%03d", n)
	mac := fmt.Sprintf("02:00:00:00:00:%02x", n)
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"fleet.datumapis.com/hardware-model": "example"}}, Spec: inventory.DeviceSpec{
		ClaimRef:   inventory.LocalReference{Name: "claim-" + name},
		Identity:   inventory.DeviceIdentity{Model: "example", Serial: "serial-" + name, SystemUUID: uid(100 + n)},
		BMC:        &inventory.BMC{Endpoint: fmt.Sprintf("https://192.0.2.%d:443", n)},
		Interfaces: []inventory.Interface{{Name: "primary", MACAddress: mac}},
	}}
	e.create(device)
	key := fmt.Sprintf("%064x", n)
	e.enrollment[namespace+"/"+name] = fixture.Target{BMCEndpoint: device.Spec.BMC.Endpoint, SystemUUID: uid(100 + n), BootMACAddress: mac, BMCPublicKeySHA256: key, Disks: e.diskNames(),
		Hardware: &ops.InspectedHardware{BootMode: fleetv1.FirmwareUEFI, CPU: ops.InspectedCPU{Architecture: "amd64", Cores: 2}, Memory: "2Gi", Disks: []ops.InspectedDisk{{Name: "disk-0", Capacity: "2Gi"}}, Interfaces: []ops.InspectedInterface{{Name: "primary", MACAddress: mac}}}}
	e.loop.Courier.Sites.Devices[name] = siteName
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-" + name, Namespace: namespace, Labels: map[string]string{"pool": "example"}},
		Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: name}, DeviceRef: &fleetv1.LocalReference{Name: name}, LocationRef: &fleetv1.LocalReference{Name: locationName}, AllocationPolicy: "Enabled", CleaningPolicyRef: fleetv1.LocalReference{Name: "example-cleaning"}, ReclaimPolicy: "Retain"}}
	e.create(capacity)
	if err := fixture.Discover(e.ctx, e.admin, fixture.Enrollment{namespace + "/" + name: e.enrollment[namespace+"/"+name]}, time.Now()); err != nil {
		e.t.Fatal(err)
	}
	e.until("custody exists", func() bool { return e.custody(name) != nil })
	e.commission(device, capacity)
	return e.device(name)
}

// commission commissions the server under the fixture plan and waits until
// the projector offers its capacity.
func (e *env) commission(device *inventory.Device, capacity *fleetv1.MachineCapacity) {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		e.t.Fatal(err)
	}
	operation, err := custody.NewCommissioning(device, e.plan, ops.Creator{Username: "operator@example.com", UID: uid(805)}, "fixture intake")
	if err != nil {
		e.t.Fatal(err)
	}
	e.create(operation)
	e.until("the capacity is offered", func() bool {
		offered, _, err := e.projector.Offer(e.ctx, capacity)
		return err == nil && offered
	})
}

// until runs coordinator passes until done holds.
func (e *env) until(what string, done func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting until %s", what)
		}
		if err := e.loop.Pass(e.ctx); err != nil {
			e.t.Logf("pass: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) custody(name string) *ops.DeviceCustody {
	state := &ops.DeviceCustody{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, state); err != nil {
		return nil
	}
	return state
}

func machine(n int) Machine {
	return Machine{Consumer: tenancy.Project(fmt.Sprintf("consumer-%d", n)), ConsumerUID: types.UID(uid(500 + n)), Namespace: "default", Name: "allocation", UID: types.UID(uid(600 + n))}
}

func (e *env) request(n int) Request {
	return Request{Machine: machine(n), Class: e.class, Offering: e.offering, Profile: e.profile, Location: locationName, Authority: fleetv1.AllocationAuthority{Principal: "fixture", Decision: fmt.Sprintf("fixture-%d", n)}}
}

func (e *env) installation(n int, name, predecessor string) *fleetv1.Installation {
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid(700 + n))},
		Spec: fleetv1.InstallationSpec{MachineRef: fleetv1.MachineReference{Name: "allocation"}, ImageRef: fleetv1.LocalReference{Name: imageName}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}}}
	if predecessor != "" {
		installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "Installation", Name: predecessor}
	}
	return installation
}

// overWorkload makes an Installation say that it may erase a workload Fleet
// did not install.
func overWorkload(installation *fleetv1.Installation) *fleetv1.Installation {
	installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: fleetv1.PredecessorExistingWorkload}
	return installation
}

// image is the catalog's resolution of the fixture image.
func image() catalog.Image {
	return catalog.Image{Name: imageName, Definition: fleetv1.ImageDefinition{Family: "debian", Version: "12", Architecture: "amd64", FirmwareModes: []string{fleetv1.FirmwareUEFI}, Digest: imageDigest}}
}

// release repeats Release while the coordinator runs, until it is Released.
func (e *env) release(allocation *fleetv1.MachineAllocation, owner Machine) {
	e.t.Helper()
	e.until("the allocation is Released", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil {
			e.t.Fatal(err)
		}
		released, err := e.allocator.Release(e.ctx, allocation, owner)
		if err != nil {
			e.t.Logf("release: %v", err)
		}
		return released
	})
}

// releaseUntilWipeFails repeats Release while the coordinator runs, until the
// release stops at its last wipe step. A release that frees the server fails
// the test with freed.
func (e *env) releaseUntilWipeFails(allocation *fleetv1.MachineAllocation, owner Machine, freed string) {
	e.t.Helper()
	e.until("the release stops at the last wipe step", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil {
			e.t.Fatal(err)
		}
		released, err := e.allocator.Release(e.ctx, allocation, owner)
		if released {
			e.t.Fatal(freed)
		}
		if err != nil && !errors.Is(err, ErrWipeFailed) {
			e.t.Logf("release: %v", err)
		}
		return errors.Is(err, ErrWipeFailed)
	})
}

// requireEveryWipeStepFailed checks that each wipe step up to the bound ended
// Failed for reason.
func (e *env) requireEveryWipeStepFailed(allocation *fleetv1.MachineAllocation, reason string) {
	e.t.Helper()
	for step := int32(1); step <= maxWipeSteps; step++ {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(allocation.Name, step)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseFailed || wipe.Status.Reason != reason {
			e.t.Fatalf("wipe step %d = %+v, %v", step, wipe.Status, err)
		}
	}
}

// requireReleaseStillOpen checks that the Device is in Release with the
// Cleaning gate open and the allocation Releasing.
func (e *env) requireReleaseStillOpen(device *inventory.Device, allocation *fleetv1.MachineAllocation) {
	e.t.Helper()
	state := e.custody(device.Name)
	if state.Spec.Holder.Type != ops.HolderRelease || !slices.Contains(state.Spec.Holder.OpenGates, ops.GateCleaning) || allocation.Status.Phase != fleetv1.AllocationReleasing {
		e.t.Fatalf("holder = %+v, allocation %s", state.Spec.Holder, allocation.Status.Phase)
	}
}

// requireStopped reads the allocation again and checks that its release says it
// stopped for reason, or, with none, that it says nothing.
func (e *env) requireStopped(allocation *fleetv1.MachineAllocation, reason, message string) {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil {
		e.t.Fatal(err)
	}
	condition := apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionCleaning)
	if reason == "" {
		if condition != nil {
			e.t.Fatalf("condition = %+v, want none", condition)
		}
		return
	}
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != reason || !strings.Contains(condition.Message, message) {
		e.t.Fatalf("condition = %+v, want %s", condition, reason)
	}
}

// sweepingSite is the simulator site's API, also keeping payloads the way
// the federation hub does, so a test sees what each coordinator pass tells
// a site to keep. failDeliver makes every delivery fail, and holdDeliver
// accepts every delivery without handing it to the site, so the operation
// stays active for as long as a test needs it to.
type sweepingSite struct {
	*siteapi.Client
	mu          sync.Mutex
	sweeps      [][]string
	failDeliver bool
	holdDeliver bool
}

func (s *sweepingSite) Deliver(ctx context.Context, assignment site.Assignment, payload *site.Payload) error {
	s.mu.Lock()
	fail, hold := s.failDeliver, s.holdDeliver
	s.mu.Unlock()
	if fail {
		return errors.New("delivery failed")
	}
	if hold {
		return nil
	}
	return s.Client.Deliver(ctx, assignment, payload)
}

func (s *sweepingSite) SweepPayloads(_ context.Context, keep []site.Assignment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, assignment := range keep {
		names = append(names, assignment.Operation.Name)
	}
	s.sweeps = append(s.sweeps, names)
	return nil
}

// lastSweep returns the names the last sweep kept, and how many sweeps ran.
func (s *sweepingSite) lastSweep() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sweeps) == 0 {
		return nil, 0
	}
	return s.sweeps[len(s.sweeps)-1], len(s.sweeps)
}

// examplePolicy is the CleaningPolicy every fixture capacity names.
func examplePolicy(namespace string) *ops.CleaningPolicy {
	return &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "example-cleaning", Namespace: namespace}, Spec: ops.CleaningPolicySpec{
		Assurance: ops.AssuranceClear,
		Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
			Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}},
	}}
}

// device reads the Device as the allocator would.
func (e *env) device(name string) *inventory.Device {
	e.t.Helper()
	device := &inventory.Device{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, device); err != nil {
		e.t.Fatal(err)
	}
	return device
}

// addDrive makes discovery report one more simulated drive for the Device.
func (e *env) addDrive(name, disk string) {
	e.t.Helper()
	device := e.device(name)
	storage := device.Status.Discovery.Inventory.Systems[0].Storage
	extra := fixture.Drives(namespace+"/"+name, fixture.Target{Disks: []string{disk}})
	storage.Drives = append(storage.Drives, extra.Drives...)
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// unreportedDrive makes discovery report a drive with no serial number or
// capacity, as a BMC's empty virtual media does. No cleaning policy covers it.
func (e *env) unreportedDrive(name string) {
	e.t.Helper()
	device := e.device(name)
	storage := device.Status.Discovery.Inventory.Systems[0].Storage
	storage.Drives = append(storage.Drives, inventory.ObservedDrive{ID: "virtual-media-0", Protocol: "USB", MediaType: "HDD"})
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// diskNames are the disks the site enrolls for each new server.
func (e *env) diskNames() []string {
	if len(e.disks) == 0 {
		return []string{"disk-0"}
	}
	return e.disks
}
