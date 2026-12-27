package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site/fixture"
)

// These tests check each guard of a wipe request on its own, on stored
// objects alone. The tests with a real API server and a site run whole
// requests.

// wipingSite is one site that network-boots and overwrites NVMe drives.
type wipingSite struct {
	custody.Sites
	methods []custody.OfferedMethod
	unknown bool
}

func (wipingSite) Serving(*inventory.Device) []string { return []string{siteName} }

func (s wipingSite) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return s.methods, !s.unknown, nil
}

func (wipingSite) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return custody.WipeCapability{Protocols: []ops.DriveProtocol{ops.ProtocolNVMe}, Methods: []ops.CleaningMethod{ops.MethodOverwrite}, MaxDrives: httpsboot.MaxEraseDisks}, nil
}

// storedWipe is a free server and a wipe request for it, as stored objects.
// Tests change the objects before they build the allocator.
type storedWipe struct {
	t        *testing.T
	device   *inventory.Device
	custody  *ops.DeviceCustody
	capacity *fleetv1.MachineCapacity
	policy   *ops.CleaningPolicy
	request  *ops.DeviceWipeRequest
	others   []client.Object
	// absent is an object that is not stored.
	absent client.Object
	// unread names a kind of read, as "<verb> <type>". One such read fails,
	// after readable of them worked, so only the guard on that read sees it.
	unread    string
	readable  int
	configure func(*Allocator)
	api       client.Client
	allocator *Allocator
}

func newStoredWipe(t *testing.T) *storedWipe {
	key := namespace + "/server-example-001"
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: namespace, UID: types.UID(uid(1))}, Spec: inventory.DeviceSpec{
		Identity: inventory.DeviceIdentity{Model: "example", Serial: "serial-example-001", SystemUUID: uid(101)}, Interfaces: []inventory.Interface{{Name: "primary", MACAddress: "02:00:00:00:00:01"}}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{UUID: uid(101), Storage: fixture.Drives(key, fixture.Target{Disks: []string{"disk-0"}})}}}}
	s := &storedWipe{t: t, device: device, policy: examplePolicy(namespace), request: newWipeRequest("wipe-a", device),
		custody: &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: device.Name, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
			Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: device.Name}, Holder: ops.Holder{Type: ops.HolderNone}, Fence: 4}},
		capacity: &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-" + device.Name, Namespace: namespace},
			Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: device.Name}, DeviceRef: &fleetv1.LocalReference{Name: device.Name}, CleaningPolicyRef: fleetv1.LocalReference{Name: "example-cleaning"}}}}
	s.request.UID, s.request.CreationTimestamp = types.UID(uid(2)), metav1.Now()
	return s
}

// reads fails one of the reads unread names, after readable of them worked.
func (s *storedWipe) reads(verb string, object any) error {
	if s.unread != verb+" "+strings.TrimPrefix(fmt.Sprintf("%T", object), "*v1alpha1.") {
		return nil
	}
	if s.readable > 0 {
		s.readable--
		return nil
	}
	s.unread = ""
	return errors.New("synthetic: not readable")
}

func (s *storedWipe) build() {
	s.t.Helper()
	var objects []client.Object
	for _, object := range append([]client.Object{s.device, s.custody, s.capacity, s.policy, s.request}, s.others...) {
		if object != s.absent {
			objects = append(objects, object)
		}
	}
	s.api = fake.NewClientBuilder().WithScheme(scheme(s.t)).WithObjects(objects...).WithStatusSubresource(&ops.DeviceWipeRequest{}, &ops.DeviceWipe{}).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if err := s.reads("get", object); err != nil {
				return err
			}
			return api.Get(ctx, key, object, options...)
		},
		List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if err := s.reads("list", list); err != nil {
				return err
			}
			return api.List(ctx, list, options...)
		},
	}).Build()
	principals := custody.Principals{custody.CreatorMetalProvider: {{Username: providerUser}}, custody.CreatorReleaseController: {{Username: releaseUser}}}
	s.allocator = &Allocator{Provider: s.api, Releaser: s.api, ReleaseCreator: ops.Creator{Username: releaseUser, UID: uid(802)}, Namespace: namespace, BootInterface: "primary",
		Sites:   wipingSite{methods: custody.NetworkBootOnly},
		Custody: &custody.Coordinator{Client: s.api, Config: custody.Config{Namespace: namespace, Principals: principals}}}
	if s.configure != nil {
		s.configure(s.allocator)
	}
}

// pass runs one pass over the request and returns it as stored.
func (s *storedWipe) pass() (*ops.DeviceWipeRequest, error) {
	s.t.Helper()
	_, err := s.allocator.WipeFreeServer(context.Background(), client.ObjectKeyFromObject(s.request))
	got := &ops.DeviceWipeRequest{}
	if err := s.api.Get(context.Background(), client.ObjectKeyFromObject(s.request), got); err != nil {
		s.t.Fatal(err)
	}
	return got, err
}

// wipes counts the stored wipes.
func (s *storedWipe) wipes() int {
	s.t.Helper()
	var list ops.DeviceWipeList
	if err := s.api.List(context.Background(), &list); err != nil {
		s.t.Fatal(err)
	}
	return len(list.Items)
}

// accepted runs the request's acceptance, so change can then change what was
// accepted.
func (s *storedWipe) accepted() {
	s.t.Helper()
	s.build()
	got, err := s.pass()
	if err != nil || got.Status.Phase != ops.WipeRequestWiping || got.Status.Acceptance == nil {
		s.t.Fatalf("request = %+v, %v, want it accepted", got.Status, err)
	}
	s.request = got
}

// rebuild stores the objects again, as the test left them.
func (s *storedWipe) rebuild() {
	s.t.Helper()
	for _, object := range append([]client.Object{s.device, s.custody, s.capacity, s.policy, s.request}, s.others...) {
		object.SetResourceVersion("")
	}
	s.build()
}

// succeed records on the wipe and on custody that the wipe ran and proved
// each drive.
func (s *storedWipe) succeed(wipe *ops.DeviceWipe) {
	s.t.Helper()
	digest, err := custody.SpecDigest(wipe.Spec)
	if err != nil {
		s.t.Fatal(err)
	}
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "erased", CompletedAt: now}}, PolicyDigest: wipe.Spec.Policy.Digest}
	for _, drive := range wipe.Spec.Drives {
		evidence.WipedDisks = append(evidence.WipedDisks, drive.Name)
		evidence.Drives = append(evidence.Drives, ops.DriveWipeEvidence{Name: drive.Name, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes,
			Method: ops.MethodOverwrite, Verify: ops.VerifyFull, OverwrittenBytes: drive.CapacityBytes, VerifiedBytes: drive.CapacityBytes})
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		s.t.Fatal(err)
	}
	fence := s.custody.Spec.Fence + 1
	wipe.Status = ops.OperationStatus{Phase: ops.PhaseSucceeded, Fence: fence, Admission: &ops.OperationAdmission{Fence: fence}, AdmittedAt: &now, FinishedAt: &now, InputDigest: digest, Evidence: &runtime.RawExtension{Raw: raw}}
	s.custody.Spec.Fence = fence
	s.custody.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: fence, Phase: ops.PhaseSucceeded, FinishedAt: now, Evidence: &runtime.RawExtension{Raw: raw}}
}

// ranWipe makes the request's first wipe, and records that it ran and proved
// each drive.
func (s *storedWipe) ranWipe() *ops.DeviceWipe {
	s.t.Helper()
	s.accepted()
	made, err := s.pass()
	if err != nil || len(made.Status.Wipes) != 1 {
		s.t.Fatalf("request = %+v, %v, want one wipe", made.Status, err)
	}
	s.request = made
	wipe := &ops.DeviceWipe{}
	if err := s.api.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil {
		s.t.Fatal(err)
	}
	s.succeed(wipe)
	s.others = append(s.others, wipe)
	return wipe
}

// TestAWipeRequestStopsForAnotherOperation fails the request's first wipe.
// The request makes its next one only if nothing else ran, or runs, since.
func TestAWipeRequestStopsForAnotherOperation(t *testing.T) {
	type spec = ops.DeviceCustodySpec
	operation := func(kind string) ops.OperationReference { return ops.OperationReference{Kind: kind, Name: "other-a"} }
	// The site can report a deadline too, and then the fence did not rise.
	running := func(kind string) func(*spec) {
		return func(c *spec) {
			c.Fence++
			c.LastResult.Reason = custody.ReasonDeadlineExceeded
			c.Holder = ops.Holder{Type: ops.HolderService}
			c.ActiveOperation = &ops.ActiveOperation{OperationReference: operation(kind), Fence: c.Fence, Phase: ops.PhaseDispatched}
		}
	}
	ended := func(kind string) func(*spec) {
		return func(c *spec) {
			c.Fence++
			result := &ops.OperationResult{OperationReference: operation(kind), Fence: c.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.Now()}
			if kind == "DeviceBMCReset" {
				c.LastBMCResult, c.LastResult.Reason = result, custody.ReasonDeadlineExceeded
			} else {
				c.LastResult = result
			}
		}
	}
	unaccepted := func(reason string) func(*spec) {
		return func(c *spec) { c.Fence, c.LastResult.Reason = c.Fence+1, reason }
	}
	for name, test := range map[string]struct {
		change func(*spec)
		wipes  int
		ended  bool
	}{
		"nothing ran":                        {func(*spec) {}, 2, false},
		"the wipe passed its deadline":       {unaccepted(custody.ReasonDeadlineExceeded), 2, false},
		"the wipe's evidence was refused":    {unaccepted(custody.ReasonInvalidEvidence), 2, false},
		"the fence rose and nothing says so": {func(c *spec) { c.Fence++ }, 1, true},
		"an installation runs":               {running("DeviceInstallation"), 1, true},
		"a disk wipe runs":                   {running("DeviceDiskWipe"), 1, true},
		"a BMC reset runs":                   {running("DeviceBMCReset"), 1, true},
		"an installation ended":              {ended("DeviceInstallation"), 1, true},
		"a disk wipe ended":                  {ended("DeviceDiskWipe"), 1, true},
		"a BMC reset ended":                  {ended("DeviceBMCReset"), 1, true},
		"custody still names the wipe": {func(c *spec) {
			c.ActiveOperation, c.LastResult = &ops.ActiveOperation{OperationReference: c.LastResult.OperationReference, Fence: c.Fence, Phase: ops.PhaseAdmitted}, nil
		}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStoredWipe(t)
			wipe := s.ranWipe()
			wipe.Status.Phase, wipe.Status.Evidence = ops.PhaseFailed, nil
			s.custody.Spec.LastResult.Phase, s.custody.Spec.LastResult.Evidence = ops.PhaseFailed, nil
			test.change(&s.custody.Spec)
			s.rebuild()
			got, err := s.pass()
			if err != nil || len(got.Status.Wipes) != test.wipes || s.wipes() != test.wipes || got.Status.Phase.Ended() != test.ended || (test.ended && got.Status.Reason != WipeRequestServerChanged) {
				t.Fatalf("request = %+v, %v, want %d wipes, ended %v", got.Status, err, test.wipes, test.ended)
			}
		})
	}
}

// TestAProvenWipeOutlivesAFailedRead cannot read the capacity after the wipe
// proved the server clean. The request reads it again until the staff expiry,
// and then ends. A capacity that gives no pin ends it at once.
func TestAProvenWipeOutlivesAFailedRead(t *testing.T) {
	stored := func(t *testing.T, change func(*Allocator)) *storedWipe {
		s := newStoredWipe(t)
		cleaning.StorageOf(s.device).Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
		s.capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: "primary", TargetDiskSerial: cleaning.StorageOf(s.device).Drives[0].SerialNumber}
		s.configure = func(a *Allocator) { a.PhysicalHTTPS = true }
		s.ranWipe()
		s.configure = func(a *Allocator) {
			a.PhysicalHTTPS = true
			change(a)
		}
		return s
	}
	for _, unread := range []string{"list MachineCapacityList", "get CleaningPolicy"} {
		t.Run(unread, func(t *testing.T) {
			s := stored(t, func(*Allocator) {})
			s.unread = unread
			s.rebuild()
			if got, err := s.pass(); err == nil || got.Status.Phase != ops.WipeRequestWiping || len(got.Status.Wipes) != 1 {
				t.Fatalf("request = %+v, %v, want another try", got.Status, err)
			}
			if got, err := s.pass(); err != nil || got.Status.Phase != ops.WipeRequestSucceeded {
				t.Fatalf("request = %+v, %v, want Succeeded", got.Status, err)
			}
		})
	}
	for name, test := range map[string]struct {
		change func(*Allocator)
		unread string
		says   string
	}{
		"still unreadable after the expiry": {func(a *Allocator) { a.Now = func() time.Time { return time.Now().Add(time.Hour) } }, "list MachineCapacityList", "could not be read within"},
		"the server is allocation-only":     {func(a *Allocator) { a.AllocationOnly = func(string) bool { return true } }, "", "cannot be read as the allocator reads it"},
	} {
		t.Run(name, func(t *testing.T) {
			s := stored(t, test.change)
			s.unread = test.unread
			s.rebuild()
			if got, err := s.pass(); err != nil || got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonWipeUnproven || !strings.Contains(got.Status.Message, test.says) || s.wipes() != 1 {
				t.Fatalf("request = %+v, %v, want Failed that says %q", got.Status, err, test.says)
			}
		})
	}
}
