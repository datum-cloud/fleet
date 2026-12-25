package custody

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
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
