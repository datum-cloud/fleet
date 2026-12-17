package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/bmcwork"
)

func TestAHardwareSiteSendsNoBMCResetOutsideItsNetworks(t *testing.T) {
	const ipmiTunnel = "GET /.well-known/masque/udp/192.0.2.31/623/"
	for name, c := range map[string]struct {
		networks string
		method   ops.BMCResetMethod
		reason   string
		says     string
		ipmi     bool
	}{
		"IPMI outside":    {networks: "198.51.100.0/24", method: ops.BMCResetIPMI, reason: site.ReasonNotEnrolled, says: "outside this site's management networks"},
		"IPMI unset":      {method: ops.BMCResetIPMI, reason: site.ReasonNotEnrolled, says: "no BMC management networks configured"},
		"Redfish outside": {networks: "198.51.100.0/24", reason: site.ReasonNotEnrolled, says: "outside this site's management networks"},
		"IPMI inside":     {networks: "198.51.100.0/24,192.0.2.0/24", method: ops.BMCResetIPMI, reason: custody.ReasonIPMIResetNotSent, ipmi: true},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, r.Method+" "+r.URL.Path)
				http.Error(w, "refused", http.StatusForbidden)
			}))
			defer proxy.Close()
			dir := t.TempDir()
			t.Setenv("FLEET_SITE_PROVIDER", "hardware")
			t.Setenv("FLEET_BMC_PROXY", proxy.URL)
			t.Setenv("FLEET_BMC_NETWORKS", c.networks)
			t.Setenv(ipmiResetEnv, "Enabled")
			runner, _, err := siteRunner(nil, siteOptions{cell: "cell-example", credentialDir: dir}, site.NewStore(nil))
			if err != nil {
				t.Fatal(err)
			}
			runner.Begun = &site.ProcessBeginnings{}
			spec := ops.DeviceBMCResetSpec{ExpectedSystemUUID: "00000000-0000-4000-8000-000000000031", Method: c.method}
			spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "the BMC stopped answering"}
			assignment := admitted(t, bmcwork.Kind, spec)
			assignment.Snapshot.Extra = map[string]string{custody.SnapshotSystemID: "Self"}
			if c.ipmi {
				for key, value := range map[string]string{"username": "operator", "password": "synthetic-secret", "tlsPublicKeySHA256": assignment.Snapshot.BMCPublicKeySHA256} {
					if err := os.WriteFile(filepath.Join(dir, "server-example-031."+key), []byte(value), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			result, err := runner.Run(t.Context(), assignment)
			if err != nil || result.Phase != ops.PhaseFailed || result.Reason != c.reason || !strings.Contains(result.Message, c.says) {
				t.Fatalf("result = %+v, %v", result, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !c.ipmi && len(requests) != 0 || c.ipmi && !slices.Contains(requests, ipmiTunnel) {
				t.Fatalf("the proxy was asked for %q", requests)
			}
		})
	}
}
