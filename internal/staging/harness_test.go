package staging

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/capacity"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
	"go.datum.net/fleet/internal/site/siteapi"
)

const (
	fixtureDigest     = "sha256:0c2b77e1d9a4000000000000000000000000000000000000000000000000cafe"
	providerNamespace = "fleet-provider"
	providerUser      = "system:serviceaccount:fleet-system:metal-provider"
	releaseUser       = "system:serviceaccount:fleet-system:release-controller"
	siteName          = "site-example-a"
	siteToken         = "synthetic-site-token"
	locationName      = "us-central-1"
	className         = "central-metal"
	profileName       = "general-purpose-24c-128g"
)

func uid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// stack is a real API server holding the provider project: the metal,
// provider, inventory and custody CRDs, simulator Devices behind one site's
// HTTP API, and the custody coordinator loop. Consumer projects are separate
// clients, each with the catalog the publisher writes from the provider's
// assignments.
type stack struct {
	t         *testing.T
	ctx       context.Context
	admin     client.Client
	config    *rest.Config
	allocator *allocation.Allocator
	loop      *delivery.Loop
	servers   fixture.Enrollment
	sites     *delivery.Sites
	offering  *providerv1.MachineOffering
	profile   *fleetv1.MachineProfile
	// public is the default consumer project's API.
	public    client.Client
	machines  int
	projector *capacity.Projector
	kinds     map[string]site.Kind
	plan      *ops.DeviceCommissioningPlan
	// runner is the one site's worker, whose settings the site API reports.
	runner *site.Runner
}

func stackScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, inventory.AddToScheme, fleetv1.AddToScheme, providerv1.AddToScheme, ops.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// quietLogs sets the global logger once, since parallel tests start stacks.
var quietLogs = sync.OnceFunc(func() { ctrllog.SetLogger(logr.Discard()) })

func startStack(t *testing.T) *stack {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	quietLogs()
	root := filepath.Join("..", "..")
	environment := &envtest.Environment{CRDDirectoryPaths: []string{
		filepath.Join(root, "config", "base", "crd"),
		filepath.Join(root, "config", "components", "inventory", "crds"),
		filepath.Join(root, "config", "components", "device-operations", "crds"),
	}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	admin, err := client.New(config, client.Options{Scheme: stackScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &stack{t: t, ctx: ctx, admin: admin, config: config}
	s.create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: providerNamespace}})

	store := site.NewStore(nil)
	enrollment := fixture.Enrollment{}
	runner := &site.Runner{Begun: &site.ProcessBeginnings{}, Site: siteName, Store: store, Results: site.NewResults(store), Access: fixture.Access{Enrollment: enrollment},
		Kinds: map[string]site.Kind{"DeviceInstallation": simwork.Installation{}, "DeviceWipe": simwork.Wipe{}, "DeviceCommissioning": simwork.Commissioning{},
			"DeviceManagementSession": servingGateway{}}, Poll: 20 * time.Millisecond}
	dispatcher := &siteapi.Dispatcher{Runner: runner, Context: ctx}
	server := httptest.NewServer(siteapi.Handler(dispatcher, store, runner.Results, custody.NetworkBootOnly, exampleConnection.RelayURLs[0], func() (string, error) { return siteToken, nil }))
	t.Cleanup(func() { cancel(); server.Close(); dispatcher.Wait() })
	remote, err := siteapi.NewClient(server.URL, func() (string, error) { return siteToken, nil }, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	sites := &delivery.Sites{Sites: map[string]delivery.Site{siteName: remote}, Devices: map[string]string{}}
	coordinator := &custody.Coordinator{Client: admin, Registry: registry, Sites: sites, Config: custody.Config{Namespace: providerNamespace, Principals: custody.Principals{
		custody.CreatorMetalProvider: {{Username: providerUser}}, custody.CreatorReleaseController: {{Username: releaseUser}},
	}}}
	s.projector = &capacity.Projector{Reader: admin, Writer: admin, Namespace: providerNamespace, Cleaning: capacity.Policies(admin, providerNamespace)}
	s.loop = &delivery.Loop{Client: admin, Coordinator: coordinator, Namespace: providerNamespace, Capacity: s.projector,
		Courier: &delivery.Courier{Client: admin, Registry: registry, Coordinator: coordinator, Sites: sites, Namespace: providerNamespace}}
	s.allocator = &allocation.Allocator{
		Provider: admin, ProviderCreator: ops.Creator{Username: providerUser, UID: uid(801)},
		Releaser: admin, ReleaseCreator: ops.Creator{Username: releaseUser, UID: uid(802)},
		Custody: coordinator, Namespace: providerNamespace,
		Capacity:      s.projector,
		BootInterface: "primary", TargetDisks: []string{"disk-0"},
		Sites: sites,
	}
	// One qualified plan covers every fixture server.
	s.plan = &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "example-plan", Namespace: providerNamespace}, Spec: ops.DeviceCommissioningPlanSpec{
		Creator:        ops.Creator{Username: "plan-author@example.com", UID: uid(803)},
		DeviceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"fleet.datumapis.com/hardware-model": "example"}},
		Content: ops.CommissioningPlanContent{
			Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 24}, Memory: ops.InspectionValue{Capacity: "128Gi"},
				Disks: ops.InspectionDisks{Count: 1, MinCapacity: "100Gi"}, Interfaces: ops.InspectionCount{Count: 1}},
			BurnIn: ops.CommissioningBurnIn{Image: ops.ImageInput{Name: "burn-in", Digest: fixtureDigest}, Duration: metav1.Duration{Duration: time.Minute}},
		},
	}}
	s.create(s.plan)
	approval, err := custody.NewApproval(s.plan, ops.Creator{Username: "plan-approver@example.com", UID: uid(804)})
	if err != nil {
		t.Fatal(err)
	}
	s.create(approval)
	s.servers = enrollment
	s.kinds = runner.Kinds
	s.runner = runner
	s.sites = sites
	s.offering = exampleOffering()
	s.create(s.offering)
	s.create(examplePolicy(providerNamespace))
	s.profile = &fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: profileName}, Spec: fleetv1.MachineProfileSpec{CPU: fleetv1.CPURequirement{Architecture: "amd64", Cores: 24}, Memory: fleetv1.MemoryRequirement{Capacity: "128Gi"}}}
	s.create(s.profile)
	// Every engaged consumer is entitled to the offering's supported
	// profiles.
	s.create(entitled("everyone", className, nil))
	s.public = s.consumer(consumerProject)
	return s
}

// exampleOffering offers profileName on the capacity labelled pool=example.
func exampleOffering() *providerv1.MachineOffering {
	return &providerv1.MachineOffering{ObjectMeta: metav1.ObjectMeta{Name: className}, Spec: providerv1.MachineOfferingSpec{
		ProfilePolicy: fleetv1.ProfilePolicy{AllowedProfiles: []fleetv1.LocalReference{{Name: profileName}}},
		Capacity:      providerv1.CapacityPolicy{MachineCapacities: providerv1.MachineSelector{Namespace: providerNamespace, Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "example"}}}},
	}}
}

// entitled is an Active assignment of an offering to every engaged consumer;
// profiles nil means AllSupported.
func entitled(name, offering string, profiles []string) *providerv1.MachineOfferingAssignment {
	assignment := &providerv1.MachineOfferingAssignment{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: providerv1.MachineOfferingAssignmentSpec{
		MachineOfferingRef: fleetv1.LocalReference{Name: offering},
		Audience:           providerv1.Audience{EntitledProjects: &providerv1.EntitledProjects{Enabled: true}},
		State:              providerv1.AssignmentActive,
	}}
	restrict(assignment, profiles)
	return assignment
}

// assigned is an Active assignment of an offering to one named project.
func assigned(name, offering, project string, profiles []string) *providerv1.MachineOfferingAssignment {
	assignment := &providerv1.MachineOfferingAssignment{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: providerv1.MachineOfferingAssignmentSpec{
		MachineOfferingRef: fleetv1.LocalReference{Name: offering},
		Audience:           providerv1.Audience{ProjectRef: &providerv1.ProjectReference{Name: project}},
		State:              providerv1.AssignmentActive,
	}}
	restrict(assignment, profiles)
	return assignment
}

func restrict(assignment *providerv1.MachineOfferingAssignment, profiles []string) {
	if profiles == nil {
		return
	}
	assignment.Spec.Profiles = &providerv1.ProfileRestriction{Mode: providerv1.ProfilesSelected}
	for _, name := range profiles {
		assignment.Spec.Profiles.AllowedProfiles = append(assignment.Spec.Profiles.AllowedProfiles, fleetv1.LocalReference{Name: name})
	}
}

// consumer is a consumer project's API, holding the default Namespace and
// the catalog the publisher writes for it now.
func (s *stack) consumer(project controller.ProjectIdentity) client.Client {
	s.t.Helper()
	c := fake.NewClientBuilder().WithScheme(stackScheme(s.t)).
		WithStatusSubresource(&fleetv1.Machine{}, &fleetv1.MachineClass{}, &fleetv1.MachineProfile{}).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID("namespace-" + project.UID)}}).
		// An API server starts every object at generation 1.
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			if object.GetGeneration() == 0 {
				object.SetGeneration(1)
			}
			return c.Create(ctx, object, opts...)
		}}).Build()
	s.publish(c, project)
	return c
}

// publish runs the publisher for one consumer project, as an assignment,
// offering or engagement event does.
func (s *stack) publish(c client.Client, project controller.ProjectIdentity) {
	s.t.Helper()
	if err := (&Publisher{Consumer: c, Provider: s.admin, ProviderProject: providerProject, Project: project}).Reconcile(s.ctx); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stack) create(object client.Object) {
	s.t.Helper()
	if err := s.admin.Create(s.ctx, object); err != nil {
		s.t.Fatal(err)
	}
}

// server adds a synthetic Device, its enrollment at the site, its capacity
// and fixture discovery, and waits until custody is Verified. The capacity
// is named capacity-<device>.
func (s *stack) server(n int) *inventory.Device {
	s.t.Helper()
	name := fmt.Sprintf("server-example-%03d", n)
	device := s.record(n, "claim-"+name)
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-" + name, Namespace: providerNamespace, Labels: map[string]string{"pool": "example"}},
		Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: name}, DeviceRef: &fleetv1.LocalReference{Name: name}, LocationRef: &fleetv1.LocalReference{Name: locationName}, AllocationPolicy: "Enabled", CleaningPolicyRef: fleetv1.LocalReference{Name: "example-cleaning"}, ReclaimPolicy: "Retain"}}
	s.create(capacity)
	s.commission(device, capacity)
	return device
}

// record adds a synthetic Device at a DeviceClaim, its enrollment at the
// site and fixture discovery, and waits until custody exists.
func (s *stack) record(n int, claim string) *inventory.Device {
	s.t.Helper()
	name := fmt.Sprintf("server-example-%03d", n)
	mac := fmt.Sprintf("02:00:00:00:00:%02x", n)
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: providerNamespace, Labels: map[string]string{"fleet.datumapis.com/hardware-model": "example"}}, Spec: inventory.DeviceSpec{
		ClaimRef:      inventory.LocalReference{Name: claim},
		DeviceTypeRef: &inventory.LocalReference{Name: "example"},
		Identity:      inventory.DeviceIdentity{Model: "example", Serial: "serial-" + name, SystemUUID: uid(100 + n)},
		BMC:           &inventory.BMC{Endpoint: fmt.Sprintf("https://192.0.2.%d:443", n)},
		Interfaces:    []inventory.Interface{{Name: "primary", MACAddress: mac}},
	}}
	s.create(device)
	target := fixture.Target{BMCEndpoint: device.Spec.BMC.Endpoint, SystemUUID: uid(100 + n), BootMACAddress: mac, BMCPublicKeySHA256: fmt.Sprintf("%064x", n), Disks: []string{"disk-0"},
		Hardware: &ops.InspectedHardware{BootMode: fleetv1.FirmwareUEFI, CPU: ops.InspectedCPU{Architecture: "amd64", Sockets: 2, Cores: 24}, Memory: "128Gi", Disks: []ops.InspectedDisk{{Name: "disk-0", Capacity: "960Gi"}}, Interfaces: []ops.InspectedInterface{{Name: "primary", MACAddress: mac}}}}
	s.servers[providerNamespace+"/"+name] = target
	s.sites.Devices[name] = siteName
	if err := fixture.Discover(s.ctx, s.admin, fixture.Enrollment{providerNamespace + "/" + name: target}, time.Now()); err != nil {
		s.t.Fatal(err)
	}
	s.until("custody exists", func() bool { return s.custody(name) != nil })
	return device
}

// commission commissions the Device and waits until the projector offers
// its capacity.
func (s *stack) commission(device *inventory.Device, capacity *fleetv1.MachineCapacity) {
	s.t.Helper()
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		s.t.Fatal(err)
	}
	operation, err := custody.NewCommissioning(device, s.plan, ops.Creator{Username: "operator@example.com", UID: uid(805)}, "fixture intake")
	if err != nil {
		s.t.Fatal(err)
	}
	s.create(operation)
	s.until("the capacity is offered", func() bool {
		offered, _, err := s.projector.Offer(s.ctx, capacity)
		return err == nil && offered
	})
}

// until runs coordinator passes until done holds.
func (s *stack) until(what string, done func() bool) {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out waiting until %s", what)
		}
		if err := s.loop.Pass(s.ctx); err != nil {
			s.t.Logf("pass: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (s *stack) custody(name string) *ops.DeviceCustody {
	state := &ops.DeviceCustody{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: name}, state); err != nil {
		return nil
	}
	return state
}

var (
	consumerProject = controller.ProjectIdentity{AuthorityID: "staging", RouteName: "consumer-example", UID: types.UID(uid(11))}
	providerProject = controller.ProjectIdentity{AuthorityID: "staging", RouteName: "provider-example", UID: types.UID(uid(13))}
)

// handler is the staging handler for the default consumer project.
func (s *stack) handler() Handler {
	return s.handlerFor(s.public, consumerProject)
}

// handlerFor is the staging handler for one consumer project; the provider
// project's objects live on the stack's API server.
func (s *stack) handlerFor(public client.Client, project controller.ProjectIdentity) Handler {
	return Handler{Public: public, Live: public, Provider: s.admin, ProviderLive: s.admin, Allocator: s.allocator, Project: project, ProviderProject: providerProject, Now: time.Now, waits: &sync.Map{}, siteAsks: &sync.Map{}, siteWaits: &sync.Map{}, resultHolds: &sync.Map{}}
}

// claim creates a powered-off Machine in the default consumer's default
// namespace.
func (s *stack) claim(name string) *fleetv1.Machine {
	s.t.Helper()
	return s.claimIn(s.public, name, profileName)
}

// claimIn creates a powered-off Machine of the offering's class.
func (s *stack) claimIn(public client.Client, name, profile string) *fleetv1.Machine {
	s.t.Helper()
	claim := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}, Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profile}, LocationRef: fleetv1.LocalReference{Name: locationName}}}
	s.createIn(public, claim)
	return claim
}

// createIn creates a Machine in a consumer project with a fresh UID, as an
// API server would.
func (s *stack) createIn(public client.Client, claim *fleetv1.Machine) {
	s.t.Helper()
	s.machines++
	claim.UID = types.UID(uid(900 + s.machines))
	claim.Generation = 1
	if err := public.Create(s.ctx, claim); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stack) get(claim *fleetv1.Machine) *fleetv1.Machine {
	s.t.Helper()
	return s.getIn(s.public, claim)
}

func (s *stack) getIn(public client.Client, claim *fleetv1.Machine) *fleetv1.Machine {
	s.t.Helper()
	var current fleetv1.Machine
	if err := public.Get(s.ctx, client.ObjectKeyFromObject(claim), &current); err != nil {
		s.t.Fatal(err)
	}
	return &current
}

func projectRequest(project controller.ProjectIdentity, claim *fleetv1.Machine) manager.ProjectRequest {
	return manager.ProjectRequest{AuthorityID: project.AuthorityID, ProjectUID: project.UID, Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}
}

// drive handles n events for the claim and fails on any retry error.
func drive(t *testing.T, ctx context.Context, handler manager.Handler, project controller.ProjectIdentity, claim *fleetv1.Machine, n int) {
	t.Helper()
	for range n {
		if out := handler.ReconcileEvent(ctx, projectRequest(project, claim)); out.RetryError != nil {
			t.Fatal(out.RetryError)
		}
	}
}

func machineIdentity(project controller.ProjectIdentity, claim *fleetv1.Machine) allocation.Machine {
	return allocation.MachineOf(manager.ProjectConsumer(project, nil), claim)
}

// examplePolicy is the CleaningPolicy every fixture capacity names.
func examplePolicy(namespace string) *ops.CleaningPolicy {
	return &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "example-cleaning", Namespace: namespace}, Spec: ops.CleaningPolicySpec{
		Assurance: ops.AssuranceClear,
		Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
			Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}},
	}}
}

// What an ended Installation did to the disk, as status.outcome.diskEffect says.
const (
	diskWritten        = "Written"
	diskMayHaveChanged = "MayHaveChanged"
)

// diskOf is an Installation's disk effect, or "" before an outcome.
func diskOf(installation *fleetv1.Installation) string {
	if outcome := installation.Status.Outcome; outcome != nil {
		return outcome.DiskEffect
	}
	return ""
}

// untouched reports whether an ended Installation is proven to have left the
// disk as it was: nothing was sent, or nothing was written.
func untouched(installation *fleetv1.Installation) bool {
	disk := diskOf(installation)
	return disk == "NothingSent" || disk == "Unchanged"
}

// endedStatus is an ended install operation's status as the custody
// coordinator writes it: the reason for staff, and the outcome it places that
// reason in. An admitted operation may have changed the disk; one never
// admitted sent nothing.
func endedStatus(phase ops.Phase, reason string, admitted bool) ops.OperationStatus {
	at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	cause := custody.CauseForReason(custody.OutcomeInstall, reason)
	rule, _ := custody.CauseRuleFor(cause)
	outcome := &ops.Outcome{Result: ops.ResultFailed, Cause: &ops.OutcomeCause{Reason: cause, Side: rule.Side, Message: rule.StaffWords}, DiskEffect: ops.DiskMayHaveChanged,
		Retry: &ops.OutcomeRetry{Safety: ops.RetryUnsafe}, Next: ops.NextReinstall, NextMessage: rule.StaffWords}
	status := ops.OperationStatus{Phase: phase, Reason: reason, FinishedAt: &at, Outcome: outcome}
	switch {
	case !admitted:
		outcome.Result, outcome.DiskEffect, outcome.DiskProof = ops.ResultRefused, ops.DiskNothingSent, ops.ProofNotAdmitted
	case phase == ops.PhaseCancelled:
		outcome.Result, status.AdmittedAt = ops.ResultInterrupted, &at
	default:
		status.AdmittedAt = &at
	}
	return status
}
