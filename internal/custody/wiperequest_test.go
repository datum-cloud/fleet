package custody

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
)

// freeDevice is a Device with one discovered drive, named and identified by n.
func freeDevice(name, uuid, serial, drive string) *inventory.Device {
	return &inventory.Device{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
		Spec:       inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uuid, Serial: serial}},
		Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{
			UUID: uuid, SerialNumber: serial, Storage: &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{{ID: "disk-0", SerialNumber: drive}}},
		}}}}},
	}
}

func TestInUseElsewhereFindsACustomerThatCustodyDoesNotShow(t *testing.T) {
	device := freeDevice("node7", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7")
	allocation := func(name, deviceName string, phase string, drives ...string) *metal.MachineAllocation {
		allocation := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Status: metal.MachineAllocationStatus{Phase: phase}}
		allocation.Spec.DeviceRef.Name = deviceName
		for _, serial := range drives {
			allocation.Spec.Drives = append(allocation.Spec.Drives, ops.ManifestDrive{Name: "disk-0", SerialNumber: serial})
		}
		return allocation
	}
	custodyOf := func(name string, holder ops.HolderType, held *ops.HeldServer) *ops.DeviceCustody {
		return &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: name}, Holder: ops.Holder{Type: holder}, Held: held}}
	}
	running := custodyOf("node7-again", ops.HolderNone, nil)
	running.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceBMCReset", Name: "reset-a"}, Fence: 1}
	for name, test := range map[string]struct {
		objects []client.Object
		want    string
	}{
		"nothing":                         {objects: []client.Object{custodyOf("node7", ops.HolderNone, nil)}},
		"its own custody":                 {objects: []client.Object{custodyOf("node7", ops.HolderService, &ops.HeldServer{DriveSerials: []string{"EXAMPLE-DRIVE-7"}})}},
		"a released allocation":           {objects: []client.Object{allocation("alloc-a", "node7", metal.AllocationReleased)}},
		"an allocation of the Device":     {objects: []client.Object{allocation("alloc-a", "node7", metal.AllocationActive)}, want: "allocation alloc-a"},
		"a pending allocation":            {objects: []client.Object{allocation("alloc-a", "node7", "")}, want: "allocation alloc-a"},
		"an allocation pinning a drive":   {objects: []client.Object{allocation("alloc-b", "node9", metal.AllocationReleasing, "EXAMPLE-DRIVE-7")}, want: "allocation alloc-b"},
		"an allocation of another server": {objects: []client.Object{allocation("alloc-b", "node9", metal.AllocationActive, "EXAMPLE-DRIVE-9")}},
		"another Device, held, for the same server": {objects: []client.Object{
			freeDevice("node7-again", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7"), custodyOf("node7-again", ops.HolderAllocation, nil)}, want: "custody node7-again"},
		"another Device, free, for the same server": {objects: []client.Object{
			freeDevice("node7-again", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7"), custodyOf("node7-again", ops.HolderNone, nil)}},
		"another Device, running an operation, for the same server": {objects: []client.Object{
			freeDevice("node7-again", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7"), running}, want: "custody node7-again"},
		"custody that held a drive of the server": {objects: []client.Object{
			custodyOf("node9", ops.HolderRelease, &ops.HeldServer{DriveSerials: []string{"EXAMPLE-DRIVE-7"}})}, want: "custody node9"},
		"custody of another server": {objects: []client.Object{
			freeDevice("node9", "00000000-0000-4000-8000-0000000000a9", "EXAMPLE-SERIAL-9", "EXAMPLE-DRIVE-9"), custodyOf("node9", ops.HolderAllocation, nil)}},
	} {
		t.Run(name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(test.objects...).Build()
			got, err := InUseElsewhere(context.Background(), reader, device)
			if err != nil || got != test.want {
				t.Fatalf("InUseElsewhere = %q, %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestCurrentProofIsOnlyTheWipeCustodyShowsAsClean(t *testing.T) {
	evidence := func(serials ...string) *runtime.RawExtension {
		recorded := ops.WipeEvidence{}
		for _, serial := range serials {
			recorded.Drives = append(recorded.Drives, ops.DriveWipeEvidence{Name: "disk-0", SerialNumber: serial})
		}
		raw, err := json.Marshal(recorded)
		if err != nil {
			t.Fatal(err)
		}
		return &runtime.RawExtension{Raw: raw}
	}
	result := func(kind, name string, fence int64, phase ops.Phase, proof *runtime.RawExtension) *ops.OperationResult {
		return &ops.OperationResult{OperationReference: ops.OperationReference{Kind: kind, Name: name}, Fence: fence, Phase: phase, FinishedAt: metav1.Now(), Evidence: proof}
	}
	for name, test := range map[string]struct {
		spec ops.DeviceCustodySpec
		want string
	}{
		"its success":    {spec: ops.DeviceCustodySpec{Fence: 4, LastResult: result("DeviceWipe", "wipe-a-wipe-1", 4, ops.PhaseSucceeded, evidence("EXAMPLE-DRIVE-7"))}},
		"another kind":   {spec: ops.DeviceCustodySpec{Fence: 4, LastResult: result("DeviceInstallation", "wipe-a-wipe-1", 4, ops.PhaseSucceeded, evidence("EXAMPLE-DRIVE-7"))}, want: "not wipe"},
		"another wipe":   {spec: ops.DeviceCustodySpec{Fence: 4, LastResult: result("DeviceWipe", "wipe-b-wipe-1", 4, ops.PhaseSucceeded, evidence("EXAMPLE-DRIVE-7"))}, want: "not wipe"},
		"another fence":  {spec: ops.DeviceCustodySpec{Fence: 5, LastResult: result("DeviceWipe", "wipe-a-wipe-1", 5, ops.PhaseSucceeded, evidence("EXAMPLE-DRIVE-7"))}, want: "not wipe"},
		"a later fence":  {spec: ops.DeviceCustodySpec{Fence: 5, LastResult: result("DeviceWipe", "wipe-a-wipe-1", 4, ops.PhaseSucceeded, evidence("EXAMPLE-DRIVE-7"))}, want: "not wipe"},
		"a failure":      {spec: ops.DeviceCustodySpec{Fence: 4, LastResult: result("DeviceWipe", "wipe-a-wipe-1", 4, ops.PhaseFailed, nil)}, want: "as Failed"},
		"no serials":     {spec: ops.DeviceCustodySpec{Fence: 4, LastResult: result("DeviceWipe", "wipe-a-wipe-1", 4, ops.PhaseSucceeded, evidence())}, want: "serial number"},
		"no result":      {spec: ops.DeviceCustodySpec{Fence: 4}, want: "not wipe"},
		"an ended proof": {spec: ops.DeviceCustodySpec{Fence: 4, LastResult: result("DeviceWipe", "wipe-a-wipe-1", 4, ops.PhaseSucceeded, evidence("EXAMPLE-DRIVE-7")), WipeProof: &ops.WipeProof{Wipe: "wipe-a-wipe-1", Fence: 4, Ended: "a drive was read in another server"}}, want: "no longer proves"},
	} {
		t.Run(name, func(t *testing.T) {
			err := CurrentProof(&test.spec, "wipe-a-wipe-1", 4)
			if (test.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("CurrentProof = %v, want %q", err, test.want)
			}
		})
	}
}

// requestedWipe is a free server, a wipe request accepted for it, and the
// request's first wipe, as the release controller made them. unread, when
// set, is an object or a list the reader cannot read.
type requestedWipe struct {
	device  *inventory.Device
	custody *ops.DeviceCustody
	request *ops.DeviceWipeRequest
	wipe    *ops.DeviceWipe
	others  []client.Object
	unread  client.ObjectList
	// missing leaves out the request, and gone the Device.
	missing, gone bool
	// listing runs before each list.
	listing func(client.Client, client.ObjectList)
}

func newRequestedWipe(t *testing.T) *requestedWipe {
	t.Helper()
	device := freeDevice("node7", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7")
	device.Status.Discovery.Inventory.Systems[0].Storage = harnessStorage(device)
	policy := ops.PinnedCleaningPolicy{CleaningPolicyReference: ops.CleaningPolicyReference{Name: "example-cleaning", Generation: 1, Digest: policyDigest},
		Spec: ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
			Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}}}}
	drives, err := cleaning.Manifest(policy.Spec, cleaning.StorageOf(device))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := cleaning.Plan(policy.Spec, drives, cleaning.StorageOf(device), nil)
	if err != nil || len(plan) != 1 {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	const fence = 4
	request := &ops.DeviceWipeRequest{ObjectMeta: metav1.ObjectMeta{Name: "wipe-a", Namespace: "default", UID: "uid-wipe-a", Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec:   ops.DeviceWipeRequestSpec{OperationEnvelope: envelope(device, staffUser, service("synthetic wipe")), ExpectedSystemUUID: device.Spec.Identity.SystemUUID},
		Status: ops.DeviceWipeRequestStatus{Phase: ops.WipeRequestWiping, Wipes: []ops.RequestWipe{{Name: WipeName("wipe-a", 1), Step: 1, Fence: fence}}}}
	request.Status.Acceptance = &ops.WipeRequestAcceptance{At: metav1.Now(), Fence: fence, Pin: ops.RecoveryPin{CleaningPolicy: policy, Drives: drives, BootInterface: "primary"}}
	wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: WipeName("wipe-a", 1), Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: string(device.UID), ops.LabelWipeRequestUID: string(request.UID)}},
		Spec: ops.DeviceWipeSpec{OperationEnvelope: envelope(device, releaseUser, service("synthetic wipe")), Step: 1, Policy: policy.CleaningPolicyReference, Assurance: policy.Spec.Assurance,
			Drives: plan, BootInterface: "primary", WipeRequest: &ops.LocalReference{Name: request.Name}}}
	return &requestedWipe{device: device, request: request, wipe: wipe, custody: &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: device.Name, Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: device.Name}, Holder: ops.Holder{Type: ops.HolderNone}, Fence: fence}}}
}

// accept records the request's spec, as it is now, as the one accepted.
func (r *requestedWipe) accept(t *testing.T) {
	t.Helper()
	digest, err := SpecDigest(r.request.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if r.request.Status.Acceptance != nil {
		r.request.Status.Acceptance.InputDigest = digest
	}
}

func (r *requestedWipe) client(t *testing.T) client.Client {
	t.Helper()
	objects := append([]client.Object{r.custody, r.wipe}, r.others...)
	if !r.gone {
		objects = append(objects, r.device)
	}
	if !r.missing {
		objects = append(objects, r.request)
	}
	return fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).WithStatusSubresource(&ops.DeviceWipe{}, &ops.DeviceWipeRequest{}).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			_, request := object.(*ops.DeviceWipeRequest)
			if _, unread := r.unread.(*ops.DeviceWipeRequestList); request && unread {
				return errors.New("synthetic: not readable")
			}
			return api.Get(ctx, key, object, options...)
		},
		List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if r.listing != nil {
				r.listing(api, list)
			}
			_, devices := list.(*inventory.DeviceList)
			_, allocations := list.(*metal.MachineAllocationList)
			switch r.unread.(type) {
			case *inventory.DeviceList:
				if devices {
					return errors.New("synthetic: not readable")
				}
			case *metal.MachineAllocationList:
				if allocations {
					return errors.New("synthetic: not readable")
				}
			}
			return api.List(ctx, list, options...)
		},
	}).Build()
}

// TestARequestWipeIsCheckedAgainAtAdmission changes one thing after the
// request was accepted. The wipe is then refused, or waits where the change
// is only that a record cannot be read.
func TestARequestWipeIsCheckedAgainAtAdmission(t *testing.T) {
	occupant := func(phase string) *metal.MachineAllocation {
		allocation := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-a", Namespace: "default", Labels: map[string]string{metal.LabelDeviceUID: "uid-node7"}}, Status: metal.MachineAllocationStatus{Phase: phase}}
		allocation.Spec.DeviceRef.Name = "node7"
		return allocation
	}
	for name, test := range map[string]struct {
		change func(*requestedWipe)
		// late changes the request after its spec was recorded as accepted.
		late   func(*requestedWipe)
		reason string
		says   string
		waits  bool
	}{
		"nothing":                       {},
		"a released allocation":         {change: func(r *requestedWipe) { r.others = append(r.others, occupant(metal.AllocationReleased)) }},
		"the wipe names no request":     {change: func(r *requestedWipe) { r.wipe.Spec.WipeRequest = nil }, reason: ReasonWipeRequestMismatch, says: "names its DeviceWipeRequest"},
		"the wipe has no authority":     {change: func(r *requestedWipe) { r.wipe.Spec.Authority.ServiceRequest = nil }, reason: ReasonWipeRequestMismatch, says: "names its DeviceWipeRequest"},
		"the wipe names an allocation":  {change: func(r *requestedWipe) { r.wipe.Spec.Authority.AllocationRef = &ops.LocalReference{Name: "alloc-a"} }, reason: ReasonWipeRequestMismatch, says: "no allocation"},
		"the wipe names a recovery":     {change: func(r *requestedWipe) { r.wipe.Spec.Recovery = &ops.LocalReference{Name: "recovery-a"} }, reason: ReasonWipeRequestMismatch, says: "no recovery"},
		"the request is gone":           {change: func(r *requestedWipe) { r.missing = true }, reason: ReasonWipeRequestMismatch, says: "does not exist"},
		"the request cannot be read":    {change: func(r *requestedWipe) { r.unread = &ops.DeviceWipeRequestList{} }, reason: ReasonWipeRequestMismatch, says: "could not be read", waits: true},
		"the request was not accepted":  {change: func(r *requestedWipe) { r.request.Status.Acceptance = nil }, reason: ReasonWipeRequestMismatch, says: "no acceptance"},
		"the request ended":             {change: func(r *requestedWipe) { r.request.Status.Phase = ops.WipeRequestFailed }, reason: ReasonWipeRequestMismatch, says: "is Failed, not Wiping"},
		"the request lists another":     {change: func(r *requestedWipe) { r.request.Status.Wipes[0].Name = WipeName("wipe-a", 2) }, reason: ReasonWipeRequestMismatch, says: "does not list"},
		"the request lists its step":    {change: func(r *requestedWipe) { r.request.Status.Wipes[0].Step = 2 }, reason: ReasonWipeRequestMismatch, says: "does not list"},
		"the request was made again":    {change: func(r *requestedWipe) { r.request.UID = "uid-wipe-a-again" }, reason: ReasonWipeRequestMismatch, says: "earlier wipe request"},
		"an operation ran":              {change: func(r *requestedWipe) { r.custody.Spec.Fence++ }, reason: ReasonWipeRequestMismatch, says: "an operation ran since"},
		"the request changed":           {late: func(r *requestedWipe) { r.request.Spec.Authority = service("another reason") }, reason: ReasonWipeRequestMismatch, says: "changed since"},
		"the request is for another":    {change: func(r *requestedWipe) { r.request.Spec.DeviceRef.Name = "node9" }, reason: ReasonWipeRequestMismatch, says: "another Device"},
		"the request is for an earlier": {change: func(r *requestedWipe) { r.request.Labels[ops.LabelDeviceUID] = "uid-earlier" }, reason: ReasonWipeRequestMismatch, says: "another Device"},
		"the Device was recorded again": {change: func(r *requestedWipe) { r.device.UID = "uid-node7-again" }, reason: ReasonWipeRequestMismatch, says: "another Device"},
		"the Device left service":       {change: func(r *requestedWipe) { r.device.Spec.Lifecycle = inventory.DeviceDecommissioning }, reason: ReasonDeviceNotActive},
		"an allocation is active":       {change: func(r *requestedWipe) { r.others = append(r.others, occupant(metal.AllocationActive)) }, reason: ReasonHolderMismatch, says: "allocation alloc-a still names the Device"},
		"an allocation is pending":      {change: func(r *requestedWipe) { r.others = append(r.others, occupant("")) }, reason: ReasonHolderMismatch, says: "allocation alloc-a shows"},
		"the allocations cannot be read": {change: func(r *requestedWipe) { r.unread = &metal.MachineAllocationList{} }, reason: ReasonHolderMismatch,
			says: "the allocations naming the Device could not be read", waits: true},
		"another record of the server is held": {change: func(r *requestedWipe) {
			again := freeDevice("node7-again", r.device.Spec.Identity.SystemUUID, "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7")
			r.others = append(r.others, again, &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: again.Name, Namespace: "default"},
				Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: again.Name}, Holder: ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "alloc-b"}}}})
		}, reason: ReasonHolderMismatch, says: "custody node7-again shows"},
		"the other Devices cannot be read": {change: func(r *requestedWipe) { r.unread = &inventory.DeviceList{} }, reason: ReasonHolderMismatch, says: "whether a customer uses the server", waits: true},
		"the storage could not be read": {change: func(r *requestedWipe) {
			r.device.Status.Discovery.Inventory.Systems[0].Storage = nil
			r.device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionDocumentsRead, Status: metav1.ConditionFalse, Reason: inventory.ReasonStorageUnread}}
		}, reason: ReasonPlanMismatch, says: "waiting for discovery", waits: true},
		"no storage is reported": {change: func(r *requestedWipe) { r.device.Status.Discovery.Inventory.Systems[0].Storage = nil }, reason: ReasonPlanMismatch, says: "cannot be planned"},
		"another policy":         {change: func(r *requestedWipe) { r.wipe.Spec.Policy.Generation++ }, reason: ReasonPlanMismatch},
		"another assurance":      {change: func(r *requestedWipe) { r.wipe.Spec.Assurance = ops.AssurancePurge }, reason: ReasonPlanMismatch},
		"another boot interface": {change: func(r *requestedWipe) { r.wipe.Spec.BootInterface = "secondary" }, reason: ReasonPlanMismatch},
		"a drive was added": {change: func(r *requestedWipe) {
			storage := cleaning.StorageOf(r.device)
			added := storage.Drives[0]
			added.ID, added.SerialNumber = "Storage/1/Drives/1", "EXAMPLE-SN-added"
			storage.Drives = append(storage.Drives, added)
		}, reason: ReasonPlanMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRequestedWipe(t)
			if test.change != nil {
				test.change(r)
			}
			r.accept(t)
			if test.late != nil {
				test.late(r)
			}
			refusal := checkWipePlan(context.Background(), &Admission{Operation: r.wipe, Custody: r.custody, Device: r.device, Reader: r.client(t)})
			if test.reason == "" {
				if refusal != nil {
					t.Fatalf("refusal = %+v, want none", refusal)
				}
				return
			}
			if refusal == nil || refusal.Reason != test.reason || refusal.Retry != test.waits || !strings.Contains(refusal.Message, test.says) {
				t.Fatalf("refusal = %+v, want %s that says %q, waits %v", refusal, test.reason, test.says, test.waits)
			}
		})
	}
}

// discovered gives the server what admission needs to run a wipe on it, and
// returns the coordinator that decides it.
func (r *requestedWipe) discovered(t *testing.T) (*Coordinator, *clock) {
	t.Helper()
	r.accept(t)
	now := &clock{now: time.Now().UTC().Truncate(time.Second)}
	observed := metav1.NewTime(now.Now())
	r.device.Spec.BMC = &inventory.BMC{Endpoint: "https://192.0.2.10:443"}
	r.device.Spec.Interfaces = []inventory.Interface{{Name: "primary", MACAddress: "02:00:00:00:00:07"}}
	r.device.Status.Discovery.TLS = &inventory.ObservedTLS{ObservedAt: observed, Endpoint: r.device.Spec.BMC.Endpoint, PublicKeySHA256: testKeyA}
	r.device.Status.Discovery.Inventory.ObservedAt = observed
	r.device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, Reason: "Matched", LastTransitionTime: observed}}
	r.wipe.CreationTimestamp = observed
	return &Coordinator{Client: r.client(t), Registry: testRegistry(t), Sites: newFakeSites(), Config: Config{Principals: testPrincipals()}, Now: now.Now}, now
}

// read reads custody and the wipe as stored.
func (r *requestedWipe) read(t *testing.T, api client.Client) (ops.DeviceCustodySpec, ops.OperationStatus) {
	t.Helper()
	state, wipe := &ops.DeviceCustody{}, &ops.DeviceWipe{}
	for stored, object := range map[client.Object]client.Object{r.custody: state, r.wipe: wipe} {
		if err := api.Get(context.Background(), client.ObjectKeyFromObject(stored), object); err != nil {
			t.Fatal(err)
		}
	}
	return state.Spec, wipe.Status
}

// TestARequestWipeHoldsItsServerWhileItRuns admits a request's wipe. Custody
// is then in service, so no allocation can claim the server until the wipe
// ends, and free again after it.
func TestARequestWipeHoldsItsServerWhileItRuns(t *testing.T) {
	r := newRequestedWipe(t)
	coord, now := r.discovered(t)
	settleWith(t, context.Background(), coord, r.device.Name)
	if spec, _ := r.read(t, coord.Client); spec.ActiveOperation == nil || spec.ActiveOperation.Name != r.wipe.Name || spec.Holder.Type != ops.HolderService {
		t.Fatalf("custody = %+v, want the wipe to run and hold the server", spec)
	}
	now.Advance(1000 * time.Hour)
	settleWith(t, context.Background(), coord, r.device.Name)
	if spec, _ := r.read(t, coord.Client); spec.ActiveOperation != nil || spec.Holder.Type != ops.HolderNone {
		t.Fatalf("custody = %+v, want the wipe ended and the server free", spec)
	}
}

// TestARequestWipeIsNotAdmittedOnAnEarlierRead changes the server while one
// reconcile decides the wipe: an allocation claims it as the coordinator lists
// the operations, or its Device leaves service after the checks read it.
// Nothing is recorded from the earlier read.
func TestARequestWipeIsNotAdmittedOnAnEarlierRead(t *testing.T) {
	for name, test := range map[string]struct {
		// lists is how many Device lists run first.
		lists  int
		change func(*requestedWipe, client.Client) error
		reason string
	}{
		"an allocation claims it": {-1, func(r *requestedWipe, api client.Client) error {
			state := &ops.DeviceCustody{}
			if err := api.Get(context.Background(), client.ObjectKeyFromObject(r.custody), state); err != nil {
				return err
			}
			state.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "alloc-a"}}
			return api.Update(context.Background(), state)
		}, ReasonHolderMismatch},
		"its Device leaves service": {1, func(r *requestedWipe, api client.Client) error {
			device := &inventory.Device{}
			if err := api.Get(context.Background(), client.ObjectKeyFromObject(r.device), device); err != nil {
				return err
			}
			device.Spec.Lifecycle = inventory.DeviceDecommissioning
			return api.Update(context.Background(), device)
		}, ReasonDeviceNotActive},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRequestedWipe(t)
			seen, changed := 0, false
			r.listing = func(api client.Client, list client.ObjectList) {
				_, wipes := list.(*ops.DeviceWipeList)
				_, devices := list.(*inventory.DeviceList)
				due := wipes && test.lists < 0
				if devices {
					due = seen == test.lists
					seen++
				}
				if due && !changed {
					changed = true
					if err := test.change(r, api); err != nil {
						t.Fatal(err)
					}
				}
			}
			coord, _ := r.discovered(t)
			if _, err := coord.Reconcile(context.Background(), r.device.Name); err != nil {
				t.Fatal(err)
			}
			if spec, status := r.read(t, coord.Client); !changed || spec.ActiveOperation != nil || status.Phase != "" || status.Admission != nil {
				t.Fatalf("changed %v, custody = %+v, wipe = %+v, want nothing recorded", changed, spec, status)
			}
			settleWith(t, context.Background(), coord, r.device.Name)
			if spec, status := r.read(t, coord.Client); spec.ActiveOperation != nil || status.Phase != ops.PhaseFailed || status.Reason != test.reason || status.Admission != nil {
				t.Fatalf("custody = %+v, wipe = %+v, want it refused with %s", spec, status, test.reason)
			}
		})
	}
}

// TestALostWipeIsRefusedOnlyWhileNothingRunsIt deletes the wipe's Device. The
// wipe ends only if nothing shows that it was admitted.
func TestALostWipeIsRefusedOnlyWhileNothingRunsIt(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*requestedWipe)
		refused bool
	}{
		"not decided": {func(*requestedWipe) {}, true},
		"waiting":     {func(r *requestedWipe) { r.wipe.Status.Phase = ops.PhasePending }, true},
		"custody names it": {func(r *requestedWipe) {
			r.custody.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: reference("DeviceWipe", r.wipe)}
		}, false},
		"the Device was recorded again": {func(r *requestedWipe) {
			r.others = append(r.others, freeDevice("node7", "00000000-0000-4000-8000-0000000000a7", "", ""))
			r.others[0].SetUID("uid-node7-again")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRequestedWipe(t)
			test.change(r)
			before := r.wipe.Status.Phase
			r.gone = true
			coord := &Coordinator{Client: r.client(t)}
			if err := coord.RefuseLostWipe(context.Background(), r.wipe.Name); err != nil {
				t.Fatal(err)
			}
			_, status := r.read(t, coord.Client)
			if refused := status.Phase == ops.PhaseFailed && status.Reason == ReasonDeviceIdentityMismatch; refused != test.refused || (!refused && status.Phase != before) {
				t.Fatalf("wipe = %+v, want refused %v", status, test.refused)
			}
		})
	}
}

// TestARunningWipeEndsOnlyOnceCustodyAndDeviceAreGone loses custody of a wipe
// that runs. Nothing ends it once its Device is deleted too, so it ends Failed
// and says that it may have run. In any other state custody or the coordinator
// still ends it.
func TestARunningWipeEndsOnlyOnceCustodyAndDeviceAreGone(t *testing.T) {
	const fence = 5
	ended := func(r *requestedWipe, fence int64) {
		r.custody.Spec.LastResult = &ops.OperationResult{OperationReference: reference("DeviceWipe", r.wipe), Fence: fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.Now()}
	}
	for name, test := range map[string]struct {
		change func(*requestedWipe)
		stays  bool
		kept   bool
	}{
		"both gone":                         {change: func(*requestedWipe) {}},
		"custody that knows no wipe":        {change: func(*requestedWipe) {}, kept: true},
		"custody ended an earlier namesake": {change: func(r *requestedWipe) { ended(r, fence-1) }, kept: true},
		"custody recorded its end":          {change: func(r *requestedWipe) { ended(r, fence) }, kept: true, stays: true},
		"custody runs it": {change: func(r *requestedWipe) {
			r.custody.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: reference("DeviceWipe", r.wipe), Fence: fence}
		}, kept: true, stays: true},
		"the Device is there": {change: func(r *requestedWipe) { r.gone = false }, stays: true},
	} {
		for _, phase := range []ops.Phase{ops.PhaseAdmitted, ops.PhaseDispatched} {
			t.Run(name+", "+string(phase), func(t *testing.T) {
				r := newRequestedWipe(t)
				at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
				until := metav1.NewTime(at.Add(time.Hour))
				r.wipe.Status = ops.OperationStatus{Phase: phase, Fence: fence, Admission: &ops.OperationAdmission{Fence: fence}, AdmittedAt: &at, Deadline: &until, InputDigest: "example-digest", Snapshot: &ops.DeviceSnapshot{SystemUUID: "00000000-0000-4000-8000-0000000000a7"},
					Waiting: &ops.OperationWaiting{Reason: ops.WaitingForSite, Since: at}}
				before := r.wipe.Status
				r.gone = true
				test.change(r)
				api := r.client(t)
				if !test.kept {
					if err := api.Delete(context.Background(), r.custody); err != nil {
						t.Fatal(err)
					}
				}
				registry, err := DefaultRegistry()
				if err != nil {
					t.Fatal(err)
				}
				coord := &Coordinator{Client: api, Registry: registry}
				if err := coord.RefuseLostWipe(context.Background(), r.wipe.Name); err != nil {
					t.Fatal(err)
				}
				wipe := &ops.DeviceWipe{}
				if err := api.Get(context.Background(), client.ObjectKeyFromObject(r.wipe), wipe); err != nil {
					t.Fatal(err)
				}
				status := wipe.Status
				if test.stays {
					if status.Phase != phase {
						t.Fatalf("wipe = %+v, want it left %s", status, phase)
					}
					return
				}
				if status.Phase != ops.PhaseFailed || status.Reason != ReasonDeviceIdentityMismatch || !MayHaveRun(status) {
					t.Fatalf("wipe = %+v, want Failed, and a record that it may have run", status)
				}
				if status.Fence != before.Fence || status.InputDigest != before.InputDigest || status.Snapshot == nil || !reflect.DeepEqual(*status.Snapshot, *before.Snapshot) || !status.Deadline.Equal(before.Deadline) || !status.AdmittedAt.Equal(before.AdmittedAt) || status.Waiting != nil {
					t.Fatalf("wipe = %+v, want what the admission recorded: %+v", status, before)
				}
				if !strings.Contains(status.Message, "until the wipe's deadline") {
					t.Fatalf("message = %q, want it to say that the site may still be working", status.Message)
				}
				if status.Outcome == nil || status.Outcome.Result == ops.ResultSucceeded || status.Outcome.DiskEffect != ops.DiskMayHaveChanged {
					t.Fatalf("outcome = %+v, want the disk effect unknown", status.Outcome)
				}
			})
		}
	}
}

// TestALostWipeHoldsBackAutomaticResetsOfItsServer ends a wipe that has the BMC
// erase a drive, and records its server again as another Device with the same
// system UUID. A wipe that was admitted may still run there, so no automatic
// reset goes to the BMC until the drive's time after the wipe's deadline. One
// that was not admitted never ran and holds nothing back.
func TestALostWipeHoldsBackAutomaticResetsOfItsServer(t *testing.T) {
	now := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)
	for name, admitted := range map[string]bool{"the wipe was admitted": true, "the wipe was not admitted": false} {
		t.Run(name, func(t *testing.T) {
			r := newRequestedWipe(t)
			drive := hiddenDrive("disk-0", "EXAMPLE-DRIVE-7")
			drive.CapacityBytes, drive.TimePerTiB = 4<<40, &metav1.Duration{Duration: time.Hour}
			r.wipe.Spec.Drives = []ops.PlannedDrive{drive}
			snapshot := &ops.DeviceSnapshot{SystemUUID: r.device.Spec.Identity.SystemUUID}
			deadline := metav1.NewTime(now.Add(2 * time.Hour))
			if admitted {
				at := metav1.NewTime(now.Add(-time.Hour))
				r.wipe.Status = ops.OperationStatus{Phase: ops.PhaseAdmitted, Fence: 5, Admission: &ops.OperationAdmission{Fence: 5}, AdmittedAt: &at, Deadline: &deadline, Snapshot: snapshot}
			}
			r.gone = true
			api := r.client(t)
			if err := api.Delete(context.Background(), r.custody); err != nil {
				t.Fatal(err)
			}
			registry, err := DefaultRegistry()
			if err != nil {
				t.Fatal(err)
			}
			again := freeDevice("node7-again", r.device.Spec.Identity.SystemUUID, "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7")
			again.SetUID("uid-node7-again")
			state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: again.Name, Namespace: "default"}}
			holds := func(at time.Time) bool {
				t.Helper()
				wipe, err := BMCEraseMayRun(context.Background(), api, again, state, at)
				if err != nil {
					t.Fatal(err)
				}
				return wipe != ""
			}
			if holds(now) != admitted {
				t.Fatalf("before the wipe ended, resets held back = %v, want %v", !admitted, admitted)
			}
			coord := &Coordinator{Client: api, Registry: registry, Now: func() time.Time { return now }}
			if err := coord.RefuseLostWipe(context.Background(), r.wipe.Name); err != nil {
				t.Fatal(err)
			}
			wipe := &ops.DeviceWipe{}
			if err := api.Get(context.Background(), client.ObjectKeyFromObject(r.wipe), wipe); err != nil {
				t.Fatal(err)
			}
			if status := wipe.Status; status.Phase != ops.PhaseFailed || status.Reason != ReasonDeviceIdentityMismatch || CustodyWasLost(status) != admitted || Unproven(status) != admitted {
				t.Fatalf("wipe = %+v, want Failed %s and counted as run %v", status, ReasonDeviceIdentityMismatch, admitted)
			}
			for at, want := range map[time.Time]bool{now: admitted, deadline.Add(4*time.Hour - time.Second): admitted, deadline.Add(4 * time.Hour): false} {
				if holds(at) != want {
					t.Errorf("%s after the wipe ended, resets held back = %v, want %v", at.Sub(now), !want, want)
				}
			}
			outcome := wipe.Status.Outcome
			if waits := strings.Contains(outcome.NextMessage, "Wait until 2000-01-02T02:00:00Z, then wipe the server") && outcome.Retry.Safety != ops.RetrySafe && strings.Contains(outcome.Retry.Reason, "2000-01-02T02:00:00Z"); waits != admitted {
				t.Errorf("outcome = %+v with retry %+v, want it to say to wait %v", outcome, outcome.Retry, admitted)
			}
		})
	}
}

// TestALaterRequestWipeIsRefusedOverAnotherOperation decides the request's
// second wipe, after its first failed. The fence is the one the request made
// it at, so only custody's results show that another operation ran.
func TestALaterRequestWipeIsRefusedOverAnotherOperation(t *testing.T) {
	result := func(kind, name string, fence int64, reason string) *ops.OperationResult {
		return &ops.OperationResult{OperationReference: ops.OperationReference{Kind: kind, Name: name}, Fence: fence, Phase: ops.PhaseFailed, Reason: reason, FinishedAt: metav1.Now()}
	}
	first := func(reason string) *ops.OperationResult {
		return result("DeviceWipe", WipeName("wipe-a", 1), 5, reason)
	}
	for name, test := range map[string]struct {
		fence     int64
		last, bmc *ops.OperationResult
		refused   bool
	}{
		"the first wipe failed":              {5, first(ReasonStepFailed), nil, false},
		"the first wipe passed its deadline": {6, first(ReasonDeadlineExceeded), nil, false},
		"the first wipe's evidence":          {6, first(ReasonInvalidEvidence), nil, false},
		"the fence rose and nothing says so": {6, first(ReasonStepFailed), nil, true},
		"an installation ended":              {6, result("DeviceInstallation", "install-a", 6, ""), nil, true},
		"a disk wipe ended":                  {6, result("DeviceDiskWipe", "diskwipe-a", 6, ""), nil, true},
		"a BMC reset ended":                  {6, first(ReasonStepFailed), result("DeviceBMCReset", "reset-a", 6, ""), false},
		"two BMC resets, one not on record":  {7, first(ReasonStepFailed), result("DeviceBMCReset", "reset-b", 7, ""), true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRequestedWipe(t)
			r.wipe.Name, r.wipe.Spec.Step = WipeName("wipe-a", 2), 2
			r.request.Status.Wipes = append(r.request.Status.Wipes, ops.RequestWipe{Name: r.wipe.Name, Step: 2, Fence: test.fence})
			r.custody.Spec.Fence, r.custody.Spec.LastResult, r.custody.Spec.LastBMCResult = test.fence, test.last, test.bmc
			r.accept(t)
			refusal := checkWipePlan(context.Background(), &Admission{Operation: r.wipe, Custody: r.custody, Device: r.device, Reader: r.client(t)})
			if (refusal != nil) != test.refused || (refusal != nil && (refusal.Reason != ReasonWipeRequestMismatch || refusal.Retry)) {
				t.Fatalf("refusal = %+v, want refused %v", refusal, test.refused)
			}
		})
	}
}
