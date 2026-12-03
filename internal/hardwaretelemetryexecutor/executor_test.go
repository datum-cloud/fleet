package hardwaretelemetryexecutor

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.datum.net/fleet/internal/hardwaretelemetryadmission"
)

const testUUID = "11111111-1111-1111-1111-111111111111"

func rpcFixture(t *testing.T, enrollments ...hardwaretelemetryadmission.Enrollment) (*Client, *hardwaretelemetryadmission.Store) {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := hardwaretelemetryadmission.Initialize(directory, "test", enrollments); err != nil {
		t.Fatal(err)
	}
	store, err := hardwaretelemetryadmission.Open(directory, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	identity, _ := url.Parse("spiffe://fleet.invalid/manager")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, URIs: []*url.URL{identity}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	certificate, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certificatePEM)
	server := httptest.NewUnstartedServer(Handler(store, identity.String()))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	write := func(name string, body []byte) string {
		filename := filepath.Join(directory, name)
		if err := os.WriteFile(filename, body, 0600); err != nil {
			t.Fatal(err)
		}
		return filename
	}
	client, err := NewClient(Config{Endpoint: server.URL, CAFile: write("ca.pem", certificatePEM), CertificateFile: write("cert.pem", certificatePEM), KeyFile: write("key.pem", keyPEM)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.client.CloseIdleConnections)
	return client, store
}

func TestRemoteReadAndSharedDenial(t *testing.T) {
	var calls atomic.Int32
	bmc := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.Method != http.MethodGet {
			t.Error("non-GET BMC request")
		}
		username, password, ok := request.BasicAuth()
		if !ok || username != "reader" || password != "synthetic" {
			t.Error("missing authentication")
		}
		writer.WriteHeader(http.StatusForbidden)
	}))
	defer bmc.Close()
	digest := sha256.Sum256(bmc.Certificate().RawSubjectPublicKeyInfo)
	pin := hex.EncodeToString(digest[:])
	binding := hardwaretelemetryadmission.Binding{ScopeID: testUUID, PhysicalUUID: testUUID, BMCOrigin: bmc.URL, SPKISHA256: pin}
	client, store := rpcFixture(t, hardwaretelemetryadmission.Enrollment{Binding: binding, State: hardwaretelemetryadmission.Allowed})
	request, _ := http.NewRequest(http.MethodGet, bmc.URL+"/redfish/v1/", nil)
	request.SetBasicAuth("reader", "synthetic")
	response, err := client.Execute(testUUID, pin, request)
	if err != nil || response.StatusCode != http.StatusForbidden {
		t.Fatal("denial classification lost", err)
	}
	response.Body.Close()
	if _, err := client.Execute(testUUID, pin, request); err == nil || calls.Load() != 1 {
		t.Fatal("denial retried")
	}
	if _, err := store.Do(binding, pin, bmc.Client(), request); err == nil || calls.Load() != 1 {
		t.Fatal("scrape bypassed discovery denial")
	}
}

func TestRemoteSuccessAndDeniedIdentity(t *testing.T) {
	var calls atomic.Int32
	bmc := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writer.Write([]byte(`{"ok":true}`))
	}))
	defer bmc.Close()
	digest := sha256.Sum256(bmc.Certificate().RawSubjectPublicKeyInfo)
	binding := hardwaretelemetryadmission.Binding{ScopeID: testUUID, PhysicalUUID: testUUID, BMCOrigin: bmc.URL, SPKISHA256: hex.EncodeToString(digest[:])}
	client, store := rpcFixture(t, hardwaretelemetryadmission.Enrollment{Binding: binding, State: hardwaretelemetryadmission.Allowed})
	request, _ := http.NewRequest(http.MethodGet, bmc.URL+"/redfish/v1/", nil)
	request.SetBasicAuth("reader", "synthetic")
	response, err := client.Execute(testUUID, hex.EncodeToString(digest[:]), request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatal("remote read failed", err)
	}
	response.Body.Close()
	if _, err := client.Execute("22222222-2222-2222-2222-222222222222", hex.EncodeToString(digest[:]), request); err == nil || calls.Load() != 1 {
		t.Fatal("unenrolled physical identity allowed")
	}
	for _, identity := range []string{"", "spiffe://fleet.invalid/other"} {
		rpc := httptest.NewRequest(http.MethodPost, "/execute", bytes.NewBufferString(`{}`))
		if identity != "" {
			uri, _ := url.Parse(identity)
			leaf := &x509.Certificate{URIs: []*url.URL{uri}}
			rpc.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		}
		writer := httptest.NewRecorder()
		Handler(store, "spiffe://fleet.invalid/manager").ServeHTTP(writer, rpc)
		if writer.Code != http.StatusForbidden || calls.Load() != 1 {
			t.Fatal("unauthorized caller reached executor")
		}
	}
}

func TestAllowedUUIDCannotReachAnotherBMC(t *testing.T) {
	var allowedCalls, deniedCalls atomic.Int32
	allowed := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		allowedCalls.Add(1)
		writer.Write([]byte(`{"ok":true}`))
	}))
	defer allowed.Close()
	denied := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		deniedCalls.Add(1)
		writer.WriteHeader(http.StatusForbidden)
	}))
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certificate := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, public, private)
	if err != nil {
		t.Fatal(err)
	}
	denied.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}, MinVersion: tls.VersionTLS12}
	denied.StartTLS()
	defer denied.Close()
	digest := sha256.Sum256(allowed.Certificate().RawSubjectPublicKeyInfo)
	pin := hex.EncodeToString(digest[:])
	deniedDigest := sha256.Sum256(denied.Certificate().RawSubjectPublicKeyInfo)
	deniedPin := hex.EncodeToString(deniedDigest[:])
	deniedUUID := "22222222-2222-2222-2222-222222222222"
	client, _ := rpcFixture(t,
		hardwaretelemetryadmission.Enrollment{Binding: hardwaretelemetryadmission.Binding{ScopeID: testUUID, PhysicalUUID: testUUID, BMCOrigin: allowed.URL, SPKISHA256: pin}, State: hardwaretelemetryadmission.Allowed},
		hardwaretelemetryadmission.Enrollment{Binding: hardwaretelemetryadmission.Binding{ScopeID: deniedUUID, PhysicalUUID: deniedUUID, BMCOrigin: denied.URL, SPKISHA256: deniedPin}, State: hardwaretelemetryadmission.Denied},
	)
	for _, candidate := range []struct{ uuid, endpoint, pin string }{
		{testUUID, denied.URL, deniedPin},
		{testUUID, allowed.URL, strings.Repeat("b", 64)},
		{testUUID, allowed.URL, ""},
		{deniedUUID, denied.URL, deniedPin},
	} {
		request, _ := http.NewRequest(http.MethodGet, candidate.endpoint+"/redfish/v1/", nil)
		request.SetBasicAuth("reader", "synthetic")
		if response, err := client.Execute(candidate.uuid, candidate.pin, request); err == nil {
			response.Body.Close()
			t.Fatal("mismatched or blocked binding accepted", candidate)
		}
	}
	if allowedCalls.Load() != 0 || deniedCalls.Load() != 0 {
		t.Fatal("rejected binding caused BMC request")
	}
	request, _ := http.NewRequest(http.MethodGet, allowed.URL+"/redfish/v1/", nil)
	request.SetBasicAuth("reader", "synthetic")
	response, err := client.Execute(testUUID, pin, request)
	if err != nil {
		t.Fatal("rejected binding poisoned healthy device", err)
	}
	response.Body.Close()
	if allowedCalls.Load() != 1 || deniedCalls.Load() != 0 {
		t.Fatal("unexpected BMC request count")
	}
}
