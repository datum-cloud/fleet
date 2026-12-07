package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/redfishwork"
)

// windowClient stands in for the boot endpoint's window client.
type windowClient struct{}

func (windowClient) LoaderDigest(context.Context) (string, error) { return "", nil }
func (windowClient) OpenWindow(context.Context, string, httpsboot.OpenRequest) (httpsboot.OpenedWindow, error) {
	return httpsboot.OpenedWindow{}, nil
}
func (windowClient) Window(context.Context, string) (httpsboot.WindowStatus, bool, error) {
	return httpsboot.WindowStatus{}, false, nil
}
func (windowClient) CloseWindow(context.Context, string) error { return nil }

func syntheticRoot(t *testing.T) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(4), Subject: pkix.Name{CommonName: "synthetic root"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	root := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(root, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func installEnv(t *testing.T) map[string]string {
	return map[string]string{
		"FLEET_HTTPS_BOOT_URL":                 "https://192.0.2.152/boot/v1/ipxe.efi",
		"FLEET_HTTPS_BOOT_LOADER_DIGEST":       "sha256:" + strings.Repeat("a", 64),
		"FLEET_HTTPS_BOOT_ROOT_FILE":           syntheticRoot(t),
		"FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN":     "https://192.0.2.152:443",
		"FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE": tokenFile(t, strings.Repeat("c", httpsboot.MinTokenLength)+"\n"),
		"FLEET_HTTPS_INSTALL_INSTALLER_DIGEST": "sha256:" + strings.Repeat("b", 64),
	}
}

func tokenFile(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token), 0o400); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHardwareHTTPSInstallChecksTheEvidenceToken(t *testing.T) {
	withWindowClient(t)
	for name, path := range map[string]string{
		"missing":     filepath.Join(t.TempDir(), "absent"),
		"empty":       tokenFile(t, ""),
		"short":       tokenFile(t, "short-token"),
		"two-tokens":  tokenFile(t, strings.Repeat("c", 40)+" "+strings.Repeat("d", 40)),
		"oversized":   tokenFile(t, strings.Repeat("c", 5000)),
		"a-directory": t.TempDir(),
	} {
		values := installEnv(t)
		values["FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE"] = path
		_, err := hardwareHTTPSInstall(lookup(values))
		if err == nil || !strings.Contains(err.Error(), "Secret fleet-site-https-boot-token") || !strings.Contains(err.Error(), "token") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func lookup(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func withWindowClient(t *testing.T) {
	t.Helper()
	original := newInstallEndpoint
	newInstallEndpoint = func(origin string, identity netip.Addr, rootPEM []byte, tokenFile string) (redfishwork.InstallEndpoint, error) {
		if _, err := httpsboot.NewEvidenceClient(origin, identity, rootPEM, tokenFile, time.Second); err != nil {
			return nil, err
		}
		return windowClient{}, nil
	}
	t.Cleanup(func() { newInstallEndpoint = original })
}

func TestHardwareHTTPSInstallConfig(t *testing.T) {
	if install, err := hardwareHTTPSInstall(lookup(nil)); install != nil || err != nil {
		t.Fatalf("no HTTPS environment = %+v, %v", install, err)
	}
	good := installEnv(t)
	if install, err := hardwareHTTPSInstall(lookup(good)); err != nil || install == nil {
		t.Fatalf("with the evidence client = %+v, %v", install, err)
	} else if _, ok := install.Endpoint.(*httpsboot.EvidenceClient); !ok {
		t.Fatalf("the site's endpoint is %T, not the evidence client", install.Endpoint)
	}
	withWindowClient(t)
	install, err := hardwareHTTPSInstall(lookup(good))
	if err != nil || install == nil || install.BootURL.URL != good["FLEET_HTTPS_BOOT_URL"] || install.InstallerDigest != good["FLEET_HTTPS_INSTALL_INSTALLER_DIGEST"] ||
		len(install.RootSHA256) != 64 || install.RootPEM == "" || install.Endpoint == nil {
		t.Fatalf("%+v %v", install, err)
	}
	for key, value := range map[string]string{
		"FLEET_HTTPS_BOOT_DEVICE":              "default/server-example-001",
		"FLEET_HTTPS_BOOT_SOURCE":              "192.0.2.22",
		"FLEET_HTTPS_BOOT_TRUST":               "Enrolled",
		"FLEET_HTTPS_BOOT_URL":                 "http://192.0.2.152/boot/v1/ipxe.efi",
		"FLEET_HTTPS_BOOT_LOADER_DIGEST":       "sha256:" + strings.Repeat("A", 64),
		"FLEET_HTTPS_INSTALL_INSTALLER_DIGEST": "sha512:" + strings.Repeat("b", 64),
		"FLEET_HTTPS_BOOT_ROOT_FILE":           filepath.Join(t.TempDir(), "missing"),
		"FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN":     "http://192.0.2.152:443",
	} {
		values := maps.Clone(good)
		values[key] = value
		if _, err := hardwareHTTPSInstall(lookup(values)); err == nil {
			t.Errorf("accepted %s=%s", key, value)
		}
	}
	// The diagnostic's keys are refused even with no install configured.
	if _, err := hardwareHTTPSInstall(lookup(map[string]string{"FLEET_HTTPS_BOOT_TRUST": "Enrolled"})); err == nil {
		t.Error("accepted the diagnostic's trust on a hardware site")
	}
	for key := range good {
		values := maps.Clone(good)
		delete(values, key)
		if _, err := hardwareHTTPSInstall(lookup(values)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("without %s: %v", key, err)
		}
	}
}

// TestAHardwareSiteRunsTheHTTPSInstallOnlyWhenConfigured requires a hardware
// site with no HTTPS environment to run exactly what it ran before, and one
// with it to install any Device it enrolls, with no per-Device setting.
func TestAHardwareSiteRunsTheHTTPSInstallOnlyWhenConfigured(t *testing.T) {
	t.Setenv("FLEET_SITE_PROVIDER", "hardware")
	dir := t.TempDir()
	const server = `{"bmc":{"endpoint":"https://192.0.2.31:443","systemID":"Self","systemUUID":"00000000-0000-4000-8000-000000000031"},"ssh":{"endpoint":"198.51.100.31:22","hostKey":"SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`
	config := filepath.Join(dir, "site.json")
	if err := os.WriteFile(config, []byte(`{"site":"cell-example","devices":{"default/server-example-031":`+server+`}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	options := siteOptions{cell: "cell-example", hardwareConfig: config, credentialDir: dir, sshKey: filepath.Join(dir, "id")}
	runner, servers, err := siteRunner(nil, options, site.NewStore(nil))
	if err != nil || len(servers) != 0 {
		t.Fatal(err)
	}
	if kinds := slices.Sorted(maps.Keys(runner.Kinds)); !slices.Equal(kinds, []string{"DeviceCommissioning", "DevicePowerOperation"}) {
		t.Fatalf("kinds without the HTTPS environment = %v", kinds)
	}
	withWindowClient(t)
	for key, value := range installEnv(t) {
		t.Setenv(key, value)
	}
	runner, _, err = siteRunner(nil, options, site.NewStore(nil))
	if err != nil {
		t.Fatal(err)
	}
	install, ok := runner.Kinds["DeviceInstallation"].(redfishwork.HTTPSInstall)
	if !ok || install.Endpoint == nil || install.InstallerDigest == "" {
		t.Fatalf("kinds = %v", runner.Kinds)
	}
	optedIn := filepath.Join(dir, "opted-in.json")
	if err := os.WriteFile(optedIn, []byte(`{"site":"cell-example","devices":{"default/server-example-031":`+server+`,"httpsInstall":{"source":"203.0.113.22"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	removed := options
	removed.hardwareConfig = optedIn
	if _, _, err := siteRunner(nil, removed, site.NewStore(nil)); err == nil || !strings.Contains(err.Error(), "httpsInstall is removed") {
		t.Fatalf("a site started with the removed httpsInstall field: %v", err)
	}
	t.Setenv("FLEET_HTTPS_BOOT_SOURCE", "192.0.2.22")
	if _, _, err := siteRunner(nil, options, site.NewStore(nil)); err == nil {
		t.Fatal("a hardware site took the diagnostic's source")
	}
}

// captureWarnings replaces the site's warn-level log for one test.
func captureWarnings(t *testing.T) *[]string {
	t.Helper()
	previous, lines := warn, new([]string)
	warn = func(message string, keysAndValues ...any) { *lines = append(*lines, message) }
	t.Cleanup(func() { warn = previous })
	return lines
}

// TestAHardwareSiteNeedsNoEnrollment requires a hardware site with no
// enrollment file, or with one that enrolls no Device, to start and offer
// installs and power on the targets admitted snapshots name, with no SSH
// key, and to say at warn level that it enrolls nothing. A site told to
// read an enrollment file that is absent or unreadable does not start.
func TestAHardwareSiteNeedsNoEnrollment(t *testing.T) {
	t.Setenv("FLEET_SITE_PROVIDER", "hardware")
	withWindowClient(t)
	for key, value := range installEnv(t) {
		t.Setenv(key, value)
	}
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, []byte(`{"site":"cell-example","devices":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, config := range map[string]string{"no flag": "", "no Device": empty} {
		warnings := captureWarnings(t)
		runner, _, err := siteRunner(nil, siteOptions{cell: "cell-example", hardwareConfig: config, credentialDir: dir}, site.NewStore(nil))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if kinds := slices.Sorted(maps.Keys(runner.Kinds)); !slices.Equal(kinds, []string{"DeviceCommissioning", "DeviceInstallation", "DevicePowerOperation"}) {
			t.Fatalf("%s: kinds = %v", name, kinds)
		}
		if access := runner.Access.(site.RedfishAccess); !slices.Equal(access.SnapshotKinds, []string{"DeviceInstallation", "DevicePowerOperation"}) {
			t.Fatalf("%s: snapshot kinds = %v", name, access.SnapshotKinds)
		}
		if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "enrolls no Device") || !strings.Contains((*warnings)[0], "no BMC gateway route") || !strings.Contains((*warnings)[0], "no running host is commissioned") {
			t.Fatalf("%s: warnings = %q", name, *warnings)
		}
	}
	// A named enrollment file the site cannot read stops it, by name: a
	// lost enrollment would drop its gateway routes and its hosts.
	unreadable := filepath.Join(dir, "unreadable.json")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	malformed := filepath.Join(dir, "malformed.json")
	if err := os.WriteFile(malformed, []byte(`{"site":`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, config := range map[string]string{"absent file": filepath.Join(dir, "absent.json"), "unreadable file": unreadable, "malformed file": malformed} {
		warnings := captureWarnings(t)
		_, _, err := siteRunner(nil, siteOptions{cell: "cell-example", hardwareConfig: config, credentialDir: dir}, site.NewStore(nil))
		if err == nil || !strings.Contains(err.Error(), config) || !strings.Contains(err.Error(), "--config-file") {
			t.Fatalf("%s: a site started without its enrollment: %v", name, err)
		}
		if len(*warnings) != 0 {
			t.Fatalf("%s: warnings = %q", name, *warnings)
		}
	}
	// The credential directory stays required, an enrollment still names
	// its cell, and an enrolled running host still needs the SSH key.
	if _, _, err := siteRunner(nil, siteOptions{cell: "cell-example"}, site.NewStore(nil)); err == nil {
		t.Fatal("a hardware site started with no credential directory")
	}
	if _, _, err := siteRunner(nil, siteOptions{cell: "cell-other", hardwareConfig: empty, credentialDir: dir}, site.NewStore(nil)); err == nil {
		t.Fatal("a hardware site took another cell's enrollment")
	}
	host := filepath.Join(dir, "host.json")
	const server = `{"bmc":{"endpoint":"https://192.0.2.31:443","systemID":"Self","systemUUID":"00000000-0000-4000-8000-000000000031"},"ssh":{"endpoint":"198.51.100.31:22","hostKey":"SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}}`
	if err := os.WriteFile(host, []byte(`{"site":"cell-example","devices":{"default/server-example-031":`+server+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := siteRunner(nil, siteOptions{cell: "cell-example", hardwareConfig: host, credentialDir: dir}, site.NewStore(nil)); err == nil {
		t.Fatal("a hardware site commissions a host with no SSH key")
	}
	// The site's BMC proxy is one address for every BMC.
	t.Setenv("FLEET_BMC_PROXY", "socks5://192.0.2.9:1080")
	if _, _, err := siteRunner(nil, siteOptions{cell: "cell-example", credentialDir: dir}, site.NewStore(nil)); err != nil {
		t.Fatalf("a site with a BMC proxy: %v", err)
	}
	t.Setenv("FLEET_BMC_PROXY", "192.0.2.9:1080")
	if _, _, err := siteRunner(nil, siteOptions{cell: "cell-example", credentialDir: dir}, site.NewStore(nil)); err == nil {
		t.Fatal("a hardware site took a BMC proxy with no scheme")
	}
}
