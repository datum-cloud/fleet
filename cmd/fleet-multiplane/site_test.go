package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/site/powerwork"
	"go.datum.net/fleet/internal/site/redfishwork"
)

// TestAWorkerRunsOnlyAgainstARuntimeWithItsAccelerator refuses a runtime
// that published nothing or another accelerator.
func TestAWorkerRunsOnlyAgainstARuntimeWithItsAccelerator(t *testing.T) {
	dir := t.TempDir()
	if err := runtimeAccelerator(dir, "kvm"); err == nil {
		t.Fatal("a runtime that published no accelerator was accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "accelerator"), []byte("tcg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtimeAccelerator(dir, "kvm"); err == nil {
		t.Fatal("a KVM worker accepted a TCG runtime")
	}
	if err := runtimeAccelerator(dir, "tcg"); err != nil {
		t.Fatalf("a TCG worker refused a TCG runtime: %v", err)
	}
}

// TestARedfishSiteRunsPowerOperations requires the Redfish site's worker kinds,
// which siteRunner installs, to include power beside the install, wipe and
// commissioning workers. siteRunner itself reads the site image's artifacts,
// so the multi-plane Redfish run covers that it uses them.
func TestARedfishSiteRunsPowerOperations(t *testing.T) {
	kinds := redfishKinds(redfishwork.Config{}, "sha256:"+strings.Repeat("0", 64))
	if _, ok := kinds["DevicePowerOperation"].(powerwork.Power); !ok {
		t.Fatalf("kinds = %v", kinds)
	}
	for _, kind := range []string{"DeviceInstallation", "DeviceWipe", "DeviceCommissioning"} {
		if kinds[kind] == nil {
			t.Fatalf("%s is not registered", kind)
		}
	}
}
