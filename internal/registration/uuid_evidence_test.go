package registration

import (
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestObservedCompletionUUID(t *testing.T) {
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stamp := metav1.NewTime(now)
	const uuid = "a0000000-0000-4000-8000-000000000001"
	const endpoint = "https://bmc.example.test"
	fixture := func() *inventory.Device {
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{UID: "asset-1", Generation: 2, ResourceVersion: "3"}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "claim-1"}, Identity: inventory.DeviceIdentity{Serial: "example-serial"}, BMC: &inventory.BMC{Endpoint: endpoint}}}
		device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: endpoint, Inventory: &inventory.ObservedInventory{Endpoint: endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{UUID: uuid, SerialNumber: "example-serial"}}}}
		for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
			device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: 2})
		}
		return device
	}
	device := fixture()
	if candidate, err := ObservedCompletionUUID(device, now); err != nil || candidate != uuid || device.Spec.Identity.SystemUUID != "" {
		t.Fatalf("candidate %q, error %v, stored %q", candidate, err, device.Spec.Identity.SystemUUID)
	}
	for name, change := range map[string]func(*inventory.Device){
		"already set": func(d *inventory.Device) { d.Spec.Identity.SystemUUID = uuid },
		"ambiguous": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems = append(d.Status.Discovery.Inventory.Systems, inventory.ObservedSystem{})
		},
		"wrong serial": func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems[0].SerialNumber = "other" },
		"zero UUID": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems[0].UUID = "00000000-0000-0000-0000-000000000000"
		},
		"stale generation":  func(d *inventory.Device) { d.Generation++ },
		"new endpoint":      func(d *inventory.Device) { d.Spec.BMC.Endpoint += "/other" },
		"not authenticated": func(d *inventory.Device) { d.Status.Conditions[0].Status = metav1.ConditionFalse },
		"retained inventory": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(now.Add(-time.Minute))
		},
	} {
		t.Run(name, func(t *testing.T) {
			device := fixture()
			change(device)
			if _, err := ObservedCompletionUUID(device, now); err == nil {
				t.Fatal("unexpected evidence accepted")
			}
		})
	}
	for _, offset := range []time.Duration{-time.Second, 16 * time.Minute} {
		if _, err := ObservedCompletionUUID(fixture(), now.Add(offset)); err == nil {
			t.Fatal("accepted observation outside freshness window")
		}
	}
}
