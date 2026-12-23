package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"

	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/serverstatus"
)

// TestTheStatusAsksForAWipeWhereTheAllocatorDoes wires each mode as main does.
// The capacity status and the allocator must agree on whether a used server
// needs a verified wipe, and the server summaries must get the customers.
func TestTheStatusAsksForAWipeWhereTheAllocatorDoes(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certs := clientCertDir(t, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "synthetic-client-ca"}}, key, "example")
	asked := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		asked++
		_, _ = fmt.Fprintf(w, `{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"example-%[1]d","uid":"example-uid-%[1]d"}}}`, asked)
	}))
	defer server.Close()
	enrollment, token := filepath.Join(t.TempDir(), "enrollment.json"), filepath.Join(t.TempDir(), "token")
	for path, content := range map[string]string{enrollment: "{}", token: "example"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, test := range map[string]struct {
		synthetic, lifecycle, allocates, wipes bool
	}{
		"physical customers": {lifecycle: true, allocates: true, wipes: true},
		"synthetic staging":  {synthetic: true, allocates: true},
		"no customers":       {},
	} {
		flags := &managerFlags{syntheticStaging: test.synthetic, physicalLifecycle: test.lifecycle, syntheticDeviceNamespace: "default", syntheticProviderURL: server.URL,
			syntheticEnrollmentFile: enrollment, syntheticTokenFile: token, syntheticCoordinatorCertDir: certs, syntheticReleaseCertDir: certs, syntheticProjectorCertDir: certs}
		allocator, loop, _, _, err := providerCustody(context.Background(), runtime.NewScheme(), &rest.Config{Host: server.URL}, flags, nil,
			func(context.Context) (map[string]bool, error) { return map[string]bool{"project-a": true}, nil })
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if wipes := loop.Capacity.(*capacity.Projector).PhysicalHTTPS; wipes != test.wipes || (allocator != nil) != test.allocates || (allocator != nil && allocator.PhysicalHTTPS != wipes) {
			t.Errorf("%s: the status asks for a wipe %v, allocator %+v", name, wipes, allocator)
		}
		if loop.ServerStatus.(*serverstatus.Projector).BurnInDigest == nil {
			t.Errorf("%s: the summaries do not ask the sites for their burn-in image", name)
		}
		served := loop.ServerStatus.(*serverstatus.Projector).Customers
		if served == nil {
			t.Errorf("%s: the summaries do not get the customers", name)
		} else if found, err := served(context.Background()); err != nil || !found["project-a"] {
			t.Errorf("%s: customers = %v, %v", name, found, err)
		}
	}
}
