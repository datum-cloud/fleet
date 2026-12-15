package allocation

import (
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestRestartActionPrefersGracefulOnlyWhenDiscoverySawItOffered chooses a
// graceful restart only when discovery read the BMC's reset types and they
// include it. Otherwise the restart is forced.
func TestRestartActionPrefersGracefulOnlyWhenDiscoverySawItOffered(t *testing.T) {
	const systemUUID = "00000000-0000-4000-8000-000000000101"
	device := func(system *inventory.ObservedSystem) *inventory.Device {
		device := &inventory.Device{Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: systemUUID}}}
		if system != nil {
			device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{*system}}}
		}
		return device
	}
	for _, test := range []struct {
		name   string
		device *inventory.Device
		want   ops.PowerAction
	}{
		{"offered", device(&inventory.ObservedSystem{UUID: systemUUID, ResetTypes: []string{"On", "ForceOff", "GracefulRestart", "ForceRestart"}, ResetTypesObserved: true}), ops.PowerGracefulRestart},
		{"not offered", device(&inventory.ObservedSystem{UUID: systemUUID, ResetTypes: []string{"On", "ForceOff", "ForceRestart"}, ResetTypesObserved: true}), ops.PowerForceRestart},
		{"not read", device(&inventory.ObservedSystem{UUID: systemUUID, ResetTypes: []string{"GracefulRestart"}}), ops.PowerForceRestart},
		{"another system", device(&inventory.ObservedSystem{UUID: "00000000-0000-4000-8000-000000000102", ResetTypes: []string{"GracefulRestart"}, ResetTypesObserved: true}), ops.PowerForceRestart},
		{"no discovery", device(nil), ops.PowerForceRestart},
	} {
		if got := RestartAction(test.device); got != test.want {
			t.Errorf("%s: %s, want %s", test.name, got, test.want)
		}
	}
}
