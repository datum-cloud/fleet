package registration

import (
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestObservedCompletionUUID(t *testing.T) {
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stamp := metav1.NewTime(now)
	const uuid = "a0000000-0000-4000-8000-000000000001"
	const endpoint = "https://192.0.2.20:443"
	fixture := func() *inventory.Device {
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{UID: "asset-1", Generation: 2, ResourceVersion: "3"}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "claim-1"}, Identity: inventory.DeviceIdentity{Serial: "example-serial"}, BMC: &inventory.BMC{Endpoint: endpoint}}}
		device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: endpoint, Inventory: &inventory.ObservedInventory{Endpoint: endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{UUID: uuid, SerialNumber: "example-serial"}}}}
		for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
			device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: 2})
		}
		return device
	}
	placeholder := func(serial string) func(*inventory.Device) {
		return func(d *inventory.Device) {
			d.Spec.Identity.Serial, d.Status.Discovery.Inventory.Systems[0].SerialNumber = serial, serial
		}
	}
	device := fixture()
	if candidate, err := ObservedCompletionUUID(device, now); err != nil || candidate != uuid || device.Spec.Identity.SystemUUID != "" {
		t.Fatalf("candidate %q, error %v, stored %q", candidate, err, device.Spec.Identity.SystemUUID)
	}
	for name, extra := range map[string]inventory.ObservedSystem{
		"baseboard with no serial or UUID": {ID: "baseboard", Manufacturer: "Example"},
		"baseboard with its own identity":  {ID: "baseboard", UUID: "a0000000-0000-4000-8000-000000000003", SerialNumber: "other"},
	} {
		t.Run(name, func(t *testing.T) {
			device := fixture()
			device.Status.Discovery.Inventory.Systems = append([]inventory.ObservedSystem{extra}, device.Status.Discovery.Inventory.Systems...)
			if candidate, err := ObservedCompletionUUID(device, now); err != nil || candidate != uuid {
				t.Fatalf("candidate %q, error %v", candidate, err)
			}
		})
	}
	for name, change := range map[string]func(*inventory.Device){
		"already set": func(d *inventory.Device) { d.Spec.Identity.SystemUUID = uuid },
		"no system":   func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems = nil },
		"ambiguous": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems = append(d.Status.Discovery.Inventory.Systems, inventory.ObservedSystem{UUID: "a0000000-0000-4000-8000-000000000002", SerialNumber: "example-serial"})
		},
		"shared UUID": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems = append(d.Status.Discovery.Inventory.Systems, inventory.ObservedSystem{ID: "baseboard", UUID: strings.ToUpper(uuid)})
		},
		"wrong serial": func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems[0].SerialNumber = "other" },
		"zero UUID": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems[0].UUID = "00000000-0000-0000-0000-000000000000"
		},
		"stale generation":    func(d *inventory.Device) { d.Generation++ },
		"new endpoint":        func(d *inventory.Device) { d.Spec.BMC.Endpoint += "/other" },
		"attempted elsewhere": func(d *inventory.Device) { d.Status.Discovery.LastAttemptEndpoint = "https://192.0.2.31:443" },
		"not authenticated":   func(d *inventory.Device) { d.Status.Conditions[0].Status = metav1.ConditionFalse },
		"not discovered":      func(d *inventory.Device) { d.Status.Conditions[1].Status = metav1.ConditionUnknown },
		"identity mismatched": func(d *inventory.Device) { d.Status.Conditions[2].Status = metav1.ConditionFalse },
		"shared public key":   func(d *inventory.Device) { d.Status.Conditions[3].Status = metav1.ConditionFalse },
		"all-f UUID": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems[0].UUID = "ffffffff-ffff-ffff-ffff-ffffffffffff"
		},
		"decommissioning":            func(d *inventory.Device) { d.Spec.Lifecycle = inventory.DeviceDecommissioning },
		"retired":                    func(d *inventory.Device) { d.Spec.Lifecycle = inventory.DeviceRetired },
		"blank serial":               placeholder(" "),
		"serial unknown":             placeholder(" Unknown "),
		"serial none":                placeholder("none"),
		"serial n/a":                 placeholder("N/A"),
		"serial default string":      placeholder("Default string"),
		"serial to be filled by oem": placeholder("To Be Filled By O.E.M."),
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
