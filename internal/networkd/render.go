// Package networkd renders the bounded static host-network contract without
// inspecting or modifying the host. Rendering is not authorization to install.
package networkd

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"go.datum.net/fleet/internal/hostnetwork"
)

// Version identifies exact rendered bytes. Any output change requires a new
// identity and qualification; golden tests preserve the existing v1 bytes.
const Version = "fleet-networkd/debian12-static-v1"

var linkName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
var domainLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func validMAC(s string) bool {
	m, err := net.ParseMAC(s)
	return err == nil && len(m) == 6 && m.String() == s && m[0]&1 == 0 && s != "00:00:00:00:00:00"
}
func address(s string) (netip.Addr, error) {
	a, e := netip.ParseAddr(s)
	if e != nil || a.String() != s || a.Zone() != "" || a.Is4In6() || a.IsUnspecified() || a.IsMulticast() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return netip.Addr{}, fmt.Errorf("invalid canonical address %q", s)
	}
	return a, nil
}
func usable(a netip.Addr, p netip.Prefix) bool {
	if !p.Contains(a) {
		return false
	}
	if !a.Is4() || p.Bits() >= 31 {
		return true
	}
	if a == p.Masked().Addr() {
		return false
	}
	b := a.As4()
	n := p.Masked().Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	v := uint32(n[0])<<24 | uint32(n[1])<<16 | uint32(n[2])<<8 | uint32(n[3])
	return uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]) != v|host
}

type link struct {
	kind string
	mtu  int
	mac  string
	bond hostnetwork.Bond
	vlan hostnetwork.VLAN
}

// Render validates all inputs before producing deterministic networkd files.
// Optional nil and empty slices both represent no entries in the typed contract.
func Render(c hostnetwork.Resolved) (map[string][]byte, error) {
	fail := func(s string) (map[string][]byte, error) { return nil, fmt.Errorf("networkd: %s", s) }
	if c.SchemaVersion != hostnetwork.SchemaVersion || len(c.PhysicalLinks) == 0 || len(c.PhysicalLinks) > 32 || len(c.Bonds) > 16 || len(c.VLANs) > 64 || len(c.Bindings) == 0 || len(c.Bindings) > 64 {
		return fail("unsupported schema or topology bounds")
	}
	links := map[string]link{}
	identities := map[string]bool{}
	members := map[string]string{}
	add := func(n string, l link) bool {
		if !linkName.MatchString(n) || l.mtu < 1280 || l.mtu > 9216 {
			return false
		}
		if _, ok := links[n]; ok {
			return false
		}
		links[n] = l
		return true
	}
	for _, p := range c.PhysicalLinks {
		if p.InventoryInterface == "" || !validMAC(p.PermanentMAC) || identities[p.PermanentMAC] || !add(p.Name, link{kind: "Physical", mtu: p.MTU, mac: p.PermanentMAC}) {
			return fail("invalid physical identity or link")
		}
		identities[p.PermanentMAC] = true
	}
	for _, b := range c.Bonds {
		if !add(b.Name, link{kind: "Bond", mtu: b.MTU, bond: b}) || !validMAC(b.StableMAC) || identities[b.StableMAC] || b.Mode != "802.3ad" || (b.LACPRate != "slow" && b.LACPRate != "fast") || (b.TransmitHashPolicy != "layer3+4" && b.TransmitHashPolicy != "encap3+4") || (len(b.Members) != 2 && len(b.Members) != 4) {
			return fail("invalid bond policy")
		}
		identities[b.StableMAC] = true
		for _, m := range b.Members {
			if links[m].kind != "Physical" || members[m] != "" || links[m].mtu < b.MTU {
				return fail("invalid bond member")
			}
			members[m] = b.Name
		}
	}
	tags := map[string]bool{}
	for _, v := range c.VLANs {
		p := links[v.Parent.Name]
		tag := fmt.Sprintf("%s/%d", v.Parent.Name, v.Tag)
		if (v.Parent.Kind != "Physical" && v.Parent.Kind != "Bond") || p.kind != v.Parent.Kind || members[v.Parent.Name] != "" || v.Tag < 1 || v.Tag > 4094 || tags[tag] || v.MACPolicy != "InheritParent" || v.MTU > p.mtu || !add(v.Name, link{kind: "VLAN", mtu: v.MTU, vlan: v}) {
			return fail("invalid VLAN policy")
		}
		tags[tag] = true
	}
	bindings := map[string]hostnetwork.ResolvedBinding{}
	names := map[string]bool{}
	assigned := map[netip.Addr]bool{}
	routes := map[string]bool{}
	var dns *hostnetwork.DNS
	for _, b := range c.Bindings {
		n := b.Link.Name
		if !linkName.MatchString(b.Name) || names[b.Name] || links[n].kind == "" || links[n].kind != b.Link.Kind || members[n] != "" {
			return fail("invalid binding identity")
		}
		if _, ok := bindings[n]; ok {
			return fail("duplicate binding link")
		}
		names[b.Name] = true
		bindings[n] = b
		if len(b.Addresses) == 0 || len(b.Addresses) > 16 || len(b.Routes) > 66 || len(b.DNS.Servers) > 8 || len(b.DNS.SearchDomains) > 8 {
			return fail("binding exceeds bounds")
		}
		var networks []netip.Prefix
		for _, s := range b.Addresses {
			p, e := netip.ParsePrefix(s)
			if e != nil || p.String() != s {
				return fail("noncanonical CIDR")
			}
			a, e := address(p.Addr().String())
			if e != nil || !usable(a, p) || assigned[a] {
				return fail("invalid or duplicate host address")
			}
			assigned[a] = true
			networks = append(networks, p.Masked())
		}
		p := b.IPv6
		if p.Mode == "Disabled" {
			return fail("unsupported IPv6 policy: Disabled requires a qualified kernel IPv6 disable mechanism")
		}
		if p.Mode != "Enabled" || p.DHCP || p.SLAAC || p.RouterAdvertisements != "Ignore" || (p.LinkLocal != "Enabled" && p.LinkLocal != "Disabled") || p.RA != nil || len(p.Addresses) != 0 {
			return fail("unsupported IPv6 policy")
		}
		for _, r := range b.Routes {
			dst, e := netip.ParsePrefix(r.Destination)
			if e != nil || dst.Masked() != dst || dst.String() != r.Destination || dst.Addr().Is4In6() {
				return fail("noncanonical route")
			}
			gw, e := address(r.Gateway)
			reachable := false
			for _, subnet := range networks {
				reachable = reachable || usable(gw, subnet)
			}
			if e != nil || r.OnLink || dst.Addr().BitLen() != gw.BitLen() || !reachable || r.Metric < 0 || uint64(r.Metric) > 4294967295 || routes[r.Destination] {
				return fail("invalid or conflicting route")
			}
			routes[r.Destination] = true
		}
		seen := map[string]bool{}
		for _, s := range b.DNS.Servers {
			if _, e := address(s); e != nil || seen[s] {
				return fail("invalid DNS server")
			}
			seen[s] = true
		}
		seen = map[string]bool{}
		for _, d := range b.DNS.SearchDomains {
			if len(d) > 253 || seen[d] {
				return fail("invalid DNS domain")
			}
			for _, label := range strings.Split(d, ".") {
				if !domainLabel.MatchString(label) {
					return fail("invalid DNS domain")
				}
			}
			seen[d] = true
		}
		if len(b.DNS.Servers) > 0 || len(b.DNS.SearchDomains) > 0 {
			if dns != nil && (!equalStrings(dns.Servers, b.DNS.Servers) || !equalStrings(dns.SearchDomains, b.DNS.SearchDomains)) {
				return fail("conflicting DNS contributions")
			}
			copy := b.DNS
			dns = &copy
		}
	}
	for _, b := range c.Bindings {
		for _, r := range b.Routes {
			a, _ := address(r.Gateway)
			if assigned[a] {
				return fail("gateway is an assigned host address")
			}
		}
	}
	files := map[string][]byte{}
	vlans := append([]hostnetwork.VLAN(nil), c.VLANs...)
	sort.Slice(vlans, func(i, j int) bool { return vlans[i].Name < vlans[j].Name })
	for n, l := range links {
		match := "PermanentMACAddress=" + l.mac
		if l.kind != "Physical" {
			match = "Name=" + n
			text := fmt.Sprintf("[NetDev]\nName=%s\nKind=%s\nMTUBytes=%d\n", n, strings.ToLower(l.kind), l.mtu)
			if l.kind == "Bond" {
				b := l.bond
				text += fmt.Sprintf("MACAddress=%s\n\n[Bond]\nMode=802.3ad\nLACPTransmitRate=%s\nTransmitHashPolicy=%s\nMIIMonitorSec=100ms\n", b.StableMAC, b.LACPRate, b.TransmitHashPolicy)
			} else {
				text += fmt.Sprintf("\n[VLAN]\nId=%d\n", l.vlan.Tag)
			}
			files["10-fleet-"+n+".netdev"] = []byte(text)
		}
		b, bound := bindings[n]
		local := "no"
		if bound && b.IPv6.LinkLocal == "Enabled" {
			local = "ipv6"
		}
		text := fmt.Sprintf("[Match]\n%s\n\n[Link]\nMTUBytes=%d\n\n[Network]\nDHCP=no\nIPv6AcceptRA=no\nLinkLocalAddressing=%s\n", match, l.mtu, local)
		if members[n] != "" {
			text += "Bond=" + members[n] + "\n"
		}
		for _, v := range vlans {
			if v.Parent.Name == n {
				text += "VLAN=" + v.Name + "\n"
			}
		}
		if bound {
			addresses := append([]string(nil), b.Addresses...)
			sort.Strings(addresses)
			for _, a := range addresses {
				text += "Address=" + a + "\n"
			}
			for _, s := range b.DNS.Servers {
				text += "DNS=" + s + "\n"
			}
			if len(b.DNS.SearchDomains) > 0 {
				text += "Domains=" + strings.Join(b.DNS.SearchDomains, " ") + "\n"
			}
			rs := append([]hostnetwork.Route(nil), b.Routes...)
			sort.Slice(rs, func(i, j int) bool {
				a, b := rs[i], rs[j]
				if a.Destination != b.Destination {
					return a.Destination < b.Destination
				}
				if a.Metric != b.Metric {
					return a.Metric < b.Metric
				}
				return a.Gateway < b.Gateway
			})
			for _, r := range rs {
				text += fmt.Sprintf("\n[Route]\nDestination=%s\nGateway=%s\nGatewayOnLink=no\nMetric=%d\n", r.Destination, r.Gateway, r.Metric)
			}
		}
		files["20-fleet-"+n+".network"] = []byte(text)
	}
	return files, nil
}
func equalStrings(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || reflect.DeepEqual(a, b))
}

// Digests renders and hashes each file using the retained sha256:<hex> format.
func Digests(c hostnetwork.Resolved) (map[string]string, error) {
	files, err := Render(c)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(files))
	for name, data := range files {
		result[name] = fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	}
	return result, nil
}
