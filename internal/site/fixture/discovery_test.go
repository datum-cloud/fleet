package fixture

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

// TestDiscoverPowerKeepsTheLastReadWhenPowerCannotBeRead requires a Device
// whose power the observer cannot read to keep its last discovery, rather
// than report a running server as off, and a readable one to report what the
// observer read.
func TestDiscoverPowerKeepsTheLastReadWhenPowerCannotBeRead(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const uuid = "00000000-0000-4000-8000-0000000000a1"
	earlier := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "fleet-provider", Name: "server-example-001"}, Spec: inventory.DeviceSpec{
		Identity: inventory.DeviceIdentity{SystemUUID: uuid}, BMC: &inventory.BMC{Endpoint: "https://[2001:db8::1]"}},
		Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: earlier, Endpoint: "https://[2001:db8::1]",
			Systems: []inventory.ObservedSystem{{ID: "simulated", UUID: uuid, PowerState: "On", ResetTypes: []string{"On", "ForceOff"}}}}}}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).WithStatusSubresource(&inventory.Device{}).Build()
	enrollment := Enrollment{"fleet-provider/server-example-001": {BMCEndpoint: "https://[2001:db8::1]", SystemUUID: uuid, BMCPublicKeySHA256: "aa"}}
	read := func() inventory.ObservedSystem {
		current := &inventory.Device{}
		if err := api.Get(context.Background(), client.ObjectKeyFromObject(device), current); err != nil {
			t.Fatal(err)
		}
		return current.Status.Discovery.Inventory.Systems[0]
	}

	unreadable := errors.New("the simulated server could not be read")
	err := DiscoverPower(context.Background(), api, enrollment, earlier.Add(time.Minute), func(string) (string, []string, error) { return "", nil, unreadable })
	if !errors.Is(err, unreadable) {
		t.Fatalf("err = %v", err)
	}
	if system := read(); system.PowerState != "On" || !slices.Equal(system.ResetTypes, []string{"On", "ForceOff"}) {
		t.Fatalf("after an unreadable server: %+v", system)
	}

	if err := DiscoverPower(context.Background(), api, enrollment, earlier.Add(time.Minute), func(string) (string, []string, error) { return "Off", []string{"On"}, nil }); err != nil {
		t.Fatal(err)
	}
	if system := read(); system.PowerState != "Off" || !slices.Equal(system.ResetTypes, []string{"On"}) || system.ID != "simulated" {
		t.Fatalf("after a read: %+v", system)
	}
	// A lab target a real BMC serves reports that BMC's System ID.
	target := enrollment["fleet-provider/server-example-001"]
	target.SystemID = "System-1"
	enrollment["fleet-provider/server-example-001"] = target
	if err := Discover(context.Background(), api, enrollment, earlier.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if system := read(); system.ID != "System-1" {
		t.Fatalf("with a System ID: %+v", system)
	}
}

func TestSimulatedDrivesAreStableAndDistinct(t *testing.T) {
	target := Target{Disks: []string{"disk-0", "disk-1"}}
	a, again, b := Drives("default/server-a", target), Drives("default/server-a", target), Drives("default/server-b", target)
	if len(a.Drives) != 2 || a.Drives[0] != again.Drives[0] || a.Drives[0].SerialNumber == a.Drives[1].SerialNumber || a.Drives[0].SerialNumber == b.Drives[0].SerialNumber {
		t.Fatalf("serials must be stable per Device and disk and distinct otherwise: %+v %+v", a.Drives, b.Drives)
	}
	if d := a.Drives[0]; d.Model != SimulatedModel || d.Protocol != "NVMe" || d.MediaType != "SSD" || d.CapacityBytes != SimulatedDriveBytes {
		t.Fatalf("drive = %+v", d)
	}
	many := Drives("default/server-a", Target{Disks: []string{"disk-0", "disk-1", "disk-2", "disk-3", "disk-4", "disk-5", "disk-6", "disk-7", "disk-8", "disk-9", "disk-10"}})
	for i := 1; i < len(many.Drives); i++ {
		if many.Drives[i-1].SerialNumber >= many.Drives[i].SerialNumber {
			t.Fatalf("serials must sort in enrollment order: %s >= %s", many.Drives[i-1].SerialNumber, many.Drives[i].SerialNumber)
		}
	}
	if empty := Drives("default/server-c", Target{}); empty == nil || len(empty.Drives) != 0 {
		t.Fatal("a target with no disks reports a verified empty list")
	}
	if fixed := Drives("default/server-a", Target{Disks: []string{"disk-0"}, DiskSerials: []string{"LAB-DISK-A"}}); fixed.Drives[0].SerialNumber != "LAB-DISK-A" {
		t.Fatalf("a target with fixed serials reports them: %+v", fixed.Drives)
	}
}
