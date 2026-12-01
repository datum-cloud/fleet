package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go.datum.net/fleet/internal/site"
)

func TestRuntimeInstallerDeliveryPolicy(t *testing.T) {
	for _, test := range []struct {
		name, rootfs, origin string
		valid                bool
	}{
		{"disabled", "", "", true},
		{"explicit", "/artifacts/rootfs.tar.gz", "https://installer.example.test:8443", true},
		{"missing origin", "/artifacts/rootfs.tar.gz", "", false},
		{"missing artifact", "", "https://installer.example.test", false},
		{"relative artifact", "rootfs.tar.gz", "https://installer.example.test", false},
		{"unclean artifact", "/artifacts/../rootfs.tar.gz", "https://installer.example.test", false},
		{"plaintext", "/artifacts/rootfs.tar.gz", "http://installer.example.test", false},
		{"credentials", "/artifacts/rootfs.tar.gz", "https://user:password@installer.example.test", false},
		{"path", "/artifacts/rootfs.tar.gz", "https://installer.example.test/path", false},
		{"query", "/artifacts/rootfs.tar.gz", "https://installer.example.test?", false},
		{"fragment", "/artifacts/rootfs.tar.gz", "https://installer.example.test#fragment", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy, _ := runtimePolicyFixture(t)
			policy.InstallerRootFS, policy.InstallerOrigin = test.rootfs, test.origin
			if err := policy.validate(); (err == nil) != test.valid {
				t.Fatalf("valid=%v error=%v", test.valid, err)
			}
		})
	}
}

func TestRuntimeInstallerDeliveryRoutesAreOptInAndAuthenticated(t *testing.T) {
	policy, _ := runtimePolicyFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := site.OpenStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	current := func(context.Context, site.Assignment) error { return nil }
	handler, err := runtimeEnrollmentRoutes(policy, store, nil, current)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "https://installer.example.test/runtime-install/unknown/config", nil)
	request.TLS = &tls.ConnectionState{}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled installer route returned %d", response.Code)
	}
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	policy.VerifierKeyFile = filepath.Join(t.TempDir(), "verifier")
	if err := os.WriteFile(policy.VerifierKeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), 0600); err != nil {
		t.Fatal(err)
	}
	policy.InstallerRootFS, policy.InstallerOrigin = "/artifacts/rootfs.tar.gz", "https://installer.example.test"
	handler, err = runtimeEnrollmentRoutes(policy, store, nil, current)
	if err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated installer route returned %d", response.Code)
	}
}
