package custody

import (
	"context"
	"encoding/json"
	"errors"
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
	for name, test := range map[string]struct {
		objects []client.Object
		want    string
	}{
		"nothing":                         {objects: []client.Object{custodyOf("node7", ops.HolderNone, nil)}},
		"a released allocation":           {objects: []client.Object{allocation("alloc-a", "node7", metal.AllocationReleased)}},
		"an allocation of the Device":     {objects: []client.Object{allocation("alloc-a", "node7", metal.AllocationActive)}, want: "allocation alloc-a"},
		"a pending allocation":            {objects: []client.Object{allocation("alloc-a", "node7", "")}, want: "allocation alloc-a"},
		"an allocation pinning a drive":   {objects: []client.Object{allocation("alloc-b", "node9", metal.AllocationReleasing, "EXAMPLE-DRIVE-7")}, want: "allocation alloc-b"},
		"an allocation of another server": {objects: []client.Object{allocation("alloc-b", "node9", metal.AllocationActive, "EXAMPLE-DRIVE-9")}},
		"another Device, held, for the same server": {objects: []client.Object{
			freeDevice("node7-again", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7"), custodyOf("node7-again", ops.HolderAllocation, nil)}, want: "custody node7-again"},
		"another Device, free, for the same server": {objects: []client.Object{
			freeDevice("node7-again", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7"), custodyOf("node7-again", ops.HolderNone, nil)}},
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
		"a BMC reset ended":                  {6, first(ReasonDeadlineExceeded), result("DeviceBMCReset", "reset-a", 6, ""), true},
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
