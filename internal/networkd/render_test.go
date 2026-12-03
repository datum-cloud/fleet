package networkd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/hostnetwork"
)

func fixture(t *testing.T, name string) hostnetwork.Resolved {
	t.Helper()
	raw, e := os.ReadFile("../hostnetwork/testdata/" + name + "-resolved.json")
	if e != nil {
		t.Fatal(e)
	}
	var c hostnetwork.Resolved
	if e = json.Unmarshal(raw, &c); e != nil {
		t.Fatal(e)
	}
	return c
}
func TestGolden(t *testing.T) {
	c := fixture(t, "yul")
	files, e := Render(c)
	if e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile("../../hack/runtime-os-proof/networkd-golden.json")
	if e != nil {
		t.Fatal(e)
	}
	var golden map[string]string
	if e = json.Unmarshal(raw, &golden); e != nil {
		t.Fatal(e)
	}
	if len(files) != len(golden) {
		t.Fatal("file set changed")
	}
	for n, want := range golden {
		if string(files[n]) != want {
			t.Fatalf("%s bytes changed; a new renderer identity is required", n)
		}
	}
	if Version != "fleet-networkd/debian12-static-v1" {
		t.Fatal("update golden qualification for new identity")
	}
	hashes, e := Digests(c)
	if e != nil {
		t.Fatal(e)
	}
	for n, data := range files {
		if hashes[n] != fmt.Sprintf("sha256:%x", sha256.Sum256(data)) {
			t.Fatal("hash mismatch")
		}
	}
	before, _ := json.Marshal(c)
	_, _ = Render(c)
	after, _ := json.Marshal(c)
	if string(before) != string(after) {
		t.Fatal("mutated input")
	}
	slices.Reverse(c.PhysicalLinks)
	slices.Reverse(c.Bonds[0].Members)
	slices.Reverse(c.Bindings)
	for i := range c.Bindings {
		slices.Reverse(c.Bindings[i].Addresses)
		slices.Reverse(c.Bindings[i].Routes)
	}
	shuffled, e := Render(c)
	if e != nil || !reflect.DeepEqual(files, shuffled) {
		t.Fatalf("not deterministic: %v", e)
	}
}
func TestProfiles(t *testing.T) {
	for _, count := range []int{2, 4} {
		c := fixture(t, "yul")
		for len(c.PhysicalLinks) < count {
			p := c.PhysicalLinks[0]
			p.Name = fmt.Sprintf("uplink%d", len(c.PhysicalLinks))
			p.PermanentMAC = fmt.Sprintf("02:00:00:00:10:%02x", len(c.PhysicalLinks)+1)
			c.PhysicalLinks = append(c.PhysicalLinks, p)
			c.Bonds[0].Members = append(c.Bonds[0].Members, p.Name)
		}
		files, e := Render(c)
		if e != nil {
			t.Fatal(e)
		}
		for _, p := range c.PhysicalLinks {
			text := string(files["20-fleet-"+p.Name+".network"])
			if !strings.Contains(text, "PermanentMACAddress="+p.PermanentMAC) || strings.Contains(text, "\nMACAddress=") || strings.Contains(text, "\nAddress=") {
				t.Fatal("member identity or address drift")
			}
		}
		for n, data := range files {
			if strings.HasSuffix(n, ".network") && (!strings.Contains(string(data), "DHCP=no\n") || !strings.Contains(string(data), "IPv6AcceptRA=no\n")) {
				t.Fatal("dynamic networking enabled")
			}
		}
	}
	c := fixture(t, "hosting")
	c.Bindings[0].IPv6.Mode = "Enabled"
	c.PhysicalLinks[0].InventoryInterface = "inventory-name-longer-than-kernel-interface-names"
	c.VLANs = nil
	if _, e := Render(c); e != nil {
		t.Fatal(e)
	}
	c.Bonds = nil
	c.PhysicalLinks = c.PhysicalLinks[:1]
	c.Bindings = c.Bindings[:1]
	c.Bindings[0].Link = hostnetwork.LinkRef{Kind: "Physical", Name: c.PhysicalLinks[0].Name}
	c.Bindings[0].DNS = hostnetwork.DNS{}
	c.Bindings[0].Routes = nil
	for _, cidr := range []string{"192.0.2.0/31", "192.0.2.1/32"} {
		c.Bindings[0].Addresses = []string{cidr}
		if _, e := Render(c); e != nil {
			t.Fatal(e)
		}
	}
}
func TestDisabledIPv6FailsClosed(t *testing.T) {
	for _, profile := range []string{"hosting", "mixed"} {
		t.Run(profile, func(t *testing.T) {
			config := fixture(t, "hosting")
			if profile == "mixed" {
				config = fixture(t, "yul")
				config.Bindings[0].Addresses = []string{"198.51.100.18/28"}
				config.Bindings[0].IPv6.Mode = "Disabled"
				config.Bindings[0].IPv6.LinkLocal = "Disabled"
			}
			before, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			files, err := Render(config)
			if err == nil || !strings.Contains(err.Error(), "Disabled requires a qualified kernel IPv6 disable mechanism") || files != nil {
				t.Fatalf("Disabled policy must fail without files: files=%v error=%v", files, err)
			}
			digests, err := Digests(config)
			if err == nil || !strings.Contains(err.Error(), "Disabled requires a qualified kernel IPv6 disable mechanism") || digests != nil {
				t.Fatalf("Disabled policy must fail without digests: digests=%v error=%v", digests, err)
			}
			after, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatal("unsupported policy was mutated")
			}
		})
	}
}
func TestEnabledIPv6WithoutAddressesOrLinkLocal(t *testing.T) {
	config := fixture(t, "hosting")
	config.Bindings[0].IPv6.Mode = "Enabled"
	files, err := Render(config)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Match]\nName=bond0\n\n[Link]\nMTUBytes=1500\n\n[Network]\nDHCP=no\nIPv6AcceptRA=no\nLinkLocalAddressing=no\nAddress=192.0.2.10/24\nDNS=192.0.2.53\nDNS=2001:db8::53\nDomains=example.test\n\n[Route]\nDestination=0.0.0.0/0\nGateway=192.0.2.1\nGatewayOnLink=no\nMetric=100\n"
	if got := string(files["20-fleet-bond0.network"]); got != want {
		t.Fatalf("Enabled IPv6 without addresses changed rendered bytes:\ngot %q\nwant %q", got, want)
	}
}
func TestRejectedProfiles(t *testing.T) {
	tests := map[string]func(*hostnetwork.Resolved){
		"schema":           func(c *hostnetwork.Resolved) { c.SchemaVersion = "future" },
		"path":             func(c *hostnetwork.Resolved) { c.PhysicalLinks[0].Name = "../escape" },
		"duplicate MAC":    func(c *hostnetwork.Resolved) { c.PhysicalLinks[0].PermanentMAC = c.PhysicalLinks[1].PermanentMAC },
		"multicast MAC":    func(c *hostnetwork.Resolved) { c.PhysicalLinks[0].PermanentMAC = "01:00:00:00:00:01" },
		"member reuse":     func(c *hostnetwork.Resolved) { c.Bonds[0].Members[1] = c.Bonds[0].Members[0] },
		"member count":     func(c *hostnetwork.Resolved) { c.Bonds[0].Members = c.Bonds[0].Members[:1] },
		"mode":             func(c *hostnetwork.Resolved) { c.Bonds[0].Mode = "active-backup" },
		"mtu":              func(c *hostnetwork.Resolved) { c.Bonds[0].MTU = 9000 },
		"tag":              func(c *hostnetwork.Resolved) { c.VLANs[0].Tag = 4095 },
		"parent":           func(c *hostnetwork.Resolved) { c.VLANs[0].Parent.Name = c.VLANs[0].Name },
		"DHCP":             func(c *hostnetwork.Resolved) { c.Bindings[0].IPv6.DHCP = true },
		"SLAAC":            func(c *hostnetwork.Resolved) { c.Bindings[0].IPv6.SLAAC = true },
		"RA":               func(c *hostnetwork.Resolved) { c.Bindings[0].IPv6.RouterAdvertisements = "Accept" },
		"RA controls":      func(c *hostnetwork.Resolved) { c.Bindings[0].IPv6.RA = &hostnetwork.RAPolicy{} },
		"disabled IPv6":    func(c *hostnetwork.Resolved) { c.Bindings[0].IPv6.Mode = "Disabled" },
		"DNS conflict":     func(c *hostnetwork.Resolved) { c.Bindings[0].DNS.Servers = []string{"198.51.100.53"} },
		"domain injection": func(c *hostnetwork.Resolved) { c.Bindings[0].DNS.SearchDomains = []string{"evil\nAddress=1.2.3.4"} },
		"DNS bounds":       func(c *hostnetwork.Resolved) { c.Bindings[0].DNS.Servers = make([]string, 9) },
	}
	// The public binding has the IPv4 default route and 192.0.2.10/24.
	for _, gw := range []string{"192.0.2.0", "192.0.2.255", "192.0.2.10", "198.51.100.1"} {
		tests["gateway "+gw] = func(c *hostnetwork.Resolved) {
			for i := range c.Bindings {
				for j := range c.Bindings[i].Routes {
					if c.Bindings[i].Routes[j].Destination == "0.0.0.0/0" {
						c.Bindings[i].Routes[j].Gateway = gw
					}
				}
			}
		}
	}
	for _, ip := range []string{"192.0.2.0/24", "192.0.2.255/24"} {
		tests["host "+ip] = func(c *hostnetwork.Resolved) { c.Bindings[1].Addresses[0] = ip }
	}
	tests["onlink"] = func(c *hostnetwork.Resolved) { c.Bindings[1].Routes[0].OnLink = true }
	tests["duplicate route"] = func(c *hostnetwork.Resolved) {
		c.Bindings[1].Routes = append(c.Bindings[1].Routes, c.Bindings[1].Routes[0])
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			c := fixture(t, "yul")
			mutate(&c)
			files, e := Render(c)
			if e == nil || files != nil {
				t.Fatal("invalid input produced files")
			}
		})
	}
}
