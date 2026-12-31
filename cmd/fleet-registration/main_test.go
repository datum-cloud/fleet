package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/registration"
)

func TestWebhookRequiresTrustedAPIServerClient(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "synthetic-api-server-ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	ca, err := x509.CreateCertificate(rand.Reader, issuer, issuer, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "synthetic-api-server"}, NotBefore: issuer.NotBefore, NotAfter: issuer.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	certificate, err := x509.CreateCertificate(rand.Reader, leaf, issuer, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "client-ca.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca}), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := webhookTLS(path, []string{"synthetic-api-server"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) }))
	server.TLS = config
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	if response, err := server.Client().Get(server.URL); err == nil {
		response.Body.Close()
		t.Fatal("unauthenticated AdmissionReview transport was accepted")
	}
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{certificate}, PrivateKey: privateKey}}
	trusted := &http.Client{Transport: transport}
	response, err := trusted.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal("trusted API-server client failed")
	}
	untrustedTransport := server.Client().Transport.(*http.Transport).Clone()
	untrustedTransport.TLSClientConfig.Certificates = server.TLS.Certificates
	untrusted := &http.Client{Transport: untrustedTransport}
	if response, err := untrusted.Get(server.URL); err == nil {
		response.Body.Close()
		t.Fatal("untrusted client certificate was accepted")
	}
	if _, err := webhookTLS(filepath.Join(t.TempDir(), "absent"), []string{"synthetic-api-server"}); err == nil {
		t.Fatal("missing CA accepted")
	}
	if _, err := webhookTLS(path, nil); err == nil {
		t.Fatal("a webhook with no configured client identity started")
	}
	// A certificate from the same CA with another subject is refused during
	// the handshake.
	other := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "synthetic-other-client"}, NotBefore: issuer.NotBefore, NotAfter: issuer.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	otherCertificate, err := x509.CreateCertificate(rand.Reader, other, issuer, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	otherTransport := server.Client().Transport.(*http.Transport).Clone()
	otherTransport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{otherCertificate}, PrivateKey: privateKey}}
	if response, err := (&http.Client{Transport: otherTransport}).Get(server.URL); err == nil {
		response.Body.Close()
		t.Fatal("a client certificate with an unlisted subject was accepted")
	}
}

func TestUUIDCompleterIsItsOwnIdentity(t *testing.T) {
	for _, name := range []string{"", "uuid-completer"} {
		if err := separateCompleter(name, "manager", []string{"projector"}); err != nil {
			t.Fatalf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"manager", "projector", " uuid-completer"} {
		if err := separateCompleter(name, "manager", []string{"projector"}); err == nil {
			t.Fatalf("%q accepted", name)
		}
	}
}

func TestFlagsReachTheHandler(t *testing.T) {
	parse := func(args ...string) *registration.Handler {
		t.Helper()
		flags := flag.NewFlagSet("fleet-registration", flag.ContinueOnError)
		o := bindFlags(flags)
		if err := flags.Parse(args); err != nil {
			t.Fatal(err)
		}
		return o.handler("milo", []string{"project-a"}, nil, nil, nil)
	}
	if handler := parse(); handler.UUIDCompleter != "" || len(handler.Managers) != 0 || len(handler.Projectors) != 0 {
		t.Fatalf("defaults: %q, %v, %v", handler.UUIDCompleter, handler.Managers, handler.Projectors)
	}
	handler := parse("--uuid-completer=uuid-completer", "--machine-power-writer=manager", "--capacity-projectors=projector, other")
	if handler.UUIDCompleter != "uuid-completer" || !slices.Equal(handler.Managers, []string{"manager"}) || !slices.Equal(handler.Projectors, []string{"projector", "other"}) || !slices.Equal(handler.Projects, []string{"project-a"}) {
		t.Fatalf("handler: %q, %v, %v, %v", handler.UUIDCompleter, handler.Managers, handler.Projectors, handler.Projects)
	}
}

func TestLogFlagsAreBound(t *testing.T) {
	flags := flag.NewFlagSet("fleet-registration", flag.ContinueOnError)
	o := bindFlags(flags)
	if err := flags.Parse([]string{"--zap-log-level=debug", "--zap-encoder=json"}); err != nil {
		t.Fatal(err)
	}
	if o.zap.Level == nil || !o.zap.Level.Enabled(-1) || o.zap.Development {
		t.Fatalf("log options: level %v, development %t", o.zap.Level, o.zap.Development)
	}
}

func TestRunRefusesASharedCompleterIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{apiVersion: "+projectdiscovery.ConfigAPIVersion+", kind: "+projectdiscovery.ConfigKind+", authorityID: milo, discovery: {mode: single, project: project-a, discoveryKubeconfigPath: /absent}}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, o := range []*options{{uuidCompleter: "manager", powerWriter: "manager"}, {uuidCompleter: "projector", projectors: "projector"}} {
		o.configFile, o.providers = path, "project-a"
		if err := run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "an identity of its own") {
			t.Fatalf("run: %v", err)
		}
	}
}

// TestRunRequiresANamedProjector takes the placeholder from the manifest the
// service ships in, so the two cannot drift apart.
func TestRunRequiresANamedProjector(t *testing.T) {
	manifest, err := os.ReadFile("../../config/base/registration/deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(string(manifest), "- --capacity-projectors=")
	if !found {
		t.Fatal("the base manifest sets no --capacity-projectors")
	}
	placeholder, _, _ := strings.Cut(after, "\n")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{apiVersion: "+projectdiscovery.ConfigAPIVersion+", kind: "+projectdiscovery.ConfigKind+", authorityID: milo, discovery: {mode: single, project: project-a, discoveryKubeconfigPath: /absent}}"), 0600); err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"":                          "must name the capacity projector",
		" , ":                       "must name the capacity projector",
		placeholder:                 "still holds the placeholder",
		"projector, " + placeholder: "still holds the placeholder",
		// A named projector gets past the check, to the absent kubeconfig.
		"projector": "/absent",
	} {
		err := run(context.Background(), &options{configFile: path, providers: "project-a", projectors: value})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--capacity-projectors=%q: got %v, want %q", value, err, want)
		}
	}
}
