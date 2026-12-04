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
		args := map[string]string{"-loader": loader, "-loader-digest": digest, "-root": p.root, "-boot-address": "192.0.2.152", "-allow": "192.0.2.21",
			"-tls-cert": p.cert, "-tls-key": p.key, "-listen": "127.0.0.1:0", "-evidence-listen": "127.0.0.1:0", "-evidence-token-file": token}
		for i := 0; i < len(overrides); i += 2 {
			args[overrides[i]] = overrides[i+1]
		}
		var out []string
		for k, v := range args {
			out = append(out, k+"="+v)
		}
		return out
	}
	short := filepath.Join(dir, "short")
	os.WriteFile(short, []byte("short"), 0o600)
	for name, args := range map[string][]string{
		"loader digest":     base("-loader-digest", "sha256:"+strings.Repeat("0", 64)),
		"other root":        base("-root", p.other),
		"wrong address SAN": base("-tls-cert", p.wrongCert, "-tls-key", p.wrongKey),
		"expired leaf":      base("-tls-cert", p.expiredCert, "-tls-key", p.expiredKey),
		"short token":       base("-evidence-token-file", short),
		"no allowlist":      base("-allow", ""),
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
