package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/delivery"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

const exampleRoute = `providerProject: provider-example
deviceNamespace: inventory
coordinatorCertDir: /credentials/coordinator
releaseCertDir: /credentials/release
projectorCertDir: /credentials/projector
hubKubeconfig: /credentials/hub/config
cell: cell-example
devices:
  server-example: 00000000-0000-4000-8000-000000000001
`

func routeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "route.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPhysicalEnrollmentRoutesOnlyNamedDeviceLifetime(t *testing.T) {
	route, err := readPhysicalSite(routeFile(t, exampleRoute))
	if err != nil {
		t.Fatal(err)
	}
	api := fake.NewSimpleDynamicClient(runtime.NewScheme())
	sites := &delivery.Sites{Sites: map[string]delivery.Site{syntheticSite: nil}, Devices: map[string][]string{"fixture": {syntheticSite}}}
	if err := route.attach(sites, api); err != nil {
		t.Fatal(err)
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example", Namespace: "inventory", UID: route.Devices["server-example"]}}
	if !slices.Equal(sites.Serving(device), []string{"cell-example"}) {
		t.Fatal("physical Device not routed exclusively to member")
	}
	if _, reported, err := sites.Fence(context.Background(), route.Cell, device); err != nil || reported {
		t.Fatalf("missing member observation was not unknown: %v, %v", reported, err)
	}
	handoff, err := api.Resource(coordination.Resource).Namespace("fleet-coordination").Get(context.Background(), coordination.ReportName("inventory/server-example"), metav1.GetOptions{})
	if err != nil || handoff.GetLabels()[coordination.CellLabel] != route.Cell {
		t.Fatalf("missing cell-targeted report intent: %v", err)
	}
	device.UID = "replacement"
	if len(sites.Serving(device)) != 0 {
		t.Fatal("replacement inherited route")
	}
	device.Name = "fixture"
	if !slices.Equal(sites.Serving(device), []string{syntheticSite}) {
		t.Fatal("synthetic route changed")
	}
	fixtureSites := &delivery.Sites{Sites: map[string]delivery.Site{syntheticSite: nil}, Devices: map[string][]string{"server-example": {syntheticSite}}}
	if err := route.attach(fixtureSites, api); err == nil || len(fixtureSites.Sites) != 1 {
		t.Fatal("overlapping enrollment accepted")
	}
}

func TestPhysicalConfigRejectsAmbiguousRoutes(t *testing.T) {
	for _, bad := range []string{exampleRoute + "cel: elsewhere\n", exampleRoute + "cell: other\n", strings.Replace(exampleRoute, "cell-example", syntheticSite, 1), strings.Replace(exampleRoute, "server-example:", "inventory/server-example:", 1), strings.Replace(exampleRoute, "/credentials/hub/config", "''", 1)} {
		if _, err := readPhysicalSite(routeFile(t, bad)); err == nil {
			t.Fatal("accepted invalid config")
		}
	}
	route, err := readPhysicalSite(routeFile(t, exampleRoute))
	if err != nil {
		t.Fatal(err)
	}
	flags := &managerFlags{}
	if err := route.checkScope(flags, ""); err != nil {
		t.Fatal(err)
	}
	flags.syntheticStaging = true
	if err := route.checkScope(flags, "other"); err == nil {
		t.Fatal("mixed provider scopes accepted")
	}
	flags.syntheticDeviceNamespace = route.DeviceNamespace
	flags.syntheticCoordinatorCertDir = route.CoordinatorCertDir
	flags.syntheticProjectorCertDir = route.ProjectorCertDir
	flags.syntheticReleaseCertDir = route.ReleaseCertDir
	if err := route.checkScope(flags, route.ProviderProject); err != nil {
		t.Fatal(err)
	}
}
