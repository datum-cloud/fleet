package guestproof

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.datum.net/fleet/internal/hostnetwork"
)

type link struct {
	Name        string `json:"ifname"`
	Index       int    `json:"ifindex"`
	MTU         int    `json:"mtu"`
	Master      string `json:"master"`
	Address     string `json:"address"`
	Parent      string `json:"link"`
	ParentIndex int    `json:"link_index"`
	Info        struct {
		Kind string `json:"info_kind"`
		Data struct {
			Mode string `json:"mode"`
			Rate string `json:"lacp_rate"`
			Hash string `json:"xmit_hash_policy"`
			Tag  int    `json:"id"`
		} `json:"info_data"`
	} `json:"linkinfo"`
}

var interfacePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

func observeNetwork(ctx context.Context, o Observer, n hostnetwork.Resolved) error {
	var links []link
	if e := commandJSON(ctx, o, &links, "/usr/sbin/ip", "-d", "-j", "link", "show"); e != nil {
		return e
	}
	byName := map[string]link{}
	indexes := map[int]bool{}
	permanent := map[string][]string{}
	for _, l := range links {
		if !interfacePattern.MatchString(l.Name) || l.Index < 1 || indexes[l.Index] || byName[l.Name].Name != "" {
			return errors.New("ambiguous kernel link")
		}
		byName[l.Name] = l
		indexes[l.Index] = true
		physical, e := o.Exists("/sys/class/net/" + l.Name + "/device")
		if e != nil {
			return e
		}
		if !physical {
			continue
		}
		b, e := command(ctx, o, "/usr/sbin/ethtool", "-P", l.Name)
		if e != nil {
			return e
		}
		s := string(b)
		if !strings.HasPrefix(s, "Permanent address: ") {
			return errors.New("invalid permanent MAC observation")
		}
		mac := strings.ToLower(strings.TrimPrefix(s, "Permanent address: "))
		permanent[mac] = append(permanent[mac], l.Name)
	}
	names := map[string]string{}
	used := map[string]bool{}
	add := func(logical, kernel string) error {
		if names[logical] != "" || used[kernel] || byName[kernel].Name == "" {
			return errors.New("link identity collision or absent link")
		}
		names[logical] = kernel
		used[kernel] = true
		return nil
	}
	for _, p := range n.PhysicalLinks {
		matches := permanent[p.PermanentMAC]
		if len(matches) != 1 {
			return errors.New("missing or ambiguous permanent NIC identity")
		}
		if e := add(p.Name, matches[0]); e != nil {
			return e
		}
	}
	for _, b := range n.Bonds {
		if e := add(b.Name, b.Name); e != nil {
			return e
		}
	}
	for _, v := range n.VLANs {
		if e := add(v.Name, v.Name); e != nil {
			return e
		}
	}
	members := map[string]string{}
	for _, b := range n.Bonds {
		for _, m := range b.Members {
			if members[m] != "" {
				return errors.New("ambiguous bond membership")
			}
			members[m] = b.Name
		}
	}
	check := func(name string, mtu int) error {
		l := byName[names[name]]
		if l.MTU != mtu || l.Master != members[name] {
			return errors.New("MTU or bond membership mismatch")
		}
		return nil
	}
	for _, p := range n.PhysicalLinks {
		if e := check(p.Name, p.MTU); e != nil {
			return e
		}
	}
	for _, b := range n.Bonds {
		if e := check(b.Name, b.MTU); e != nil {
			return e
		}
		l := byName[b.Name]
		if l.Info.Kind != "bond" || l.Address != b.StableMAC || l.Info.Data.Mode != b.Mode || l.Info.Data.Rate != b.LACPRate || l.Info.Data.Hash != b.TransmitHashPolicy {
			return errors.New("bond policy mismatch")
		}
		actual := []string{}
		expected := []string{}
		for _, l := range links {
			if l.Master == b.Name {
				actual = append(actual, l.Name)
			}
		}
		for _, m := range b.Members {
			expected = append(expected, names[m])
		}
		if !sameSet(actual, expected) {
			return errors.New("extra or missing bond member")
		}
	}
	for _, v := range n.VLANs {
		if e := check(v.Name, v.MTU); e != nil {
			return e
		}
		l := byName[v.Name]
		p := byName[names[v.Parent.Name]]
		if l.Info.Kind != "vlan" || l.Info.Data.Tag != v.Tag || l.Address != p.Address || (l.Parent == "" && l.ParentIndex == 0) || (l.Parent != "" && l.Parent != p.Name) || (l.ParentIndex != 0 && l.ParentIndex != p.Index) {
			return errors.New("VLAN topology mismatch")
		}
	}
	bindings := map[string]hostnetwork.ResolvedBinding{}
	for _, b := range n.Bindings {
		kernel := names[b.Link.Name]
		if kernel == "" || bindings[kernel].Name != "" {
			return errors.New("ambiguous binding")
		}
		bindings[kernel] = b
	}
	for kernel := range used {
		b, e := read(o, "/proc/sys/net/ipv6/conf/"+kernel+"/accept_ra")
		if e != nil {
			return e
		}
		if strings.TrimSpace(string(b)) != "0" {
			return errors.New("dynamic IPv6 policy enabled")
		}
	}
	linkLocal := map[string][]string{}
	if e := observeAddresses(ctx, o, used, bindings, linkLocal); e != nil {
		return e
	}
	if e := observeRoutes(ctx, o, used, bindings, linkLocal); e != nil {
		return e
	}
	if e := observeDNS(ctx, o, byName, bindings); e != nil {
		return e
	}
	for kernel := range used {
		exists, e := o.Exists("/run/systemd/netif/leases/" + strconv.Itoa(byName[kernel].Index))
		if e != nil {
			return e
		}
		if exists {
			return errors.New("unexpected dynamic lease")
		}
	}
	return nil
}
func sameSet(a, b []string) bool {
	a = append([]string(nil), a...)
	b = append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return equal(a, b)
}
func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func observeAddresses(ctx context.Context, o Observer, used map[string]bool, bindings map[string]hostnetwork.ResolvedBinding, linkLocal map[string][]string) error {
	var entries []struct {
		Name      string `json:"ifname"`
		Addresses []struct {
			Family     string `json:"family"`
			Local      string `json:"local"`
			Prefix     int    `json:"prefixlen"`
			Scope      string `json:"scope"`
			Dynamic    bool   `json:"dynamic"`
			Tentative  bool   `json:"tentative"`
			Deprecated bool   `json:"deprecated"`
			Failed     bool   `json:"dadfailed"`
		} `json:"addr_info"`
	}
	if e := commandJSON(ctx, o, &entries, "/usr/sbin/ip", "-j", "address", "show"); e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if seen[entry.Name] || !interfacePattern.MatchString(entry.Name) {
			return errors.New("ambiguous address interface")
		}
		seen[entry.Name] = true
		actual := []string{}
		for _, a := range entry.Addresses {
			ip, e := netip.ParseAddr(a.Local)
			if e != nil || ip.Zone() != "" || a.Prefix < 0 || a.Prefix > ip.BitLen() {
				return errors.New("invalid observed address")
			}
			if (ip.Is4() && a.Family != "inet") || (ip.Is6() && a.Family != "inet6") {
				return errors.New("address family mismatch")
			}
			if a.Dynamic || a.Tentative || a.Deprecated || a.Failed {
				return errors.New("dynamic or unusable address")
			}
			switch a.Scope {
			case "global":
				actual = append(actual, netip.PrefixFrom(ip, a.Prefix).String())
			case "link":
				if used[entry.Name] && (!ip.Is6() || !ip.IsLinkLocalUnicast() || bindings[entry.Name].IPv6.LinkLocal != "Enabled") {
					return errors.New("unexpected link-local address")
				}
				if used[entry.Name] {
					linkLocal[entry.Name] = append(linkLocal[entry.Name], netip.PrefixFrom(ip, a.Prefix).String())
				}
			case "host":
				if entry.Name != "lo" || !ip.IsLoopback() {
					return errors.New("unexpected host address")
				}
			default:
				return errors.New("unexpected address scope")
			}
		}
		if !sameSet(actual, bindings[entry.Name].Addresses) {
			return errors.New("exact static address set mismatch")
		}
	}
	for name := range used {
		if !seen[name] {
			return errors.New("missing address interface observation")
		}
	}
	return nil
}

type route struct {
	Dev      string   `json:"dev"`
	Dst      string   `json:"dst"`
	Gateway  string   `json:"gateway"`
	Protocol string   `json:"protocol"`
	Table    string   `json:"table"`
	Type     string   `json:"type"`
	Flags    []string `json:"flags"`
	Metric   int      `json:"metric"`
	Scope    string   `json:"scope"`
	PrefSrc  string   `json:"prefsrc"`
	Pref     string   `json:"pref"`
}

func routeKey(dev, dst, gw string, metric int, onlink bool) string {
	return fmt.Sprintf("%s %s %s %d %t", dev, dst, gw, metric, onlink)
}
func observeRoutes(ctx context.Context, o Observer, used map[string]bool, bindings map[string]hostnetwork.ResolvedBinding, linkLocal map[string][]string) error {
	if e := observeRules(ctx, o); e != nil {
		return e
	}
	actual := []string{}
	expected := []string{}
	for dev, b := range bindings {
		for _, r := range b.Routes {
			expected = append(expected, routeKey(dev, r.Destination, r.Gateway, r.Metric, r.OnLink))
		}
	}
	for _, family := range []string{"-4", "-6"} {
		var routes []route
		raw, e := command(ctx, o, "/usr/sbin/ip", "-j", family, "route", "show", "table", "all")
		if e != nil {
			return e
		}
		// Reject next-hop IDs, multipath, source selectors, encapsulation, expiry,
		// and other unmodelled route semantics instead of dropping them.
		if e = decode(raw, &routes, true); e != nil {
			return e
		}
		for _, r := range routes {
			if r.Pref != "" && r.Pref != "medium" {
				return errors.New("unexpected route preference")
			}
			if r.PrefSrc != "" {
				found := false
				for _, s := range bindings[r.Dev].Addresses {
					p, e := netip.ParsePrefix(s)
					if e == nil && p.Addr().String() == r.PrefSrc {
						found = true
					}
				}
				if !found && r.Dev != "lo" {
					return errors.New("unexpected route source")
				}
			}
			if r.Scope != "" && r.Scope != "global" && !(r.Protocol == "kernel" && (r.Scope == "host" || r.Scope == "link")) {
				return errors.New("unexpected route scope")
			}
			if r.Protocol == "kernel" {
				if !kernelRoute(r, family, bindings[r.Dev], linkLocal[r.Dev]) || (r.Dev != "lo" && !used[r.Dev]) {
					return errors.New("unexpected kernel route tuple")
				}
				continue
			}
			if !used[r.Dev] {
				return errors.New("route on unexpected interface")
			}
			onlink := len(r.Flags) == 1 && r.Flags[0] == "onlink"
			if r.Protocol != "static" || (r.Table != "" && r.Table != "main") || (len(r.Flags) > 0 && !onlink) || (r.Type != "" && r.Type != "unicast") {
				return errors.New("dynamic or policy route")
			}
			gw, e := netip.ParseAddr(r.Gateway)
			if e != nil || gw.Zone() != "" || (family == "-4") != gw.Is4() {
				return errors.New("invalid gateway")
			}
			dst := r.Dst
			if dst == "default" {
				if gw.Is4() {
					dst = "0.0.0.0/0"
				} else {
					dst = "::/0"
				}
			}
			p, e := netip.ParsePrefix(dst)
			if e != nil || p != p.Masked() || p.Addr().Is4() != gw.Is4() {
				return errors.New("invalid route destination")
			}
			actual = append(actual, routeKey(r.Dev, p.String(), gw.String(), r.Metric, onlink))
		}
	}
	if !sameSet(actual, expected) {
		return errors.New("exact static route set mismatch")
	}
	return nil
}

// Only the unmodified Linux policy routing baseline is supported. Decode closed
// objects so selectors, actions, suppression, inversion, and future semantics
// cannot disappear during comparison. Order and multiplicity are significant.
func observeRules(ctx context.Context, o Observer) error {
	type rule struct {
		Priority *int   `json:"priority"`
		Source   string `json:"src"`
		Table    string `json:"table"`
	}
	for _, family := range []string{"-4", "-6"} {
		raw, err := command(ctx, o, "/usr/sbin/ip", "-j", family, "rule", "show")
		if err != nil {
			return err
		}
		var rules []rule
		if err = decode(raw, &rules, true); err != nil {
			return err
		}
		priorities, tables := []int{0, 32766}, []string{"local", "main"}
		if family == "-4" {
			priorities = append(priorities, 32767)
			tables = append(tables, "default")
		}
		if len(rules) != len(tables) {
			return errors.New("unexpected policy routing baseline")
		}
		for i, r := range rules {
			if r.Priority == nil || *r.Priority != priorities[i] || r.Source != "all" || r.Table != tables[i] {
				return errors.New("unexpected policy routing rule")
			}
		}
	}
	return nil
}

// Match complete kernel-generated tuples, not destinations alone. Omitted
// unicast/main/global values are iproute2's equivalent default spellings.
func kernelRoute(r route, family string, b hostnetwork.ResolvedBinding, linkLocal []string) bool {
	if len(r.Flags) != 0 {
		return false
	}
	r.Flags = nil
	if r.Type == "" {
		r.Type = "unicast"
	}
	if r.Table == "" {
		r.Table = "main"
	}
	if r.Scope == "" {
		r.Scope = "global"
	}
	if family == "-6" && r.Pref == "" {
		r.Pref = "medium"
	}
	if p, err := netip.ParsePrefix(r.Dst); err == nil && p.Bits() == p.Addr().BitLen() {
		r.Dst = p.Addr().String()
	}
	match := func(dst, typ, table, scope, source string, metric int) bool {
		pref := ""
		if family == "-6" {
			pref = "medium"
		}
		want := route{Dev: r.Dev, Dst: dst, Protocol: "kernel", Type: typ, Table: table, Scope: scope, PrefSrc: source, Metric: metric, Pref: pref}
		if p, err := netip.ParsePrefix(want.Dst); err == nil && p.Bits() == p.Addr().BitLen() {
			want.Dst = p.Addr().String()
		}
		return reflect.DeepEqual(r, want)
	}
	if r.Dev == "lo" {
		if family == "-4" {
			return match("127.0.0.0/8", "local", "local", "host", "127.0.0.1", 0) ||
				match("127.0.0.1", "local", "local", "host", "127.0.0.1", 0) ||
				match("127.0.0.0", "broadcast", "local", "link", "127.0.0.1", 0) ||
				match("127.255.255.255", "broadcast", "local", "link", "127.0.0.1", 0)
		}
		return match("::1", "unicast", "main", "global", "", 256) || match("::1", "local", "local", "global", "", 0)
	}
	addresses := append(append([]string(nil), b.Addresses...), linkLocal...)
	for _, s := range addresses {
		p, err := netip.ParsePrefix(s)
		if err != nil || (family == "-4") != p.Addr().Is4() {
			continue
		}
		ip, network := p.Addr(), p.Masked()
		if ip.Is4() {
			if (p.Bits() < 32 && match(network.String(), "unicast", "main", "link", ip.String(), 0)) || match(ip.String(), "local", "local", "host", ip.String(), 0) {
				return true
			}
			// /31 and /32 addresses have no broadcast routes.
			if p.Bits() < 31 {
				v := network.Addr().As4()
				for bit := p.Bits(); bit < 32; bit++ {
					v[bit/8] |= 1 << uint(7-bit%8)
				}
				if match(network.Addr().String(), "broadcast", "local", "link", ip.String(), 0) || match(netip.AddrFrom4(v).String(), "broadcast", "local", "link", ip.String(), 0) {
					return true
				}
			}
		} else {
			if match(network.String(), "unicast", "main", "global", "", 256) || match(ip.String(), "local", "local", "global", "", 0) {
				return true
			}
		}
	}
	return family == "-6" && b.IPv6.Mode == "Enabled" && match("ff00::/8", "multicast", "local", "global", "", 256)
}

var dnsLine = regexp.MustCompile(`^Link ([0-9]+) \(([^)]+)\):\s*(.*)$`)

func observeDNS(ctx context.Context, o Observer, links map[string]link, bindings map[string]hostnetwork.ResolvedBinding) error {
	for _, kind := range []string{"dns", "domain"} {
		raw, e := command(ctx, o, "/usr/bin/resolvectl", kind)
		if e != nil {
			return e
		}
		lines := strings.Split(string(raw), "\n")
		if len(lines) == 0 || strings.TrimSpace(lines[0]) != "Global:" {
			return errors.New("unexpected global DNS")
		}
		seen := map[string]bool{}
		for _, line := range lines[1:] {
			m := dnsLine.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				return errors.New("unrecognized resolver evidence")
			}
			index, e := strconv.Atoi(m[1])
			name := m[2]
			if e != nil || links[name].Index != index || seen[name] {
				return errors.New("ambiguous resolver link")
			}
			seen[name] = true
			want := bindings[name].DNS.Servers
			if kind == "domain" {
				want = bindings[name].DNS.SearchDomains
			}
			if !equal(strings.Fields(m[3]), want) {
				return errors.New("ordered per-link DNS mismatch")
			}
		}
		// resolvectl may omit links with no DNS. Nonempty retained values must appear.
		for name, b := range bindings {
			want := b.DNS.Servers
			if kind == "domain" {
				want = b.DNS.SearchDomains
			}
			if len(want) > 0 && !seen[name] {
				return errors.New("missing per-link DNS")
			}
		}
	}
	return nil
}
