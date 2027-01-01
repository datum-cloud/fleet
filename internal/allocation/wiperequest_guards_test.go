package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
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
	registry, err := custody.DefaultRegistry()
	if err != nil {
		s.t.Fatal(err)
	}
	s.allocator = &Allocator{Provider: s.api, Releaser: s.api, ReleaseCreator: ops.Creator{Username: releaseUser, UID: uid(802)}, Namespace: namespace, BootInterface: "primary",
		Sites:   wipingSite{methods: custody.NetworkBootOnly},
		Custody: &custody.Coordinator{Client: s.api, Registry: registry, Config: custody.Config{Namespace: namespace, Principals: principals}}}
	if s.configure != nil {
		s.configure(s.allocator)
	}
	s.allocator.Custody.Now = s.allocator.Now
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

// TestAWipeRequestIsAcceptedOnlyForAServerItShowsFree changes one thing about
// a server whose request is otherwise accepted. The request then fails with
// nothing accepted, or stays Pending where a record cannot be read.
func TestAWipeRequestIsAcceptedOnlyForAServerItShowsFree(t *testing.T) {
	another := func(s *storedWipe, change func(*ops.DeviceWipeRequest)) {
		other := newWipeRequest("wipe-b", s.device)
		other.Status = ops.DeviceWipeRequestStatus{Phase: ops.WipeRequestWiping, Acceptance: &ops.WipeRequestAcceptance{}}
		if change != nil {
			change(other)
		}
		s.others = append(s.others, other)
	}
	occupant := func(phase string) client.Object {
		return &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-a", Namespace: namespace, Labels: map[string]string{fleetv1.LabelDeviceUID: uid(1)}},
			Spec: fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: "server-example-001"}}, Status: fleetv1.MachineAllocationStatus{Phase: phase}}
	}
	const accept, wait = "", RecoveryUndecided
	for name, test := range map[string]struct {
		change func(*storedWipe)
		want   string
		says   string
	}{
		"nothing":                        {func(*storedWipe) {}, accept, ""},
		"no service request":             {func(s *storedWipe) { s.request.Spec.Authority.ServiceRequest = nil }, RecoveryAuthorityInvalid, ""},
		"a blank reason":                 {func(s *storedWipe) { s.request.Spec.Authority.ServiceRequest.Reason = " " }, RecoveryAuthorityInvalid, ""},
		"an allocation as its authority": {func(s *storedWipe) { s.request.Spec.Authority.AllocationRef = &ops.LocalReference{Name: "alloc-a"} }, RecoveryAuthorityInvalid, ""},
		"no Device":                      {func(s *storedWipe) { s.absent = s.device }, custody.ReasonDeviceIdentityMismatch, "does not exist"},
		"a Device that cannot be read":   {func(s *storedWipe) { s.unread = "get Device" }, wait, "the Device could not be read"},
		"no recorded system UUID":        {func(s *storedWipe) { s.device.Spec.Identity.SystemUUID, s.request.Spec.ExpectedSystemUUID = "", "" }, RecoverySystemUUIDMismatch, ""},
		"no custody":                     {func(s *storedWipe) { s.absent = s.custody }, WipeRequestNotFree, "has no custody"},
		"custody that cannot be read":    {func(s *storedWipe) { s.unread = "get DeviceCustody" }, wait, "custody could not be read"},
		"custody of an earlier Device":   {func(s *storedWipe) { s.custody.Labels[ops.LabelDeviceUID] = uid(9) }, custody.ReasonDeviceIdentityMismatch, "earlier incarnation"},
		"custody that is being deleted": {func(s *storedWipe) {
			now := metav1.Now()
			s.custody.DeletionTimestamp, s.custody.Finalizers = &now, []string{ops.CustodyFinalizer}
		}, WipeRequestNotFree, "being deleted"},
		"a holder": {func(s *storedWipe) { s.custody.Spec.Holder = ops.Holder{Type: ops.HolderService} }, WipeRequestNotFree, "the holder is Service"},
		"an operation that runs": {func(s *storedWipe) {
			s.custody.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceDiskWipe", Name: "diskwipe-a"}, Fence: 4}
		}, custody.ReasonOperationInProgress, "diskwipe-a"},
		"an active allocation":              {func(s *storedWipe) { s.others = append(s.others, occupant(fleetv1.AllocationActive)) }, WipeRequestNotFree, "alloc-a still names the server"},
		"a pending allocation":              {func(s *storedWipe) { s.others = append(s.others, occupant("")) }, WipeRequestNotFree, "alloc-a shows"},
		"allocations that cannot be read":   {func(s *storedWipe) { s.unread = "list MachineAllocationList" }, wait, "the allocations that name the Device"},
		"an adoption that cannot be read":   {func(s *storedWipe) { s.unread = "list MachineCapacityList" }, wait, "may adopt the Device"},
		"other custody that cannot be read": {func(s *storedWipe) { s.unread = "list DeviceCustodyList" }, wait, "whether a customer uses the server"},
		"requests that cannot be read":      {func(s *storedWipe) { s.unread = "list DeviceWipeRequestList" }, wait, "the other wipe requests"},
		"wipes that cannot be read":         {func(s *storedWipe) { s.unread = "get DeviceWipe" }, wait, "the wipes the request would make"},
		"capacities that cannot be counted": {func(s *storedWipe) { s.unread, s.readable = "list MachineCapacityList", 1 }, wait, "the server's capacity"},
		"a policy that cannot be read":      {func(s *storedWipe) { s.unread = "get CleaningPolicy" }, wait, "the server's capacity"},
		"another request that runs":         {func(s *storedWipe) { another(s, nil) }, WipeRequestInProgress, "wipe-b"},
		"another request that ended": {func(s *storedWipe) {
			another(s, func(r *ops.DeviceWipeRequest) { r.Status.Phase = ops.WipeRequestFailed })
		}, accept, ""},
		"another request, not accepted": {func(s *storedWipe) {
			another(s, func(r *ops.DeviceWipeRequest) { r.Status = ops.DeviceWipeRequestStatus{} })
		}, accept, ""},
		"a request for another server": {func(s *storedWipe) {
			another(s, func(r *ops.DeviceWipeRequest) { r.Spec.DeviceRef.Name = "server-example-002" })
		}, accept, ""},
		"two capacities": {func(s *storedWipe) {
			second := s.capacity.DeepCopyObject().(*fleetv1.MachineCapacity)
			second.Name = "capacity-second"
			s.others = append(s.others, second)
		}, RecoveryNoCleaningPolicy, "2 capacities"},
		"no capacity":        {func(s *storedWipe) { s.absent = s.capacity }, RecoveryNoCleaningPolicy, "no capacity names"},
		"no cleaning policy": {func(s *storedWipe) { s.absent = s.policy }, RecoveryNoCleaningPolicy, "does not exist"},
		"an allocation-only server": {func(s *storedWipe) {
			s.configure = func(a *Allocator) { a.AllocationOnly = func(string) bool { return true } }
		}, RecoveryNothingCanWipe, "allocation-only"},
		"no boot interface": {func(s *storedWipe) { s.configure = func(a *Allocator) { a.BootInterface = "" } }, RecoveryNothingCanWipe, "no boot interface"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStoredWipe(t)
			test.change(s)
			s.build()
			got, err := s.pass()
			if err != nil {
				t.Fatal(err)
			}
			want := ops.WipeRequestFailed
			switch test.want {
			case accept:
				want = ops.WipeRequestWiping
			case wait:
				want = ops.WipeRequestPending
			}
			if got.Status.Phase != want || got.Status.Reason != test.want || !strings.Contains(got.Status.Message, test.says) || (got.Status.Acceptance != nil) != (test.want == accept) {
				t.Fatalf("request = %+v, want %s %s that says %q", got.Status, want, test.want, test.says)
			}
		})
	}
}

// TestAnAcceptedWipeRequestMakesNoWipeForAServerThatChanged changes one thing
// after the acceptance. The request fails and makes no wipe, or tries again
// where a record cannot be read.
func TestAnAcceptedWipeRequestMakesNoWipeForAServerThatChanged(t *testing.T) {
	const retry = "retry"
	unread := func(what string, readable int) func(*storedWipe) {
		return func(s *storedWipe) { s.unread, s.readable = what, readable }
	}
	for name, test := range map[string]struct {
		change func(*storedWipe)
		want   string
	}{
		"nothing":                       {func(*storedWipe) {}, ""},
		"no acceptance":                 {func(s *storedWipe) { s.request.Status.Acceptance = nil }, custody.ReasonWipeRequestMismatch},
		"the Device is gone":            {func(s *storedWipe) { s.absent = s.device }, custody.ReasonDeviceIdentityMismatch},
		"the Device was recorded again": {func(s *storedWipe) { s.device.UID = types.UID(uid(9)) }, custody.ReasonDeviceIdentityMismatch},
		"the Device cannot be read":     {unread("get Device", 0), retry},
		"custody is gone":               {func(s *storedWipe) { s.absent = s.custody }, WipeRequestNotFree},
		"custody cannot be read":        {unread("get DeviceCustody", 0), retry},
		"an operation ran":              {func(s *storedWipe) { s.custody.Spec.Fence++ }, WipeRequestServerChanged},
		"boot addresses come from claims": {func(s *storedWipe) {
			s.configure = func(a *Allocator) { a.BootAddresses = &bootaddress.Claimer{Class: "provisioning"} }
		}, WipeRequestBootAddressClaims},
		"the capacity is gone": {func(s *storedWipe) { s.absent = s.capacity }, WipeRequestServerChanged},
		"a second capacity names the Device": {func(s *storedWipe) {
			second := s.capacity.DeepCopyObject().(*fleetv1.MachineCapacity)
			second.Name = "capacity-second"
			s.others = append(s.others, second)
		}, WipeRequestServerChanged},
		"the capacities cannot be counted":  {unread("list MachineCapacityList", 0), retry},
		"the capacity cannot be read again": {unread("list MachineCapacityList", 1), retry},
		"the server is allocation-only": {func(s *storedWipe) {
			s.configure = func(a *Allocator) { a.AllocationOnly = func(string) bool { return true } }
		}, WipeRequestServerChanged},
		"the cleaning policy changed":         {func(s *storedWipe) { s.policy.Spec.Rules[0].TimePerTiB.Duration *= 2 }, WipeRequestServerChanged},
		"the boot interface changed":          {func(s *storedWipe) { s.configure = func(a *Allocator) { a.BootInterface = "secondary" } }, WipeRequestServerChanged},
		"a drive was replaced":                {func(s *storedWipe) { cleaning.StorageOf(s.device).Drives[0].SerialNumber = "EXAMPLE-REPLACED" }, WipeRequestServerChanged},
		"the accepted policy cleans no drive": {func(s *storedWipe) { s.request.Status.Acceptance.Pin.CleaningPolicy.Spec.Rules = nil }, custody.ReasonDriveUncovered},
		"the site offers no network boot": {func(s *storedWipe) {
			s.configure = func(a *Allocator) {
				a.Sites = wipingSite{methods: []custody.OfferedMethod{{Method: ops.DeliveryVirtualMedia}}}
			}
		}, custody.ReasonNoWipeMethod},
		"the site's methods are not known": {func(s *storedWipe) { s.configure = func(a *Allocator) { a.Sites = wipingSite{unknown: true} } }, retry},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStoredWipe(t)
			s.accepted()
			test.change(s)
			s.rebuild()
			got, err := s.pass()
			if test.want == "" {
				if err != nil || got.Status.Phase != ops.WipeRequestWiping || len(got.Status.Wipes) != 1 || got.Status.Wipes[0].Fence != 4 || s.wipes() != 1 {
					t.Fatalf("request = %+v, %v, want one wipe at custody's fence", got.Status, err)
				}
				return
			}
			if len(got.Status.Wipes) != 0 || s.wipes() != 0 {
				t.Fatalf("request = %+v, want no wipe", got.Status)
			}
			if test.want == retry {
				if err == nil || got.Status.Phase != ops.WipeRequestWiping {
					t.Fatalf("request = %+v, %v, want another try", got.Status, err)
				}
				return
			}
			if err != nil || got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != test.want {
				t.Fatalf("request = %+v, %v, want Failed %s", got.Status, err, test.want)
			}
		})
	}
}

// TestNothingElseRanSinceTheRequestLooked is each change of custody that
// shows another operation ran, and each that the request's own wipe makes.
func TestNothingElseRanSinceTheRequestLooked(t *testing.T) {
	result := func(kind, name string, fence int64) *ops.OperationResult {
		return &ops.OperationResult{OperationReference: ops.OperationReference{Kind: kind, Name: name}, Fence: fence, Phase: ops.PhaseFailed}
	}
	own := func(fence int64) *ops.OperationResult { return result("DeviceWipe", "wipe-a-wipe-1", fence) }
	late := own(5)
	late.Reason = custody.ReasonDeadlineExceeded
	made := []ops.RequestWipe{{Name: "wipe-a-wipe-1", Step: 1, Fence: 4}}
	refused := append(slices.Clone(made), ops.RequestWipe{Name: "wipe-a-wipe-2", Step: 2, Fence: 5})
	reset := func(name string, fence int64, phase ops.Phase, reason string) ops.DeviceBMCReset {
		return ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: ops.OperationStatus{Phase: phase, Reason: reason, Admission: &ops.OperationAdmission{Fence: fence}}}
	}
	late6 := result("DeviceBMCReset", "reset-a", 6)
	late6.Reason = custody.ReasonDeadlineExceeded
	for name, test := range map[string]struct {
		wipes []ops.RequestWipe
		spec  ops.DeviceCustodySpec
		ran   bool
		// resets are the Device's stored BMC resets.
		resets []ops.DeviceBMCReset
	}{
		"nothing since the acceptance":         {nil, ops.DeviceCustodySpec{Fence: 4}, false, nil},
		"an operation since the acceptance":    {nil, ops.DeviceCustodySpec{Fence: 5}, true, nil},
		"the wipe was not admitted":            {made, ops.DeviceCustodySpec{Fence: 4}, false, nil},
		"the wipe ended":                       {made, ops.DeviceCustodySpec{Fence: 5, LastResult: own(5)}, false, nil},
		"the wipe passed its deadline":         {made, ops.DeviceCustodySpec{Fence: 6, LastResult: late}, false, nil},
		"no result":                            {made, ops.DeviceCustodySpec{Fence: 5}, true, nil},
		"the result of another wipe":           {made, ops.DeviceCustodySpec{Fence: 5, LastResult: result("DeviceWipe", "wipe-b-wipe-1", 5)}, true, nil},
		"the result of another kind":           {made, ops.DeviceCustodySpec{Fence: 5, LastResult: result("DeviceInstallation", "wipe-a-wipe-1", 5)}, true, nil},
		"a result from before the wipe":        {made, ops.DeviceCustodySpec{Fence: 5, LastResult: own(4)}, true, nil},
		"operations after the wipe":            {made, ops.DeviceCustodySpec{Fence: 7, LastResult: own(5)}, true, nil},
		"a BMC operation after the wipe":       {made, ops.DeviceCustodySpec{Fence: 6, LastResult: own(5), LastBMCResult: result("DeviceBMCReset", "reset-a", 6)}, false, nil},
		"a BMC operation from before the wipe": {made, ops.DeviceCustodySpec{Fence: 5, LastResult: own(5), LastBMCResult: result("DeviceBMCReset", "reset-a", 3)}, false, nil},
		"a BMC reset since the acceptance":     {nil, ops.DeviceCustodySpec{Fence: 5, LastBMCResult: result("DeviceBMCReset", "reset-a", 5)}, false, nil},
		"a BMC reset that passed its deadline": {made, ops.DeviceCustodySpec{Fence: 7, LastResult: own(5), LastBMCResult: late6}, false, nil},
		"a deadline of the wipe, then a reset": {made, ops.DeviceCustodySpec{Fence: 7, LastResult: late, LastBMCResult: result("DeviceBMCReset", "reset-a", 7)}, false, nil},
		"a BMC reset after a refused wipe":     {refused, ops.DeviceCustodySpec{Fence: 6, LastResult: own(5), LastBMCResult: result("DeviceBMCReset", "reset-a", 6)}, false, nil},
		"another kind in the BMC's record":     {made, ops.DeviceCustodySpec{Fence: 6, LastResult: own(5), LastBMCResult: result("DeviceOther", "other-a", 6)}, true, nil},
		"a rise before a BMC reset":            {made, ops.DeviceCustodySpec{Fence: 7, LastResult: own(5), LastBMCResult: result("DeviceBMCReset", "reset-b", 7)}, true, nil},
		"an operation and a BMC reset":         {made, ops.DeviceCustodySpec{Fence: 7, LastResult: result("DeviceDiskWipe", "diskwipe-a", 6), LastBMCResult: result("DeviceBMCReset", "reset-a", 7)}, true, nil},
		"two BMC resets": {made, ops.DeviceCustodySpec{Fence: 7, LastResult: own(5), LastBMCResult: result("DeviceBMCReset", "reset-b", 7)}, false,
			[]ops.DeviceBMCReset{reset("reset-a", 6, ops.PhaseSucceeded, ""), reset("reset-b", 7, ops.PhaseSucceeded, "")}},
		"two BMC resets, one past its deadline": {made, ops.DeviceCustodySpec{Fence: 8, LastResult: own(5), LastBMCResult: result("DeviceBMCReset", "reset-b", 8)}, false,
			[]ops.DeviceBMCReset{reset("reset-a", 6, ops.PhaseFailed, custody.ReasonDeadlineExceeded)}},
		"a BMC reset that has not ended": {made, ops.DeviceCustodySpec{Fence: 7, LastResult: own(5), LastBMCResult: result("DeviceBMCReset", "reset-b", 7)}, true,
			[]ops.DeviceBMCReset{reset("reset-a", 6, ops.PhaseDispatched, "")}},
		"a disk wipe at a fence a BMC reset also recorded": {nil, ops.DeviceCustodySpec{Fence: 5, LastResult: result("DeviceDiskWipe", "diskwipe-a", 5)}, true,
			[]ops.DeviceBMCReset{reset("reset-a", 5, ops.PhaseFailed, "")}},
	} {
		t.Run(name, func(t *testing.T) {
			request := &ops.DeviceWipeRequest{Status: ops.DeviceWipeRequestStatus{Acceptance: &ops.WipeRequestAcceptance{Fence: 4}, Wipes: test.wipes}}
			if got := custody.RanSince(request, request.Status.Wipes, test.resets, &test.spec); (got != "") != test.ran {
				t.Fatalf("RanSince = %q, want a change %v", got, test.ran)
			}
		})
	}
}

// TestAWipeRequestEndsOnlyAsItsWipeShows ends the request's wipe in each way,
// or changes what its proof rests on. Only a wipe that is the request's own
// and is custody's current proof frees the server. The manager serves
// physical customers, so the proof must also be one the allocator takes.
func TestAWipeRequestEndsOnlyAsItsWipeShows(t *testing.T) {
	const retry, next = "retry", "next"
	refused := func(reason string) func(*storedWipe, *ops.DeviceWipe) {
		return func(s *storedWipe, wipe *ops.DeviceWipe) {
			wipe.Status = ops.OperationStatus{Phase: ops.PhaseFailed, Reason: reason}
			s.custody.Spec.Fence, s.custody.Spec.LastResult = 4, nil
		}
	}
	failed := func(reason string, evidence *runtime.RawExtension) func(*storedWipe, *ops.DeviceWipe) {
		return func(s *storedWipe, wipe *ops.DeviceWipe) {
			wipe.Status.Phase, wipe.Status.Reason, wipe.Status.Evidence = ops.PhaseFailed, reason, evidence
			s.custody.Spec.LastResult.Phase, s.custody.Spec.LastResult.Evidence = ops.PhaseFailed, evidence
		}
	}
	proves := func(change func(*ops.WipeEvidence)) func(*storedWipe, *ops.DeviceWipe) {
		return func(s *storedWipe, wipe *ops.DeviceWipe) {
			var evidence ops.WipeEvidence
			if err := json.Unmarshal(wipe.Status.Evidence.Raw, &evidence); err != nil {
				t.Fatal(err)
			}
			change(&evidence)
			raw, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			wipe.Status.Evidence.Raw, s.custody.Spec.LastResult.Evidence = raw, &runtime.RawExtension{Raw: raw}
		}
	}
	proofEnded := func(s *storedWipe, wipe *ops.DeviceWipe) {
		s.custody.Spec.WipeProof = &ops.WipeProof{Wipe: wipe.Name, Fence: wipe.Status.Fence, Ended: "synthetic: a drive of the server was read in another server"}
	}
	unread := func(what string) func(*storedWipe, *ops.DeviceWipe) {
		return func(s *storedWipe, _ *ops.DeviceWipe) { s.unread = what }
	}
	for name, test := range map[string]struct {
		change func(*storedWipe, *ops.DeviceWipe)
		// want is the reason the request fails with, or retry, next for
		// another wipe, or empty for a success.
		want string
		// simulated is a manager that serves no physical customers.
		simulated bool
	}{
		"it proves the server clean":                         {func(*storedWipe, *ops.DeviceWipe) {}, "", false},
		"it names no request":                                {func(_ *storedWipe, wipe *ops.DeviceWipe) { wipe.Spec.WipeRequest = nil }, WipeRequestNameTaken, false},
		"it names another request":                           {func(_ *storedWipe, wipe *ops.DeviceWipe) { wipe.Spec.WipeRequest.Name = "wipe-b" }, WipeRequestNameTaken, false},
		"it is an earlier request's":                         {func(_ *storedWipe, wipe *ops.DeviceWipe) { wipe.Labels[ops.LabelWipeRequestUID] = uid(9) }, WipeRequestNameTaken, false},
		"its evidence names no drive":                        {proves(func(e *ops.WipeEvidence) { e.Drives = nil }), custody.ReasonWipeUnproven, false},
		"its proof ended":                                    {proofEnded, next, false},
		"its evidence names no drive, on a simulated server": {change: proves(func(e *ops.WipeEvidence) { e.Drives = nil }), want: custody.ReasonWipeUnproven, simulated: true},
		"it missed a part of a drive, and its proof ended": {func(s *storedWipe, wipe *ops.DeviceWipe) {
			proves(func(e *ops.WipeEvidence) { e.Drives[0].OverwrittenBytes-- })(s, wipe)
			proofEnded(s, wipe)
		}, custody.ReasonWipeUnproven, false},
		"it missed a part of a drive":      {proves(func(e *ops.WipeEvidence) { e.Drives[0].OverwrittenBytes-- }), custody.ReasonWipeUnproven, false},
		"custody is gone":                  {func(s *storedWipe, _ *ops.DeviceWipe) { s.absent = s.custody }, custody.ReasonWipeUnproven, false},
		"custody cannot be read":           {unread("get DeviceCustody"), retry, false},
		"an operation ran after it":        {func(s *storedWipe, _ *ops.DeviceWipe) { s.custody.Spec.Fence += 2 }, WipeRequestServerChanged, false},
		"the Device is gone":               {func(s *storedWipe, _ *ops.DeviceWipe) { s.absent = s.device }, custody.ReasonWipeUnproven, false},
		"the Device cannot be read":        {unread("get Device"), retry, false},
		"the cleaning policy is gone":      {func(s *storedWipe, _ *ops.DeviceWipe) { s.absent = s.policy }, custody.ReasonWipeUnproven, false},
		"the cleaning policy changed":      {func(s *storedWipe, _ *ops.DeviceWipe) { s.policy.Spec.Rules[0].TimePerTiB.Duration *= 2 }, custody.ReasonWipeUnproven, false},
		"it was refused":                   {refused(custody.ReasonAdoptedDevice), custody.ReasonAdoptedDevice, false},
		"it was refused for its plan":      {refused(custody.ReasonPlanMismatch), next, false},
		"no worker of the site takes it":   {failed(custody.ReasonUnsupportedKind, nil), custody.ReasonUnsupportedKind, false},
		"an older site refuses it":         {failed(custody.ReasonTargetUnsupported, nil), custody.ReasonTargetUnsupported, false},
		"a worker refused it, nothing ran": {failed(custody.ReasonTargetUnsupported, &runtime.RawExtension{Raw: []byte(`{"policyDigest":"sha256:aa","window":{"opened":true,"closed":true}}`)}), custody.ReasonTargetUnsupported, false},
		"a worker refused it and erased":   {failed(custody.ReasonTargetUnsupported, &runtime.RawExtension{Raw: []byte(`{"drives":[{"name":"disk-0"}],"window":{"opened":true,"closed":true}}`)}), next, false},
		"a worker refused it midway":       {failed(custody.ReasonTargetUnsupported, &runtime.RawExtension{Raw: []byte(`{"steps":[]}`)}), next, false},
		"a worker started it and failed":   {failed(custody.ReasonUnsupportedKind, &runtime.RawExtension{Raw: []byte(`{"steps":[]}`)}), next, false},
		"it failed":                        {failed("Synthetic", nil), next, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStoredWipe(t)
			cleaning.StorageOf(s.device).Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
			s.capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: "primary", TargetDiskSerial: cleaning.StorageOf(s.device).Drives[0].SerialNumber}
			s.configure = func(a *Allocator) { a.PhysicalHTTPS = !test.simulated }
			s.accepted()
			made, err := s.pass()
			if err != nil || len(made.Status.Wipes) != 1 {
				t.Fatalf("request = %+v, %v, want one wipe", made.Status, err)
			}
			s.request = made
			wipe := &ops.DeviceWipe{}
			if err := s.api.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil {
				t.Fatal(err)
			}
			s.succeed(wipe)
			test.change(s, wipe)
			s.readAt(time.Now().Add(time.Minute))
			s.others = append(s.others, wipe)
			s.rebuild()
			got, err := s.pass()
			switch test.want {
			case "":
				if err != nil || got.Status.Phase != ops.WipeRequestSucceeded {
					t.Fatalf("request = %+v, %v, want Succeeded", got.Status, err)
				}
			case retry:
				if err == nil || got.Status.Phase != ops.WipeRequestWiping || len(got.Status.Wipes) != 1 {
					t.Fatalf("request = %+v, %v, want another try", got.Status, err)
				}
			case next:
				if err != nil || got.Status.Phase != ops.WipeRequestWiping || len(got.Status.Wipes) != 2 || s.wipes() != 2 {
					t.Fatalf("request = %+v, %v, want a second wipe", got.Status, err)
				}
			default:
				if err != nil || got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != test.want || len(got.Status.Wipes) != 1 || s.wipes() != 1 {
					t.Fatalf("request = %+v, %v, want Failed %s after one wipe", got.Status, err, test.want)
				}
			}
		})
	}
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

// TestAWipeRequestMakesNoMoreWipesThanItsBound records the last wipe a
// request may make. Neither its failure nor a direct call makes another.
func TestAWipeRequestMakesNoMoreWipesThanItsBound(t *testing.T) {
	s := newStoredWipe(t)
	s.accepted()
	for step := int32(1); step <= ops.MaxRequestWipes; step++ {
		s.request.Status.Wipes = append(s.request.Status.Wipes, ops.RequestWipe{Name: custody.WipeName(s.request.Name, step), Step: step, Fence: 4})
	}
	last := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: custody.WipeName(s.request.Name, ops.MaxRequestWipes), Namespace: namespace, Labels: map[string]string{ops.LabelWipeRequestUID: string(s.request.UID)}},
		Spec: ops.DeviceWipeSpec{WipeRequest: &ops.LocalReference{Name: s.request.Name}}, Status: ops.OperationStatus{Phase: ops.PhaseFailed, Reason: custody.ReasonPlanMismatch}}
	s.others = append(s.others, last)
	full := s.request.DeepCopy()
	for name, test := range map[string]struct {
		step func() error
		says string
	}{
		"its last wipe failed": {func() error { _, err := s.pass(); return err }, "the last of 3"},
		"a direct call": {func() error {
			_, err := s.allocator.startRequestWipe(context.Background(), s.request, ops.MaxRequestWipes+1)
			return err
		}, "made its last wipe"},
	} {
		t.Run(name, func(t *testing.T) {
			s.request = full.DeepCopy()
			s.rebuild()
			if err := s.api.Get(context.Background(), client.ObjectKeyFromObject(s.request), s.request); err != nil {
				t.Fatal(err)
			}
			if err := test.step(); err != nil {
				t.Fatal(err)
			}
			got := &ops.DeviceWipeRequest{}
			if err := s.api.Get(context.Background(), client.ObjectKeyFromObject(s.request), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonWipeFailed || !strings.Contains(got.Status.Message, test.says) || len(got.Status.Wipes) != ops.MaxRequestWipes || s.wipes() != 1 {
				t.Fatalf("request = %+v, want Failed %s and no other wipe", got.Status, custody.ReasonWipeFailed)
			}
		})
	}
}

// TestARecordedWipeWaitsForAnUnreadableDevice records a wipe whose create was
// lost. A Device that cannot be read is not one that is gone, so the request
// does not end.
func TestARecordedWipeWaitsForAnUnreadableDevice(t *testing.T) {
	s := newStoredWipe(t)
	s.accepted()
	s.request.Status.Wipes = []ops.RequestWipe{{Name: custody.WipeName(s.request.Name, 1), Step: 1, Fence: 4}}
	s.unread = "get Device"
	s.rebuild()
	if got, err := s.pass(); err == nil || got.Status.Phase != ops.WipeRequestWiping || s.wipes() != 0 {
		t.Fatalf("request = %+v, %v, want another try", got.Status, err)
	}
	if got, err := s.pass(); err != nil || got.Status.Phase != ops.WipeRequestWiping || s.wipes() != 1 {
		t.Fatalf("request = %+v, %v, want the recorded wipe", got.Status, err)
	}
}

// TestALostWipeEndsItsRequestUnlessItRuns deletes the Device of a recorded
// wipe that does not exist. Only that wipe, still running in custody, keeps
// the request from ending.
func TestALostWipeEndsItsRequestUnlessItRuns(t *testing.T) {
	for name, want := range map[string]ops.WipeRequestPhase{"wipe-a-wipe-1": ops.WipeRequestWiping, "wipe-b-wipe-1": ops.WipeRequestFailed} {
		t.Run(name, func(t *testing.T) {
			s := newStoredWipe(t)
			s.accepted()
			s.request.Status.Wipes = []ops.RequestWipe{{Name: "wipe-a-wipe-1", Step: 1, Fence: 4}}
			s.custody.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: name}, Fence: 5}
			s.absent = s.device
			s.rebuild()
			if got, err := s.pass(); err != nil || got.Status.Phase != want || s.wipes() != 0 {
				t.Fatalf("request = %+v, %v, want %s", got.Status, err, want)
			}
		})
	}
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
		"a BMC reset runs":                   {running("DeviceBMCReset"), 1, false},
		"another release wipe runs":          {running("DeviceWipe"), 1, true},
		"an installation ended":              {ended("DeviceInstallation"), 1, true},
		"a disk wipe ended":                  {ended("DeviceDiskWipe"), 1, true},
		"a BMC reset ended":                  {ended("DeviceBMCReset"), 2, false},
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
			s.readAt(time.Now().Add(time.Minute))
			s.rebuild()
			got, err := s.pass()
			if err != nil || len(got.Status.Wipes) != test.wipes || s.wipes() != test.wipes || got.Status.Phase.Ended() != test.ended || (test.ended && got.Status.Reason != WipeRequestServerChanged) {
				t.Fatalf("request = %+v, %v, want %d wipes, ended %v", got.Status, err, test.wipes, test.ended)
			}
		})
	}
}

// readAt records that discovery read the server.
func (s *storedWipe) readAt(at time.Time) {
	s.device.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(at)
	s.discovered(metav1.ConditionTrue, "InventoryRead")
}

func (s *storedWipe) discovered(status metav1.ConditionStatus, reason string) {
	apimeta.SetStatusCondition(&s.device.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: status, Reason: reason, ObservedGeneration: s.device.Generation})
}

// bmcReset stores a BMC reset of the server, admitted at fence, or not yet
// admitted when fence is 0.
func (s *storedWipe) bmcReset(name string, fence int64, phase ops.Phase) *ops.DeviceBMCReset {
	reset := &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(s.device.UID)}}, Status: ops.OperationStatus{Phase: phase}}
	reset.Spec.DeviceRef.Name = s.device.Name
	if fence != 0 {
		reset.Status.Admission = &ops.OperationAdmission{Fence: fence}
	}
	s.others = append(s.others, reset)
	return reset
}

// failedWipe is a request whose first wipe failed at now, with a clock the
// test moves.
func failedWipe(t *testing.T) (*storedWipe, *time.Time) {
	now := time.Now().Truncate(time.Second)
	s := newStoredWipe(t)
	s.configure = func(a *Allocator) { a.Now = func() time.Time { return now } }
	wipe := s.ranWipe()
	finished := metav1.NewTime(now)
	wipe.Status.Phase, wipe.Status.Evidence, wipe.Status.FinishedAt = ops.PhaseFailed, nil, &finished
	s.custody.Spec.LastResult.Phase, s.custody.Spec.LastResult.Evidence, s.custody.Spec.LastResult.FinishedAt = ops.PhaseFailed, nil, finished
	return s, &now
}

// TestAWipeRequestWaitsForTheBMC fails the request's first wipe and leaves
// the BMC not ready for another. The request waits, says for what, and uses
// no wipe. Once the server is read again it makes the next one.
func TestAWipeRequestWaitsForTheBMC(t *testing.T) {
	admit := func(s *storedWipe) {
		c := &s.custody.Spec
		c.Fence++
		c.Holder = ops.Holder{Type: ops.HolderService}
		c.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceBMCReset", Name: "reset-a"}, Fence: c.Fence, Phase: ops.PhaseDispatched}
	}
	for name, test := range map[string]struct {
		arrange func(*storedWipe, time.Time)
		says    string
	}{
		"a reset is pending": {func(s *storedWipe, now time.Time) {
			s.readAt(now.Add(time.Second))
			s.bmcReset("reset-a", 0, ops.PhasePending)
		}, "DeviceBMCReset reset-a has not ended"},
		"a reset runs": {func(s *storedWipe, now time.Time) {
			s.readAt(now.Add(time.Second))
			admit(s)
		}, "DeviceBMCReset reset-a is running"},
		"discovery reports a fault": {func(s *storedWipe, now time.Time) {
			s.readAt(now.Add(time.Second))
			s.discovered(metav1.ConditionFalse, custody.ReasonBMCSystemUnanswered)
		}, custody.ReasonBMCSystemUnanswered},
		"no read since the wipe": {func(s *storedWipe, now time.Time) { s.readAt(now.Add(-time.Minute)) }, "since wipe wipe-a-wipe-1 ended"},
		"no read since the reset": {func(s *storedWipe, now time.Time) {
			s.readAt(now.Add(time.Minute))
			c := &s.custody.Spec
			c.Fence++
			c.LastBMCResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceBMCReset", Name: "reset-a"}, Fence: c.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(now.Add(2 * time.Minute))}
		}, "since DeviceBMCReset reset-a ended"},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := failedWipe(t)
			test.arrange(s, *now)
			s.rebuild()
			got, err := s.pass()
			if err != nil || got.Status.Phase != ops.WipeRequestWiping || got.Status.Reason != WipeRequestWaitingForBMC || !strings.Contains(got.Status.Message, test.says) || len(got.Status.Wipes) != 1 || s.wipes() != 1 {
				t.Fatalf("request = %+v, %v, want it to wait for %q", got.Status, err, test.says)
			}
			if result, err := s.allocator.WipeFreeServer(context.Background(), client.ObjectKeyFromObject(s.request)); err != nil || result.Done || result.RequeueAfter <= 0 || result.RequeueAfter > wipeBMCRecheck {
				t.Fatalf("second pass = %+v, %v, want another look within %s", result, err, wipeBMCRecheck)
			}
			if again, _ := s.pass(); again.ResourceVersion != got.ResourceVersion {
				t.Fatal("a pass that changed nothing wrote the request")
			}

			// The reset ends and discovery reads the server.
			s.request = got
			c := &s.custody.Spec
			if c.ActiveOperation != nil {
				c.LastBMCResult = &ops.OperationResult{OperationReference: c.ActiveOperation.OperationReference, Fence: c.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(*now)}
				c.ActiveOperation, c.Holder = nil, ops.Holder{Type: ops.HolderNone}
			}
			for _, object := range s.others {
				if reset, ok := object.(*ops.DeviceBMCReset); ok {
					reset.Status.Phase = ops.PhaseCancelled
				}
			}
			s.readAt(now.Add(time.Hour))
			s.rebuild()
			if got, err := s.pass(); err != nil || got.Status.Phase != ops.WipeRequestWiping || got.Status.Reason != "" || len(got.Status.Wipes) != 2 || s.wipes() != 2 {
				t.Fatalf("request = %+v, %v, want its second wipe", got.Status, err)
			}
		})
	}
}

// TestAWaitingWipeRequestEnds ends the wait for the BMC: at its limit, for an
// allocation that took the server, and for another operation that ran.
func TestAWaitingWipeRequestEnds(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*storedWipe, *time.Time)
		reason string
	}{
		"just before the limit": {func(_ *storedWipe, now *time.Time) { *now = now.Add(wipeBMCWait - time.Second) }, ""},
		"at the limit":          {func(_ *storedWipe, now *time.Time) { *now = now.Add(wipeBMCWait) }, WipeRequestBMCNotReady},
		"an allocation holds the server": {func(s *storedWipe, _ *time.Time) {
			s.custody.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "machine-a"}}
		}, WipeRequestNotFree},
		"an allocation names the server": {func(s *storedWipe, _ *time.Time) {
			claim := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "machine-a", Namespace: namespace}}
			claim.Spec.DeviceRef.Name = s.device.Name
			claim.Labels = map[string]string{fleetv1.LabelDeviceUID: string(s.device.UID)}
			s.others = append(s.others, claim)
		}, WipeRequestNotFree},
		"a disk wipe ran": {func(s *storedWipe, now *time.Time) {
			c := &s.custody.Spec
			c.Fence++
			c.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceDiskWipe", Name: "diskwipe-a"}, Fence: c.Fence, Phase: ops.PhaseFailed, FinishedAt: metav1.NewTime(*now)}
		}, WipeRequestServerChanged},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := failedWipe(t)
			s.discovered(metav1.ConditionFalse, custody.ReasonBMCSystemUnanswered)
			test.change(s, now)
			s.rebuild()
			got, err := s.pass()
			if err != nil || got.Status.Phase.Ended() != (test.reason != "") || test.reason != "" && got.Status.Reason != test.reason || s.wipes() != 1 {
				t.Fatalf("request = %+v, %v, want it ended with %q", got.Status, err, test.reason)
			}
		})
	}
}

// TestARequestReadsTheServerAgainUnlessItsEraseFailed ends the first wipe
// with no discovery read since. Only an outcome that names the erase, which
// does not concern the BMC, goes on without one, and not after a reset.
func TestARequestReadsTheServerAgainUnlessItsEraseFailed(t *testing.T) {
	for name, test := range map[string]struct {
		cause ops.CauseReason
		reset bool
		wipes int
	}{
		"the erase failed":               {ops.CauseEraseFailed, false, 2},
		"the erase was not proven":       {ops.CauseEraseNotProven, false, 2},
		"the erase failed, then a reset": {ops.CauseEraseFailed, true, 1},
		"the server was unreachable":     {ops.CauseServerUnreachable, false, 1},
		"the eraser did not start":       {ops.CauseEraserNotStarted, false, 1},
		"an unknown cause":               {ops.CauseUnknown, false, 1},
		"no outcome":                     {"", false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := failedWipe(t)
			s.readAt(now.Add(-time.Minute))
			c := &s.custody.Spec
			c.LastResult.Reason = custody.ReasonStepFailed
			if test.cause != "" {
				c.LastResult.Outcome = &ops.Outcome{Result: ops.ResultFailed, Cause: &ops.OutcomeCause{Reason: test.cause}}
			}
			if test.reset {
				c.Fence++
				c.LastBMCResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceBMCReset", Name: "reset-a"}, Fence: c.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(now.Add(time.Second))}
			}
			s.rebuild()
			if got, err := s.pass(); err != nil || got.Status.Phase.Ended() || len(got.Status.Wipes) != test.wipes {
				t.Fatalf("request = %+v, %v, want %d wipes", got.Status, err, test.wipes)
			}
		})
	}
}

// TestAWaitSaysWhenTheBMCMustNotBeReset waits, and reaches the limit, with and
// without a wipe that may still be working on the server.
func TestAWaitSaysWhenTheBMCMustNotBeReset(t *testing.T) {
	for name, erasing := range map[string]bool{"a wipe may still be working": true, "no wipe may": false} {
		t.Run(name, func(t *testing.T) {
			s, now := failedWipe(t)
			ended := *now
			s.discovered(metav1.ConditionFalse, "AuthenticationFailed")
			wipe := s.others[0].(*ops.DeviceWipe)
			wipe.Status.Reason = custody.ReasonStepFailed
			if erasing {
				wipe.Spec.Drives[0].Attachment = ops.AttachmentRAIDController
				wipe.Spec.Drives[0].CapacityBytes, wipe.Spec.Drives[0].TimePerTiB = 10<<40, &metav1.Duration{Duration: time.Hour}
			}
			allowed, _ := custody.WipeTime(wipe.Spec.Drives[:1])
			if allowed <= wipeBMCWait && erasing {
				t.Fatalf("the drive's time %s is inside the wait", allowed)
			}
			hold := fmt.Sprintf("Wipe %s may still be working on the server until %s: do not reset the BMC before then.", wipe.Name, ended.Add(allowed).UTC().Format(time.RFC3339))
			s.rebuild()
			for _, at := range []time.Time{ended, ended.Add(wipeBMCWait)} {
				*now = at
				got, err := s.pass()
				message := got.Status.Message
				if err != nil || got.Status.Phase.Ended() != at.After(ended) || strings.Contains(message, hold) != erasing || strings.Contains(message, "do not reset") != erasing || !strings.Contains(message, "AuthenticationFailed") {
					t.Fatalf("request = %+v, %v, want it to name the wipe: %v", got.Status, err, erasing)
				}
				if got.Status.Phase.Ended() && (got.Status.Reason != WipeRequestBMCNotReady || !strings.Contains(message, "Correct what discovery reports")) {
					t.Fatalf("request = %+v", got.Status)
				}
			}
		})
	}
}

// TestAWipeRequestMadeDuringABMCResetWaits accepts a request while a reset
// holds the free server, and makes its first wipe once the reset ended.
func TestAWipeRequestMadeDuringABMCResetWaits(t *testing.T) {
	s := newStoredWipe(t)
	s.readAt(time.Now())
	c := &s.custody.Spec
	reset := ops.OperationReference{Kind: "DeviceBMCReset", Name: "reset-a"}
	c.Holder = ops.Holder{Type: ops.HolderService}
	c.ActiveOperation = &ops.ActiveOperation{OperationReference: reset, Fence: c.Fence, Phase: ops.PhaseDispatched}
	s.accepted()
	got, err := s.pass()
	if err != nil || got.Status.Reason != WipeRequestWaitingForBMC || len(got.Status.Wipes) != 0 {
		t.Fatalf("request = %+v, %v, want it to wait", got.Status, err)
	}
	s.request = got
	c.ActiveOperation, c.Holder = nil, ops.Holder{Type: ops.HolderNone}
	c.LastBMCResult = &ops.OperationResult{OperationReference: reset, Fence: c.Fence, Phase: ops.PhaseFailed, Reason: custody.ReasonDeadlineExceeded, FinishedAt: metav1.NewTime(time.Now().Add(time.Second))}
	c.Fence++
	s.readAt(time.Now().Add(time.Minute))
	s.rebuild()
	if got, err := s.pass(); err != nil || len(got.Status.Wipes) != 1 || s.wipes() != 1 {
		t.Fatalf("request = %+v, %v, want its first wipe", got.Status, err)
	}
}

// runsEarlier stores an installation that was admitted for an earlier record of
// the server, whose Device is gone, and that ends at the deadline.
func (s *storedWipe) runsEarlier(name string, deadline time.Time) *ops.DeviceInstallation {
	until := metav1.NewTime(deadline)
	earlier := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: uid(900)}},
		Status: ops.OperationStatus{Phase: ops.PhaseDispatched, Fence: 1, Admission: &ops.OperationAdmission{Fence: 1}, Deadline: &until, Snapshot: &ops.DeviceSnapshot{SystemUUID: s.device.Spec.Identity.SystemUUID}}}
	earlier.Spec.DeviceRef.Name = "server-example-old"
	s.others = append(s.others, earlier)
	return earlier
}

// TestAWipeRequestWaitsForAnEarlierRecordsOperation has an operation that may
// still run under an earlier record of the server, for longer than the request
// waits for a BMC. Before its first wipe and its second, the request waits until
// custody lets the server go, says for what and until when, and uses no wipe.
func TestAWipeRequestWaitsForAnEarlierRecordsOperation(t *testing.T) {
	for name, made := range map[string]int{"before the first wipe": 0, "before the second wipe": 1} {
		t.Run(name, func(t *testing.T) {
			var s *storedWipe
			var now *time.Time
			if made == 0 {
				at := time.Now().Truncate(time.Second)
				s, now = newStoredWipe(t), &at
				s.configure = func(a *Allocator) { a.Now = func() time.Time { return at } }
				s.accepted()
			} else {
				s, now = failedWipe(t)
			}
			start := *now
			s.runsEarlier("install-old", start.Add(10*time.Hour))
			s.readAt(start.Add(time.Second))
			s.rebuild()
			until := start.Add(10 * time.Hour).Add(s.allocator.Custody.SkewMargin())
			var first *ops.DeviceWipeRequest
			for _, at := range []time.Time{start, start.Add(wipeBMCWait + time.Minute), until.Add(-time.Second)} {
				*now = at
				got, err := s.pass()
				if err != nil || got.Status.Phase != ops.WipeRequestWiping || got.Status.Reason != WipeRequestWaitingForEarlierRun || len(got.Status.Wipes) != made || s.wipes() != made ||
					!strings.Contains(got.Status.Message, "DeviceInstallation install-old was admitted for an earlier record of this server") || !strings.Contains(got.Status.Message, until.UTC().Format(time.RFC3339)) {
					t.Fatalf("%s after the start: request = %+v, %v, want it to wait", at.Sub(start), got.Status, err)
				}
				if first == nil {
					first = got
				} else if got.ResourceVersion != first.ResourceVersion {
					t.Fatal("a pass that changed nothing wrote the request")
				}
				if result, err := s.allocator.WipeFreeServer(context.Background(), client.ObjectKeyFromObject(s.request)); err != nil || result.RequeueAfter <= 0 || result.RequeueAfter > min(wipeBMCRecheck, until.Sub(at)) {
					t.Fatalf("pass = %+v, %v, want another look by then", result, err)
				}
			}
			*now = until
			if got, err := s.pass(); err != nil || got.Status.Phase != ops.WipeRequestWiping || got.Status.Reason != "" || len(got.Status.Wipes) != made+1 || s.wipes() != made+1 {
				t.Fatalf("request = %+v, %v, want its next wipe", got.Status, err)
			}
		})
	}
}

// TestAWaitForAnEarlierRecordsOperationEnds ends that wait for a server that is
// claimed. A BMC that is not ready once it is over gets its own four hours.
func TestAWaitForAnEarlierRecordsOperationEnds(t *testing.T) {
	t.Run("claimed", func(t *testing.T) {
		s, now := failedWipe(t)
		s.runsEarlier("install-old", now.Add(10*time.Hour))
		s.custody.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "machine-a"}}
		s.rebuild()
		if got, err := s.pass(); err != nil || got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != WipeRequestNotFree || s.wipes() != 1 {
			t.Fatalf("request = %+v, %v, want it ended", got.Status, err)
		}
	})
	// The operation's record says how it ended, or still that it runs, and the
	// four hours count from then. Each step is a manager that just started.
	const deadline = 10 * time.Hour
	for name, test := range map[string]struct {
		phase ops.Phase
		// ended is when its record says it ended, after the start.
		ended func(held time.Duration) time.Duration
		// from is when the four hours begin.
		from func(held time.Duration) time.Duration
	}{
		"then the BMC, still recorded as running": {phase: ops.PhaseDispatched, from: func(held time.Duration) time.Duration { return held }},
		"then the BMC, ended at its deadline":     {ops.PhaseFailed, func(held time.Duration) time.Duration { return held }, func(held time.Duration) time.Duration { return held }},
		"then the BMC, ended by a late manager":   {ops.PhaseFailed, func(held time.Duration) time.Duration { return held + time.Hour }, func(held time.Duration) time.Duration { return held }},
		"then the BMC, ended early by its site":   {ops.PhaseSucceeded, func(time.Duration) time.Duration { return 6 * time.Hour }, func(time.Duration) time.Duration { return 6 * time.Hour }},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := failedWipe(t)
			start := *now
			earlier := s.runsEarlier("install-old", start.Add(deadline))
			s.discovered(metav1.ConditionFalse, custody.ReasonBMCSystemUnanswered)
			held := deadline + s.allocator.Custody.SkewMargin()
			from := test.from(held)
			step := func(at time.Duration, want string) {
				t.Helper()
				*now = start.Add(at)
				s.rebuild()
				got, err := s.pass()
				if err != nil || got.Status.Reason != want || s.wipes() != 1 {
					t.Fatalf("%s after the start: request = %+v, %v, want %s", at, got.Status, err, want)
				}
				s.request = got
			}
			step(from-time.Second, WipeRequestWaitingForEarlierRun)
			if test.ended != nil {
				finished := metav1.NewTime(start.Add(test.ended(held)))
				earlier.Status.Phase, earlier.Status.Reason, earlier.Status.FinishedAt = test.phase, custody.ReasonDeadlineExceeded, &finished
			}
			step(from, WipeRequestWaitingForBMC)
			step(from+wipeBMCWait-time.Second, WipeRequestWaitingForBMC)
			step(from+wipeBMCWait, WipeRequestBMCNotReady)
		})
	}
}

// TestAResetThatEndsDuringTheAcceptanceIsReadAfter ends a BMC reset between the
// acceptance's read of custody and its record. The first wipe then waits for a
// discovery read after that reset.
func TestAResetThatEndsDuringTheAcceptanceIsReadAfter(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	s := newStoredWipe(t)
	s.readAt(now.Add(-time.Minute))
	ends := now.Add(10 * time.Second)
	s.configure = func(a *Allocator) {
		// The clock moves while the acceptance makes its reads.
		calls := 0
		a.Now = func() time.Time { calls++; return now.Add(time.Duration(calls) * 5 * time.Second) }
	}
	s.accepted()
	c := &s.custody.Spec
	c.LastBMCResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceBMCReset", Name: "reset-a"}, Fence: c.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(ends)}
	s.rebuild()
	if got, err := s.pass(); err != nil || got.Status.Reason != WipeRequestWaitingForBMC || s.wipes() != 0 {
		t.Fatalf("request = %+v, %v, want it to wait for a read after the reset", got.Status, err)
	}
}

// TestAWipeRequestMadeDuringABMCResetKeepsAProof accepts a request while a reset
// runs on a server that a wipe already proved clean. The reset hides the proof.
// Once it ended, the request ends with no wipe, unless something may have used
// the server since that proof.
func TestAWipeRequestMadeDuringABMCResetKeepsAProof(t *testing.T) {
	// The proof is an hour old, so it is older than what the cases add.
	const age = time.Hour
	for name, test := range map[string]struct {
		change func(s *storedWipe, proven time.Time)
		// raised has the reset end at its deadline, which raises the fence.
		raised bool
		wiped  bool
	}{
		"the reset succeeded":        {},
		"the reset passed its limit": {raised: true},
		"an installation ran since": {change: func(s *storedWipe, _ time.Time) {
			s.custody.Spec.Fence++
			s.custody.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-a"}, Fence: s.custody.Spec.Fence, Phase: ops.PhaseFailed, FinishedAt: metav1.Now()}
		}, wiped: true},
		"one of its drives was used elsewhere": {change: func(s *storedWipe, _ time.Time) {
			s.custody.Spec.WipeProof = &ops.WipeProof{Wipe: "wipe-old", Fence: s.custody.Spec.Fence, Ended: "a drive was in another server"}
		}, wiped: true},
		"an allocation-only customer had it since": {change: func(s *storedWipe, proven time.Time) {
			held := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "machine-a", Namespace: namespace, CreationTimestamp: metav1.NewTime(proven.Add(time.Minute))}, Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationReleased}}
			held.Spec.DeviceRef.Name, held.Spec.AllocationOnly = s.device.Name, true
			s.others = append(s.others, held)
		}, wiped: true},
		"an allocation-only customer had it before": {change: func(s *storedWipe, proven time.Time) {
			held := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "machine-a", Namespace: namespace, CreationTimestamp: metav1.NewTime(proven.Add(-time.Hour))}, Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationReleased}}
			held.Spec.DeviceRef.Name, held.Spec.AllocationOnly = s.device.Name, true
			s.others = append(s.others, held)
		}},
		"an earlier record's operation ended since": {change: func(s *storedWipe, proven time.Time) {
			earlier, finished := s.runsEarlier("install-old", proven.Add(age)), metav1.NewTime(proven.Add(time.Minute))
			earlier.Status.Phase, earlier.Status.FinishedAt = ops.PhaseSucceeded, &finished
		}, wiped: true},
		"an earlier record's operation ended before": {change: func(s *storedWipe, proven time.Time) {
			earlier, finished := s.runsEarlier("install-old", proven.Add(age)), metav1.NewTime(proven.Add(-time.Minute))
			earlier.Status.Phase, earlier.Status.FinishedAt = ops.PhaseSucceeded, &finished
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStoredWipe(t)
			s.provenBy("wipe-old")
			c := &s.custody.Spec
			proven := time.Now().Add(-age).Truncate(time.Second)
			c.LastResult.FinishedAt = metav1.NewTime(proven)
			if test.change != nil {
				test.change(s, proven)
			}
			reset := ops.OperationReference{Kind: "DeviceBMCReset", Name: "reset-a"}
			c.Fence++
			c.Holder = ops.Holder{Type: ops.HolderService}
			c.ActiveOperation = &ops.ActiveOperation{OperationReference: reset, Fence: c.Fence, Phase: ops.PhaseDispatched}
			s.accepted()
			got, err := s.pass()
			if err != nil || got.Status.Reason != WipeRequestWaitingForBMC {
				t.Fatalf("request = %+v, %v, want it to wait for the reset", got.Status, err)
			}
			s.request = got
			c.ActiveOperation, c.Holder = nil, ops.Holder{Type: ops.HolderNone}
			c.LastBMCResult = &ops.OperationResult{OperationReference: reset, Fence: c.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(time.Now().Add(time.Second))}
			if test.raised {
				c.LastBMCResult.Phase, c.LastBMCResult.Reason = ops.PhaseFailed, custody.ReasonDeadlineExceeded
				c.Fence++
			}
			s.readAt(time.Now().Add(time.Minute))
			s.rebuild()
			got, err = s.pass()
			switch {
			case err != nil:
				t.Fatal(err)
			case test.wiped && (got.Status.Phase != ops.WipeRequestWiping || len(got.Status.Wipes) != 1 || s.wipes() != 1):
				t.Fatalf("request = %+v, want its first wipe", got.Status)
			case !test.wiped && (got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != WipeRequestAlreadyWiped || !strings.Contains(got.Status.Message, "wipe-old") || s.wipes() != 0):
				t.Fatalf("request = %+v, want it ended by the proof", got.Status)
			}
		})
	}
}

// provenBy records a wipe of that name as custody's current proof.
func (s *storedWipe) provenBy(name string) {
	s.t.Helper()
	serial := cleaning.StorageOf(s.device).Drives[0].SerialNumber
	raw, err := json.Marshal(ops.WipeEvidence{Drives: []ops.DriveWipeEvidence{{Name: "disk-0", SerialNumber: serial}}})
	if err != nil {
		s.t.Fatal(err)
	}
	s.custody.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: name}, Fence: s.custody.Spec.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.Now(), Evidence: &runtime.RawExtension{Raw: raw}}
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
