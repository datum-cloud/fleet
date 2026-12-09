package standalone

import (
	"testing"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// TestTheFixtureLeavesPowerUnmanagedOrOff requires the standalone runner to
// accept the synthetic fixture's claim with power unset or Off, and to refuse
// one that asks for On or differs from the fixture.
func TestTheFixtureLeavesPowerUnmanagedOrOff(t *testing.T) {
	options := DefaultOptions()
	fixture := func(mutate func(*fleetv1.MachineSpec)) fleetv1.MachineSpec {
		spec := fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: options.ClassName}, MachineProfileRef: fleetv1.LocalReference{Name: options.ProfileName},
			LocationRef: fleetv1.LocalReference{Name: options.LocationName}}
		if mutate != nil {
			mutate(&spec)
		}
		return spec
	}
	for _, tc := range []struct {
		name string
		spec fleetv1.MachineSpec
		want bool
	}{
		{"power unset", fixture(nil), true},
		{"power Off", fixture(func(s *fleetv1.MachineSpec) { s.PowerState = "Off" }), true},
		{"power On", fixture(func(s *fleetv1.MachineSpec) { s.PowerState = "On" }), false},
		{"another location", fixture(func(s *fleetv1.MachineSpec) { s.LocationRef.Name = "elsewhere" }), false},
		{"a network interface", fixture(func(s *fleetv1.MachineSpec) {
			s.NetworkInterfaces = []fleetv1.NetworkInterfaceRequest{{Name: "eth0"}}
		}), false},
	} {
		if got := options.matchesFixture(tc.spec); got != tc.want {
			t.Errorf("%s: matchesFixture = %v, want %v", tc.name, got, tc.want)
		}
	}
}
