package hostnetwork

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
)

func ident(name string) Identity {
	return Identity{Authority: "https://provider.example", Project: "provider", Namespace: "default", Name: name, UID: name + "-uid", Revision: "1"}
}
func fixture(ports int) Input {
	in := Input{Device: ident("host"), Site: "site", BootInterface: "port0", AllocationBootInterface: "port0", Network: DeviceNetwork{SchemaVersion: "v1"}}
	bond := Bond{Name: "bond0", StableMAC: "02:00:00:00:20:01", MTU: 1500, Mode: "802.3ad", LACPRate: "slow", TransmitHashPolicy: "layer3+4"}
	for i := 0; i < ports; i++ {
		name := fmt.Sprintf("port%d", i)
		link := fmt.Sprintf("uplink%d", i)
		in.Ports = append(in.Ports, Port{name, fmt.Sprintf("02:00:00:00:10:%02x", i+1)})
		in.Network.PhysicalLinks = append(in.Network.PhysicalLinks, PhysicalLink{link, name, 1500})
		bond.Members = append(bond.Members, link)
	}
	in.Network.Bonds = []Bond{bond}
	in.Network.VLANs = []VLAN{{Name: "bond0.51", Parent: LinkRef{"Bond", "bond0"}, Tag: 51, MTU: 1500, MACPolicy: "InheritParent"}}
	for i, name := range []string{"public", "private"} {
		n := PhysicalNetwork{Identity: ident(name), SiteRef: Ref{"site"}}
		v4, v6 := "192.0.2.0/24", "2001:db8:100::/64"
		a4, a6 := "192.0.2.10", "2001:db8:100::10"
		link := LinkRef{"Bond", "bond0"}
		if i == 1 {
			v4, v6 = "198.51.100.16/28", "2001:db8:51::/64"
			a4, a6 = "198.51.100.18", "2001:db8:51::10"
			link = LinkRef{"VLAN", "bond0.51"}
			n.Routes = []Route{{Destination: "203.0.113.0/24", Gateway: "198.51.100.17", Metric: 100}}
		}
		n.IPv4 = &Family{Subnet: v4, IPAM: IPAM{ClassName: name + "-v4"}}
		n.IPv6 = &Family{Subnet: v6, IPAM: IPAM{ClassName: name + "-v6"}}
		if i == 0 {
			n.IPv4.Gateway = "192.0.2.1"
			n.IPv6.Gateway = "2001:db8:100::1"
			n.DNS = DNS{Servers: []string{"192.0.2.53", "2001:db8::53"}, SearchDomains: []string{"example.test"}}
		}
		in.Networks = append(in.Networks, n)
		in.ExpectedNetworks = append(in.ExpectedNetworks, n.Identity)
		in.Network.Bindings = append(in.Network.Bindings, Binding{Name: name, Scope: "ProviderHost", Link: link, Network: &BindingNetwork{PhysicalNetworkRef: Ref{name}, IPv4: &AddressPolicy{Mode: "Static"}, IPv6: &IPv6Policy{Mode: "Enabled", RouterAdvertisements: "Ignore", LinkLocal: "Enabled", Addresses: []AddressPolicy{{Mode: "Static"}}}}})
		for j, fam := range []string{"IPv4", "IPv6"} {
			addr, class := a4, n.IPv4.IPAM.ClassName
			if j == 1 {
				addr, class = a6, n.IPv6.IPAM.ClassName
			}
			allocation := ident(name + fam + "allocation")
			in.Assignments = append(in.Assignments, Assignment{Binding: name, Family: fam, Claim: ident(name + fam + "claim"), Allocation: allocation, BoundAllocationUID: allocation.UID, Phase: "Bound", Ready: true, Address: addr, NetworkUID: n.Identity.UID, ClassName: class, OwnerUID: in.Device.UID, GrantRef: "protected-grant"})
		}
	}
	return in
}
func TestYULGolden(t *testing.T) {
	in := fixture(2)
	before, _ := json.Marshal(in)
	r, e := Compile(in)
	if e != nil {
		t.Fatal(e)
	}
	after, _ := json.Marshal(in)
	if !bytes.Equal(before, after) {
		t.Fatal("input mutated")
	}
	b, e := json.MarshalIndent(r.Configuration, "", "  ")
	if e != nil {
		t.Fatal(e)
	}
	b = append(b, '\n')
	if os.Getenv("UPDATE_HOSTNETWORK_GOLDEN") == "1" {
		if e = os.WriteFile("testdata/yul-resolved.json", b, 0644); e != nil {
			t.Fatal(e)
		}
	}
	want, e := os.ReadFile("testdata/yul-resolved.json")
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(b, want) {
		t.Fatalf("golden mismatch: %s", b)
	}
	private, public := r.Configuration.Bindings[0], r.Configuration.Bindings[1]
	if len(private.Routes) != 1 || len(public.Routes) != 2 || len(private.DNS.Servers) != 0 || len(public.DNS.Servers) != 2 {
		t.Fatal("routes/DNS lost")
	}
}
func TestDFWAndDeterminism(t *testing.T) {
	in := fixture(4)
	in.Network.Bonds[0].TransmitHashPolicy = "encap3+4"
	a, e := Compile(in)
	if e != nil {
		t.Fatal(e)
	}
	in.Ports[0], in.Ports[3] = in.Ports[3], in.Ports[0]
	in.Network.PhysicalLinks[0], in.Network.PhysicalLinks[3] = in.Network.PhysicalLinks[3], in.Network.PhysicalLinks[0]
	in.Network.Bonds[0].Members[0], in.Network.Bonds[0].Members[3] = in.Network.Bonds[0].Members[3], in.Network.Bonds[0].Members[0]
	in.Networks[0], in.Networks[1] = in.Networks[1], in.Networks[0]
	in.Assignments[0], in.Assignments[3] = in.Assignments[3], in.Assignments[0]
	b, e := Compile(in)
	if e != nil {
		t.Fatal(e)
	}
	ab, ad, e := Canonical(a)
	if e != nil {
		t.Fatal(e)
	}
	bb, bd, e := Canonical(b)
	if e != nil || !bytes.Equal(ab, bb) || ad != bd {
		t.Fatal("non deterministic retained bytes")
	}
	in.Networks[0].Identity.Revision = "new"
	if _, e = Compile(in); e == nil {
		t.Fatal("changed revision accepted")
	}
	ab2, ad2, _ := Canonical(a)
	if !bytes.Equal(ab, ab2) || ad != ad2 {
		t.Fatal("retained retry changed")
	}
}
func TestReject(t *testing.T) {
	tests := map[string]func(*Input){
		"three members":       func(i *Input) { i.Network.Bonds[0].Members = append(i.Network.Bonds[0].Members, "third") },
		"replacement":         func(i *Input) { i.Networks[0].Identity.UID = "replacement" },
		"site":                func(i *Input) { i.Networks[0].SiteRef.Name = "wrong" },
		"authority":           func(i *Input) { i.Assignments[0].Claim.Authority = "ambient" },
		"pending":             func(i *Input) { i.Assignments[0].Phase = "Pending" },
		"not ready":           func(i *Input) { i.Assignments[0].Ready = false },
		"allocation mismatch": func(i *Input) { i.Assignments[0].BoundAllocationUID = "other" },
		"subnet":              func(i *Input) { i.Assignments[0].Address = "198.51.100.19" },
		"class":               func(i *Input) { i.Assignments[0].ClassName = "other" },
		"scope":               func(i *Input) { i.Assignments[0].Scope = map[string]string{"location": "other"} },
		"owner":               func(i *Input) { i.Assignments[0].OwnerUID = "other" },
		"grant":               func(i *Input) { i.Assignments[0].GrantRef = "" },
		"explicit claim":      func(i *Input) { i.Network.Bindings[0].Network.IPv4.ClaimRef = &Ref{"missing"} },
		"boot":                func(i *Input) { i.AllocationBootInterface = "port1" },
		"missing port":        func(i *Input) { i.Network.PhysicalLinks[0].InventoryInterface = "missing" },
		"shared member":       func(i *Input) { i.Network.Bonds[0].Members[1] = i.Network.Bonds[0].Members[0] },
		"cycle":               func(i *Input) { i.Network.VLANs[0].Parent = LinkRef{"VLAN", "bond0.51"} },
		"member address":      func(i *Input) { i.Network.Bindings[0].Link = LinkRef{"Physical", "uplink0"} },
		"DHCP":                func(i *Input) { i.Network.Bindings[0].Network.IPv4.Mode = "DHCP" },
		"tenant":              func(i *Input) { i.Network.Bindings[0].Scope = "Allocation" },
		"RA":                  func(i *Input) { i.Network.Bindings[0].Network.IPv6.RouterAdvertisements = "Accept" },
		"on link":             func(i *Input) { i.Networks[1].Routes[0].OnLink = true },
		"default conflict":    func(i *Input) { i.Networks[1].IPv4.Gateway = "198.51.100.17" },
		"route family":        func(i *Input) { i.Networks[1].Routes[0].Gateway = "2001:db8:51::1" },
		"dns conflict":        func(i *Input) { i.Networks[1].DNS.Servers = []string{"198.51.100.20"} },
		"duplicate mac":       func(i *Input) { i.Ports[1].PermanentMAC = i.Ports[0].PermanentMAC },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			in := fixture(2)
			change(&in)
			if _, e := Compile(in); e == nil {
				t.Fatal("accepted invalid input")
			}
		})
	}
}
func TestHostingAndDisabledIPv6(t *testing.T) {
	in := fixture(2)
	in.Network.Bindings = in.Network.Bindings[:1]
	in.Network.VLANs = nil
	in.Networks = in.Networks[:1]
	in.ExpectedNetworks = in.ExpectedNetworks[:1]
	in.Assignments = in.Assignments[:1]
	in.Network.Bindings[0].Network.IPv6 = nil
	r, e := Compile(in)
	if e != nil {
		t.Fatal(e)
	}
	raw, err := json.MarshalIndent(r.Configuration, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if os.Getenv("UPDATE_HOSTNETWORK_GOLDEN") == "1" {
		if err := os.WriteFile("testdata/hosting-resolved.json", raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := os.ReadFile("testdata/hosting-resolved.json")
	if err != nil || !bytes.Equal(raw, expected) {
		t.Fatal("hosting golden mismatch", err)
	}
	b := r.Configuration.Bindings[0]
	if b.IPv6.Mode != "Disabled" || len(b.Routes) != 1 || !reflect.DeepEqual(b.Addresses, []string{"192.0.2.10/24"}) {
		t.Fatal(b)
	}
}

func TestEnabledIPv6WithoutStaticAddresses(t *testing.T) {
	for _, linkLocal := range []string{"Enabled", "Disabled"} {
		t.Run(linkLocal, func(t *testing.T) {
			input := fixture(2)
			input.Network.Bindings = input.Network.Bindings[:1]
			input.Network.VLANs = nil
			input.Networks = input.Networks[:1]
			input.ExpectedNetworks = input.ExpectedNetworks[:1]
			input.Assignments = input.Assignments[:1]
			input.Network.Bindings[0].Network.IPv6 = &IPv6Policy{Mode: "Enabled", RouterAdvertisements: "Ignore", LinkLocal: linkLocal, Addresses: []AddressPolicy{}}
			before, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			retained, err := Compile(input)
			if err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(input)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("compiler mutated explicit IPv6 policy", err)
			}
			binding := retained.Configuration.Bindings[0]
			if binding.IPv6.Mode != "Enabled" || binding.IPv6.LinkLocal != linkLocal || len(binding.IPv6.Addresses) != 0 || !reflect.DeepEqual(binding.Addresses, []string{"192.0.2.10/24"}) || len(binding.Routes) != 1 || binding.Routes[0].Destination != "0.0.0.0/0" {
				t.Fatalf("unexpected address or route effects: %+v", binding)
			}
			input.Networks[0].Routes = []Route{{Destination: "2001:db8:200::/64", Gateway: "2001:db8:100::1", Metric: 100}}
			if _, err := Compile(input); err == nil {
				t.Fatal("accepted IPv6 route without an assigned IPv6 address")
			}
			input.Networks[0].Routes = nil
			input.Networks[0].IPv6 = nil
			if _, err := Compile(input); err != nil {
				t.Fatal("addressless IPv6 required an unused subnet", err)
			}
			input.Network.Bindings[0].Network.IPv4 = nil
			input.Assignments = nil
			if _, err := Compile(input); err == nil {
				t.Fatal("accepted a binding without any static addresses")
			}
		})
	}
	input := fixture(2)
	input.Network.Bindings[0].Network.IPv6.LinkLocal = "Disabled"
	if _, err := Compile(input); err == nil {
		t.Fatal("accepted static IPv6 without link-local policy")
	}
}

func TestInvalidGateways(t *testing.T) {
	for _, gateway := range []string{"192.0.2.0", "192.0.2.255", "192.0.2.10"} {
		for _, explicit := range []bool{false, true} {
			in := fixture(2)
			if explicit {
				in.Networks[0].Routes = []Route{{Destination: "203.0.114.0/24", Gateway: gateway}}
			} else {
				in.Networks[0].IPv4.Gateway = gateway
			}
			if _, err := Compile(in); err == nil {
				t.Fatalf("accepted gateway %s explicit=%v", gateway, explicit)
			}
		}
	}
}

func TestCanonicalEscaping(t *testing.T) {
	r, e := Compile(fixture(2))
	if e != nil {
		t.Fatal(e)
	}
	r.Assignments[0].GrantRef = "literal \\u2028 and actual \u2028 <>&"
	r.Assignments[0].Scope = map[string]string{"\U00010000": "supplementary", "\ue000": "bmp"}
	b, _, e := Canonical(r)
	if e != nil {
		t.Fatal(e)
	}
	var got Retained
	if e = json.Unmarshal(b, &got); e != nil {
		t.Fatal(e)
	}
	if got.Assignments[0].GrantRef != r.Assignments[0].GrantRef {
		t.Fatal("canonical encoding changed string")
	}
	if bytes.Index(b, []byte("\U00010000")) > bytes.Index(b, []byte("\ue000")) {
		t.Fatal("keys not UTF16 ordered")
	}
}
