package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHTTPSBootConfig(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "synthetic root"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	root := filepath.Join(t.TempDir(), "root.pem")
	os.WriteFile(root, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	good := map[string]string{
		"FLEET_HTTPS_BOOT_DEVICE":              "server-example-001",
		"FLEET_HTTPS_BOOT_URL":                 "https://192.0.2.200/boot/v1/ipxe.efi",
		"FLEET_HTTPS_BOOT_LOADER_DIGEST":       "sha256:" + strings.Repeat("a", 64),
		"FLEET_HTTPS_BOOT_ROOT_FILE":           root,
		"FLEET_HTTPS_BOOT_SOURCE":              "192.0.2.21",
		"FLEET_HTTPS_BOOT_TRUST":               "Enrolled",
		"FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN":     "https://boot-https-evidence.fleet-boot-https.svc:9443",
		"FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE": "/run/boot-evidence/token",
	}
	env := func(overrides map[string]string) func(string) string {
		return func(key string) string {
			if value, ok := overrides[key]; ok {
				return value
			}
			return good[key]
		}
	}
	boot, err := httpsBootConfig(env(nil))
	if err != nil || boot == nil || boot.BootURL.URL != good["FLEET_HTTPS_BOOT_URL"] || len(boot.RootSHA256) != 64 {
		t.Fatalf("%+v %v", boot, err)
	}
	if boot, err := httpsBootConfig(env(map[string]string{"FLEET_HTTPS_BOOT_URL": ""})); boot != nil || err != nil {
		t.Fatal("configured without a boot URL")
	}
	for key, value := range map[string]string{
		"FLEET_HTTPS_BOOT_URL":             "http://192.0.2.200/boot/v1/ipxe.efi",
		"FLEET_HTTPS_BOOT_LOADER_DIGEST":   "sha256:" + strings.Repeat("A", 64),
		"FLEET_HTTPS_BOOT_ROOT_FILE":       filepath.Join(t.TempDir(), "missing"),
		"FLEET_HTTPS_BOOT_SOURCE":          "2001:db8::1",
		"FLEET_HTTPS_BOOT_TRUST":           "Unknown",
		"FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN": "http://boot-https-evidence:9443",
	} {
		if _, err := httpsBootConfig(env(map[string]string{key: value})); err == nil {
			t.Errorf("accepted %s=%s", key, value)
		}
	}
}
