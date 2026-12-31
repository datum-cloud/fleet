package v1alpha1

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestEvidenceSpecDigestLeavesOutOnlyAddresses(t *testing.T) {
	base := syntheticDevice()
	digest := EvidenceSpecSHA256(&base.Spec)
	for name, edit := range map[string]func(*DeviceSpec){
		"first addresses": func(s *DeviceSpec) {
			s.Addresses = []DeviceAddress{{Address: "203.0.113.10/24", Family: AddressFamilyIPv4, Primary: true}}
		},
		"empty addresses": func(s *DeviceSpec) { s.Addresses = []DeviceAddress{} },
	} {
		spec := syntheticDevice().Spec
		edit(&spec)
		if got := EvidenceSpecSHA256(&spec); got != digest {
			t.Errorf("%s changed the digest", name)
		}
	}
	for name, edit := range map[string]func(*DeviceSpec){
		"asset tag":     func(s *DeviceSpec) { s.AssetTag = "asset-0001" },
		"display name":  func(s *DeviceSpec) { s.DisplayName = "node7" },
		"BMC endpoint":  func(s *DeviceSpec) { s.BMC = &BMC{Endpoint: "https://192.0.2.101:443"} },
		"interfaces":    func(s *DeviceSpec) { s.Interfaces = s.Interfaces[:1] },
		"unmapped MACs": func(s *DeviceSpec) { s.UnmappedMACAddresses = nil },
		"lifecycle":     func(s *DeviceSpec) { s.Lifecycle = DeviceDecommissioning },
		"addresses and asset tag": func(s *DeviceSpec) {
			s.Addresses = []DeviceAddress{{Address: "203.0.113.10/24", Family: AddressFamilyIPv4}}
			s.AssetTag = "asset-0001"
		},
	} {
		spec := syntheticDevice().Spec
		edit(&spec)
		if EvidenceSpecSHA256(&spec) == digest {
			t.Errorf("%s left the digest unchanged", name)
		}
	}
}

func TestConditionCurrent(t *testing.T) {
	discovered := func(generation int64) *metav1.Condition {
		return &metav1.Condition{Type: ConditionDiscovered, Status: metav1.ConditionTrue, ObservedGeneration: generation}
	}
	at := func(generation int64, edit func(*Device), observed *ObservedSpec) *Device {
		d := syntheticDevice()
		d.Generation = generation
		if edit != nil {
			edit(&d)
		}
		d.Status.ObservedSpec = observed
		return &d
	}
	recorded := func(generation int64) *ObservedSpec {
		d := syntheticDevice()
		return &ObservedSpec{Generation: generation, SHA256: EvidenceSpecSHA256(&d.Spec)}
	}
	addresses := func(d *Device) {
		d.Spec.Addresses = []DeviceAddress{{Address: "203.0.113.10/24", Family: AddressFamilyIPv4, Primary: true}}
	}
	for name, tc := range map[string]struct {
		device    *Device
		condition *metav1.Condition
		want      bool
	}{
		"no condition":                    {at(1, nil, nil), nil, false},
		"same generation":                 {at(1, nil, nil), discovered(1), true},
		"older generation, no record":     {at(2, addresses, nil), discovered(1), false},
		"address edit since the record":   {at(2, addresses, recorded(1)), discovered(1), true},
		"address edit, older condition":   {at(3, addresses, recorded(2)), discovered(1), false},
		"address and asset tag edit":      {at(2, func(d *Device) { addresses(d); d.Spec.AssetTag = "asset-0001" }, recorded(1)), discovered(1), false},
		"asset tag edit":                  {at(2, func(d *Device) { d.Spec.AssetTag = "asset-0001" }, recorded(1)), discovered(1), false},
		"record without a digest":         {at(2, addresses, &ObservedSpec{Generation: 1}), discovered(1), false},
		"record with another spec digest": {at(2, addresses, &ObservedSpec{Generation: 1, SHA256: strings.Repeat("0", 64)}), discovered(1), false},
	} {
		if got := ConditionCurrent(tc.device, tc.condition); got != tc.want {
			t.Errorf("%s: ConditionCurrent = %v, want %v", name, got, tc.want)
		}
	}
}

func TestDeviceObservedSpecSchema(t *testing.T) {
	device := syntheticDevice()
	device.Status.ObservedSpec = &ObservedSpec{Generation: 1, SHA256: EvidenceSpecSHA256(&device.Spec)}
	if errs := admit(t, "Device", object(t, device), nil); len(errs) > 0 {
		t.Fatalf("rejected: %v", errs)
	}
	device.Status.ObservedSpec.SHA256 = "not-a-digest"
	if errs := admit(t, "Device", object(t, device), nil); len(errs) == 0 {
		t.Fatal("a malformed digest was accepted")
	}
}
