package runtimeproofv2

import (
	"reflect"
	"testing"

	"go.datum.net/fleet/internal/hostnetwork"
	"go.datum.net/fleet/internal/networkd"
)

func TestCompileConfigDerivesRenderedHashes(t *testing.T) {
	identity := func(name string) hostnetwork.Identity {
		return hostnetwork.Identity{Authority: "https://provider.example", Project: "provider", Namespace: "default", Name: name, UID: name + "-uid", Revision: "1"}
	}
	device, network, claim, allocation := identity("device"), identity("network"), identity("claim"), identity("allocation")
	c, _, _ := fixture(t)
	input := hostnetwork.Input{
		Device: device, Site: "site", BootInterface: "port0", AllocationBootInterface: "port0",
		Ports:            []hostnetwork.Port{{Name: "port0", PermanentMAC: c.BootPermanentMAC}},
		Network:          hostnetwork.DeviceNetwork{SchemaVersion: "v1", PhysicalLinks: []hostnetwork.PhysicalLink{{Name: "uplink0", InventoryInterface: "port0", MTU: 1500}}, Bindings: []hostnetwork.Binding{{Name: "public", Scope: "ProviderHost", Link: hostnetwork.LinkRef{Kind: "Physical", Name: "uplink0"}, Network: &hostnetwork.BindingNetwork{PhysicalNetworkRef: hostnetwork.Ref{Name: network.Name}, IPv4: &hostnetwork.AddressPolicy{Mode: "Static"}}}}},
		Networks:         []hostnetwork.PhysicalNetwork{{Identity: network, SiteRef: hostnetwork.Ref{Name: "site"}, IPv4: &hostnetwork.Family{Subnet: "192.0.2.0/24", Gateway: "192.0.2.1", IPAM: hostnetwork.IPAM{ClassName: "public"}}}},
		ExpectedNetworks: []hostnetwork.Identity{network},
		Assignments:      []hostnetwork.Assignment{{Binding: "public", Family: "IPv4", Claim: claim, Allocation: allocation, BoundAllocationUID: allocation.UID, Phase: "Bound", Ready: true, Address: "192.0.2.10", NetworkUID: network.UID, ClassName: "public", OwnerUID: device.UID, GrantRef: "protected-grant"}},
	}
	input.Network.Bindings[0].Network.IPv6 = &hostnetwork.IPv6Policy{Mode: "Enabled", RouterAdvertisements: "Ignore", LinkLocal: "Disabled", Addresses: []hostnetwork.AddressPolicy{}}
	for _, supplied := range []map[string]string{nil, {"not-a-rendered-file": Hash([]byte("caller bytes"))}} {
		c.RenderedFiles = supplied
		compiled, err := CompileConfig(input, c)
		if err != nil {
			t.Fatal(err)
		}
		want, err := networkd.Digests(compiled.Network)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(compiled.RenderedFiles, want) || compiled.RendererVersion != networkd.Version {
			t.Fatal("hashes not derived by renderer")
		}
		if _, err = compiled.Canonical(); err != nil {
			t.Fatal(err)
		}
	}
	input.Network.Bindings[0].Network.IPv6 = nil
	if _, err := CompileConfig(input, c); err == nil {
		t.Fatal("compiled unsupported kernel IPv6 disable policy")
	}
}
func TestCanonicalRejectsRenderedDriftWithoutExpectedDigest(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"hash": func(c *Config) {
			for n := range c.RenderedFiles {
				c.RenderedFiles[n] = Hash([]byte("changed"))
				break
			}
		},
		"network":            func(c *Config) { c.Network.PhysicalLinks[0].MTU = 9000 },
		"unsupported policy": func(c *Config) { c.Network.Bindings[0].IPv6.DHCP = true },
		"version":            func(c *Config) { c.RendererVersion = "future" },
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := fixture(t)
			mutate(&c)
			if _, err := c.Canonical(); err == nil {
				t.Fatal("unverified rendering accepted")
			}
		})
	}
}
