package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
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

const exampleFacilitySite = `facilitySites:
- cell: cell-b
  hubKubeconfig: /credentials/hub-b/config
  facilities: [facility-b, facility-c]
`

func TestPhysicalConfigReadsFacilitySites(t *testing.T) {
	for name, test := range map[string]struct {
		config string
		cells  []string
		valid  bool
	}{
		"single site":           {config: exampleRoute, cells: []string{"cell-example"}, valid: true},
		"facility site":         {config: exampleRoute + exampleFacilitySite, cells: []string{"cell-example", "cell-b"}, valid: true},
		"the default cell":      {config: exampleRoute + strings.Replace(exampleFacilitySite, "cell-b", "cell-example", 1)},
		"the synthetic cell":    {config: exampleRoute + strings.Replace(exampleFacilitySite, "cell-b", syntheticSite, 1)},
		"no facility":           {config: exampleRoute + strings.Replace(exampleFacilitySite, "[facility-b, facility-c]", "[]", 1)},
		"a facility twice":      {config: exampleRoute + strings.Replace(exampleFacilitySite, "facility-c", "facility-b", 1)},
		"an invalid facility":   {config: exampleRoute + strings.Replace(exampleFacilitySite, "facility-c", "Facility C", 1)},
		"a relative kubeconfig": {config: exampleRoute + strings.Replace(exampleFacilitySite, "/credentials/hub-b/config", "hub-b", 1)},
		"an unknown field":      {config: exampleRoute + exampleFacilitySite + "  devices: [server-1]\n"},
		"a cell twice":          {config: exampleRoute + exampleFacilitySite + strings.Replace(strings.TrimPrefix(exampleFacilitySite, "facilitySites:\n"), "facility-b, facility-c", "facility-d", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			route, err := readPhysicalSite(routeFile(t, test.config))
			if (err == nil) != test.valid {
				t.Fatalf("error = %v, want valid %v", err, test.valid)
			}
			if err == nil && !slices.Equal(route.cells(), test.cells) {
				t.Fatalf("cells = %v, want %v", route.cells(), test.cells)
			}
		})
	}
}

func TestFacilitySiteServesOnlyItsFacilities(t *testing.T) {
	kubeconfig := routeFile(t, "apiVersion: v1\nkind: Config\ncurrent-context: hub\nclusters: [{name: hub, cluster: {server: \"https://hub.example.test\"}}]\ncontexts: [{name: hub, context: {cluster: hub, user: hub}}]\nusers: [{name: hub, user: {token: example}}]\n")
	config := strings.ReplaceAll(exampleRoute+exampleFacilitySite, "/credentials/hub/config", kubeconfig)
	config = strings.ReplaceAll(config, "/credentials/hub-b/config", kubeconfig)
	route, err := readPhysicalSite(routeFile(t, config))
	if err != nil {
		t.Fatal(err)
	}
	sites := delivery.NewSites()
	if err := route.attach(sites, false); err != nil {
		t.Fatal(err)
	}
	if sites.Default != "cell-example" {
		t.Fatalf("default site = %s", sites.Default)
	}
	if !maps.Equal(sites.Facilities, map[string]string{"facility-b": "cell-b", "facility-c": "cell-b"}) {
		t.Fatalf("facilities = %v", sites.Facilities)
	}
}
