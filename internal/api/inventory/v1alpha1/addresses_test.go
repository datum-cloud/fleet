package v1alpha1

import (
	"fmt"
	"testing"
)

func addressedDevice(addresses ...DeviceAddress) Device {
	device := syntheticDevice()
	device.Spec.Addresses = addresses
	return device
}

func TestDeviceAddressesAreAccepted(t *testing.T) {
	for name, addresses := range map[string][]DeviceAddress{
		"host bits and both families": {
			{Address: "203.0.113.10/24", Family: AddressFamilyIPv4, Interface: "bond0", Primary: true},
			{Address: "198.51.100.7/32", Family: AddressFamilyIPv4, Interface: "bond0.100"},
			{Address: "2001:db8::10/64", Family: AddressFamilyIPv6, Primary: true},
			{Address: "2001:db8:0:1::10/64", Family: AddressFamilyIPv6},
		},
		"no primary":                    {{Address: "203.0.113.10/24", Family: AddressFamilyIPv4}},
		"one address with two prefixes": {{Address: "203.0.113.10/24", Family: AddressFamilyIPv4}, {Address: "203.0.113.10/32", Family: AddressFamilyIPv4}},
		"none":                          nil,
	} {
		if errs := admit(t, "Device", object(t, addressedDevice(addresses...)), nil); len(errs) > 0 {
			t.Errorf("%s rejected: %v", name, errs)
		}
	}
}

func TestInvalidDeviceAddressesAreRejected(t *testing.T) {
	v4 := func(address string) DeviceAddress { return DeviceAddress{Address: address, Family: AddressFamilyIPv4} }
	v6 := func(address string) DeviceAddress { return DeviceAddress{Address: address, Family: AddressFamilyIPv6} }
	primary := func(address DeviceAddress) DeviceAddress { address.Primary = true; return address }
	for name, addresses := range map[string][]DeviceAddress{
		"no prefix":              {v4("203.0.113.10")},
		"not an address":         {v4("not-an-ip/24")},
		"prefix too long":        {v4("203.0.113.10/33")},
		"leading zero":           {v4("203.0.113.010/24")},
		"uppercase IPv6":         {v6("2001:DB8::10/64")},
		"uncompressed IPv6":      {v6("2001:db8:0:0:0:0:0:10/64")},
		"zone":                   {v6("fe80::1%eth0/64")},
		"IPv4-mapped IPv6":       {v6("::ffff:203.0.113.10/120")},
		"IPv4 said to be IPv6":   {v6("203.0.113.10/24")},
		"IPv6 said to be IPv4":   {v4("2001:db8::10/64")},
		"unknown family":         {{Address: "203.0.113.10/24", Family: "inet"}},
		"missing family":         {{Address: "203.0.113.10/24"}},
		"duplicate address":      {v4("203.0.113.10/24"), v4("203.0.113.10/24")},
		"two IPv4 primaries":     {primary(v4("203.0.113.10/24")), primary(v4("198.51.100.7/24"))},
		"two IPv6 primaries":     {primary(v6("2001:db8::10/64")), primary(v6("2001:db8::11/64"))},
		"empty address":          {v4("")},
		"thirty-three addresses": thirtyThree(),
	} {
		if errs := admit(t, "Device", object(t, addressedDevice(addresses...)), nil); len(errs) == 0 {
			t.Errorf("%s accepted", name)
		}
	}
}

func thirtyThree() []DeviceAddress {
	out := make([]DeviceAddress, 0, 33)
	for i := range 33 {
		out = append(out, DeviceAddress{Address: fmt.Sprintf("2001:db8::%x/64", i+1), Family: AddressFamilyIPv6})
	}
	return out
}

// The importer renumbers a Device by rewriting its addresses: they are not
// identity, so an update may change, add or remove them.
func TestDeviceAddressesAreMutable(t *testing.T) {
	stored := addressedDevice(DeviceAddress{Address: "203.0.113.10/24", Family: AddressFamilyIPv4, Primary: true})
	for name, next := range map[string]Device{
		"renumbered": addressedDevice(DeviceAddress{Address: "198.51.100.7/24", Family: AddressFamilyIPv4, Primary: true}),
		"added":      addressedDevice(DeviceAddress{Address: "203.0.113.10/24", Family: AddressFamilyIPv4, Primary: true}, DeviceAddress{Address: "2001:db8::10/64", Family: AddressFamilyIPv6}),
		"removed":    addressedDevice(),
	} {
		if errs := admit(t, "Device", object(t, next), object(t, stored)); len(errs) > 0 {
			t.Errorf("%s rejected: %v", name, errs)
		}
	}
}
