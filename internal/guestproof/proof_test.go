package guestproof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/networkd"
	"go.datum.net/fleet/internal/runtimeproofv2"
)

type fixtureObserver struct {
	files    map[string][]byte
	dirs     map[string][]string
	exists   map[string]bool
	resolved map[string]string
	commands map[string][]byte
	calls    int
}

func (f *fixtureObserver) ReadFile(p string) ([]byte, error) {
	b, ok := f.files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}
func (f *fixtureObserver) ReadDir(p string) ([]string, error) { return f.dirs[p], nil }
func (f *fixtureObserver) Exists(p string) (bool, error)      { return f.exists[p], nil }
func (f *fixtureObserver) Resolve(p string) (string, error) {
	s, ok := f.resolved[p]
	if !ok {
		return "", os.ErrNotExist
	}
	return s, nil
}
func (f *fixtureObserver) Command(ctx context.Context, p string, args ...string) ([]byte, error) {
	f.calls++
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	b, ok := f.commands[strings.Join(append([]string{p}, args...), " ")]
	if !ok {
		return nil, errors.New("unexpected command")
	}
	return b, nil
}
func js(v any) []byte {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}

const rootUUID = "12345678-1234-1234-1234-123456789abc"

func fixture(t *testing.T) (*fixtureObserver, runtimeproofv2.Config) {
	t.Helper()
	raw, e := os.ReadFile("../runtimeproofv2/testdata/config.json")
	if e != nil {
		t.Fatal(e)
	}
	var c runtimeproofv2.Config
	if e = json.Unmarshal(raw, &c); e != nil {
		t.Fatal(e)
	}
	f := &fixtureObserver{files: map[string][]byte{}, dirs: map[string][]string{}, exists: map[string]bool{}, resolved: map[string]string{c.Disk: "/dev/sda", "/dev/sda": "/dev/sda"}, commands: map[string][]byte{}}
	f.files["/etc/fleet-runtime-proof/config.json"] = raw
	f.files["/etc/fleet-runtime-proof/identity.json"] = js(Identity{IdentitySchema, rootUUID, c.Disk, c.InstallationIncarnation, c.ImageDigest, runtimeproofv2.Hash(raw)})
	f.files["/proc/sys/kernel/random/boot_id"] = []byte(rootUUID + "\n")
	rendered, e := networkd.Render(c.Network)
	if e != nil {
		t.Fatal(e)
	}
	for name, b := range rendered {
		f.files["/etc/systemd/network/"+name] = b
		f.dirs["/etc/systemd/network"] = append(f.dirs["/etc/systemd/network"], name)
	}
	// All four operational MACs are intentionally identical. Hardware identity
	// must come from ethtool permanent addresses, never the ip address field.
	shared := c.Network.Bonds[0].StableMAC
	links := []map[string]any{{"ifname": "eno1", "ifindex": 2, "mtu": 1500, "master": "bond0", "address": shared}, {"ifname": "eno2", "ifindex": 3, "mtu": 1500, "master": "bond0", "address": shared}, {"ifname": "bond0", "ifindex": 4, "mtu": 1500, "address": shared, "linkinfo": map[string]any{"info_kind": "bond", "info_data": map[string]any{"mode": "802.3ad", "lacp_rate": "slow", "xmit_hash_policy": "layer3+4"}}}, {"ifname": "bond0.51", "ifindex": 5, "mtu": 1500, "address": shared, "link": "bond0", "link_index": 4, "linkinfo": map[string]any{"info_kind": "vlan", "info_data": map[string]any{"id": 51}}}}
	f.commands["/usr/sbin/ip -d -j link show"] = js(links)
	for i, name := range []string{"eno1", "eno2"} {
		f.exists["/sys/class/net/"+name+"/device"] = true
		f.commands["/usr/sbin/ethtool -P "+name] = []byte("Permanent address: " + c.Network.PhysicalLinks[i].PermanentMAC)
	}
	addresses := []map[string]any{}
	routes4 := []map[string]any{}
	routes6 := []map[string]any{}
	for _, name := range []string{"eno1", "eno2", "bond0", "bond0.51"} {
		f.files["/proc/sys/net/ipv6/conf/"+name+"/accept_ra"] = []byte("0\n")
		aa := []map[string]any{}
		for _, b := range c.Network.Bindings {
			if b.Link.Name != name {
				continue
			}
			for _, s := range b.Addresses {
				p := netip.MustParsePrefix(s)
				family := "inet6"
				if p.Addr().Is4() {
					family = "inet"
				}
				aa = append(aa, map[string]any{"family": family, "local": p.Addr().String(), "prefixlen": p.Bits(), "scope": "global"})
			}
			for _, r := range b.Routes {
				x := map[string]any{"dev": name, "dst": r.Destination, "gateway": r.Gateway, "protocol": "static", "metric": r.Metric}
				if netip.MustParseAddr(r.Gateway).Is4() {
					routes4 = append(routes4, x)
				} else {
					routes6 = append(routes6, x)
				}
			}
		}
		addresses = append(addresses, map[string]any{"ifname": name, "addr_info": aa})
	}
	f.commands["/usr/sbin/ip -j -4 rule show"] = []byte(`[{"priority":0,"src":"all","table":"local"},{"priority":32766,"src":"all","table":"main"},{"priority":32767,"src":"all","table":"default"}]`)
	f.commands["/usr/sbin/ip -j -6 rule show"] = []byte(`[{"priority":0,"src":"all","table":"local"},{"priority":32766,"src":"all","table":"main"}]`)
	f.commands["/usr/sbin/ip -j address show"] = js(addresses)
	f.commands["/usr/sbin/ip -j -4 route show table all"] = js(routes4)
	f.commands["/usr/sbin/ip -j -6 route show table all"] = js(routes6)
	f.commands["/usr/bin/resolvectl dns"] = []byte("Global:\nLink 2 (eno1):\nLink 3 (eno2):\nLink 4 (bond0): 192.0.2.53 2001:db8::53\nLink 5 (bond0.51):")
	f.commands["/usr/bin/resolvectl domain"] = []byte("Global:\nLink 2 (eno1):\nLink 3 (eno2):\nLink 4 (bond0): example.test\nLink 5 (bond0.51):")
	f.commands["/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /"] = []byte(`{"filesystems":[{"source":"/dev/sda2","uuid":"` + rootUUID + `","fstype":"ext4","options":"rw,relatime"}]}`)
	f.commands["/usr/bin/lsblk -ndo PKNAME /dev/sda2"] = []byte("sda\n")
	return f, c
}
func run(f *fixtureObserver) ([]byte, error) {
	return Observe(context.Background(), f, "fleet-runtime-proof-v2 "+strings.Repeat("a", 64), "192.0.2.100 34567 192.0.2.10 22")
}
func TestObserveStaticDualStack(t *testing.T) {
	f, c := fixture(t)
	raw, e := run(f)
	if e != nil {
		t.Fatal(e)
	}
	var p runtimeproofv2.Proof
	if e = json.Unmarshal(raw, &p); e != nil {
		t.Fatal(e)
	}
	if p.Network.PhysicalLinks[0].PermanentMAC != c.Network.PhysicalLinks[0].PermanentMAC || p.Root.UUID != rootUUID || p.InstalledDisk != c.Disk || p.ConfigDigest != runtimeproofv2.Hash(f.files["/etc/fleet-runtime-proof/config.json"]) || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatal("incorrect witness")
	}
}
func mutateCommand(f *fixtureObserver, key string, fn func([]map[string]any) []map[string]any) {
	var entries []map[string]any
	if e := json.Unmarshal(f.commands[key], &entries); e != nil {
		panic(e)
	}
	f.commands[key] = js(fn(entries))
}
func TestRejectDrift(t *testing.T) {
	tests := map[string]func(*fixtureObserver){
		"ambiguous permanent MAC": func(f *fixtureObserver) {
			f.commands["/usr/sbin/ethtool -P eno2"] = f.commands["/usr/sbin/ethtool -P eno1"]
		},
		"wrong permanent MAC": func(f *fixtureObserver) {
			f.commands["/usr/sbin/ethtool -P eno1"] = []byte("Permanent address: 02:00:00:00:ff:ff")
		},
		"duplicate link": func(f *fixtureObserver) {
			mutateCommand(f, "/usr/sbin/ip -d -j link show", func(x []map[string]any) []map[string]any { return append(x, x[0]) })
		},
		"extra member": func(f *fixtureObserver) {
			mutateCommand(f, "/usr/sbin/ip -d -j link show", func(x []map[string]any) []map[string]any {
				return append(x, map[string]any{"ifname": "eno3", "ifindex": 6, "master": "bond0", "mtu": 1500})
			})
		},
		"wrong MTU": func(f *fixtureObserver) {
			mutateCommand(f, "/usr/sbin/ip -d -j link show", func(x []map[string]any) []map[string]any { x[0]["mtu"] = 9000; return x })
		},
		"wrong VLAN parent": func(f *fixtureObserver) {
			mutateCommand(f, "/usr/sbin/ip -d -j link show", func(x []map[string]any) []map[string]any { x[3]["link_index"] = 2; return x })
		},
		"dynamic IPv6": func(f *fixtureObserver) { f.files["/proc/sys/net/ipv6/conf/eno1/accept_ra"] = []byte("1") },
		"dynamic address": func(f *fixtureObserver) {
			mutateCommand(f, "/usr/sbin/ip -j address show", func(x []map[string]any) []map[string]any {
				x[2]["addr_info"].([]any)[0].(map[string]any)["dynamic"] = true
				return x
			})
		},
		"missing addresses": func(f *fixtureObserver) { f.commands["/usr/sbin/ip -j address show"] = []byte("[]") },
		"dynamic route": func(f *fixtureObserver) {
			mutateCommand(f, "/usr/sbin/ip -j -4 route show table all", func(x []map[string]any) []map[string]any { x[0]["protocol"] = "dhcp"; return x })
		},
		"route metric": func(f *fixtureObserver) {
			mutateCommand(f, "/usr/sbin/ip -j -6 route show table all", func(x []map[string]any) []map[string]any { x[0]["metric"] = 200; return x })
		},
		"global DNS": func(f *fixtureObserver) { f.commands["/usr/bin/resolvectl dns"] = []byte("Global: 192.0.2.99") },
		"DNS order": func(f *fixtureObserver) {
			f.commands["/usr/bin/resolvectl dns"] = []byte("Global:\nLink 4 (bond0): 2001:db8::53 192.0.2.53")
		},
		"extra DNS": func(f *fixtureObserver) {
			f.commands["/usr/bin/resolvectl dns"] = append(f.commands["/usr/bin/resolvectl dns"], []byte("\nLink 6 (eno3): 192.0.2.99")...)
		},
		"lease":          func(f *fixtureObserver) { f.exists["/run/systemd/netif/leases/4"] = true },
		"file drift":     func(f *fixtureObserver) { f.files["/etc/systemd/network/20-fleet-bond0.network"] = []byte("drift") },
		"competing file": func(f *fixtureObserver) { f.dirs["/run/systemd/network"] = []string{"01-extra.network"} },
		"drop-in": func(f *fixtureObserver) {
			f.dirs["/etc/systemd/network"] = append(f.dirs["/etc/systemd/network"], "20-fleet-bond0.network.d")
		},
		"root disk":          func(f *fixtureObserver) { f.resolved["/dev/sda"] = "/dev/sdb" },
		"ambiguous ancestry": func(f *fixtureObserver) { f.commands["/usr/bin/lsblk -ndo PKNAME /dev/sda2"] = []byte("sda\nsdb") },
		"boot ID":            func(f *fixtureObserver) { f.files["/proc/sys/kernel/random/boot_id"] = []byte("unknown") },
		"identity unknown field": func(f *fixtureObserver) {
			f.files["/etc/fleet-runtime-proof/identity.json"] = bytes.Replace(f.files["/etc/fleet-runtime-proof/identity.json"], []byte(`"schema":`), []byte(`"unknown":1,"schema":`), 1)
		},
		"identity version": func(f *fixtureObserver) {
			f.files["/etc/fleet-runtime-proof/identity.json"] = bytes.ReplaceAll(f.files["/etc/fleet-runtime-proof/identity.json"], []byte("identity/v2"), []byte("identity/v1"))
		},
		"oversize command": func(f *fixtureObserver) {
			f.commands["/usr/sbin/ip -d -j link show"] = bytes.Repeat([]byte(" "), MaxBytes+1)
		},
		"duplicate native field": func(f *fixtureObserver) {
			f.commands["/usr/sbin/ip -d -j link show"] = []byte(`[{"ifname":"eno1","ifname":"eno2"}]`)
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			f, _ := fixture(t)
			mutate(f)
			if raw, e := run(f); e == nil || len(raw) > 0 {
				t.Fatal("drift produced proof")
			}
		})
	}
}
func TestChallengeAndConnectionFailBeforeObservation(t *testing.T) {
	for i, original := range []string{"", "fleet-runtime-proof-v1 " + strings.Repeat("a", 64), "fleet-runtime-proof-v2 " + strings.Repeat("a", 64) + "\n", "fleet-runtime-proof-v2 " + strings.Repeat("A", 64)} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			f, _ := fixture(t)
			if _, e := Observe(context.Background(), f, original, "192.0.2.1 1 192.0.2.10 22"); e == nil || f.calls != 0 {
				t.Fatal("invalid challenge accepted")
			}
		})
	}
	f, _ := fixture(t)
	for _, connection := range []string{"", "192.0.2.1 0 192.0.2.10 22", "192.0.2.1 1 192.0.2.99 22"} {
		if _, e := Observe(context.Background(), f, "fleet-runtime-proof-v2 "+strings.Repeat("a", 64), connection); e == nil {
			t.Fatal("invalid connection accepted")
		}
	}
}
func TestCancelledObservation(t *testing.T) {
	f, _ := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if raw, e := Observe(ctx, f, "fleet-runtime-proof-v2 "+strings.Repeat("a", 64), "192.0.2.1 1 192.0.2.10 22"); e == nil || raw != nil {
		t.Fatal("cancelled observation succeeded")
	}
}

func TestProofMatchesExistingVerifier(t *testing.T) {
	f, c := fixture(t)
	raw, e := run(f)
	if e != nil {
		t.Fatal(e)
	}
	expected := runtimeproofv2.Expected{OperationUID: "synthetic-op", Fence: "1", InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: runtimeproofv2.Hash(f.files["/etc/fleet-runtime-proof/config.json"]), Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware}
	receipt := runtimeproofv2.Receipt{Schema: "fleet-installer-receipt/v2", InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: expected.ConfigDigest, HostPublicKey: c.ProofPublicKey, RootUUID: rootUUID, Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware, Readback: "verified", NextPowerAction: "Off"}
	receiptBytes := js(receipt)
	accepted := runtimeproofv2.Accepted{Expected: expected, Receipt: receipt, RawReceipt: receiptBytes, ReceiptSHA256: runtimeproofv2.Hash(receiptBytes)}
	if _, e = runtimeproofv2.ValidateProof(accepted, c, "192.0.2.10", strings.Repeat("a", 64), raw); e != nil {
		t.Fatal(e)
	}
}
func TestRejectTopologyAndRouteSemantics(t *testing.T) {
	for _, test := range []struct {
		name, key string
		index     int
		field     string
		value     any
	}{
		{"hash", "/usr/sbin/ip -d -j link show", 2, "xmit_hash_policy", "layer2"},
		{"LACP rate", "/usr/sbin/ip -d -j link show", 2, "lacp_rate", "fast"},
		{"bond mode", "/usr/sbin/ip -d -j link show", 2, "mode", "active-backup"},
		{"VLAN tag", "/usr/sbin/ip -d -j link show", 3, "id", 52},
		{"next hop ID", "/usr/sbin/ip -j -4 route show table all", 0, "nhid", 1},
		{"unapproved onlink", "/usr/sbin/ip -j -4 route show table all", 0, "flags", []string{"onlink"}},
		{"source selector", "/usr/sbin/ip -j -6 route show table all", 0, "from", "2001:db8::/64"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _ := fixture(t)
			mutateCommand(f, test.key, func(x []map[string]any) []map[string]any {
				target := x[test.index]
				if strings.Contains(test.key, "link show") {
					target = target["linkinfo"].(map[string]any)["info_data"].(map[string]any)
				}
				target[test.field] = test.value
				return x
			})
			if raw, e := run(f); e == nil || raw != nil {
				t.Fatal("unexpected semantics accepted")
			}
		})
	}
}
func TestBoundsAndStrictJSON(t *testing.T) {
	var b boundedBuffer
	if _, e := b.Write(make([]byte, MaxBytes)); e != nil {
		t.Fatal(e)
	}
	if _, e := b.Write([]byte("x")); e == nil || b.Len() != MaxBytes {
		t.Fatal("output bound not enforced")
	}
	for _, raw := range []string{`{"schema":"x","schema":"y"}`, `{"schema":"x"} {}`, `{"unknown":1}`, `null trailing`} {
		var id Identity
		if e := decode([]byte(raw), &id, true); e == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	f, _ := fixture(t)
	f.files["/etc/fleet-runtime-proof/config.json"] = bytes.Repeat([]byte(" "), MaxBytes+1)
	if _, e := run(f); e == nil {
		t.Fatal("oversize file accepted")
	}
}
