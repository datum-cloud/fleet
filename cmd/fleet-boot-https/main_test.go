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
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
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
		"max windows":                           {base("-installer-dir", installer, "-installer-digest", installerDigest, "-max-windows", "0"), "max windows is 1 to"},
		"windows, no installs":                  {base("-max-windows", "2"), "-max-windows needs an installer"},
		"no loader assertion":                   {base("-loader-digest", ""), "the health file is not writable"},
		"installs, no assertion":                {base("-installer-dir", installer), "the health file is not writable"},
		"a named installer that is absent":      {base("-installer-dir", filepath.Join(dir, "missing")), "SHA256SUMS is unreadable"},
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
		c, err := parseFlags(append([]string{"-loader=" + loader}, args...))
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
