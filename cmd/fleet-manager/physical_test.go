package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/delivery"
)

const exampleRoute = `providerProject: provider-example
deviceNamespace: inventory
coordinatorCertDir: /credentials/coordinator
releaseCertDir: /credentials/release
projectorCertDir: /credentials/projector
hubKubeconfig: /credentials/hub/config
cell: cell-example
`

func routeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "route.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPhysicalConfigRejectsAmbiguousRoutes(t *testing.T) {
	for name, bad := range map[string]string{
		"unknown field":              exampleRoute + "cel: elsewhere\n",
		"repeated field":             exampleRoute + "cell: other\n",
		"synthetic cell":             strings.Replace(exampleRoute, "cell-example", syntheticSite, 1),
		"inferred routing":           exampleRoute + "site: site-example\n",
		"recovery of every firmware": exampleRoute + "bmcRecovery: [{model: EXAMPLE-1U}]\n",
		"relative mount":             strings.Replace(exampleRoute, "/credentials/hub/config", "''", 1),
	} {
		if _, err := readPhysicalSite(routeFile(t, bad)); err == nil {
			t.Fatalf("%s: accepted invalid config", name)
		}
	}
	route, err := readPhysicalSite(routeFile(t, exampleRoute))
	if err != nil {
		t.Fatal(err)
	}
	if route.ProviderProject == "" {
		t.Fatal("missing provider route")
	}
	if len(route.BMCRecovery) != 0 {
		t.Fatal("a route that names no model recovers BMCs")
	}
	route, err = readPhysicalSite(routeFile(t, exampleRoute+"bmcRecovery: [{model: EXAMPLE-1U, firmware: [\"1.2.3\"]}]\n"))
	if err != nil || len(route.BMCRecovery) != 1 || route.BMCRecovery[0].Model != "EXAMPLE-1U" {
		t.Fatalf("recovery = %+v, %v", route, err)
	}
}

// TestPhysicalCellServesTheDevicesNoSiteNames attaches the cell through the
// hub as the default site, and leaves a Device another site names with that
// site.
func TestPhysicalCellServesTheDevicesNoSiteNames(t *testing.T) {
	kubeconfig := func(server string) string {
		return routeFile(t, "apiVersion: v1\nkind: Config\ncurrent-context: hub\nclusters: [{name: hub, cluster: {server: \""+server+"\"}}]\ncontexts: [{name: hub, context: {cluster: hub, user: hub}}]\nusers: [{name: hub, user: {token: example}}]\n")
	}
	route := func(server string) *physicalSite {
		config, err := readPhysicalSite(routeFile(t, strings.Replace(exampleRoute, "/credentials/hub/config", kubeconfig(server), 1)))
		if err != nil {
			t.Fatal(err)
		}
		return config
	}
	sites := delivery.NewSites()
	if err := sites.Attach(syntheticSite, nil, "central-metal-01"); err != nil {
		t.Fatal(err)
	}
	if err := route("https://hub.example.test").attach(sites, false); err != nil {
		t.Fatal(err)
	}
	serving := func(name string) []string {
		return sites.Serving(&inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	if got := serving("server-example-001"); len(got) != 1 || got[0] != "cell-example" {
		t.Fatalf("an unnamed Device is served by %v", got)
	}
	if got := serving("central-metal-01"); len(got) != 1 || got[0] != syntheticSite {
		t.Fatalf("a named Device is served by %v", got)
	}
	if err := route("https://hub.example.test").attach(sites, false); err == nil {
		t.Fatal("a second default site attached")
	}
	if err := route("http://hub.example.test").attach(delivery.NewSites(), false); err == nil {
		t.Fatal("a hub without verified HTTPS attached")
	}
}
