package main

import (
	"bytes"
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
	"errors"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"sigs.k8s.io/yaml"
)

type pki struct{ dir, root, other, cert, key, wrongCert, wrongKey, expiredCert, expiredKey string }

func issue(t *testing.T, dir string) pki {
	t.Helper()
	write := func(name, kind string, der []byte) string {
		path := filepath.Join(dir, name)
		os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600)
		return path
	}
	ca := func(name string) (*x509.Certificate, *ecdsa.PrivateKey, string) {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		cert, _ := x509.ParseCertificate(der)
		return cert, key, write(name+".pem", "CERTIFICATE", der)
	}
	leaf := func(parent *x509.Certificate, parentKey *ecdsa.PrivateKey, ip, name string) (string, string) {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		notAfter := time.Now().Add(time.Hour)
		if name == "expired" {
			notAfter = time.Now().Add(-time.Minute)
		}
		template := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter, IPAddresses: []net.IP{net.ParseIP(ip)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, _ := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
		keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
		return write(name+".crt", "CERTIFICATE", der), write(name+".key", "PRIVATE KEY", keyDER)
	}
	rootCert, rootKey, root := ca("root")
	_, _, other := ca("other")
	cert, key := leaf(rootCert, rootKey, "192.0.2.152", "leaf")
	wrongCert, wrongKey := leaf(rootCert, rootKey, "192.0.2.153", "wrong")
	expiredCert, expiredKey := leaf(rootCert, rootKey, "192.0.2.152", "expired")
	return pki{dir: dir, root: root, other: other, cert: cert, key: key, wrongCert: wrongCert, wrongKey: wrongKey, expiredCert: expiredCert, expiredKey: expiredKey}
}

func TestStartupRefusals(t *testing.T) {
	dir := t.TempDir()
	p := issue(t, dir)
	loader := filepath.Join(dir, "ipxe.efi")
	os.WriteFile(loader, []byte("loader"), 0o600)
	sum := sha256.Sum256([]byte("loader"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	token := filepath.Join(dir, "token")
	os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0o600)
	base := func(overrides ...string) []string {
		args := map[string]string{"-loader": loader, "-loader-digest": digest, "-root": p.root, "-boot-address": "192.0.2.152",
			"-tls-cert": p.cert, "-tls-key": p.key, "-listen": "127.0.0.1:18443", "-evidence-listen": "127.0.0.1:19443", "-health-file": filepath.Join(dir, "missing", "state"), "-evidence-token-file": token}
		for i := 0; i < len(overrides); i += 2 {
			args[overrides[i]] = overrides[i+1]
		}
		var out []string
		for k, v := range args {
			out = append(out, k+"="+v)
		}
		return out
	}
	installer := filepath.Join(dir, "installer")
	os.Mkdir(installer, 0o700)
	os.WriteFile(filepath.Join(installer, "vmlinuz"), []byte("kernel"), 0o600)
	os.WriteFile(filepath.Join(installer, "installer.cpio.gz"), []byte("initrd"), 0o600)
	sums := hexSum("kernel") + "  vmlinuz\n" + hexSum("initrd") + "  installer.cpio.gz\n"
	os.WriteFile(filepath.Join(installer, "SHA256SUMS"), []byte(sums), 0o600)
	installerDigest := "sha256:" + hexSum(sums)
	tampered := filepath.Join(dir, "tampered")
	os.Mkdir(tampered, 0o700)
	os.WriteFile(filepath.Join(tampered, "vmlinuz"), []byte("other kernel"), 0o600)
	os.WriteFile(filepath.Join(tampered, "installer.cpio.gz"), []byte("initrd"), 0o600)
	os.WriteFile(filepath.Join(tampered, "SHA256SUMS"), []byte(sums), 0o600)
	short := filepath.Join(dir, "short")
	os.WriteFile(short, []byte("short"), 0o600)
	for name, args := range map[string][]string{
		"loader digest":     base("-loader-digest", "sha256:"+strings.Repeat("0", 64)),
		"other root":        base("-root", p.other),
		"wrong address SAN": base("-tls-cert", p.wrongCert, "-tls-key", p.wrongKey),
		"expired leaf":      base("-tls-cert", p.expiredCert, "-tls-key", p.expiredKey),
		"short token":       base("-evidence-token-file", short),
		"IPv6 boot address": base("-boot-address", "2001:db8::1"),
	} {
		var out bytes.Buffer
		if err := run(args, &out); err == nil {
			t.Errorf("%s: started", name)
		}
		if out.Len() != 0 {
			t.Errorf("%s: logged before refusing: %s", name, out.String())
		}
	}
	for name, scenario := range map[string]struct {
		args []string
		want string
	}{
		"nothing but the health file":           {base(), "the health file is not writable"},
		"installs, nothing but the health file": {base("-installer-dir", installer, "-installer-digest", installerDigest), "the health file is not writable"},
		"installer digest":                      {base("-installer-dir", installer, "-installer-digest", "sha256:"+strings.Repeat("0", 64)), "SHA256SUMS does not have the pinned digest"},
		"installer files":                       {base("-installer-dir", tampered, "-installer-digest", installerDigest), "vmlinuz does not match SHA256SUMS"},
		"no installer":                          {base("-installer-dir", filepath.Join(dir, "missing"), "-installer-digest", installerDigest), "SHA256SUMS is unreadable"},
		"max windows":                           {base("-installer-dir", installer, "-installer-digest", installerDigest, "-max-windows", "0"), "-max-windows must be 1 to 64"},
		"windows, no installs":                  {base("-max-windows", "2"), "-max-windows needs an installer"},
		"no loader assertion":                   {base("-loader-digest", ""), "the health file is not writable"},
		"installs, no assertion":                {base("-installer-dir", installer), "the health file is not writable"},
		"a named installer that is absent":      {base("-installer-dir", filepath.Join(dir, "missing")), "-installer-dir names " + filepath.Join(dir, "missing")},
		"a relative installer directory":        {base("-installer-dir", "installer"), `-installer-dir must be an absolute directory, not "installer"`},
		"an assertion with installs off":        {base("-installer-dir", "", "-installer-digest", installerDigest), "-installer-digest needs -installer-dir"},
		"removed boot source list":              {base("-allow", "192.0.2.21"), "the flag is removed: the endpoint takes no source address list"},
		"removed evidence source list":          {base("-evidence-allow", "192.0.2.31"), "the flag is removed: the endpoint takes no source address list"},
	} {
		var out bytes.Buffer
		if err := run(scenario.args, &out); err == nil || !strings.Contains(err.Error(), scenario.want) {
			t.Errorf("%s: %v", name, err)
		}
		if out.Len() != 0 {
			t.Errorf("%s: logged before refusing: %s", name, out.String())
		}
	}
}

func hexSum(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestWatchStopsOnAnExpiredPairAndProbeFails(t *testing.T) {
	dir := t.TempDir()
	p := issue(t, dir)
	root, _ := os.ReadFile(p.root)
	address := netip.MustParseAddr("192.0.2.152")
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	reloader, err := httpsboot.NewReloader(p.cert, p.key, now, func(chain [][]byte, at time.Time) error { return httpsboot.VerifyChain(chain, root, address, at) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "state")
	if err := writeHealth(file, reloader.Refresh(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := probe([]string{"-health-file", file}, time.Now()); err != nil {
		t.Fatalf("a healthy server failed its probe: %v", err)
	}
	if err := probe([]string{"-health-file", file}, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("a stale health file passed the probe")
	}
	mu.Lock()
	clock = clock.Add(2 * time.Hour)
	mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- watch(context.Background(), reloader, file, 10*time.Millisecond) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no longer verifies") {
			t.Fatalf("watch ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch kept serving an expired pair")
	}
	if err := probe([]string{"-health-file", file}, time.Now()); err == nil {
		t.Fatal("the probe passed an expired pair")
	}
}

func TestProbeFailsWhileARotationIsRefused(t *testing.T) {
	dir := t.TempDir()
	p := issue(t, dir)
	root, _ := os.ReadFile(p.root)
	address := netip.MustParseAddr("192.0.2.152")
	cert, key := filepath.Join(dir, "serving.crt"), filepath.Join(dir, "serving.key")
	copyFile := func(from, to string) { data, _ := os.ReadFile(from); os.WriteFile(to, data, 0o600) }
	copyFile(p.cert, cert)
	copyFile(p.key, key)
	var out bytes.Buffer
	encoder := &lockedEncoder{encoder: json.NewEncoder(&out)}
	reloader, err := httpsboot.NewReloader(cert, key, nil, func(chain [][]byte, at time.Time) error { return httpsboot.VerifyChain(chain, root, address, at) }, func(e map[string]string) { encoder.Encode(e) })
	if err != nil {
		t.Fatal(err)
	}
	copyFile(p.wrongCert, cert)
	copyFile(p.wrongKey, key)
	file := filepath.Join(dir, "state")
	health := reloader.Refresh()
	if err := writeHealth(file, health, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := probe([]string{"-health-file", file}, time.Now()); err == nil || health.Invalid {
		t.Fatalf("a refused rotation stayed ready: %+v", health)
	}
	if !strings.Contains(out.String(), `"event":"certificate-rejected"`) {
		t.Fatalf("no event for the refused rotation: %s", out.String())
	}
}

func TestBurnInStartupRefusals(t *testing.T) {
	dir := t.TempDir()
	p := issue(t, dir)
	loader := filepath.Join(dir, "ipxe.efi")
	os.WriteFile(loader, []byte("loader"), 0o600)
	token := filepath.Join(dir, "token")
	os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0o600)
	image := func(name, initrd string) (string, string) {
		path := filepath.Join(dir, name)
		os.Mkdir(path, 0o700)
		os.WriteFile(filepath.Join(path, "vmlinuz"), []byte("kernel "+name), 0o600)
		os.WriteFile(filepath.Join(path, initrd), []byte("initrd "+name), 0o600)
		sums := hexSum("initrd "+name) + "  " + initrd + "\n" + hexSum("kernel "+name) + "  vmlinuz\n"
		os.WriteFile(filepath.Join(path, "SHA256SUMS"), []byte(sums), 0o600)
		return path, "sha256:" + hexSum(sums)
	}
	installer, installerDigest := image("installer", "installer.cpio.gz")
	burnIn, burnInDigest := image("burnin", "burnin.cpio.gz")
	tampered, _ := image("tampered", "burnin.cpio.gz")
	sums, _ := os.ReadFile(filepath.Join(burnIn, "SHA256SUMS"))
	os.WriteFile(filepath.Join(tampered, "SHA256SUMS"), sums, 0o600)
	base := []string{"-loader=" + loader, "-loader-digest=sha256:" + hexSum("loader"), "-root=" + p.root, "-boot-address=192.0.2.152", "-tls-cert=" + p.cert, "-tls-key=" + p.key,
		"-listen=127.0.0.1:18443", "-evidence-listen=127.0.0.1:19443", "-health-file=" + filepath.Join(dir, "missing", "state"), "-evidence-token-file=" + token}
	installs := append(append([]string{}, base...), "-installer-dir="+installer, "-installer-digest="+installerDigest)
	for name, scenario := range map[string]struct {
		args []string
		want string
	}{
		"burn-in, nothing but the health file": {append(append([]string{}, installs...), "-burnin-dir="+burnIn, "-burnin-digest="+burnInDigest), "the health file is not writable"},
		"a directory without its digest":       {append(append([]string{}, installs...), "-burnin-dir="+burnIn), "the health file is not writable"},
		"burn-in without installs":             {append(append([]string{}, base...), "-burnin-dir="+burnIn, "-burnin-digest="+burnInDigest), "a burn-in image needs an installer"},
		"another digest":                       {append(append([]string{}, installs...), "-burnin-dir="+burnIn, "-burnin-digest=sha256:"+strings.Repeat("0", 64)), "the burn-in image SHA256SUMS does not have the pinned digest"},
		"the installer's digest":               {append(append([]string{}, installs...), "-burnin-dir="+burnIn, "-burnin-digest="+installerDigest), "the burn-in image SHA256SUMS does not have the pinned digest"},
		"the installer as the burn-in image":   {append(append([]string{}, installs...), "-burnin-dir="+installer, "-burnin-digest="+installerDigest), "must list exactly vmlinuz and burnin.cpio.gz"},
		"changed files":                        {append(append([]string{}, installs...), "-burnin-dir="+tampered, "-burnin-digest="+burnInDigest), "does not match SHA256SUMS"},
		"no directory":                         {append(append([]string{}, installs...), "-burnin-digest="+burnInDigest), "the burn-in image SHA256SUMS is unreadable"},
	} {
		var out bytes.Buffer
		if err := run(scenario.args, &out); err == nil || !strings.Contains(err.Error(), scenario.want) {
			t.Errorf("%s: %v", name, err)
		}
		if out.Len() != 0 {
			t.Errorf("%s: logged before refusing: %s", name, out.String())
		}
	}
}

func TestTheEndpointDerivesItsDigestsFromWhatItServes(t *testing.T) {
	dir := t.TempDir()
	loader := filepath.Join(dir, "ipxe.efi")
	os.WriteFile(loader, []byte("loader"), 0o600)
	image := func(name, initrd string) (string, string) {
		path := filepath.Join(dir, name)
		os.Mkdir(path, 0o700)
		os.WriteFile(filepath.Join(path, "vmlinuz"), []byte("kernel "+name), 0o600)
		os.WriteFile(filepath.Join(path, initrd), []byte("initrd "+name), 0o600)
		sums := hexSum("initrd "+name) + "  " + initrd + "\n" + hexSum("kernel "+name) + "  vmlinuz\n"
		os.WriteFile(filepath.Join(path, "SHA256SUMS"), []byte(sums), 0o600)
		return path, "sha256:" + hexSum(sums)
	}
	installer, installerDigest := image("installer", "installer.cpio.gz")
	burnIn, burnInDigest := image("burnin", "burnin.cpio.gz")
	parse := func(args ...string) config {
		t.Helper()
		c, err := parseFlags(append([]string{"-loader=" + loader}, args...), func(string) string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	served, err := readContent(parse("-installer-dir="+installer, "-burnin-dir="+burnIn))
	if err != nil {
		t.Fatal(err)
	}
	if served.loaderDigest != "sha256:"+hexSum("loader") || served.installer.Digest != installerDigest || served.burnIn.Digest != burnInDigest {
		t.Fatalf("derived %s, %s and %s", served.loaderDigest, served.installer.Digest, served.burnIn.Digest)
	}
	if _, err := readContent(parse("-installer-dir="+installer, "-burnin-dir="+burnIn, "-loader-digest=sha256:"+hexSum("loader"), "-installer-digest="+installerDigest, "-burnin-digest="+burnInDigest)); err != nil {
		t.Fatalf("assertions that hold refused the start: %v", err)
	}
	// The image's default directories are absent here, as in an image built
	// without an installer: the endpoint serves the loader alone.
	alone, err := readContent(parse("-installer-dir="+filepath.Join(dir, "absent"), "-burnin-dir="+filepath.Join(dir, "absent")))
	if err == nil {
		t.Fatalf("a named directory that is absent was taken as off: %+v", alone)
	}
	c := parse()
	c.installerDir, c.burnInDir = filepath.Join(dir, "absent"), filepath.Join(dir, "absent")
	if alone, err = readContent(c); err != nil || alone.installer != nil || alone.burnIn != nil {
		t.Fatalf("absent default directories: %+v, %v", alone, err)
	}
	if off, err := readContent(parse("-installer-dir=", "-burnin-dir=")); err != nil || off.installer != nil || off.burnIn != nil {
		t.Fatalf("empty directories: %+v, %v", off, err)
	}
	other := "sha256:" + strings.Repeat("0", 64)
	for name, scenario := range map[string]struct {
		args []string
		want string
	}{
		"another loader":    {[]string{"-loader-digest=" + other}, "the loader does not have the digest -loader-digest asserts"},
		"another installer": {[]string{"-installer-dir=" + installer, "-installer-digest=" + other}, "the installer SHA256SUMS does not have the pinned digest"},
		"another burn-in":   {[]string{"-installer-dir=" + installer, "-burnin-dir=" + burnIn, "-burnin-digest=" + other}, "the burn-in image SHA256SUMS does not have the pinned digest"},
		"burn-in alone":     {[]string{"-installer-dir=", "-burnin-dir=" + burnIn}, "a burn-in image needs an installer"},
	} {
		if _, err := readContent(parse(scenario.args...)); err == nil || !strings.Contains(err.Error(), scenario.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An environment sets the endpoint's settings by variable name. Each
// variable is its flag's default: unset or empty changes nothing, a flag
// wins, and a malformed value refuses the start and names the variable.
func TestTheEndpointTakesItsSettingsFromTheEnvironment(t *testing.T) {
	digest := func(of string) string { return "sha256:" + strings.Repeat(of, 64) }
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	set := map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.152", "FLEET_BOOT_MAX_WINDOWS": "1", "FLEET_BOOT_INSTALLER_DIR": "/srv/installer", "FLEET_BOOT_BURNIN_DIR": "/srv/burnin",
		"FLEET_BOOT_LOADER_DIGEST": digest("1"), "FLEET_BOOT_INSTALLER_DIGEST": digest("2"), "FLEET_BOOT_BURNIN_DIGEST": digest("3")}
	if len(set) != len(envSettings) {
		t.Fatalf("this test sets %d variables and the endpoint reads %d", len(set), len(envSettings))
	}
	c, err := parseFlags(nil, env(set))
	if err != nil {
		t.Fatal(err)
	}
	if c.address != "192.0.2.152" || c.maxWindows != 1 || c.installerDir != "/srv/installer" || c.burnInDir != "/srv/burnin" || c.digest != digest("1") || c.installerDigest != digest("2") || c.burnInDigest != digest("3") {
		t.Errorf("the environment set %+v", c)
	}
	if !c.installerDirSet || !c.burnInDirSet {
		t.Error("a directory named by a variable may be absent")
	}
	c, err = parseFlags([]string{"-boot-address=192.0.2.9", "-max-windows=8", "-installer-dir=/flag/installer", "-burnin-dir=", "-loader-digest=" + digest("a"), "-installer-digest=" + digest("b"), "-burnin-digest="}, env(set))
	if err != nil {
		t.Fatal(err)
	}
	if c.address != "192.0.2.9" || c.maxWindows != 8 || c.installerDir != "/flag/installer" || c.burnInDir != "" || c.digest != digest("a") || c.installerDigest != digest("b") || c.burnInDigest != "" || len(c.fromEnv) != 0 {
		t.Errorf("a flag did not win over its variable: %+v", c)
	}
	unset, err := parseFlags(nil, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	empty := map[string]string{}
	for _, setting := range envSettings {
		empty[setting.env] = ""
	}
	if c, err = parseFlags(nil, env(empty)); err != nil || !reflect.DeepEqual(c, unset) {
		t.Errorf("empty variables differ from unset ones: %+v, %v", c, err)
	}
	if unset.maxWindows != httpsboot.DefaultMaxWindows || unset.installerDir != "/boot/installer" || unset.burnInDir != "/boot/burnin" || unset.installerDirSet || unset.burnInDirSet || unset.digest != "" {
		t.Errorf("the defaults moved: %+v", unset)
	}
	for key, value := range map[string]string{"FLEET_BOOT_MAX_WINDOWS": "many", "FLEET_BOOT_LOADER_DIGEST": "sha256:short", "FLEET_BOOT_INSTALLER_DIGEST": "md5:" + strings.Repeat("0", 64), "FLEET_BOOT_BURNIN_DIGEST": strings.Repeat("0", 64)} {
		if _, err := parseFlags(nil, env(map[string]string{key: value})); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%s: %v", key, value, err)
		}
	}
	for _, value := range []string{"0", "65", "-1"} {
		if _, err := parseFlags(nil, env(map[string]string{"FLEET_BOOT_MAX_WINDOWS": value})); err == nil || !strings.Contains(err.Error(), "FLEET_BOOT_MAX_WINDOWS must be 1 to 64") {
			t.Errorf("FLEET_BOOT_MAX_WINDOWS=%s: %v", value, err)
		}
	}
	// The checks made after parsing name the variable too.
	dir := t.TempDir()
	loader := filepath.Join(dir, "ipxe.efi")
	os.WriteFile(loader, []byte("loader"), 0o600)
	for name, scenario := range map[string]struct {
		env  map[string]string
		want string
	}{
		"a malformed address":              {map[string]string{"FLEET_BOOT_ADDRESS": "boot.example"}, "FLEET_BOOT_ADDRESS must be an IPv4 address"},
		"an IPv6 address":                  {map[string]string{"FLEET_BOOT_ADDRESS": "2001:db8::1"}, "FLEET_BOOT_ADDRESS must be an IPv4 address"},
		"another loader":                   {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.152", "FLEET_BOOT_LOADER_DIGEST": digest("0")}, "the loader does not have the digest FLEET_BOOT_LOADER_DIGEST asserts"},
		"a named directory that is absent": {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.152", "FLEET_BOOT_INSTALLER_DIR": filepath.Join(dir, "absent")}, "FLEET_BOOT_INSTALLER_DIR names " + filepath.Join(dir, "absent") + ": httpsboot: the installer SHA256SUMS is unreadable"},
		"a relative installer directory":   {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.152", "FLEET_BOOT_INSTALLER_DIR": "boot/installer"}, `FLEET_BOOT_INSTALLER_DIR must be an absolute directory, not "boot/installer"`},
		"a relative burn-in directory":     {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.152", "FLEET_BOOT_INSTALLER_DIR": "", "FLEET_BOOT_BURNIN_DIR": "burnin"}, `FLEET_BOOT_BURNIN_DIR must be an absolute directory, not "burnin"`},
	} {
		for _, setting := range envSettings {
			t.Setenv(setting.env, scenario.env[setting.env])
		}
		var out bytes.Buffer
		if err := run([]string{"-loader=" + loader}, &out); err == nil || !strings.Contains(err.Error(), scenario.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The bundle's Deployment sets every variable the endpoint reads, each at
// the endpoint's own default, and passes no argument: an environment
// changes a setting with a patch that names the variable.
func TestTheBundleStatesEverySettingAsAVariable(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "boot-https", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var deployment struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Args []string `json:"args"`
						Env  []struct {
							Name      string `json:"name"`
							Value     string `json:"value"`
							ValueFrom *struct {
								ConfigMapKeyRef struct {
									Name string `json:"name"`
									Key  string `json:"key"`
								} `json:"configMapKeyRef"`
							} `json:"valueFrom"`
						} `json:"env"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &deployment); err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if len(container.Args) != 0 {
		t.Errorf("the bundle passes arguments, which an environment could only change by position: %v", container.Args)
	}
	defaults, err := parseFlags(nil, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"FLEET_BOOT_MAX_WINDOWS": strconv.Itoa(defaults.maxWindows), "FLEET_BOOT_INSTALLER_DIR": defaults.installerDir, "FLEET_BOOT_BURNIN_DIR": defaults.burnInDir,
		"FLEET_BOOT_LOADER_DIGEST": "", "FLEET_BOOT_INSTALLER_DIGEST": "", "FLEET_BOOT_BURNIN_DIGEST": ""}
	if len(container.Env) != len(envSettings) {
		t.Fatalf("the bundle sets %d variables and the endpoint reads %d", len(container.Env), len(envSettings))
	}
	for i, setting := range envSettings {
		entry := container.Env[i]
		switch {
		case entry.Name != setting.env:
			t.Errorf("variable %d is %s, want %s", i, entry.Name, setting.env)
		case setting.env == "FLEET_BOOT_ADDRESS":
			if entry.ValueFrom == nil || entry.ValueFrom.ConfigMapKeyRef.Name != "fleet-boot-https" || entry.ValueFrom.ConfigMapKeyRef.Key != "boot-address" {
				t.Errorf("the boot address is not read from the environment's ConfigMap: %+v", entry)
			}
		case entry.ValueFrom != nil || entry.Value != want[setting.env]:
			t.Errorf("%s is %q in the bundle and %q by default", setting.env, entry.Value, want[setting.env])
		}
	}
}

// fakeDrainer is an endpoint with windows that never end.
type fakeDrainer struct {
	mu      sync.Mutex
	started int
	live    int
}

func (f *fakeDrainer) StartDrain() { f.mu.Lock(); f.started++; f.mu.Unlock() }

func (f *fakeDrainer) LiveWindows() int { return f.live }

func (f *fakeDrainer) Drain(ctx context.Context, _, _ time.Duration) int {
	f.StartDrain()
	if f.live > 0 {
		<-ctx.Done()
	}
	return f.live
}

// Told to stop, the endpoint drains before it exits. It exits once nothing
// is live, at the drain's cap with windows still live, and at once when a
// listener or the certificate watch fails.
func TestDrainStopsWhenNothingIsLiveAndAtItsCap(t *testing.T) {
	events := func() (*[]map[string]string, func(map[string]string)) {
		var seen []map[string]string
		var mu sync.Mutex
		return &seen, func(event map[string]string) { mu.Lock(); seen = append(seen, event); mu.Unlock() }
	}
	loader := []byte("loader")
	server, err := httpsboot.NewServer(loader, httpsboot.Digest(loader), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen, emit := events()
	if err := drain(server, time.Hour, 0, time.Millisecond, make(chan error), emit); err != nil {
		t.Fatal(err)
	}
	if got := *seen; len(got) != 2 || got[0]["event"] != "draining" || got[0]["liveWindows"] != "0" || got[1]["event"] != "drained" {
		t.Fatalf("an idle endpoint: %v", got)
	}

	// The cap is short here so that the test reaches it; nothing else is
	// timed.
	held := &fakeDrainer{live: 2}
	seen, emit = events()
	if err := drain(held, 20*time.Millisecond, 0, time.Millisecond, make(chan error), emit); !errors.Is(err, errDrainTimeout) {
		t.Fatal(err)
	}
	if got := *seen; held.started == 0 || len(got) != 2 || got[0]["liveWindows"] != "2" || got[1]["event"] != "drain-timeout" || got[1]["liveWindows"] != "2" {
		t.Fatalf("a drain that reached its cap: %v", got)
	}

	failed := errors.New("the served certificate no longer verifies")
	errs := make(chan error, 1)
	errs <- failed
	seen, emit = events()
	if err := drain(&fakeDrainer{live: 1}, time.Hour, 0, time.Millisecond, errs, emit); !errors.Is(err, failed) {
		t.Fatalf("a failure while draining: %v", err)
	}
}

func TestDrainSettings(t *testing.T) {
	none := func(string) string { return "" }
	c, err := parseFlags(nil, none)
	if err != nil || c.drainTimeout != 30*time.Minute || c.drainSettle != 30*time.Second {
		t.Fatalf("the drain defaults moved: %v and %v, %v", c.drainTimeout, c.drainSettle, err)
	}
	if c, err = parseFlags([]string{"-drain-timeout=5m", "-drain-settle=0"}, none); err != nil || c.drainTimeout != 5*time.Minute || c.drainSettle != 0 {
		t.Fatalf("%+v, %v", c, err)
	}
	for _, args := range [][]string{{"-drain-timeout=0"}, {"-drain-timeout=-1m"}, {"-drain-settle=-1s"}, {"-drain-timeout=10s", "-drain-settle=1m"}} {
		if _, err := parseFlags(args, none); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	// The bundle gives the endpoint the whole drain before the kubelet kills
	// it, and still never runs two endpoints at once.
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "boot-https", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var deployment struct {
		Spec struct {
			Replicas int `json:"replicas"`
			Strategy struct {
				Type string `json:"type"`
			} `json:"strategy"`
			Template struct {
				Spec struct {
					TerminationGracePeriodSeconds int64 `json:"terminationGracePeriodSeconds"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &deployment); err != nil {
		t.Fatal(err)
	}
	grace := time.Duration(deployment.Spec.Template.Spec.TerminationGracePeriodSeconds) * time.Second
	if grace < httpsboot.DefaultDrainTimeout+shutdownTimeout+time.Minute {
		t.Errorf("the bundle's grace period %v does not cover the %v drain, the %v shutdown and a minute's margin", grace, httpsboot.DefaultDrainTimeout, shutdownTimeout)
	}
	if deployment.Spec.Replicas != 1 || deployment.Spec.Strategy.Type != "Recreate" {
		t.Errorf("the bundle may run two endpoints at once: %+v", deployment.Spec)
	}
}
