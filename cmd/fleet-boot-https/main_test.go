package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type pki struct{ dir, root, other, cert, key, wrongCert, wrongKey string }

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
		template := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP(ip)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, _ := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
		keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
		return write(name+".crt", "CERTIFICATE", der), write(name+".key", "PRIVATE KEY", keyDER)
	}
	rootCert, rootKey, root := ca("root")
	_, _, other := ca("other")
	cert, key := leaf(rootCert, rootKey, "192.0.2.152", "leaf")
	wrongCert, wrongKey := leaf(rootCert, rootKey, "192.0.2.153", "wrong")
	return pki{dir: dir, root: root, other: other, cert: cert, key: key, wrongCert: wrongCert, wrongKey: wrongKey}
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
