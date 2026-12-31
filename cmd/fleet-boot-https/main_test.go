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
	"k8s.io/client-go/rest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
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
	cert, key := leaf(rootCert, rootKey, "192.0.2.200", "leaf")
	wrongCert, wrongKey := leaf(rootCert, rootKey, "192.0.2.153", "wrong")
	expiredCert, expiredKey := leaf(rootCert, rootKey, "192.0.2.200", "expired")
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
		args := map[string]string{"-loader": loader, "-loader-digest": digest, "-root": p.root, "-boot-address": "192.0.2.200",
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
		if err := run(args, newEncoder(&out)); err == nil {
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
		if err := run(scenario.args, newEncoder(&out)); err == nil || !strings.Contains(err.Error(), scenario.want) {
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
	address := netip.MustParseAddr("192.0.2.200")
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	reloader, err := httpsboot.NewReloader(p.cert, p.key, now, func(chain [][]byte, at time.Time) error { return httpsboot.VerifyChain(chain, root, address, at) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "state")
	state := &health{file: file, synced: true}
	if _, err := state.certificate(reloader.Refresh()); err != nil {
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
	go func() { done <- watch(context.Background(), reloader, state, 10*time.Millisecond) }()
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

func TestASitesTokenIsTakenWithoutARestart(t *testing.T) {
	dir := t.TempDir()
	shared, sites := filepath.Join(dir, "token"), filepath.Join(dir, "sites")
	os.WriteFile(shared, []byte(strings.Repeat("x", 40)), 0o600)
	loaded := make(chan map[string]string, 1)
	tokens, err := httpsboot.NewEvidenceTokens(shared, sites, func(e map[string]string) { loaded <- e })
	if err != nil {
		t.Fatal(err)
	}
	// Written beside the file and renamed, so no tick reads half of it.
	os.WriteFile(sites+".new", []byte("site-a "+strings.Repeat("a", 40)+"\n"), 0o600)
	os.Rename(sites+".new", sites)
	go watchTokens(t.Context(), tokens, 10*time.Millisecond)
	select {
	case event := <-loaded:
		if event["event"] != "evidence-tokens-loaded" || event["evidenceSites"] != "site-a" || event["sharedEvidenceToken"] != "true" {
			t.Fatalf("%v", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the added token was never read")
	}
}

func TestProbeFailsWhileARotationIsRefused(t *testing.T) {
	dir := t.TempDir()
	p := issue(t, dir)
	root, _ := os.ReadFile(p.root)
	address := netip.MustParseAddr("192.0.2.200")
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
	if err := writeHealth(file, healthRecord{Health: health, WindowsLoaded: true, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := probe([]string{"-health-file", file}, time.Now()); err == nil || health.Invalid {
		t.Fatalf("a refused rotation stayed ready: %+v", health)
	}
	if !strings.Contains(out.String(), `"event":"certificate-rejected"`) {
		t.Fatalf("no event for the refused rotation: %s", out.String())
	}
}

// Two endpoints may run in one process, as the rollout tests run them. So an
// endpoint that serves windows must not take the process's global logger.
func TestServeLeavesTheGlobalLoggerAlone(t *testing.T) {
	dir := t.TempDir()
	p := issue(t, dir)
	loader, token, installer := filepath.Join(dir, "ipxe.efi"), filepath.Join(dir, "token"), filepath.Join(dir, "installer")
	os.WriteFile(loader, []byte("loader"), 0o600)
	os.WriteFile(token, []byte(strings.Repeat("x", 40)), 0o600)
	os.Mkdir(installer, 0o700)
	os.WriteFile(filepath.Join(installer, "vmlinuz"), []byte("kernel"), 0o600)
	os.WriteFile(filepath.Join(installer, "installer.cpio.gz"), []byte("initrd"), 0o600)
	os.WriteFile(filepath.Join(installer, "SHA256SUMS"), []byte(hexSum("kernel")+"  vmlinuz\n"+hexSum("initrd")+"  installer.cpio.gz\n"), 0o600)
	c, err := parseFlags([]string{"-loader=" + loader, "-root=" + p.root, "-boot-address=192.0.2.200", "-tls-cert=" + p.cert, "-tls-key=" + p.key,
		"-listen=127.0.0.1:18443", "-evidence-listen=127.0.0.1:19443", "-health-file=" + filepath.Join(dir, "health"), "-evidence-token-file=" + token,
		"-installer-dir=" + installer, "-burnin-dir="}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	// The endpoint gets as far as its listeners, after it made its store.
	stop := errors.New("no listener")
	c.bind = func(string, string) (net.Listener, error) { return nil, stop }
	var out bytes.Buffer
	if err := serve(t.Context(), c, func() (*rest.Config, error) { return &rest.Config{Host: "https://127.0.0.1:1"}, nil }, newEncoder(&out)); !errors.Is(err, stop) {
		t.Fatalf("serve: %v", err)
	}
	ctrllog.Log.Info("a line for the global logger")
	if strings.Contains(out.String(), "a line for the global logger") {
		t.Fatalf("serve set the global logger: %s", out.String())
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
	base := []string{"-loader=" + loader, "-loader-digest=sha256:" + hexSum("loader"), "-root=" + p.root, "-boot-address=192.0.2.200", "-tls-cert=" + p.cert, "-tls-key=" + p.key,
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
		if err := run(scenario.args, newEncoder(&out)); err == nil || !strings.Contains(err.Error(), scenario.want) {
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

// The endpoint holds the boot files of the earlier generations its image
// carries, each in a directory named by its digest, next to its own. It
// checks every one against that name when it starts and refuses to start on
// one that differs: a window is served the bytes its digest names or none.
func TestTheEndpointHoldsTheEarlierGenerationsItsImageCarries(t *testing.T) {
	dir := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// image writes an image made of name into at, or into the directory its
	// digest names under root when at is empty. It returns the directory
	// and the digest.
	image := func(root, at, name, initrd string) (string, string) {
		sums := hexSum("initrd "+name) + "  " + initrd + "\n" + hexSum("kernel "+name) + "  vmlinuz\n"
		if at == "" {
			at = filepath.Join(root, hexSum(sums))
		}
		write(filepath.Join(at, "vmlinuz"), "kernel "+name)
		write(filepath.Join(at, initrd), "initrd "+name)
		write(filepath.Join(at, "SHA256SUMS"), sums)
		return at, "sha256:" + hexSum(sums)
	}
	loader := filepath.Join(dir, "ipxe.efi")
	write(loader, "loader new")
	installer, installerDigest := image("", filepath.Join(dir, "installer"), "new", "installer.cpio.gz")
	burnIn, _ := image("", filepath.Join(dir, "burnin"), "new", "burnin.cpio.gz")
	// carried writes a previous directory that holds the generation "old",
	// and what the image serves as its own, which adds nothing.
	carried := func(name string) (string, string, string) {
		previous := filepath.Join(dir, name)
		write(filepath.Join(previous, "loader", hexSum("loader old"), "ipxe.efi"), "loader old")
		write(filepath.Join(previous, "loader", hexSum("loader new"), "ipxe.efi"), "loader new")
		_, oldInstaller := image(filepath.Join(previous, "installer"), "", "old", "installer.cpio.gz")
		image(filepath.Join(previous, "installer"), "", "new", "installer.cpio.gz")
		_, oldBurnIn := image(filepath.Join(previous, "burnin"), "", "old", "burnin.cpio.gz")
		return previous, oldInstaller, oldBurnIn
	}
	parse := func(args ...string) config {
		t.Helper()
		c, err := parseFlags(append([]string{"-loader=" + loader, "-installer-dir=" + installer, "-burnin-dir=" + burnIn}, args...), func(string) string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	previous, oldInstaller, oldBurnIn := carried("previous")
	served, err := readContent(parse("-previous-dir=" + previous))
	if err != nil {
		t.Fatal(err)
	}
	if len(served.earlierLoaders) != 1 || string(served.earlierLoaders[0]) != "loader old" {
		t.Fatalf("the earlier loaders: %q", served.earlierLoaders)
	}
	if len(served.earlierInstallers) != 1 || served.earlierInstallers[0].Digest != oldInstaller || served.installer.Digest != installerDigest {
		t.Fatalf("the earlier installers: %+v", served.earlierInstallers)
	}
	if len(served.earlierBurnIns) != 1 || served.earlierBurnIns[0].Digest != oldBurnIn {
		t.Fatalf("the earlier burn-in images: %+v", served.earlierBurnIns)
	}
	// An endpoint that serves no burn-in image holds no earlier one, and one
	// that serves no installs holds earlier loaders only.
	if without, err := readContent(parse("-previous-dir="+previous, "-burnin-dir=")); err != nil || len(without.earlierBurnIns) != 0 || len(without.earlierInstallers) != 1 {
		t.Fatalf("without a burn-in image: %+v, %v", without, err)
	}
	if alone, err := readContent(parse("-previous-dir="+previous, "-installer-dir=", "-burnin-dir=")); err != nil || len(alone.earlierInstallers) != 0 || len(alone.earlierBurnIns) != 0 || len(alone.earlierLoaders) != 1 {
		t.Fatalf("without installs: %+v, %v", alone, err)
	}
	// The image's default directory is absent here, as in an image that
	// carries nothing; an empty setting holds nothing either.
	c := parse()
	c.previousDir = filepath.Join(dir, "absent")
	if none, err := readContent(c); err != nil || len(none.earlierLoaders)+len(none.earlierInstallers)+len(none.earlierBurnIns) != 0 {
		t.Fatalf("an absent default directory: %+v, %v", none, err)
	}
	if off, err := readContent(parse("-previous-dir=")); err != nil || len(off.earlierLoaders)+len(off.earlierInstallers)+len(off.earlierBurnIns) != 0 {
		t.Fatalf("an empty directory setting: %+v, %v", off, err)
	}
	if empty, err := readContent(parse("-previous-dir=" + t.TempDir())); err != nil || len(empty.earlierLoaders)+len(empty.earlierInstallers) != 0 {
		t.Fatalf("a directory that holds no generation: %+v, %v", empty, err)
	}

	oldLoaderHex, oldInstallerHex, oldBurnInHex := hexSum("loader old"), strings.TrimPrefix(oldInstaller, "sha256:"), strings.TrimPrefix(oldBurnIn, "sha256:")
	for name, scenario := range map[string]struct {
		change func(previous string)
		want   string
	}{
		"a changed loader":                    {func(p string) { write(filepath.Join(p, "loader", oldLoaderHex, "ipxe.efi"), "loader other") }, "the loader " + oldLoaderHex + " does not have the digest it is named by"},
		"a loader directory without its file": {func(p string) { os.Remove(filepath.Join(p, "loader", oldLoaderHex, "ipxe.efi")) }, "the loader " + oldLoaderHex + " is not a file"},
		"a changed kernel":                    {func(p string) { write(filepath.Join(p, "installer", oldInstallerHex, "vmlinuz"), "kernel other") }, "installer/" + oldInstallerHex + ": httpsboot: the installer vmlinuz does not match SHA256SUMS"},
		"a changed burn-in initrd":            {func(p string) { write(filepath.Join(p, "burnin", oldBurnInHex, "burnin.cpio.gz"), "initrd other") }, "burnin/" + oldBurnInHex + ": httpsboot: the burn-in image burnin.cpio.gz does not match SHA256SUMS"},
		"an installer under another digest's name": {func(p string) {
			os.Rename(filepath.Join(p, "installer", oldInstallerHex), filepath.Join(p, "installer", strings.Repeat("0", 64)))
		}, "the installer SHA256SUMS does not have the pinned digest"},
		"a burn-in image among the installers": {func(p string) {
			os.Rename(filepath.Join(p, "burnin", oldBurnInHex), filepath.Join(p, "installer", oldBurnInHex))
		}, "must list exactly"},
		"a directory that is no digest": {func(p string) { os.Mkdir(filepath.Join(p, "installer", "latest"), 0o700) }, "installer/latest is not a directory named by a SHA-256"},
		"a file among the loaders":      {func(p string) { write(filepath.Join(p, "loader", strings.Repeat("a", 64)), "loader") }, "is not a directory named by a SHA-256"},
	} {
		previous, _, _ := carried(strings.ReplaceAll(name, " ", "-"))
		scenario.change(previous)
		if _, err := readContent(parse("-previous-dir=" + previous)); err == nil || !strings.Contains(err.Error(), scenario.want) || !strings.Contains(err.Error(), "-previous-dir names "+previous) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := readContent(parse("-previous-dir=" + filepath.Join(dir, "absent"))); err == nil || !strings.Contains(err.Error(), "-previous-dir names") {
		t.Errorf("a named directory that is absent was taken as none: %v", err)
	}
	if _, err := readContent(parse("-previous-dir=previous")); err == nil || !strings.Contains(err.Error(), `-previous-dir must be an absolute directory, not "previous"`) {
		t.Errorf("a relative directory: %v", err)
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
	set := map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.200", "FLEET_BOOT_MAX_WINDOWS": "1", "FLEET_BOOT_INSTALLER_DIR": "/srv/installer", "FLEET_BOOT_BURNIN_DIR": "/srv/burnin", "FLEET_BOOT_PREVIOUS_DIR": "/srv/previous",
		"FLEET_BOOT_LOADER_DIGEST": digest("1"), "FLEET_BOOT_INSTALLER_DIGEST": digest("2"), "FLEET_BOOT_BURNIN_DIGEST": digest("3"),
		"FLEET_BOOT_WINDOWS_NAMESPACE": "boot-windows", "FLEET_BOOT_IMAGE_BUCKETS": "fleet-images,other.images", "FLEET_BOOT_FRESH_READS_PER_SECOND": "30", "FLEET_BOOT_FRESH_READS_BURST": "40", "FLEET_BOOT_PROBE_READS_PER_SECOND": "5", "FLEET_BOOT_PROBE_READS_BURST": "6",
		"FLEET_BOOT_WORKER_READS_PER_SECOND": "50", "FLEET_BOOT_WORKER_READS_BURST": "60", "FLEET_BOOT_API_TIMEOUT": "4s", "FLEET_BOOT_LOAD_TIMEOUT": "5m", "FLEET_BOOT_SHUTDOWN_DELAY": "90s", "FLEET_BOOT_SHUTDOWN_TIMEOUT": "3m"}
	if len(set) != len(envSettings) {
		t.Fatalf("this test sets %d variables and the endpoint reads %d", len(set), len(envSettings))
	}
	c, err := parseFlags(nil, env(set))
	if err != nil {
		t.Fatal(err)
	}
	if c.address != "192.0.2.200" || c.maxWindows != 1 || c.installerDir != "/srv/installer" || c.burnInDir != "/srv/burnin" || c.previousDir != "/srv/previous" || c.digest != digest("1") || c.installerDigest != digest("2") || c.burnInDigest != digest("3") ||
		c.windowsNamespace != "boot-windows" || c.imageBuckets != "fleet-images,other.images" || c.freshPerSecond != 30 || c.freshBurst != 40 || c.probePerSecond != 5 || c.probeBurst != 6 ||
		c.workerPerSecond != 50 || c.workerBurst != 60 || c.apiTimeout != 4*time.Second || c.storeOptions().MaxLoadTimeout != 5*time.Minute || c.shutdownDelay != 90*time.Second || c.shutdownTimeout != 3*time.Minute {
		t.Errorf("the environment set %+v", c)
	}
	if !c.installerDirSet || !c.burnInDirSet || !c.previousDirSet {
		t.Error("a directory named by a variable may be absent")
	}
	c, err = parseFlags([]string{"-boot-address=192.0.2.9", "-max-windows=8", "-installer-dir=/flag/installer", "-burnin-dir=", "-previous-dir=/flag/previous", "-loader-digest=" + digest("a"), "-installer-digest=" + digest("b"), "-burnin-digest=",
		"-windows-namespace=flag-windows", "-image-buckets=", "-fresh-reads-per-second=7", "-fresh-reads-burst=8", "-probe-reads-per-second=1", "-probe-reads-burst=2",
		"-worker-reads-per-second=3", "-worker-reads-burst=4", "-api-timeout=2s", "-load-timeout=20m", "-shutdown-delay=10s", "-shutdown-timeout=20s"}, env(set))
	if err != nil {
		t.Fatal(err)
	}
	if c.windowsNamespace != "flag-windows" || c.imageBuckets != "" || c.freshPerSecond != 7 || c.freshBurst != 8 || c.probePerSecond != 1 || c.probeBurst != 2 ||
		c.workerPerSecond != 3 || c.workerBurst != 4 || c.apiTimeout != 2*time.Second || c.loadTimeout != 20*time.Minute || c.shutdownDelay != 10*time.Second || c.shutdownTimeout != 20*time.Second {
		t.Errorf("a flag did not win over its variable: %+v", c)
	}
	if c.address != "192.0.2.9" || c.maxWindows != 8 || c.installerDir != "/flag/installer" || c.burnInDir != "" || c.previousDir != "/flag/previous" || c.digest != digest("a") || c.installerDigest != digest("b") || c.burnInDigest != "" || len(c.fromEnv) != 0 {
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
	if unset.maxWindows != httpsboot.DefaultMaxWindows || unset.installerDir != "/boot/installer" || unset.burnInDir != "/boot/burnin" || unset.previousDir != "/boot/previous" || unset.installerDirSet || unset.burnInDirSet || unset.previousDirSet || unset.digest != "" ||
		unset.windowsNamespace != "fleet-boot-windows" || unset.imageBuckets != "" || unset.freshPerSecond != 10 || unset.freshBurst != 20 || unset.probePerSecond != 2 || unset.probeBurst != 4 ||
		unset.workerPerSecond != 10 || unset.workerBurst != 20 || unset.apiTimeout != 3*time.Second || unset.loadTimeout != 2*time.Minute {
		t.Errorf("the defaults moved: %+v", unset)
	}
	for key, value := range map[string]string{"FLEET_BOOT_MAX_WINDOWS": "many", "FLEET_BOOT_LOADER_DIGEST": "sha256:short", "FLEET_BOOT_INSTALLER_DIGEST": "md5:" + strings.Repeat("0", 64), "FLEET_BOOT_BURNIN_DIGEST": strings.Repeat("0", 64),
		"FLEET_BOOT_WINDOWS_NAMESPACE": "Boot_Windows", "FLEET_BOOT_IMAGE_BUCKETS": "fleet-images,Fleet_Images", "FLEET_BOOT_FRESH_READS_PER_SECOND": "0", "FLEET_BOOT_FRESH_READS_BURST": "many", "FLEET_BOOT_PROBE_READS_PER_SECOND": "-1", "FLEET_BOOT_PROBE_READS_BURST": "1001",
		"FLEET_BOOT_WORKER_READS_PER_SECOND": "0", "FLEET_BOOT_WORKER_READS_BURST": "1001", "FLEET_BOOT_API_TIMEOUT": "0", "FLEET_BOOT_LOAD_TIMEOUT": "9s", "FLEET_BOOT_SHUTDOWN_DELAY": "soon", "FLEET_BOOT_SHUTDOWN_TIMEOUT": "21m"} {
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
		"another loader":                   {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.200", "FLEET_BOOT_LOADER_DIGEST": digest("0")}, "the loader does not have the digest FLEET_BOOT_LOADER_DIGEST asserts"},
		"a named directory that is absent": {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.200", "FLEET_BOOT_INSTALLER_DIR": filepath.Join(dir, "absent")}, "FLEET_BOOT_INSTALLER_DIR names " + filepath.Join(dir, "absent") + ": httpsboot: the installer SHA256SUMS is unreadable"},
		"a relative installer directory":   {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.200", "FLEET_BOOT_INSTALLER_DIR": "boot/installer"}, `FLEET_BOOT_INSTALLER_DIR must be an absolute directory, not "boot/installer"`},
		"a relative burn-in directory":     {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.200", "FLEET_BOOT_INSTALLER_DIR": "", "FLEET_BOOT_BURNIN_DIR": "burnin"}, `FLEET_BOOT_BURNIN_DIR must be an absolute directory, not "burnin"`},
		"buckets without an installer":     {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.200", "FLEET_BOOT_INSTALLER_DIR": "", "FLEET_BOOT_BURNIN_DIR": "", "FLEET_BOOT_IMAGE_BUCKETS": "fleet-images"}, "FLEET_BOOT_IMAGE_BUCKETS needs an installer"},
		"a bucket named twice":             {map[string]string{"FLEET_BOOT_ADDRESS": "192.0.2.200", "FLEET_BOOT_IMAGE_BUCKETS": "fleet-images,fleet-images"}, "FLEET_BOOT_IMAGE_BUCKETS must be distinct"},
	} {
		for _, setting := range envSettings {
			t.Setenv(setting.env, scenario.env[setting.env])
		}
		var out bytes.Buffer
		if err := run([]string{"-loader=" + loader}, newEncoder(&out)); err == nil || !strings.Contains(err.Error(), scenario.want) {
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
	want := map[string]string{"FLEET_BOOT_MAX_WINDOWS": strconv.Itoa(defaults.maxWindows), "FLEET_BOOT_INSTALLER_DIR": defaults.installerDir, "FLEET_BOOT_BURNIN_DIR": defaults.burnInDir, "FLEET_BOOT_PREVIOUS_DIR": defaults.previousDir,
		"FLEET_BOOT_LOADER_DIGEST": "", "FLEET_BOOT_INSTALLER_DIGEST": "", "FLEET_BOOT_BURNIN_DIGEST": "",
		"FLEET_BOOT_WINDOWS_NAMESPACE": defaults.windowsNamespace, "FLEET_BOOT_IMAGE_BUCKETS": defaults.imageBuckets, "FLEET_BOOT_FRESH_READS_PER_SECOND": strconv.Itoa(defaults.freshPerSecond), "FLEET_BOOT_FRESH_READS_BURST": strconv.Itoa(defaults.freshBurst),
		"FLEET_BOOT_PROBE_READS_PER_SECOND": strconv.Itoa(defaults.probePerSecond), "FLEET_BOOT_PROBE_READS_BURST": strconv.Itoa(defaults.probeBurst),
		"FLEET_BOOT_WORKER_READS_PER_SECOND": strconv.Itoa(defaults.workerPerSecond), "FLEET_BOOT_WORKER_READS_BURST": strconv.Itoa(defaults.workerBurst),
		"FLEET_BOOT_API_TIMEOUT": defaults.apiTimeout.String(), "FLEET_BOOT_LOAD_TIMEOUT": defaults.loadTimeout.String(), "FLEET_BOOT_SHUTDOWN_DELAY": defaults.shutdownDelay.String(), "FLEET_BOOT_SHUTDOWN_TIMEOUT": defaults.shutdownTimeout.String()}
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

// The readiness probe passes only for an endpoint whose certificate is
// healthy, whose windows are loaded and which was not told to stop. The
// liveness probe passes for all of them while the endpoint keeps writing.
func TestTheProbesTellNotReadyFromNotAlive(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state")
	now := time.Now()
	healthy := httpsboot.Health{Ready: true}
	for name, scenario := range map[string]struct {
		record      healthRecord
		ready, live bool
	}{
		"serving":                        {healthRecord{Health: healthy, WindowsLoaded: true, At: now}, true, true},
		"windows not loaded":             {healthRecord{Health: healthy, At: now}, false, true},
		"told to stop":                   {healthRecord{Health: healthy, WindowsLoaded: true, Stopping: true, At: now}, false, true},
		"a refused rotation":             {healthRecord{Health: httpsboot.Health{Reason: "refused"}, WindowsLoaded: true, At: now}, false, true},
		"an endpoint that stopped":       {healthRecord{Health: healthy, WindowsLoaded: true, At: now.Add(-time.Minute)}, false, false},
		"a record written in the future": {healthRecord{Health: healthy, WindowsLoaded: true, At: now.Add(2 * time.Minute)}, false, false},
	} {
		if err := writeHealth(file, scenario.record); err != nil {
			t.Fatal(err)
		}
		if err := probe([]string{"-health-file", file}, now); (err == nil) != scenario.ready {
			t.Errorf("%s: the readiness probe answered %v", name, err)
		}
		if err := probe([]string{"-live", "-health-file", file}, now); (err == nil) != scenario.live {
			t.Errorf("%s: the liveness probe answered %v", name, err)
		}
	}
	for _, args := range [][]string{{"-health-file", filepath.Join(t.TempDir(), "absent")}, {"-live", "-health-file", filepath.Join(t.TempDir(), "absent")}} {
		if err := probe(args, now); err == nil {
			t.Errorf("%v passed with no health recorded", args)
		}
	}
}

// The health file follows the endpoint: not ready until the windows are
// loaded, and not ready again once it was told to stop.
func TestTheHealthFileFollowsTheEndpoint(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state")
	state := &health{file: file}
	ready := func() error { return probe([]string{"-health-file", file}, time.Now()) }
	if _, err := state.certificate(httpsboot.Health{Ready: true}); err != nil {
		t.Fatal(err)
	}
	if err := ready(); err == nil || !strings.Contains(err.Error(), "the windows are not loaded") {
		t.Fatalf("ready before the windows were loaded: %v", err)
	}
	if err := state.loaded(); err != nil {
		t.Fatal(err)
	}
	if err := ready(); err != nil {
		t.Fatalf("not ready with the windows loaded: %v", err)
	}
	// A later tick of the certificate watch keeps what the store reported.
	if _, err := state.certificate(httpsboot.Health{Ready: true}); err != nil {
		t.Fatal(err)
	}
	if err := ready(); err != nil {
		t.Fatalf("a certificate check forgot the windows: %v", err)
	}
	seen := make(chan map[string]string, 4)
	done := make(chan error, 1)
	go func() {
		done <- stopping(state, time.Hour, time.Minute, make(chan error), func(e map[string]string) { seen <- e })
	}()
	if e := <-seen; e["event"] != "stopping" {
		t.Fatalf("the first event of a stop: %v", e)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := ready(); err != nil && strings.Contains(err.Error(), "stopping") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a stopping endpoint stayed ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := probe([]string{"-live", "-health-file", file}, time.Now()); err != nil {
		t.Fatalf("a stopping endpoint is not live: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the endpoint closed its listeners before its delay: %v", err)
	default:
	}
	// A failure during the delay ends it.
	failed := errors.New("the served certificate no longer verifies")
	errs := make(chan error, 1)
	errs <- failed
	if err := stopping(state, time.Hour, time.Minute, errs, func(map[string]string) {}); !errors.Is(err, failed) {
		t.Fatalf("a failure while stopping: %v", err)
	}
	if err := stopping(state, 0, time.Minute, make(chan error), func(map[string]string) {}); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownSettings(t *testing.T) {
	none := func(string) string { return "" }
	c, err := parseFlags(nil, none)
	// A stopping endpoint serves for longer than a load balancer that sends to
	// Pods directly keeps sending to it, about a minute, and then gives a
	// kernel or initrd download two minutes to finish.
	if err != nil || c.shutdownDelay != 75*time.Second || c.shutdownTimeout != 120*time.Second {
		t.Fatalf("the shutdown defaults moved: %v and %v, %v", c.shutdownDelay, c.shutdownTimeout, err)
	}
	for _, args := range [][]string{{"-shutdown-delay=-1s"}, {"-shutdown-delay=11m"}, {"-shutdown-timeout=0"}, {"-shutdown-timeout=21m"}, {"-api-timeout=0"}, {"-api-timeout=31s"}, {"-load-timeout=9s"}, {"-load-timeout=31m"}, {"-drain-timeout=5m"}, {"-drain-settle=0"}} {
		if _, err := parseFlags(args, none); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	// The bundle gives a stopping endpoint its delay and its shutdown before
	// the kubelet kills it, runs two, and replaces them one at a time.
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "boot-https", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var deployment struct {
		Spec struct {
			Replicas int `json:"replicas"`
			Strategy struct {
				Type          string `json:"type"`
				RollingUpdate struct {
					MaxUnavailable int `json:"maxUnavailable"`
					MaxSurge       int `json:"maxSurge"`
				} `json:"rollingUpdate"`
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
	if grace < c.shutdownDelay+c.shutdownTimeout+15*time.Second {
		t.Errorf("the bundle's grace period %v does not cover the %v delay, the %v shutdown and a margin", grace, c.shutdownDelay, c.shutdownTimeout)
	}
	strategy := deployment.Spec.Strategy
	if deployment.Spec.Replicas < 2 || strategy.Type != "RollingUpdate" || strategy.RollingUpdate.MaxUnavailable != 0 || strategy.RollingUpdate.MaxSurge < 1 {
		t.Errorf("a rollout of the bundle may leave no endpoint serving: %+v", deployment.Spec)
	}
}
