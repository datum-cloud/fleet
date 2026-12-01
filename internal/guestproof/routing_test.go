package guestproof

import (
	"encoding/json"
	"testing"

	"go.datum.net/fleet/internal/hostnetwork"
)

func TestPolicyRoutingFailsClosed(t *testing.T) {
	for _, family := range []string{"-4", "-6"} {
		key := "/usr/sbin/ip -j " + family + " rule show"
		tests := map[string]func(*fixtureObserver){
			"unavailable":   func(f *fixtureObserver) { delete(f.commands, key) },
			"null":          func(f *fixtureObserver) { f.commands[key] = []byte("null") },
			"empty":         func(f *fixtureObserver) { f.commands[key] = []byte("[]") },
			"duplicate key": func(f *fixtureObserver) { f.commands[key] = []byte(`[{"priority":0,"priority":1}]`) },
		}
		for name, mutate := range map[string]func([]map[string]any) []map[string]any{
			"blackhole": func(x []map[string]any) []map[string]any {
				return append(x, map[string]any{"priority": 100, "src": "all", "action": "blackhole"})
			},
			"unreachable": func(x []map[string]any) []map[string]any { x[1]["action"] = "unreachable"; return x },
			"extra lookup": func(x []map[string]any) []map[string]any {
				return append(x, map[string]any{"priority": 100, "src": "all", "table": "100"})
			},
			"duplicate":        func(x []map[string]any) []map[string]any { return append(x, x[0]) },
			"missing":          func(x []map[string]any) []map[string]any { return x[1:] },
			"reordered":        func(x []map[string]any) []map[string]any { x[0], x[1] = x[1], x[0]; return x },
			"missing priority": func(x []map[string]any) []map[string]any { delete(x[0], "priority"); return x },
			"priority":         func(x []map[string]any) []map[string]any { x[1]["priority"] = 100; return x },
			"table":            func(x []map[string]any) []map[string]any { x[1]["table"] = "default"; return x },
			"source":           func(x []map[string]any) []map[string]any { x[1]["src"] = "192.0.2.0/24"; return x },
			"destination":      func(x []map[string]any) []map[string]any { x[1]["dst"] = "all"; return x },
			"mark":             func(x []map[string]any) []map[string]any { x[1]["fwmark"] = "0x1"; return x },
			"suppress":         func(x []map[string]any) []map[string]any { x[1]["suppress_prefixlength"] = 0; return x },
			"invert":           func(x []map[string]any) []map[string]any { x[1]["not"] = true; return x },
		} {
			tests[name] = func(f *fixtureObserver) { mutateCommand(f, key, mutate) }
		}
		for name, mutate := range tests {
			t.Run(family+"/"+name, func(t *testing.T) {
				f, _ := fixture(t)
				mutate(f)
				if raw, err := run(f); err == nil || raw != nil {
					t.Fatal("policy drift produced proof")
				}
			})
		}
	}
}

func TestKernelRouteTuples(t *testing.T) {
	// These literal fixtures model iproute2 output independently of tuple generation.
	cases := []struct{ family, raw string }{
		{"-4", `{"dst":"192.0.2.0/24","dev":"bond0","protocol":"kernel","scope":"link","prefsrc":"192.0.2.10"}`},
		{"-4", `{"type":"local","dst":"192.0.2.10","dev":"bond0","table":"local","protocol":"kernel","scope":"host","prefsrc":"192.0.2.10"}`},
		{"-4", `{"type":"broadcast","dst":"192.0.2.0","dev":"bond0","table":"local","protocol":"kernel","scope":"link","prefsrc":"192.0.2.10"}`},
		{"-4", `{"type":"broadcast","dst":"192.0.2.255","dev":"bond0","table":"local","protocol":"kernel","scope":"link","prefsrc":"192.0.2.10"}`},
		{"-6", `{"dst":"2001:db8:100::/64","dev":"bond0","protocol":"kernel","metric":256,"pref":"medium"}`},
		{"-6", `{"type":"local","dst":"2001:db8:100::10","dev":"bond0","table":"local","protocol":"kernel","metric":0,"pref":"medium"}`},
		{"-6", `{"type":"multicast","dst":"ff00::/8","dev":"bond0","table":"local","protocol":"kernel","metric":256,"pref":"medium"}`},
		{"-4", `{"type":"local","dst":"127.0.0.0/8","dev":"lo","table":"local","protocol":"kernel","scope":"host","prefsrc":"127.0.0.1"}`},
		{"-4", `{"type":"local","dst":"127.0.0.1","dev":"lo","table":"local","protocol":"kernel","scope":"host","prefsrc":"127.0.0.1"}`},
		{"-4", `{"type":"broadcast","dst":"127.255.255.255","dev":"lo","table":"local","protocol":"kernel","scope":"link","prefsrc":"127.0.0.1"}`},
		{"-6", `{"dst":"::1","dev":"lo","protocol":"kernel","metric":256,"pref":"medium"}`},
		{"-6", `{"type":"local","dst":"::1","dev":"lo","table":"local","protocol":"kernel","metric":0,"pref":"medium"}`},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			var original map[string]any
			if err := json.Unmarshal([]byte(c.raw), &original); err != nil {
				t.Fatal(err)
			}
			check := func(t *testing.T, r map[string]any, want bool) {
				t.Helper()
				f, _ := fixture(t)
				key := "/usr/sbin/ip -j " + c.family + " route show table all"
				mutateCommand(f, key, func(x []map[string]any) []map[string]any { return append(x, r) })
				raw, err := run(f)
				if want && err != nil {
					t.Fatal(err)
				}
				if !want && (err == nil || raw != nil) {
					t.Fatal("kernel route attack produced proof")
				}
			}
			check(t, original, true)
			for field, values := range map[string][]any{
				"type":   {"blackhole", "unreachable", "unicast", "local", "broadcast", "multicast"},
				"table":  {"main", "local", "default", "100"},
				"metric": {1, 100, 1024}, "scope": {"universe", "nowhere"},
				"gateway": {"192.0.2.1"}, "flags": {[]string{"onlink"}},
				"dst": {"203.0.113.0/24"}, "prefsrc": {"192.0.2.99"}, "nhid": {1},
			} {
				for _, value := range values {
					mutant := map[string]any{}
					for k, v := range original {
						mutant[k] = v
					}
					mutant[field] = value
					// Skip semantically identical explicit default spellings.
					old := original[field]
					if old == nil && field == "type" {
						old = "unicast"
					}
					if old == nil && field == "table" {
						old = "main"
					}
					if field == "type" || field == "table" {
						if old == value {
							continue
						}
					}
					check(t, mutant, false)
				}
			}
		})
	}
}

func TestKernelLinkLocalUsesObservedAddresses(t *testing.T) {
	b := hostnetwork.ResolvedBinding{}
	b.IPv6.LinkLocal = "Enabled"
	r := route{Dev: "bond0", Dst: "fe80::/64", Protocol: "kernel", Metric: 256}
	if kernelRoute(r, "-6", b, nil) {
		t.Fatal("unobserved link-local route accepted")
	}
	observed := []string{"fe80::1234/64"}
	if !kernelRoute(r, "-6", b, observed) {
		t.Fatal("observed connected link-local route rejected")
	}
	r = route{Dev: "bond0", Dst: "fe80::1234", Type: "local", Table: "local", Protocol: "kernel"}
	if !kernelRoute(r, "-6", b, observed) {
		t.Fatal("observed local route rejected")
	}
	r.Dst = "fe80::5678"
	if kernelRoute(r, "-6", b, observed) {
		t.Fatal("unobserved local route accepted")
	}
	r.Dst = "fe80::/10"
	if kernelRoute(r, "-6", b, observed) {
		t.Fatal("broad link-local route accepted")
	}
}
