package redfish

import (
	"slices"
	"testing"
)

func TestParseNetworks(t *testing.T) {
	for value, want := range map[string][]string{
		"":                                {},
		"192.0.2.0/24":                    {"192.0.2.0/24"},
		" 192.0.2.0/24 , 198.51.100.0/25": {"192.0.2.0/24", "198.51.100.0/25"},
		"203.0.113.7/32,":                 {"203.0.113.7/32"},
	} {
		networks, err := ParseNetworks(value)
		got := []string{}
		for _, network := range networks {
			got = append(got, network.String())
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("ParseNetworks(%q) = %v, %v; want %v", value, got, err, want)
		}
	}
	for _, value := range []string{"192.0.2.1", "192.0.2.1/24", "0.0.0.0/0", "2001:db8::/32", "192.0.2.0/33", "example.com/24"} {
		if networks, err := ParseNetworks(value); err == nil {
			t.Errorf("ParseNetworks(%q) = %v; want an error", value, networks)
		}
	}
}

func TestNetworksContain(t *testing.T) {
	networks, err := ParseNetworks("192.0.2.0/25,198.51.100.7/32")
	if err != nil {
		t.Fatal(err)
	}
	for endpoint, want := range map[string]bool{
		"https://192.0.2.10:443":          true,
		"https://[::ffff:192.0.2.10]:443": true,
		"https://198.51.100.7:8443":       true,
		"https://192.0.2.128:443":         false,
		"https://198.51.100.8:443":        false,
		"https://[2001:db8::1]:443":       false,
		"https://192.0.2.10.example:443":  false,
		"https://192.0.2.10@203.0.113.1":  false,
		"https://192.0.2.10":              false,
		"":                                false,
	} {
		if got := networks.Contains(endpoint); got != want {
			t.Errorf("Contains(%q) = %v, want %v", endpoint, got, want)
		}
	}
	if Networks(nil).Contains("https://192.0.2.10:443") {
		t.Error("no networks contain an endpoint")
	}
}
