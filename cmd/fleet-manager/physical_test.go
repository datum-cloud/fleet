package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const exampleRoute = `providerProject: provider-example
deviceNamespace: inventory
coordinatorCertDir: /credentials/coordinator
releaseCertDir: /credentials/release
projectorCertDir: /credentials/projector
hubKubeconfig: /credentials/hub/config
cell: cell-example
site: site-example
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
	for _, bad := range []string{exampleRoute + "cel: elsewhere\n", exampleRoute + "cell: other\n", strings.Replace(exampleRoute, "cell-example", syntheticSite, 1), exampleRoute + "devices: {}\n", exampleRoute + "commissioningDeviceUID: old\n", exampleRoute + "commissioningDeviceName: old\n", strings.Replace(exampleRoute, "/credentials/hub/config", "''", 1)} {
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
