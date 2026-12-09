package hardwaretelemetrydiscovery

import (
	"context"
	"strings"
	"testing"
)

func TestCollectionOrigin(t *testing.T) {
	for _, endpoint := range []string{"https://bmc.example.test", "https://gateway.example.test:8443", "https://127.0.0.1:443", "https://[::1]:8443"} {
		if _, valid := CollectionOrigin(endpoint); !valid {
			t.Errorf("valid origin rejected: %s", endpoint)
		}
	}
	for _, endpoint := range []string{"", "http://gateway.test", "https://user:pass@gateway.test", "https://gateway.test/", "https://gateway.test/path", "https://gateway.test?", "https://gateway.test?q=1", "https://gateway.test#", "https://gateway.test#fragment", "https://gateway.test:", "https://gateway.test:0", "https://gateway.test:65536", "https://gateway.test:abc", "https://:443", "https://bad_host", "https://-bad.test", "https://bad..test", "https://[invalid]", "https://[127.0.0.1]", "https://::1", "https://[fe80::1%25eth0]", "https://gateway.test/%2f", "https:gateway.test"} {
		if _, valid := CollectionOrigin(endpoint); valid {
			t.Errorf("invalid origin accepted: %s", endpoint)
		}
	}
	for _, pair := range [][2]string{{"https://bmc.test", "https://BMC.test.:0443"}, {"https://[::1]", "https://[0:0:0:0:0:0:0:1]:443"}} {
		left, _ := CollectionOrigin(pair[0])
		right, _ := CollectionOrigin(pair[1])
		if left != right {
			t.Fatal("equivalent routes compare differently")
		}
	}
}

func TestRoutedDiscoveryRetainsPhysicalIdentityAndSecurity(t *testing.T) {
	for _, scenario := range []string{"success", "pin", "uuid", "invalid-route"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newFixture(t)
			fixture.credential.Route = fixture.server.URL
			fixture.device.Endpoint = "https://inventory.example.invalid"
			switch scenario {
			case "pin":
				fixture.credential.SPKISHA256 = strings.Repeat("0", 64)
			case "uuid":
				fixture.device.SystemUUID = "00000000-0000-4000-8000-000000000002"
			case "invalid-route":
				fixture.credential.Route += "#"
			}
			assignment, _, err := Discover(context.Background(), fixture.device, fixture.credential, Ledger{})
			if scenario == "success" {
				if err != nil || assignment.Endpoint != fixture.server.URL || assignment.SystemUUID != testUUID || assignment.DeviceUID != fixture.device.UID {
					t.Fatalf("routed discovery failed: %v", err)
				}
			} else if err == nil {
				t.Fatal("unsafe route discovered")
			}
			if (scenario == "pin" || scenario == "invalid-route") && fixture.requests.Load() != 0 {
				t.Fatal("HTTP authentication sent before route/TLS validation")
			}
		})
	}
}
