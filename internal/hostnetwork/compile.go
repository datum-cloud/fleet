package hostnetwork

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"
)

var linkName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)

func validIdentity(i Identity) bool {
	return i.Authority != "" && i.Project != "" && i.Namespace != "" && i.Name != "" && i.UID != "" && i.Revision != ""
}
func sameScope(a, b Identity) bool {
	return a.Authority == b.Authority && a.Project == b.Project && a.Namespace == b.Namespace
}
func mac(s string) (string, error) {
	m, e := net.ParseMAC(s)
	if e != nil || len(m) != 6 || m[0]&1 != 0 || bytes.Equal(m, make([]byte, 6)) {
		return "", fmt.Errorf("invalid unicast permanent/stable MAC %q", s)
	}
	return m.String(), nil
}
func address(s string) (netip.Addr, error) {
	a, e := netip.ParseAddr(s)
	if e != nil || a.Is4In6() || a.Zone() != "" || !a.IsGlobalUnicast() {
		return netip.Addr{}, fmt.Errorf("invalid host address %q", s)
	}
	return a, nil
}
func prefix(s string) (netip.Prefix, error) {
	p, e := netip.ParsePrefix(s)
	if e != nil || p.Addr().Is4In6() {
		return netip.Prefix{}, fmt.Errorf("invalid prefix %q", s)
	}
	return p.Masked(), nil
}

// Compile resolves static provider-host intent against supplied evidence. It
// returns independent data and fails closed on unsupported dynamic/tenant use.
func Compile(input Input) (Retained, error) {
	// Copy before normalization so input slices/maps remain caller-owned.
	raw, e := json.Marshal(input)
	if e != nil {
		return Retained{}, e
	}
	if len(raw) > 1<<20 {
		return Retained{}, fmt.Errorf("input exceeds 1 MiB")
	}
	var in Input
	if e = json.Unmarshal(raw, &in); e != nil {
		return Retained{}, e
	}
	fail := func(s string) (Retained, error) { return Retained{}, fmt.Errorf("host network: %s", s) }
	if !validIdentity(in.Device) || in.Site == "" {
		return fail("missing device identity/site")
	}
	if in.Network.SchemaVersion != "v1" {
		return fail("unsupported intent schema")
	}
	if len(in.Ports) > 64 || len(in.Network.PhysicalLinks) == 0 || len(in.Network.PhysicalLinks) > 32 || len(in.Network.Bonds) > 16 || len(in.Network.VLANs) > 64 || len(in.Network.Bindings) == 0 || len(in.Network.Bindings) > 64 || len(in.Networks) > 64 || len(in.Assignments) > 128 {
		return fail("graph bounds exceeded")
	}
	ports := map[string]string{}
	macs := map[string]bool{}
	for _, p := range in.Ports {
		m, err := mac(p.PermanentMAC)
		if err != nil {
			return Retained{}, err
		}
		if p.Name == "" || ports[p.Name] != "" || macs[m] {
			return fail("duplicate port name/MAC")
		}
		ports[p.Name] = m
		macs[m] = true
	}
	if in.BootInterface == "" || in.BootInterface != in.AllocationBootInterface || ports[in.BootInterface] == "" {
		return fail("boot interface mismatch")
	}
	out := Resolved{SchemaVersion: SchemaVersion, PhysicalLinks: []ResolvedPhysicalLink{}, Bonds: in.Network.Bonds, VLANs: in.Network.VLANs, Bindings: []ResolvedBinding{}}
	if out.Bonds == nil {
		out.Bonds = []Bond{}
	}
	if out.VLANs == nil {
		out.VLANs = []VLAN{}
	}
	links := map[string]LinkRef{}
	mtus := map[string]int{}
	usedPorts := map[string]bool{}
	members := map[string]bool{}
	add := func(kind, name string, mtu int) bool {
		if !linkName.MatchString(name) || links[name].Name != "" || mtu < 1280 || mtu > 9216 {
			return false
		}
		links[name] = LinkRef{kind, name}
		mtus[name] = mtu
		return true
	}
	for _, p := range in.Network.PhysicalLinks {
		if ports[p.InventoryInterface] == "" || usedPorts[p.InventoryInterface] || !add("Physical", p.Name, p.MTU) {
			return fail("invalid physical link")
		}
		usedPorts[p.InventoryInterface] = true
		out.PhysicalLinks = append(out.PhysicalLinks, ResolvedPhysicalLink{p, ports[p.InventoryInterface]})
	}
	for i := range out.Bonds {
		b := &out.Bonds[i]
		m, err := mac(b.StableMAC)
		if err != nil {
			return Retained{}, err
		}
		b.StableMAC = m
		if macs[m] || !add("Bond", b.Name, b.MTU) || (len(b.Members) != 2 && len(b.Members) != 4) || b.Mode != "802.3ad" || (b.LACPRate != "slow" && b.LACPRate != "fast") || (b.TransmitHashPolicy != "layer3+4" && b.TransmitHashPolicy != "encap3+4") {
			return fail("invalid bond")
		}
		macs[m] = true
		for _, n := range b.Members {
			if links[n].Kind != "Physical" || members[n] || mtus[n] < b.MTU {
				return fail("invalid/shared bond member")
			}
			members[n] = true
		}
		sort.Strings(b.Members)
	}
	tags := map[string]bool{}
	for _, v := range out.VLANs {
		key := fmt.Sprintf("%s/%d", v.Parent.Name, v.Tag)
		if links[v.Parent.Name] != v.Parent || (v.Parent.Kind != "Physical" && v.Parent.Kind != "Bond") || members[v.Parent.Name] || v.Tag < 1 || v.Tag > 4094 || tags[key] || v.MTU > mtus[v.Parent.Name] || v.MACPolicy != "InheritParent" || !add("VLAN", v.Name, v.MTU) {
			return fail("invalid VLAN parent/tag/MTU")
		}
		tags[key] = true
	}
	nets := map[string]PhysicalNetwork{}
	expected := map[string]Identity{}
	for _, n := range in.ExpectedNetworks {
		if !validIdentity(n) || expected[n.Name].Name != "" {
			return fail("invalid/duplicate pinned network")
		}
		expected[n.Name] = n
	}
	for _, n := range in.Networks {
		if !validIdentity(n.Identity) || !sameScope(n.Identity, in.Device) || n.Identity != expected[n.Identity.Name] || n.SiteRef.Name != in.Site || nets[n.Identity.Name].Identity.Name != "" {
			return fail("network identity/revision/site mismatch")
		}
		if err := normalizeNetwork(&n); err != nil {
			return Retained{}, err
		}
		nets[n.Identity.Name] = n
	}
	if len(expected) != len(nets) {
		return fail("missing pinned network")
	}
	assignments := map[string]Assignment{}
	for _, a := range in.Assignments {
		if a.Scope == nil {
			a.Scope = map[string]string{}
		}
		key := fmt.Sprintf("%s/%s/%d", a.Binding, a.Family, a.Index)
		if _, ok := assignments[key]; ok {
			return fail("duplicate assignment")
		}
		assignments[key] = a
	}
	names := map[string]bool{}
	boundLinks := map[string]bool{}
	seenAddresses := map[string]bool{}
	seenRoutes := map[string]bool{}
	usedNets := map[string]bool{}
	usedAssignments := map[string]bool{}
	var effectiveDNS *DNS
	for _, b := range in.Network.Bindings {
		if !linkName.MatchString(b.Name) || names[b.Name] || boundLinks[b.Link.Name] || links[b.Link.Name] != b.Link || members[b.Link.Name] || b.Scope != "ProviderHost" || b.Network == nil {
			return fail("invalid/unsupported binding")
		}
		names[b.Name] = true
		boundLinks[b.Link.Name] = true
		n, ok := nets[b.Network.PhysicalNetworkRef.Name]
		if !ok {
			return fail("missing physical network")
		}
		usedNets[n.Identity.Name] = true
		r := ResolvedBinding{Name: b.Name, Link: b.Link, Addresses: []string{}, Routes: []Route{}, DNS: n.DNS, IPv6: IPv6Policy{Mode: "Disabled", RouterAdvertisements: "Ignore", LinkLocal: "Disabled", Addresses: []AddressPolicy{}}}
		if len(n.DNS.Servers) > 0 || len(n.DNS.SearchDomains) > 0 {
			if effectiveDNS != nil && !reflect.DeepEqual(*effectiveDNS, n.DNS) {
				return fail("incompatible DNS contributions")
			}
			d := n.DNS
			effectiveDNS = &d
		}
		resolve := func(pol AddressPolicy, fam string, index int, f *Family) error {
			if pol.Mode != "Static" || f == nil {
				return fmt.Errorf("unsupported mode or missing %s subnet", fam)
			}
			key := fmt.Sprintf("%s/%s/%d", b.Name, fam, index)
			a, ok := assignments[key]
			if !ok || !validIdentity(a.Claim) || !validIdentity(a.Allocation) || !sameScope(a.Claim, in.Device) || !sameScope(a.Allocation, in.Device) || a.BoundAllocationUID != a.Allocation.UID || a.Phase != "Bound" || !a.Ready || a.NetworkUID != n.Identity.UID || a.ClassName != f.IPAM.ClassName || !reflect.DeepEqual(a.Scope, f.IPAM.Scope) || a.OwnerUID != in.Device.UID || a.GrantRef == "" {
				return fmt.Errorf("invalid IPAM evidence for %s", key)
			}
			if pol.ClaimRef != nil && pol.ClaimRef.Name != a.Claim.Name {
				return fmt.Errorf("explicit claim mismatch")
			}
			ip, err := address(a.Address)
			if err != nil {
				return err
			}
			p, _ := prefix(f.Subnet)
			if !p.Contains(ip) || ip.Is4() != (fam == "IPv4") || seenAddresses[ip.String()] || ip.String() == f.Gateway {
				return fmt.Errorf("invalid/conflicting allocated address")
			}
			if ip.Is4() && p.Bits() < 31 {
				last := p.Addr().As4()
				mask := uint32(1)<<(32-p.Bits()) - 1
				v := uint32(last[0])<<24 | uint32(last[1])<<16 | uint32(last[2])<<8 | uint32(last[3])
				a4 := ip.As4()
				x := uint32(a4[0])<<24 | uint32(a4[1])<<16 | uint32(a4[2])<<8 | uint32(a4[3])
				if x == v || x == v|mask {
					return fmt.Errorf("network/broadcast address")
				}
			}
			seenAddresses[ip.String()] = true
			usedAssignments[key] = true
			a.Address = ip.String()
			assignments[key] = a
			r.Addresses = append(r.Addresses, netip.PrefixFrom(ip, p.Bits()).String())
			return nil
		}
		if b.Network.IPv4 != nil {
			if err := resolve(*b.Network.IPv4, "IPv4", 0, n.IPv4); err != nil {
				return Retained{}, err
			}
		}
		if v := b.Network.IPv6; v != nil {
			if v.RA != nil || v.Mode != "Enabled" || v.DHCP || v.SLAAC || v.RouterAdvertisements != "Ignore" || (v.LinkLocal != "Enabled" && v.LinkLocal != "Disabled") || (len(v.Addresses) > 0 && v.LinkLocal != "Enabled") || len(v.Addresses) > 8 {
				return fail("unsupported IPv6 policy")
			}
			r.IPv6 = *v
			for i, a := range v.Addresses {
				if err := resolve(a, "IPv6", i, n.IPv6); err != nil {
					return Retained{}, err
				}
			}
			r.IPv6.Addresses = []AddressPolicy{}
		}
		if len(r.Addresses) == 0 {
			return fail("binding has no addresses")
		}
		for _, f := range []*Family{n.IPv4, n.IPv6} {
			if f == nil || f.Gateway == "" {
				continue
			}
			p, _ := prefix(f.Subnet)
			enabled := p.Addr().Is4() && b.Network.IPv4 != nil || !p.Addr().Is4() && b.Network.IPv6 != nil && len(b.Network.IPv6.Addresses) > 0
			if !enabled {
				continue
			}
			dst := "::/0"
			if p.Addr().Is4() {
				dst = "0.0.0.0/0"
			}
			r.Routes = append(r.Routes, Route{Destination: dst, Gateway: f.Gateway, Metric: 100})
		}
		for _, route := range n.Routes {
			p, _ := prefix(route.Destination)
			if p.Addr().Is4() && b.Network.IPv4 == nil || !p.Addr().Is4() && (b.Network.IPv6 == nil || len(b.Network.IPv6.Addresses) == 0) {
				return fail("route family disabled")
			}
			r.Routes = append(r.Routes, route)
		}
		for _, route := range r.Routes {
			if seenRoutes[route.Destination] {
				return fail("duplicate/conflicting routes")
			}
			seenRoutes[route.Destination] = true
		}
		sort.Strings(r.Addresses)
		sort.Slice(r.Routes, func(i, j int) bool { return r.Routes[i].Destination < r.Routes[j].Destination })
		out.Bindings = append(out.Bindings, r)
	}
	if len(usedAssignments) != len(assignments) || len(usedNets) != len(nets) {
		return fail("unused network/assignment evidence")
	}
	for _, binding := range out.Bindings {
		for _, route := range binding.Routes {
			if seenAddresses[route.Gateway] {
				return fail("gateway is an assigned host address")
			}
		}
	}
	sort.Slice(out.PhysicalLinks, func(i, j int) bool { return out.PhysicalLinks[i].Name < out.PhysicalLinks[j].Name })
	sort.Slice(out.Bonds, func(i, j int) bool { return out.Bonds[i].Name < out.Bonds[j].Name })
	sort.Slice(out.VLANs, func(i, j int) bool { return out.VLANs[i].Name < out.VLANs[j].Name })
	sort.Slice(out.Bindings, func(i, j int) bool { return out.Bindings[i].Name < out.Bindings[j].Name })
	retained := Retained{SchemaVersion: SchemaVersion, Device: in.Device, BootInterface: in.BootInterface, Networks: []PhysicalNetwork{}, Assignments: []Assignment{}, Configuration: out}
	for _, n := range nets {
		retained.Networks = append(retained.Networks, n)
	}
	sort.Slice(retained.Networks, func(i, j int) bool { return retained.Networks[i].Identity.Name < retained.Networks[j].Identity.Name })
	keys := []string{}
	for k := range assignments {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		retained.Assignments = append(retained.Assignments, assignments[k])
	}
	return retained, nil
}

func usableHost(ip netip.Addr, subnet netip.Prefix) bool {
	if !subnet.Contains(ip) {
		return false
	}
	if !ip.Is4() || subnet.Bits() >= 31 {
		return true
	}
	base := subnet.Masked().Addr().As4()
	value := ip.As4()
	start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	current := uint32(value[0])<<24 | uint32(value[1])<<16 | uint32(value[2])<<8 | uint32(value[3])
	mask := uint32(1)<<(32-subnet.Bits()) - 1
	return current != start && current != start|mask
}

func normalizeNetwork(n *PhysicalNetwork) error {
	if len(n.Routes) > 64 || len(n.DNS.Servers) > 8 || len(n.DNS.SearchDomains) > 8 {
		return fmt.Errorf("network bounds exceeded")
	}
	for i, f := range []*Family{n.IPv4, n.IPv6} {
		if f == nil {
			continue
		}
		p, e := prefix(f.Subnet)
		if e != nil {
			return e
		}
		if p.Addr().Is4() != (i == 0) || f.IPAM.ClassName == "" {
			return fmt.Errorf("invalid network family/IPAM class")
		}
		f.Subnet = p.String()
		if f.IPAM.Scope == nil {
			f.IPAM.Scope = map[string]string{}
		}
		if f.Gateway != "" {
			g, e := address(f.Gateway)
			if e != nil || !usableHost(g, p) {
				return fmt.Errorf("gateway outside subnet")
			}
			f.Gateway = g.String()
		}
	}
	if n.DNS.Servers == nil {
		n.DNS.Servers = []string{}
	}
	if n.DNS.SearchDomains == nil {
		n.DNS.SearchDomains = []string{}
	}
	seen := map[string]bool{}
	for i, s := range n.DNS.Servers {
		a, e := address(s)
		if e != nil {
			return e
		}
		s = a.String()
		if seen[s] {
			return fmt.Errorf("duplicate DNS server")
		}
		seen[s] = true
		n.DNS.Servers[i] = s
	}
	for i, s := range n.DNS.SearchDomains {
		s = strings.ToLower(strings.TrimSuffix(s, "."))
		if len(s) > 253 || s == "" || seen[s] {
			return fmt.Errorf("invalid/duplicate search domain")
		}
		for _, label := range strings.Split(s, ".") {
			if len(label) > 63 || !regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`).MatchString(label) {
				return fmt.Errorf("invalid search domain")
			}
		}
		seen[s] = true
		n.DNS.SearchDomains[i] = s
	}
	for i := range n.Routes {
		r := &n.Routes[i]
		p, e := prefix(r.Destination)
		if e != nil {
			return e
		}
		g, e := address(r.Gateway)
		if e != nil {
			return e
		}
		f := n.IPv6
		if p.Addr().Is4() {
			f = n.IPv4
		}
		if f == nil || g.Is4() != p.Addr().Is4() || r.OnLink || r.Metric < 0 || r.Metric > 65535 {
			return fmt.Errorf("unsupported route")
		}
		sub, _ := prefix(f.Subnet)
		if !usableHost(g, sub) {
			return fmt.Errorf("unreachable route gateway")
		}
		r.Destination = p.String()
		r.Gateway = g.String()
	}
	sort.Slice(n.Routes, func(i, j int) bool { return n.Routes[i].Destination < n.Routes[j].Destination })
	return nil
}

// Canonical returns RFC 8785-compatible bytes for this restricted contract:
// numbers are bounded integers, and strings are encoded
// without HTML escaping. Unordered collections are sorted by Compile; DNS order
// is retained. Use only on Compile results, before storing immutable bytes.
func Canonical(r Retained) ([]byte, string, error) {
	b, e := json.Marshal(r)
	if e != nil {
		return nil, "", e
	}
	var v any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if e = d.Decode(&v); e != nil {
		return nil, "", e
	}
	var out bytes.Buffer
	var emit func(any) error
	emit = func(v any) error {
		switch x := v.(type) {
		case map[string]any:
			keys := []string{}
			for k := range x {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool {
				a, b := utf16.Encode([]rune(keys[i])), utf16.Encode([]rune(keys[j]))
				for k := 0; k < len(a) && k < len(b); k++ {
					if a[k] != b[k] {
						return a[k] < b[k]
					}
				}
				return len(a) < len(b)
			})
			out.WriteByte('{')
			for i, k := range keys {
				if i > 0 {
					out.WriteByte(',')
				}
				if e := emit(k); e != nil {
					return e
				}
				out.WriteByte(':')
				if e := emit(x[k]); e != nil {
					return e
				}
			}
			out.WriteByte('}')
		case string:
			out.WriteByte('"')
			for _, r := range x {
				switch r {
				case '"', '\\':
					out.WriteByte('\\')
					out.WriteRune(r)
				case '\b':
					out.WriteString(`\b`)
				case '\t':
					out.WriteString(`\t`)
				case '\n':
					out.WriteString(`\n`)
				case '\f':
					out.WriteString(`\f`)
				case '\r':
					out.WriteString(`\r`)
				default:
					if r < 32 {
						fmt.Fprintf(&out, `\u%04x`, r)
					} else {
						out.WriteRune(r)
					}
				}
			}
			out.WriteByte('"')
		case []any:
			out.WriteByte('[')
			for i, a := range x {
				if i > 0 {
					out.WriteByte(',')
				}
				if e := emit(a); e != nil {
					return e
				}
			}
			out.WriteByte(']')
		default:
			var s bytes.Buffer
			enc := json.NewEncoder(&s)
			enc.SetEscapeHTML(false)
			if e := enc.Encode(v); e != nil {
				return e
			}
			encoded := bytes.TrimSuffix(s.Bytes(), []byte("\n"))
			encoded = bytes.ReplaceAll(encoded, []byte(`\u2028`), []byte("\u2028"))
			encoded = bytes.ReplaceAll(encoded, []byte(`\u2029`), []byte("\u2029"))
			out.Write(encoded)
		}
		return nil
	}
	if e = emit(v); e != nil {
		return nil, "", e
	}
	b = out.Bytes()
	return b, fmt.Sprintf("sha256:%x", sha256.Sum256(b)), nil
}
