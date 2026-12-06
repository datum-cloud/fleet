package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/site"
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
	kinds := redfishKinds(redfishwork.Config{}, "sha256:"+strings.Repeat("0", 64), nil)
	if _, ok := kinds["DevicePowerOperation"].(powerwork.Power); !ok {
		t.Fatalf("kinds = %v", kinds)
	}
	for _, kind := range []string{"DeviceInstallation", "DeviceWipe", "DeviceCommissioning"} {
		if kinds[kind] == nil {
			t.Fatalf("%s is not registered", kind)
		}
	}
}

// syntheticEnrollment is a one-target site enrollment with the given DHCP
// fields.
func syntheticEnrollment(dhcp string) []byte {
	return []byte(`{` + dhcp + `"targets":[{"device":"fleet-provider/server-example-001","endpoint":"https://192.0.2.10:8443","systemID":"System-1",` +
		`"systemUUID":"00000000-0000-4000-8000-000000000001","diskBytes":2147483648,"console":"server-example-001.log"}]}`)
}

// TestTheDHCPFeedStartsOnlyForSyncedDHCP refuses to start the reservation
// feed for an enrollment that leaves DHCP to the site, or names no DHCP
// mode.
func TestTheDHCPFeedStartsOnlyForSyncedDHCP(t *testing.T) {
	networkBoot := []byte(`[{"method":"NetworkBoot"}]`)
	if _, err := feedEnrollment(syntheticEnrollment(`"dhcp":"static",`), networkBoot); err == nil || !strings.Contains(err.Error(), "synced DHCP") {
		t.Errorf("static DHCP: the feed started: %v", err)
	}
	if _, err := feedEnrollment(syntheticEnrollment(``), networkBoot); err == nil {
		t.Error("no DHCP mode: the feed started")
	}
	enrollment, err := feedEnrollment(syntheticEnrollment(synced), networkBoot)
	if err != nil || len(enrollment.DHCPInstances) != 1 {
		t.Fatalf("synced DHCP: %+v, %v", enrollment, err)
	}
}

// synced is the DHCP fields of a synced enrollment with one instance.
const synced = `"dhcp":"synced","dhcpInstances":["fleet-site-dhcp-0"],`

// TestTheDHCPFeedStartsOnlyWhereTheEnrollmentDeclaresNetworkBoot refuses
// to start the feed, even with synced DHCP, for a site whose enrollment
// declares only virtual media, declares nothing, or names no valid
// declaration.
func TestTheDHCPFeedStartsOnlyWhereTheEnrollmentDeclaresNetworkBoot(t *testing.T) {
	for name, declaration := range map[string]string{
		"only virtual media": `[{"method":"VirtualMedia","addresses":"DataNetwork","mediaService":"https://192.0.2.10:8443"}]`,
		"nothing":            `[]`,
		"no declaration":     ``,
		"not a declaration":  `{"method":"NetworkBoot"}`,
	} {
		if _, err := feedEnrollment(syntheticEnrollment(synced), []byte(declaration)); err == nil {
			t.Errorf("%s: the feed started", name)
		}
	}
	for name, declaration := range map[string]string{
		"network boot":                    `[{"method":"NetworkBoot"}]`,
		"virtual media then network boot": `[{"method":"VirtualMedia","addresses":"DataNetwork","mediaService":"https://192.0.2.10:8443"},{"method":"NetworkBoot"}]`,
	} {
		if _, err := feedEnrollment(syntheticEnrollment(synced), []byte(declaration)); err != nil {
			t.Errorf("%s: the feed did not start: %v", name, err)
		}
	}
}

func TestAHardwareSiteServesTheLabProbeOnlyWhenAsked(t *testing.T) {
	store := site.NewStore(nil)
	results := site.NewResults(store)
	for value, want := range map[string]int{"": 0, "yes": 0, "loopback": 1} {
		if got := len(hardwareLabProbe(func(string) string { return value }, store, results)); got != want {
			t.Errorf("FLEET_LAB_STORE_PROBE=%q serves %d probes, want %d", value, got, want)
		}
	}
}
