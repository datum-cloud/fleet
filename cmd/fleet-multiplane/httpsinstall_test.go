package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"maps"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/hardware"
	"go.datum.net/fleet/internal/site/redfishwork"
)

// windowClient stands in for the boot endpoint's window client.
type windowClient struct{}

func (windowClient) BurnInDigest(context.Context) (string, error) { return "sha256:served", nil }
func (windowClient) HoldsLoader(context.Context, string) error    { return nil }
func (windowClient) OpenWindow(context.Context, string, httpsboot.OpenRequest) (httpsboot.OpenedWindow, error) {
	return httpsboot.OpenedWindow{}, nil
}
func (windowClient) Window(context.Context, string) (httpsboot.WindowStatus, bool, error) {
	return httpsboot.WindowStatus{}, false, nil
}
func (windowClient) AuthorizeErase(context.Context, string, httpsboot.EraseAuthorization) error {
	return nil
}
func (windowClient) CloseWindow(context.Context, string) error { return nil }
func (windowClient) CloseOwnedWindow(context.Context, string, httpsboot.DiskBootConfirmation) error {
	return nil
}

func (windowClient) ConfirmDiskBoot(context.Context, string, httpsboot.DiskBootConfirmation) error {
	return nil
}

func syntheticRoot(t *testing.T) string {
	return rootNamed(t, "synthetic root")
}

func fleetRoot(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(rootNamed(t, "fleet-boot-https-example-ca"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func certificatePEM(t *testing.T, template, parent *x509.Certificate) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template.SerialNumber, template.NotBefore, template.NotAfter = big.NewInt(5), time.Now(), time.Now().Add(time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func rootNamed(t *testing.T, name string) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(4), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	root := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(root, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func installEnv(t *testing.T) map[string]string {
	return map[string]string{
		"FLEET_HTTPS_BOOT_URL":                 "https://192.0.2.200/boot/v1/ipxe.efi",
		"FLEET_HTTPS_BOOT_LOADER_DIGEST":       "sha256:" + strings.Repeat("a", 64),
		"FLEET_HTTPS_BOOT_ROOT_FILE":           syntheticRoot(t),
		"FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN":     "https://192.0.2.200:443",
		"FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE": tokenFile(t, strings.Repeat("c", httpsboot.MinTokenLength)+"\n"),
		"FLEET_HTTPS_INSTALL_INSTALLER_DIGEST": "sha256:" + strings.Repeat("b", 64),
	}
}

// burnInAssignment is an admitted staff HTTPS burn-in of one minute.
func burnInAssignment(t *testing.T) site.Assignment {
	t.Helper()
	var spec ops.DeviceCommissioningSpec
	spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "commission the server"}
	spec.Plan.Content.BurnIn = ops.CommissioningBurnIn{Method: ops.HTTPSBootBurnIn, Image: ops.ImageInput{Name: "fleet-burnin", Digest: "sha256:" + strings.Repeat("d", 64)}, Duration: metav1.Duration{Duration: time.Minute}}
	spec.Plan.Content.Inspection.CPU.Cores = 8
	spec.Plan.Content.Inspection.Memory.Capacity = "64Gi"
	spec.Plan.Content.Inspection.Disks.MinCapacity = "100Gi"
	return admitted(t, "DeviceCommissioning", spec)
}

// installAssignment is an admitted staff installation.
func installAssignment(t *testing.T) site.Assignment {
	t.Helper()
	var spec ops.DeviceInstallationSpec
	spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "install the server"}
	return admitted(t, "DeviceInstallation", spec)
}

func admitted(t *testing.T, kind string, spec any) site.Assignment {
	t.Helper()
	inputs, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(inputs)
	return site.Assignment{Device: "default/server-example-031", Fence: 1, AdmittedAt: time.Now(), Deadline: time.Now().Add(time.Hour),
		Operation: ops.OperationReference{Kind: kind, Name: "example"}, InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs,
		Snapshot: ops.DeviceSnapshot{BMCEndpoint: "https://192.0.2.31:443", SystemUUID: "00000000-0000-4000-8000-000000000031", BMCPublicKeySHA256: strings.Repeat("1", 64)}}
}

// refusedBeforeTheBMC runs an installation and a burn-in at a site whose
// install worker is install, and requires both refused with says. The
// credential directory is empty and nothing listens at the Device's BMC
// address, so a refusal with this message was made before a credential
// was read and with nothing sent to the BMC.
func refusedBeforeTheBMC(t *testing.T, install *redfishwork.HTTPSInstall, says string) {
	t.Helper()
	store := site.NewStore(nil)
	runner := hardware.Runner("cell-example", store, site.NewResults(store), t.TempDir(), nil, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})
	runner.Begun = &site.ProcessBeginnings{}
	runner.Kinds["DeviceInstallation"] = *install
	runner.Kinds["DeviceCommissioning"] = redfishwork.HTTPSBurnIn{Boot: install}
	result, err := runner.Run(t.Context(), installAssignment(t))
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason != redfishwork.ReasonUnsupportedTarget || !strings.Contains(result.Message, says) {
		t.Errorf("an installation = %+v, %v; want it refused with %q", result, err, says)
	}
	result, err = runner.Run(t.Context(), burnInAssignment(t))
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason != site.ReasonUnsupportedKind || !strings.Contains(result.Message, says) {
		t.Errorf("a burn-in = %+v, %v; want it refused with %q", result, err, says)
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
		"empty":      tokenFile(t, ""),
		"short":      tokenFile(t, "short-token"),
		"two-tokens": tokenFile(t, strings.Repeat("c", 40)+" "+strings.Repeat("d", 40)),
		"oversized":  tokenFile(t, strings.Repeat("c", 5000)),
	} {
		values := installEnv(t)
		values["FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE"] = path
		_, err := hardwareHTTPSInstall(lookup(values))
		if err == nil || !strings.Contains(err.Error(), "Secret fleet-site-https-boot-token") || !strings.Contains(err.Error(), "token") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The boot root and the evidence token come from volumes the site's
// Deployment marks optional. A site started without one of the files must
// keep running power operations: it starts, and refuses every install and
// burn-in with a reason that names the file, before it reads a credential.
// The worker holds nothing to run with, so it refuses without the reason
// too, and a start that finds the file runs installs again.
func TestAHardwareSiteWithoutItsRootOrTokenRefusesInstallsAndStillStarts(t *testing.T) {
	withWindowClient(t)
	for name, scenario := range map[string]struct {
		key, path string
		says      []string
	}{
		"no token file":         {"FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE", filepath.Join(t.TempDir(), "absent"), []string{"evidence token is unreadable", "FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE", "key token in Secret fleet-site-https-boot-token"}},
		"a token that is a dir": {"FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE", t.TempDir(), []string{"evidence token is unreadable"}},
		"no root file":          {"FLEET_HTTPS_BOOT_ROOT_FILE", filepath.Join(t.TempDir(), "absent"), []string{"boot root is unreadable", "FLEET_HTTPS_BOOT_ROOT_FILE", "key root.pem in ConfigMap fleet-site-https-boot-root"}},
		"a root that is a dir":  {"FLEET_HTTPS_BOOT_ROOT_FILE", t.TempDir(), []string{"boot root is unreadable"}},
	} {
		values := installEnv(t)
		present := values[scenario.key]
		values[scenario.key] = scenario.path
		install, err := hardwareHTTPSInstall(lookup(values))
		if err != nil || install == nil {
			t.Errorf("%s stopped the site: %v", name, err)
			continue
		}
		for _, says := range scenario.says {
			if !strings.Contains(install.Refuse, says) {
				t.Errorf("%s: refusal %q does not say %q", name, install.Refuse, says)
			}
		}
		refusedBeforeTheBMC(t, install, scenario.says[0])
		if install.Endpoint != nil || install.RootPEM != "" || install.LoaderDigest != "" {
			t.Errorf("%s: the refusing worker holds settings to run with: %+v", name, install)
		}
		unguarded := *install
		unguarded.Refuse = ""
		if refusal := (redfishwork.HTTPSBurnIn{Boot: &unguarded}).CheckInputs(burnInAssignment(t)); refusal == nil || !strings.Contains(refusal.Message, "no HTTPS boot settings") {
			t.Errorf("%s: a burn-in without the file was not refused: %+v", name, refusal)
		}
		values[scenario.key] = present
		if install, err = hardwareHTTPSInstall(lookup(values)); err != nil || install.Refuse != "" || install.Endpoint == nil {
			t.Errorf("%s: a start that finds the file = %+v, %v", name, install, err)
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
		"FLEET_HTTPS_BOOT_URL":                 "http://192.0.2.200/boot/v1/ipxe.efi",
		"FLEET_HTTPS_BOOT_LOADER_DIGEST":       "sha256:" + strings.Repeat("A", 64),
		"FLEET_HTTPS_INSTALL_INSTALLER_DIGEST": "sha512:" + strings.Repeat("b", 64),
		"FLEET_HTTPS_BOOT_ROOT_FILE":           tokenFile(t, "not a certificate"),
		"FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN":     "http://192.0.2.200:443",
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
	// A missing endpoint setting stops the site. A missing digest does
	// not: TestAHardwareSiteExpectsItsBuildsDigests covers it.
	for key := range good {
		values := maps.Clone(good)
		delete(values, key)
		install, err := hardwareHTTPSInstall(lookup(values))
		if key == loaderDigestEnv || key == installerDigestEnv {
			if err != nil || install == nil || !strings.Contains(install.Refuse, key+" is not set") {
				t.Errorf("without %s: %+v, %v", key, install, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("without %s: %v", key, err)
		}
	}
}

// TestAHardwareSiteRunsTheHTTPSInstallOnlyWhenConfigured requires a hardware
// site with no HTTPS environment to run power and to refuse a burn-in before
// it reads a credential, and one with it to install and burn in any Device
// over the same settings, with no per-Device setting.
func TestAHardwareSiteRunsTheHTTPSInstallOnlyWhenConfigured(t *testing.T) {
	t.Setenv("FLEET_SITE_PROVIDER", "hardware")
	options := siteOptions{cell: "cell-example", credentialDir: t.TempDir()}
	runner, servers, err := siteRunner(nil, options, site.NewStore(nil))
	if err != nil || len(servers) != 0 {
		t.Fatal(err)
	}
	// The site's handoff controller is the record of begun assignments.
	runner.Begun = &site.ProcessBeginnings{}
	if kinds := slices.Sorted(maps.Keys(runner.Kinds)); !slices.Equal(kinds, []string{"DeviceBMCReset", "DeviceCommissioning", "DeviceDiskWipe", "DevicePowerOperation", "DeviceWipe"}) {
		t.Fatalf("kinds without the HTTPS environment = %v", kinds)
	}
	// The credential directory is empty, so a refusal for the site's
	// settings is one made before any credential is read.
	result, err := runner.Run(t.Context(), burnInAssignment(t))
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason != site.ReasonUnsupportedKind || !strings.Contains(result.Message, "no HTTPS boot settings") {
		t.Fatalf("a burn-in at a site without HTTPS boot settings = %+v, %v", result, err)
	}
	if digest, err := burnInDigest(runner)(t.Context()); err != nil || digest != "" {
		t.Fatalf("a site without HTTPS boot settings reports the burn-in image %q, %v", digest, err)
	}
	withWindowClient(t)
	for key, value := range installEnv(t) {
		t.Setenv(key, value)
	}
	runner, _, err = siteRunner(nil, options, site.NewStore(nil))
	if err != nil {
		t.Fatal(err)
	}
	if digest, err := burnInDigest(runner)(t.Context()); err != nil || digest != "sha256:served" {
		t.Fatalf("the site reports the burn-in image %q, %v, not its endpoint's", digest, err)
	}
	if burnInDigest(&site.Runner{Kinds: map[string]site.Kind{}}) != nil {
		t.Fatal("a site with no burn-in worker asks an endpoint for its image")
	}
	// The site's handoff controller is the record of begun assignments.
	runner.Begun = &site.ProcessBeginnings{}
	install, ok := runner.Kinds["DeviceInstallation"].(redfishwork.HTTPSInstall)
	if !ok || install.Endpoint == nil || install.InstallerDigest == "" {
		t.Fatalf("kinds = %v", runner.Kinds)
	}
	burnIn, ok := runner.Kinds["DeviceCommissioning"].(redfishwork.HTTPSBurnIn)
	if !ok || burnIn.Boot == nil || burnIn.Boot.Endpoint == nil || burnIn.Boot.BootURL != install.BootURL || burnIn.Boot.RootSHA256 != install.RootSHA256 {
		t.Fatalf("the burn-in does not boot over the install's settings: %+v", runner.Kinds["DeviceCommissioning"])
	}
	wipe, ok := runner.Kinds["DeviceDiskWipe"].(redfishwork.HTTPSWipe)
	if !ok || wipe.Boot == nil || wipe.Boot.Endpoint == nil || wipe.Boot.InstallerDigest != install.InstallerDigest || wipe.Boot.RootSHA256 != install.RootSHA256 {
		t.Fatalf("the disk wipe does not boot the installer over the install's settings: %+v", runner.Kinds["DeviceDiskWipe"])
	}
	// With the settings, the same burn-in passes its input check and is
	// refused only for the credential no file holds.
	result, err = runner.Run(t.Context(), burnInAssignment(t))
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason == redfishwork.ReasonUnsupportedTarget {
		t.Fatalf("a burn-in at a configured site = %+v, %v", result, err)
	}
	t.Setenv("FLEET_HTTPS_BOOT_SOURCE", "192.0.2.22")
	if _, _, err := siteRunner(nil, options, site.NewStore(nil)); err == nil {
		t.Fatal("a hardware site took the diagnostic's source")
	}
}

// TestAHardwareSiteStartsWithNoPerDeviceConfiguration requires a hardware
// site to start from its cell name and credential directory alone, with no
// enrollment and no SSH key, to serve every kind it runs on the target the
// admitted snapshot names, and to refuse a commissioning that is not the
// HTTPS burn-in as a kind it has no worker for, before it reads a
// credential.
func TestAHardwareSiteStartsWithNoPerDeviceConfiguration(t *testing.T) {
	t.Setenv("FLEET_SITE_PROVIDER", "hardware")
	withWindowClient(t)
	for key, value := range installEnv(t) {
		t.Setenv(key, value)
	}
	dir := t.TempDir()
	runner, _, err := siteRunner(nil, siteOptions{cell: "cell-example", credentialDir: dir}, site.NewStore(nil))
	if err != nil {
		t.Fatal(err)
	}
	// The site's handoff controller is the record of begun assignments.
	runner.Begun = &site.ProcessBeginnings{}
	if kinds := slices.Sorted(maps.Keys(runner.Kinds)); !slices.Equal(kinds, []string{"DeviceBMCReset", "DeviceCommissioning", "DeviceDiskWipe", "DeviceInstallation", "DevicePowerOperation", "DeviceWipe"}) || runner.Site != "cell-example" {
		t.Fatalf("site %s runs %v", runner.Site, kinds)
	}
	access := runner.Access.(site.RedfishAccess)
	if access.Targets != nil {
		t.Fatalf("a hardware site holds an enrollment: %+v", access.Targets)
	}
	// With no endpoint in the snapshot, each kind is refused for the
	// snapshot, which only a kind served on its snapshot target is.
	for kind := range runner.Kinds {
		_, refusal := access.Prepare(t.Context(), site.Assignment{Device: "default/server-example-031", Operation: ops.OperationReference{Kind: kind}})
		if refusal == nil || !strings.Contains(refusal.Message, "the admission snapshot records no BMC endpoint") {
			t.Fatalf("%s is not served on its snapshot target: %+v", kind, refusal)
		}
	}
	commissioning := burnInAssignment(t)
	commissioning.Inputs = []byte(`{}`)
	sum := sha256.Sum256(commissioning.Inputs)
	commissioning.InputDigest = "sha256:" + hex.EncodeToString(sum[:])
	result, err := runner.Run(t.Context(), commissioning)
	if err != nil || result.Phase != ops.PhaseFailed || result.Reason != site.ReasonUnsupportedKind || !strings.Contains(result.Message, ops.HTTPSBootBurnIn) {
		t.Fatalf("a commissioning with no burn-in method at a hardware site = %+v, %v", result, err)
	}
	if _, _, err := siteRunner(nil, siteOptions{cell: "cell-example"}, site.NewStore(nil)); err == nil {
		t.Fatal("a hardware site started with no credential directory")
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

// TestRemovedSiteFlagsStopTheSite requires a site started with a flag that
// was removed to stop with the flag's name, so a Deployment that still
// mounts an enrollment or an SSH key does not run without them unnoticed.
func TestRemovedSiteFlagsStopTheSite(t *testing.T) {
	parse := func(args ...string) error {
		fs := flag.NewFlagSet("site", flag.ContinueOnError)
		fs.String("cell", "", "")
		registerRemovedFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return refuseRemovedFlags(fs)
	}
	if err := parse("--cell=cell-example"); err != nil {
		t.Fatalf("a site with no removed flag: %v", err)
	}
	for flag, object := range map[string]string{"--config-file": "enrollment ConfigMap", "--ssh-key-file": "SSH key Secret"} {
		for _, value := range []string{"/etc/fleet/site/site.json", ""} {
			err := parse("--cell=cell-example", flag+"="+value)
			if err == nil || !strings.Contains(err.Error(), flag+" was removed") || !strings.Contains(err.Error(), object) {
				t.Fatalf("%s=%q: %v", flag, value, err)
			}
		}
	}
	if err := parse("--config-file=a", "--ssh-key-file=b"); err == nil || !strings.Contains(err.Error(), "--config-file") || !strings.Contains(err.Error(), "--ssh-key-file") {
		t.Fatalf("both removed flags: %v", err)
	}
}

// TestAHardwareSiteExpectsItsBuildsDigests requires a published site, whose
// binary carries the digests its publish run built, to take them from there
// and need neither digest setting; a setting that agrees to change nothing;
// and one left from an earlier build to leave the site running and refuse
// every install and burn-in, before a credential is read, until it is
// removed.
func TestAHardwareSiteExpectsItsBuildsDigests(t *testing.T) {
	withWindowClient(t)
	built := httpsboot.BuildDigests{Loader: "sha256:" + strings.Repeat("1", 64), Installer: "sha256:" + strings.Repeat("2", 64)}
	original := buildDigests
	buildDigests = func() httpsboot.BuildDigests { return built }
	t.Cleanup(func() { buildDigests = original })

	settings := installEnv(t)
	earlier := map[string]string{loaderDigestEnv: settings[loaderDigestEnv], installerDigestEnv: settings[installerDigestEnv]}
	delete(settings, loaderDigestEnv)
	delete(settings, installerDigestEnv)
	install, err := hardwareHTTPSInstall(lookup(settings))
	if err != nil || install == nil || install.LoaderDigest != built.Loader || install.InstallerDigest != built.Installer || install.Refuse != "" {
		t.Fatalf("a published site with no digest setting = %+v, %v", install, err)
	}
	agreeing := maps.Clone(settings)
	agreeing[loaderDigestEnv], agreeing[installerDigestEnv] = built.Loader, built.Installer
	if install, err = hardwareHTTPSInstall(lookup(agreeing)); err != nil || install.LoaderDigest != built.Loader || install.InstallerDigest != built.Installer || install.Refuse != "" {
		t.Fatalf("settings that name the build's digests = %+v, %v", install, err)
	}
	for key, value := range earlier {
		stale := maps.Clone(settings)
		stale[key] = value
		install, err := hardwareHTTPSInstall(lookup(stale))
		if err != nil || install == nil {
			t.Fatalf("%s left from an earlier build stopped the site: %v", key, err)
		}
		if install.LoaderDigest != built.Loader || install.InstallerDigest != built.Installer {
			t.Errorf("%s replaced the build's digest: %+v", key, install)
		}
		if !strings.Contains(install.Refuse, key+" asserts "+value) || !strings.Contains(install.Refuse, "remove the setting") {
			t.Errorf("%s: refusal %q", key, install.Refuse)
		}
		refusedBeforeTheBMC(t, install, key+" asserts "+value)
	}
	// The digest settings alone are a partial configuration.
	if _, err := hardwareHTTPSInstall(lookup(earlier)); err == nil || !strings.Contains(err.Error(), "FLEET_HTTPS_BOOT_URL") {
		t.Errorf("digest settings without the endpoint's: %v", err)
	}
	// An image that carries no digests, as a release build does, starts
	// with digest-free settings and refuses every install and burn-in, so
	// its power operations keep running. Its empty digests are never
	// compared: the refusal comes first, and without it an empty digest is
	// a site with no HTTPS install.
	published := built
	built = httpsboot.BuildDigests{}
	install, err = hardwareHTTPSInstall(lookup(settings))
	if err != nil || install == nil || install.LoaderDigest != "" || install.InstallerDigest != "" {
		t.Fatalf("an image with no digests and no digest setting = %+v, %v", install, err)
	}
	for _, says := range []string{"carries no boot digests", loaderDigestEnv + " and " + installerDigestEnv + " are not set"} {
		if !strings.Contains(install.Refuse, says) {
			t.Errorf("refusal %q does not say %q", install.Refuse, says)
		}
	}
	refusedBeforeTheBMC(t, install, "carries no boot digests")
	unguarded := *install
	unguarded.Refuse = ""
	if refusal := (redfishwork.HTTPSBurnIn{Boot: &unguarded}).CheckInputs(burnInAssignment(t)); refusal == nil || !strings.Contains(refusal.Message, "no HTTPS boot settings") {
		t.Errorf("a burn-in against an empty loader digest was not refused: %+v", refusal)
	}
	half := maps.Clone(settings)
	half[loaderDigestEnv] = earlier[loaderDigestEnv]
	if install, err = hardwareHTTPSInstall(lookup(half)); err != nil || install.LoaderDigest != earlier[loaderDigestEnv] || !strings.Contains(install.Refuse, installerDigestEnv+" is not set") || strings.Contains(install.Refuse, loaderDigestEnv+" and") {
		t.Errorf("an image with no digests and only a loader setting = %+v, %v", install, err)
	}
	local := maps.Clone(settings)
	local[loaderDigestEnv], local[installerDigestEnv] = earlier[loaderDigestEnv], earlier[installerDigestEnv]
	if install, err = hardwareHTTPSInstall(lookup(local)); err != nil || install.Refuse != "" || install.LoaderDigest != earlier[loaderDigestEnv] || install.InstallerDigest != earlier[installerDigestEnv] {
		t.Errorf("an image with no digests and both settings = %+v, %v", install, err)
	}
	if install, err = hardwareHTTPSInstall(lookup(nil)); err != nil || install != nil {
		t.Errorf("a site with no HTTPS install settings = %+v, %v", install, err)
	}
	built = published
	built.Installer = "sha256:not-a-digest"
	if _, err := hardwareHTTPSInstall(lookup(settings)); err == nil {
		t.Error("a malformed build digest was accepted")
	}
}

func TestAHardwareSiteTakesTheBootRootsOfEarlierBuilds(t *testing.T) {
	withWindowClient(t)
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	values := installEnv(t)
	if install, err := hardwareHTTPSInstall(lookup(values)); err != nil || install.EarlierRootsPEM != nil {
		t.Fatalf("without the setting = %+v, %v", install, err)
	}
	first, second := fleetRoot(t), fleetRoot(t)
	for name, body := range map[string]string{
		"two, the current one and a repeat": first + read(values["FLEET_HTTPS_BOOT_ROOT_FILE"]) + second + first,
		"space around the certificates":     "\r\n \n" + first + "\n\t\n" + strings.ReplaceAll(second, "\n", "\r\n") + "\n\n",
	} {
		values[earlierRootsEnv] = tokenFile(t, body)
		install, err := hardwareHTTPSInstall(lookup(values))
		if err != nil || install.Refuse != "" || install.RefuseRootRemoval != "" || !slices.Equal(install.EarlierRootsPEM, []string{first, second}) {
			t.Fatalf("%s = %+v, %v", name, install, err)
		}
	}
}

func TestEveryRootFleetBuildsWithIsAnEarlierRoot(t *testing.T) {
	committed, err := filepath.Glob(filepath.Join("..", "..", "build", "boot-https", "roots", "*.pem"))
	if err != nil || len(committed) == 0 {
		t.Fatalf("committed roots %v, %v", committed, err)
	}
	for _, path := range append(committed, rootNamed(t, "fleet-https-install-lab-root")) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if roots, err := parseEarlierRoots(string(data), ""); err != nil || len(roots) != 1 {
			t.Errorf("%s: %d roots, %v", path, len(roots), err)
		}
	}
}

func TestAnEarlierRootsFileASiteCannotUseStopsOnlyInstallsAndWipes(t *testing.T) {
	withWindowClient(t)
	first := fleetRoot(t)
	ca := func(name string) *x509.Certificate {
		return &x509.Certificate{Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true}
	}
	leaf := ca("fleet-boot-https-example-ca")
	leaf.IsCA = false
	broken := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	for name, scenario := range map[string]struct{ body, says string }{
		"not a certificate":              {"not a certificate", "entry 1 does not start with a PEM certificate"},
		"text before a certificate":      {"subject=example\n" + first, "entry 1 does not start with a PEM certificate"},
		"text between certificates":      {first + "# the next one\n" + fleetRoot(t), "entry 2 does not start with a PEM certificate"},
		"text after a certificate":       {first + "trailing", "entry 2 does not start with a PEM certificate"},
		"a key":                          {first + "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n", "entry 2 does not start with a PEM certificate"},
		"a broken block before one":      {"-----BEGIN CERTIFICATE-----\n!\n-----END CERTIFICATE-----\n" + first, "entry 1 is not one whole PEM certificate"},
		"a cut off block":                {first[:len(first)/2], "entry 1 is not one whole PEM certificate"},
		"a header in the block":          {strings.Replace(first, certificateBegin+"\n", certificateBegin+"\nNote: example\n\n", 1), "entry 1 is not one whole PEM certificate"},
		"a body that does not parse":     {first + broken, "entry 2 is not a certificate that parses"},
		"a vendor's CA":                  {certificatePEM(t, ca("Example Vendor HTTP Boot CA"), ca("Example Vendor HTTP Boot CA")), "is not a Fleet boot root"},
		"a name that only holds Fleet's": {certificatePEM(t, ca("not-fleet-boot-https-example-ca"), ca("not-fleet-boot-https-example-ca")), "is not a Fleet boot root"},
		"a root another CA issued":       {certificatePEM(t, ca("fleet-boot-https-example-ca"), ca("Example Vendor CA")), "is not a Fleet boot root"},
		"a certificate that is no CA":    {certificatePEM(t, leaf, leaf), "is not a Fleet boot root"},
		"too many":                       {manyRoots(t, maxEarlierRoots+1), "more than 16 boot roots"},
		"no file":                        {"", "earlier boot roots are unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			values := installEnv(t)
			values[earlierRootsEnv] = filepath.Join(t.TempDir(), "absent")
			if scenario.body != "" {
				values[earlierRootsEnv] = tokenFile(t, scenario.body)
			}
			install, err := hardwareHTTPSInstall(lookup(values))
			if err != nil {
				t.Fatalf("the file stopped the site: %v", err)
			}
			if install.EarlierRootsPEM != nil || !strings.Contains(install.RefuseRootRemoval, "key earlier-roots.pem in ConfigMap fleet-site-https-boot-root") {
				t.Fatalf("%+v", install)
			}
			for kind, refusal := range map[string]*custody.Refusal{
				"an install":     install.CheckInputs(installAssignment(t)),
				"a disk wipe":    redfishwork.HTTPSWipe{Boot: install}.CheckInputs(admitted(t, "DeviceDiskWipe", ops.DeviceDiskWipeSpec{})),
				"a release wipe": redfishwork.HTTPSDeviceWipe{Boot: install}.CheckInputs(admitted(t, "DeviceWipe", ops.DeviceWipeSpec{})),
			} {
				if refusal == nil || !strings.Contains(refusal.Message, scenario.says) {
					t.Errorf("%s = %+v, want it refused with %q", kind, refusal, scenario.says)
				}
			}
			if refusal := (redfishwork.HTTPSBurnIn{Boot: install}).CheckInputs(burnInAssignment(t)); refusal != nil {
				t.Errorf("a burn-in was refused: %+v", refusal)
			}
		})
	}
}

func TestASiteLogsTheFingerprintOfEachBootRoot(t *testing.T) {
	withWindowClient(t)
	values := installEnv(t)
	first, second := fleetRoot(t), fleetRoot(t)
	values[earlierRootsEnv] = tokenFile(t, first+second)
	logged := func() string {
		install, err := hardwareHTTPSInstall(lookup(values))
		if err != nil {
			t.Fatal(err)
		}
		var lines strings.Builder
		logBootRoots(funcr.New(func(_, args string) { lines.WriteString(args + "\n") }, funcr.Options{}), install)
		return lines.String()
	}
	current, err := os.ReadFile(values["FLEET_HTTPS_BOOT_ROOT_FILE"])
	if err != nil {
		t.Fatal(err)
	}
	lines := logged()
	for _, root := range []string{string(current), first, second} {
		fingerprint, err := httpsboot.RootFingerprint([]byte(root))
		if err != nil || !strings.Contains(lines, fingerprint) {
			t.Errorf("the log lacks %s, %v:\n%s", fingerprint, err, lines)
		}
	}
	values[earlierRootsEnv] = tokenFile(t, "not a certificate")
	if lines := logged(); !strings.Contains(lines, "refuses every HTTPS install and disk wipe") || !strings.Contains(lines, "entry 1") {
		t.Errorf("the log does not say why installs stopped:\n%s", lines)
	}
}

func manyRoots(t *testing.T, count int) string {
	t.Helper()
	var roots strings.Builder
	for range count {
		roots.WriteString(fleetRoot(t))
	}
	return roots.String()
}
