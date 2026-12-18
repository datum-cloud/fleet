package main

import (
	"testing"

	"go.datum.net/fleet/internal/site"
)

func TestIPMIResetsFollowTheSiteSetting(t *testing.T) {
	for name, c := range map[string]struct {
		value, proxy string
		on, fails    bool
	}{
		"not set":            {},
		"off":                {value: "Disabled", proxy: "socks5://192.0.2.1:1080"},
		"on":                 {value: "Enabled", on: true},
		"on through a proxy": {value: "Enabled", proxy: "http://192.0.2.1:3128", on: true},
		"on through SOCKS":   {value: "Enabled", proxy: "socks5://192.0.2.1:1080", fails: true},
		"another spelling":   {value: "enabled", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			reset, err := ipmiColdReset(func(key string) string {
				return map[string]string{ipmiResetEnv: c.value, "FLEET_BMC_PROXY": c.proxy}[key]
			})
			if (err != nil) != c.fails {
				t.Fatal(err)
			}
			if access := withColdReset(site.RedfishAccess{}, reset).(site.RedfishAccess); (access.ColdReset != nil) != c.on {
				t.Fatalf("IPMI resets on = %v, want %v", !c.on, c.on)
			}
		})
	}
}
