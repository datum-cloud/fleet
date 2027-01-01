package custody

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/envteststart"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

func jsonMarshal(value any) ([]byte, error)    { return json.Marshal(value) }
func jsonUnmarshal(data []byte, out any) error { return json.Unmarshal(data, out) }

const (
	providerUser = "system:serviceaccount:fleet-system:metal-provider"
	releaseUser  = "system:serviceaccount:fleet-system:release-controller"
	staffUser    = "staff-example@example.com"
	testSite     = "site-example-a"
	testKeyA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imageDigest  = "sha256:9f4ad8d8b8a6000000000000000000000000000000000000000000000000beef"
	policyDigest = "sha256:0c2b77e1d9a4000000000000000000000000000000000000000000000000cafe"
)

func testPrincipals() Principals {
	return Principals{CreatorMetalProvider: {{Username: providerUser}}, CreatorReleaseController: {{Username: releaseUser}}}
}

// clock is an injectable, advanceable clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeSites is the site-fence source for Increment A.
type fakeSites struct {
	mu      sync.Mutex
	serving map[string][]string
	fences  map[string]int64
	// seen, when set for a Device, is reported as the site's seen fence in
	// place of the stored one.
	seen map[string]int64
	// noPayloads names Devices a site serves that cannot receive bootstrap
	// payloads, as a federated cell cannot yet.
	noPayloads map[string]bool
	// methods, when set, replaces the site's declared delivery methods,
	// which default to network boot then virtual media.
	methods []OfferedMethod
	// unknown makes the site report no current declaration.
	unknown bool
	// placing makes a Device that no site serves wait for one.
	placing bool
	// userData, keyed "<site>/<device>", replaces a site's answer about
	// public user-data, which defaults to carrying it.
	userData map[string]userDataAnswer
}

type userDataAnswer struct {
	carries bool
	err     error
}

// answerUserData sets what a site says about public user-data for a Device.
func (s *fakeSites) answerUserData(site, device string, carries bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userData[site+"/"+device] = userDataAnswer{carries: carries, err: err}
}

func (s *fakeSites) Unplaced(device *inventory.Device) bool {
	s.mu.Lock()
	placing := s.placing
	s.mu.Unlock()
	return placing && len(s.Serving(device)) == 0
}

func (s *fakeSites) DeliveryMethods(context.Context, string, *inventory.Device) ([]OfferedMethod, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unknown {
		return nil, false, nil
	}
	if s.methods != nil {
		return s.methods, true, nil
	}
	return []OfferedMethod{{Method: ops.DeliveryNetworkBoot}, {Method: ops.DeliveryVirtualMedia, Addresses: ops.AddressesDataNetwork, MediaService: "https://192.0.2.10:8443"}}, true, nil
}

func (s *fakeSites) CarriesPayloads(device *inventory.Device) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.noPayloads[device.Name]
}

func newFakeSites() *fakeSites {
	return &fakeSites{serving: map[string][]string{}, fences: map[string]int64{}, seen: map[string]int64{}, noPayloads: map[string]bool{}, userData: map[string]userDataAnswer{}}
}

func (s *fakeSites) Serving(device *inventory.Device) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sites, ok := s.serving[device.Name]; ok {
		return append([]string(nil), sites...)
	}
	return []string{testSite}
}

// ReleaseWipe reports a site that overwrites any drive.
func (s *fakeSites) ReleaseWipe(context.Context, string, *inventory.Device) (WipeCapability, error) {
	return testWipe, nil
}

// PublicUserData reports that the site's installs carry public user-data,
// unless an answer was set for the site and Device.
func (s *fakeSites) PublicUserData(_ context.Context, site string, device *inventory.Device) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if answer, set := s.userData[site+"/"+device.Name]; set {
		return answer.carries, answer.err
	}
	return true, nil
}

// InternetSSH reports that SSH from the internet was tested.
func (s *fakeSites) InternetSSH(context.Context, string, *inventory.Device) (bool, error) {
	return true, nil
}

// Fence reports the stored fence as seen, unless a seen fence was set for
// the Device.
func (s *fakeSites) Fence(_ context.Context, site string, device *inventory.Device) (SiteFence, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fence, ok := s.fences[site+"/"+device.Name]
	seen := fence
	if value, set := s.seen[device.Name]; set {
		seen = value
	}
	return SiteFence{Seen: seen}, ok, nil
}

// reportSeen makes the site report a seen fence above its stored fence.
func (s *fakeSites) reportSeen(device string, seen int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[device] = seen
}

// report stores the fence a site reports for a Device.
func (s *fakeSites) report(device string, fence int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fences[testSite+"/"+device] = fence
}

func (s *fakeSites) forget(device string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.fences, testSite+"/"+device)
}

type env struct {
	t      *testing.T
	config *rest.Config
	scheme *runtime.Scheme
	admin  client.Client
	clock  *clock
	sites  *fakeSites
	coord  *Coordinator
	ctx    context.Context
}

func newScheme(t *testing.T) *runtime.Scheme {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, inventory.AddToScheme, metal.AddToScheme, ops.AddToScheme, addTestKinds, admissionregistrationv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

// startEnv starts a real API server with the metal, inventory, custody and
// test-only CRDs.
func startEnv(t *testing.T) *env {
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
		filepath.Join("testdata", "crds"),
		filepath.Join(root, "internal", "bootaddress", "testdata"),
	}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := newScheme(t)
	admin, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, config: config, scheme: scheme, admin: admin, clock: &clock{now: time.Now().UTC().Truncate(time.Second)}, sites: newFakeSites(), ctx: context.Background()}
	e.coord = e.coordinator(admin)
	return e
}

// sub returns the environment for a subtest, with its own clock and
// coordinator, so helpers fail the subtest and clock moves stay in it.
func (e *env) sub(t *testing.T) *env {
	copied := *e
	copied.t = t
	copied.clock = &clock{now: time.Now().UTC().Truncate(time.Second)}
	copied.coord = copied.coordinator(copied.admin)
	return &copied
}

// logLines is what the code under test logged.
type logLines struct {
	mu    sync.Mutex
	lines strings.Builder
}

func (l *logLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lines.String()
}

// logs collects what is logged under the env's context from now on.
func (e *env) logs() *logLines {
	logged := &logLines{}
	e.ctx = ctrllog.IntoContext(e.ctx, funcr.New(func(_, args string) {
		logged.mu.Lock()
		defer logged.mu.Unlock()
		logged.lines.WriteString(args + "\n")
	}, funcr.Options{}))
	return logged
}

func (e *env) coordinator(api client.Client) *Coordinator {
	return &Coordinator{Client: api, Registry: testRegistry(e.t), Sites: e.sites, Config: Config{Principals: testPrincipals()}, Now: e.clock.Now}
}

// device creates a discovered Device ready for operations.
func (e *env) device(name, uuid, key string) *inventory.Device {
	e.t.Helper()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: inventory.DeviceSpec{
		ClaimRef:   inventory.LocalReference{Name: "claim-" + name},
		Identity:   inventory.DeviceIdentity{Model: "example", Serial: "serial-" + name, SystemUUID: uuid},
		BMC:        &inventory.BMC{Endpoint: "https://192.0.2.10:443"},
		Interfaces: []inventory.Interface{{Name: "primary", MACAddress: macFor(name)}},
	}}
	if err := e.admin.Create(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	e.discover(device, key, e.clock.Now())
	return device
}

// beginDeletion deletes a Device that a finalizer holds. The deletion changes
// its generation, so discovery is no longer current for it.
func (e *env) beginDeletion(device *inventory.Device) {
	e.t.Helper()
	current := &inventory.Device{}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), current); err != nil {
		e.t.Fatal(err)
	}
	current.Finalizers = append(current.Finalizers, "example.com/hold")
	if err := e.admin.Update(e.ctx, current); err != nil {
		e.t.Fatal(err)
	}
	if err := e.admin.Delete(e.ctx, current); err != nil {
		e.t.Fatal(err)
	}
}

// requireDeleting requires that the operation was refused because its Device
// is being deleted, and sent nothing.
func (e *env) requireDeleting(operation ops.Operation) {
	e.t.Helper()
	status := e.requirePhase(operation, ops.PhaseFailed, ReasonDeviceNotActive)
	if !strings.Contains(status.Message, "being deleted") || status.Admission != nil {
		e.t.Fatalf("status = %+v, want a refusal that says the Device is being deleted", status)
	}
}

var macs sync.Map

func macFor(name string) string {
	value, _ := macs.LoadOrStore(name, fmt.Sprintf("02:00:00:00:%02x:%02x", len(name), int(name[len(name)-1])))
	return value.(string)
}

// discover records a successful discovery, as BMC discovery would.
func (e *env) discover(device *inventory.Device, key string, at time.Time) {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		e.t.Fatal(err)
	}
	observed := metav1.NewTime(at)
	device.Status.Discovery = &inventory.DeviceDiscovery{
		TLS: &inventory.ObservedTLS{ObservedAt: observed, Endpoint: device.Spec.BMC.Endpoint, PublicKeySHA256: key},
		Inventory: &inventory.ObservedInventory{ObservedAt: observed, Endpoint: device.Spec.BMC.Endpoint, Systems: []inventory.ObservedSystem{{
			ID: "System-1", UUID: device.Spec.Identity.SystemUUID, Storage: harnessStorage(device),
		}}},
	}
	device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, Reason: "Matched", ObservedGeneration: device.Generation, LastTransitionTime: observed}}
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// settle reconciles until nothing changes.
func (e *env) settle(name string) Outcome {
	e.t.Helper()
	return settleWith(e.t, e.ctx, e.coord, name)
}

func settleWith(t *testing.T, ctx context.Context, coord *Coordinator, name string) Outcome {
	t.Helper()
	for range 60 {
		outcome, err := coord.Reconcile(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if !outcome.Changed {
			return outcome
		}
	}
	t.Fatalf("reconcile of %s did not settle", name)
	return Outcome{}
}

func (e *env) custody(name string) *ops.DeviceCustody {
	e.t.Helper()
	custody := &ops.DeviceCustody{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: name}, custody); err != nil {
		e.t.Fatal(err)
	}
	return custody
}

// verified creates a Device and its custody, holder None.
func (e *env) verified(name, uuid, key string) *inventory.Device {
	e.t.Helper()
	device := e.device(name, uuid, key)
	e.sites.report(name, 0)
	e.settle(name)
	if custody := e.custody(name); custody.Spec.Holder.Type != ops.HolderNone {
		e.t.Fatalf("custody is not free: %+v", custody.Spec)
	}
	return device
}

func envelope(device *inventory.Device, user string, authority ops.Authority) ops.OperationEnvelope {
	return ops.OperationEnvelope{Creator: ops.Creator{Username: user, UID: user + "-uid"}, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: authority}
}

func service(reason string) ops.Authority {
	return ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: reason}}
}

func allocated(name string) ops.Authority {
	return ops.Authority{AllocationRef: &ops.LocalReference{Name: name}}
}

// create creates an object. An operation without a device-uid label gets
// its Device's UID, as the operation's creator records it; a test that
// needs another value sets the label itself.
func (e *env) create(object client.Object) {
	e.t.Helper()
	if operation, ok := object.(ops.Operation); ok && operation.GetLabels()[ops.LabelDeviceUID] == "" {
		device := &inventory.Device{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: operation.Envelope().DeviceRef.Name}, device); err == nil {
			labelDevice(operation, string(device.UID))
		}
	}
	if err := e.admin.Create(e.ctx, object); err != nil {
		e.t.Fatal(err)
	}
}

// admitted is the admission record the coordinator writes to an operation
// before custody names it.
func admitted(fence int64) *ops.OperationAdmission { return &ops.OperationAdmission{Fence: fence} }

// markAdmitted gives an operation the admission record the coordinator
// would have written, as one admitted before custody was lost.
func (e *env) markAdmitted(operation ops.Operation, fence int64) {
	e.t.Helper()
	operation.OperationStatus().Admission = admitted(fence)
	if err := e.admin.Status().Update(e.ctx, operation); err != nil {
		e.t.Fatal(err)
	}
}

// labelDevice sets an object's device-uid label.
func labelDevice(object client.Object, uid string) {
	labels := object.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ops.LabelDeviceUID] = uid
	object.SetLabels(labels)
}

func (e *env) staffOp(device *inventory.Device, input string) *DeviceTestStaffOperation {
	e.t.Helper()
	operation := &DeviceTestStaffOperation{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-staff-", Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(device, staffUser, service("qualification")), Input: input}}
	e.create(operation)
	return operation
}

func (e *env) providerOp(device *inventory.Device, allocation, input string) *DeviceTestProviderOperation {
	e.t.Helper()
	operation := &DeviceTestProviderOperation{ObjectMeta: metav1.ObjectMeta{Name: allocation + "-test-" + input, Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(device, providerUser, allocated(allocation)), Input: input}}
	e.create(operation)
	return operation
}

func (e *env) installation(device *inventory.Device, allocation, request string) *ops.DeviceInstallation {
	e.t.Helper()
	operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(allocation, request), Namespace: "default", Labels: map[string]string{ops.LabelInstallationUID: request}}, Spec: ops.DeviceInstallationSpec{
		OperationEnvelope: envelope(device, providerUser, allocated(allocation)),
		Image:             ops.ImageInput{Name: "debian-12", Digest: imageDigest}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
	}}
	e.create(operation)
	return operation
}

func (e *env) wipe(device *inventory.Device, allocation string, step int32) *ops.DeviceWipe {
	e.t.Helper()
	e.ensureAllocation(device, allocation)
	operation := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: WipeName(allocation, step), Namespace: "default"}, Spec: ops.DeviceWipeSpec{
		OperationEnvelope: envelope(device, releaseUser, allocated(allocation)), Step: step, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: policyDigest},
		BootInterface: "primary", Assurance: ops.AssuranceClear, Drives: e.wipePlan(device, allocation),
	}}
	e.create(operation)
	return operation
}

// ipClaim creates a stand-in IPAM claim for an operation, with the given
// phase and address.
func (e *env) ipClaim(name, operation, kind, phase, address string) *unstructured.Unstructured {
	e.t.Helper()
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(bootaddress.GVK)
	claim.SetNamespace("default")
	claim.SetName(name)
	claim.SetLabels(map[string]string{bootaddress.OperationLabel: operation, bootaddress.KindLabel: kind})
	claim.Object["spec"] = map[string]any{"className": "provisioning", "reclaimPolicy": "Delete"}
	if err := e.admin.Create(e.ctx, claim); err != nil {
		e.t.Fatal(err)
	}
	claim.Object["status"] = map[string]any{"phase": phase, "address": address}
	if err := e.admin.Status().Update(e.ctx, claim); err != nil {
		e.t.Fatal(err)
	}
	return claim
}

// namedWipe creates a wipe with an explicit name, such as a retry's.
func (e *env) namedWipe(device *inventory.Device, allocation, name string, step int32) *ops.DeviceWipe {
	e.t.Helper()
	e.ensureAllocation(device, allocation)
	operation := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: ops.DeviceWipeSpec{
		OperationEnvelope: envelope(device, releaseUser, allocated(allocation)), Step: step, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: policyDigest},
		BootInterface: "primary", Assurance: ops.AssuranceClear, Drives: e.wipePlan(device, allocation),
	}}
	e.create(operation)
	return operation
}

// status reads an operation's status.
func (e *env) status(operation ops.Operation) ops.OperationStatus {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
		e.t.Fatal(err)
	}
	return *operation.OperationStatus()
}

func (e *env) requirePhase(operation ops.Operation, phase ops.Phase, reason string) ops.OperationStatus {
	e.t.Helper()
	status := e.status(operation)
	if status.Phase != phase || (reason != "" && status.Reason != reason) {
		e.t.Fatalf("%s: phase %s reason %s (%s), want %s %s", operation.GetName(), status.Phase, status.Reason, status.Message, phase, reason)
	}
	return status
}

func reference(kind string, operation ops.Operation) ops.OperationReference {
	return ops.OperationReference{Kind: kind, Name: operation.GetName()}
}

// result reports a site result for the active operation.
func (e *env) result(device string, phase ops.Phase, evidence string) error {
	e.t.Helper()
	active := e.custody(device).Spec.ActiveOperation
	if active == nil {
		e.t.Fatalf("%s has no active operation", device)
	}
	var raw []byte
	if evidence != "" {
		raw = []byte(evidence)
	}
	return e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device, Operation: active.OperationReference, Fence: active.Fence, Phase: phase, Evidence: raw})
}

// allocation creates a MachineCapacity for the Device and a MachineAllocation
// naming it, as the allocator will in Increment C.
func (e *env) allocation(device *inventory.Device, name, phase string, configure ...func(*metal.MachineAllocationSpec)) *metal.MachineAllocation {
	e.t.Helper()
	capacityName := "capacity-" + name
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: capacityName, Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
	if err := e.admin.Create(e.ctx, capacity); err != nil && !apierrors.IsAlreadyExists(err) {
		e.t.Fatal(err)
	}
	allocation := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{
		metal.LabelMachineUID: uid(901), metal.LabelConsumerUID: uid(900), metal.LabelDeviceUID: string(device.UID)}}, Spec: metal.MachineAllocationSpec{
		ConsumerRef:        metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"},
		MachineRef:         metal.AllocatedMachineReference{Namespace: "default", Name: "machine-" + name},
		MachineCapacityRef: metal.NamespacedReference{Namespace: "default", Name: capacityName},
		DeviceRef:          metal.AllocatedDeviceReference{Name: device.Name},
		Accepted: metal.AcceptedContract{MachineClassRef: metal.ContentReference{Name: "class-example", Generation: 1, Digest: policyDigest}, MachineOfferingRef: metal.ContentReference{Name: "offering-example", Generation: 1, Digest: policyDigest}, MachineProfileRef: metal.ContentReference{Name: "profile-example", Generation: 1, Digest: policyDigest},
			CPU: metal.CPURequirement{Architecture: "amd64", Cores: 2}, Memory: metal.MemoryRequirement{Capacity: "2Gi"}},
		Authority: metal.AllocationAuthority{Principal: "fixture", Decision: "fixture-" + name},
		CleaningPolicy: ops.PinnedCleaningPolicy{CleaningPolicyReference: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: policyDigest}, Spec: ops.CleaningPolicySpec{
			Assurance: ops.AssuranceClear,
			Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
				Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}},
		}},
		BootInterface: "primary",
		TargetDisks:   []string{"disk-0"},
	}}
	drives, err := cleaning.Manifest(allocation.Spec.CleaningPolicy.Spec, harnessStorage(device))
	if err != nil {
		e.t.Fatal(err)
	}
	allocation.Spec.Drives = drives
	for _, change := range configure {
		change(&allocation.Spec)
	}
	e.create(allocation)
	if phase != "" {
		allocation.Status.Phase = phase
		if err := e.admin.Status().Update(e.ctx, allocation); err != nil {
			e.t.Fatal(err)
		}
	}
	return allocation
}

func uid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// deviceUID is the live Device's incarnation, as an allocation's
// device-uid label records it.
func (e *env) deviceUID(name string) types.UID {
	e.t.Helper()
	device := &inventory.Device{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: name}, device); err != nil {
		e.t.Fatal(err)
	}
	return device.UID
}

// harnessStorage is the one drive fixture discovery reports for a Device.
func harnessStorage(device *inventory.Device) *inventory.ObservedStorage {
	return &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{{ID: "Storage/1/Drives/0", SerialNumber: "EXAMPLE-SN-" + device.Name, Model: "EXAMPLE-NVME",
		Firmware: "EX1", Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 2 << 30}}}
}

// plan is what the shared planner makes for a wipe of the allocation now.
func (e *env) wipePlan(device *inventory.Device, allocation string) []ops.PlannedDrive {
	e.t.Helper()
	pinned := &metal.MachineAllocation{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: allocation}, pinned); err != nil {
		// A wipe for an allocation the test never created: plan the one
		// harness drive under the harness policy.
		pinned.Spec.CleaningPolicy.Spec = ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
			Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}}}
		pinned.Spec.Drives, _ = cleaning.Manifest(pinned.Spec.CleaningPolicy.Spec, harnessStorage(device))
	}
	plan, err := cleaning.Plan(pinned.Spec.CleaningPolicy.Spec, pinned.Spec.Drives, harnessStorage(device), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return plan
}

// ensureAllocation creates the releasing allocation a wipe names, when the
// test has not, because wipe admission plans from it.
func (e *env) ensureAllocation(device *inventory.Device, name string) {
	e.t.Helper()
	err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: name}, &metal.MachineAllocation{})
	if apierrors.IsNotFound(err) {
		e.allocation(device, name, "Releasing")
		return
	}
	if err != nil {
		e.t.Fatal(err)
	}
}
