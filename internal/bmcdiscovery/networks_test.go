package bmcdiscovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/bmctest"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/redfish"
)

func networksConfig(networks ...string) Config {
	return Config{Project: project, DeviceNamespaces: []string{deviceNS}, CredentialNamespace: credNS, Concurrency: 1,
		RequestTimeout: metav1.Duration{Duration: 5 * time.Second}, BMCNetworks: networks}
}

func refusedOutside(t *testing.T, status inventory.DeviceStatus) {
	t.Helper()
	for _, kind := range []string{inventory.ConditionReachable, inventory.ConditionDiscovered} {
		if c := condition(t, status, kind); c.Status != metav1.ConditionFalse || c.Reason != ReasonOutsideNetworks || !strings.Contains(c.Message, "outside the management networks") {
			t.Errorf("%s = %+v", kind, c)
		}
	}
	if c := condition(t, status, inventory.ConditionAuthenticated); c.Reason != ReasonNotAttempted {
		t.Errorf("Authenticated = %+v", c)
	}
	if status.Discovery.LastCredential != nil {
		t.Errorf("a credential was recorded as sent: %+v", status.Discovery.LastCredential)
	}
}

func TestDiscoveryReadsOnlyInsideItsNetworks(t *testing.T) {
	for name, tc := range map[string]struct {
		networks []string
		endpoint string
		contacts bool
	}{
		"unset":            {contacts: true},
		"inside":           {networks: []string{"198.51.100.0/24", "192.0.2.0/24"}, contacts: true},
		"outside":          {networks: []string{"198.51.100.0/24"}},
		"next to the edge": {networks: []string{"192.0.2.0/29"}},
		"IPv4 in IPv6":     {networks: []string{"198.51.100.0/24"}, endpoint: "https://[::ffff:192.0.2.10]:443"},
	} {
		t.Run(name, func(t *testing.T) {
			endpoint := tc.endpoint
			if endpoint == "" {
				endpoint = "https://192.0.2.10:443"
			}
			h := newHarness(t, device("example-device-01", endpoint), secret("example-device-01", pinA))
			var err error
			if h.r.BMC, err = limit(networksConfig(tc.networks...), h.bmc); err != nil {
				t.Fatal(err)
			}
			wait := h.reconcile(t, "example-device-01").RequeueAfter
			status := h.get(t, "example-device-01").Status
			probes, reads := h.bmc.calls()
			if tc.contacts {
				if probes != 1 || reads != 1 || condition(t, status, inventory.ConditionDiscovered).Status != metav1.ConditionTrue {
					t.Fatalf("%d probes, %d credentialed reads, status %+v", probes, reads, status.Conditions)
				}
				return
			}
			if probes != 0 || reads != 0 || wait != h.r.Interval {
				t.Fatalf("%d probes, %d credentialed reads, next attempt in %s", probes, reads, wait)
			}
			refusedOutside(t, status)
		})
	}
}

func TestACredentialedReadIsRefusedOutsideTheNetworks(t *testing.T) {
	bmc := newFakeBMC()
	inside, err := limit(networksConfig("198.51.100.0/24"), bmc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inside.Inventory(context.Background(), "https://192.0.2.10:443", "operator", "synthetic-secret", pinA); !errors.Is(err, redfish.ErrOutsideNetworks) {
		t.Fatalf("err = %v", err)
	}
	if _, reads := bmc.calls(); reads != 0 {
		t.Fatalf("%d credentialed reads", reads)
	}
}

func TestOnceAndCaptureOpenNoConnectionOutsideTheNetworks(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var connections atomic.Int64
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			conn.Close()
		}
	}()
	h := newHarness(t, device("example-device-01", "https://"+listener.Addr().String()), secret("example-device-01", pinA))
	bmc := RedfishBMC{Timeout: 5 * time.Second}

	var out bytes.Buffer
	if err := RunOnce(context.Background(), networksConfig("192.0.2.0/24"), h.c, h.r.Secrets, bmc, &out); err != nil {
		t.Fatal(err)
	}
	var results []OnceResult
	if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 {
		t.Fatalf("results = %s, %v", out.String(), err)
	}
	refusedOutside(t, results[0].Status)
	out.Reset()
	if err := Capture(context.Background(), networksConfig("192.0.2.0/24"), h.c, h.r.Secrets, deviceNS+"/example-device-01", &out); !errors.Is(err, redfish.ErrOutsideNetworks) || out.Len() != 0 {
		t.Fatalf("capture = %q, %v", out.String(), err)
	}
	if n := connections.Load(); n != 0 {
		t.Fatalf("%d connections to an address outside the networks", n)
	}

	if err := RunOnce(context.Background(), networksConfig("127.0.0.0/8"), h.c, h.r.Secrets, bmc, &out); err != nil {
		t.Fatal(err)
	}
	if connections.Load() == 0 {
		t.Fatal("no connection to an address inside the networks")
	}
}

func TestABMCInsideTheNetworksCannotSendDiscoveryElsewhere(t *testing.T) {
	var elsewhere atomic.Int64
	outside := httptest.NewUnstartedServer(http.NotFoundHandler())
	outside.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			elsewhere.Add(1)
		}
	}
	outside.StartTLS()
	defer outside.Close()
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, outside.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	link := bmctest.New(t, bmctest.Fault{})
	link.Serve("/redfish/v1/Systems", `{"Members":[{"@odata.id":"`+outside.URL+`/redfish/v1/Systems/1"}]}`)

	for name, bmc := range map[string]struct{ url, pin string }{
		"redirect":     {redirect.URL, redfish.PublicKeySHA256(redirect.Certificate())},
		"Redfish link": {link.URL, link.Pin},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, device("example-device-01", bmc.url), secret("example-device-01", bmc.pin))
			var out bytes.Buffer
			if err := RunOnce(context.Background(), networksConfig("127.0.0.0/8"), h.c, h.r.Secrets, RedfishBMC{Timeout: 5 * time.Second}, &out); err != nil {
				t.Fatal(err)
			}
			var results []OnceResult
			if err := json.Unmarshal(out.Bytes(), &results); err != nil || len(results) != 1 || results[0].Status.Discovery.TLS == nil {
				t.Fatalf("the BMC was not contacted: %s, %v", out.String(), err)
			}
			if condition(t, results[0].Status, inventory.ConditionDiscovered).Status == metav1.ConditionTrue {
				t.Error("the read was accepted")
			}
			if n := elsewhere.Load(); n != 0 {
				t.Errorf("%d connections to the other address", n)
			}
		})
	}
}

func TestBMCNetworksConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		line  string
		valid bool
		want  int
	}{
		"unset":         {valid: true},
		"two networks":  {line: "bmcNetworks: [192.0.2.0/24, 198.51.100.0/25]", valid: true, want: 2},
		"empty list":    {line: "bmcNetworks: []"},
		"blank entry":   {line: `bmcNetworks: [""]`},
		"every address": {line: "bmcNetworks: [0.0.0.0/0]"},
		"host bits set": {line: "bmcNetworks: [192.0.2.1/24]"},
		"not a network": {line: "bmcNetworks: [bmc.example.com]"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "project: " + project + "\nmiloKubeconfig: /k\ndeviceNamespaces: [default]\ncredentialNamespace: " + credNS + "\n" + tc.line + "\n"
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := LoadConfig(path)
			if (err == nil) != tc.valid || (err != nil && !strings.Contains(err.Error(), "bmcNetworks")) {
				t.Fatalf("LoadConfig = %v", err)
			}
			if networks, _ := c.networks(); tc.valid && len(networks) != tc.want {
				t.Fatalf("networks = %v", networks)
			}
		})
	}
}

func TestTheRunningControllerRefusesAnAddressOutsideItsNetworks(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "components", "inventory", "crds")}, ErrorIfCRDPathMissing: true}
	admin, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme, err := NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(admin, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server, credential := device("example-device-01", "https://192.0.2.10:443"), secret("example-device-01", pinA)
	server.Generation, credential.UID, credential.ResourceVersion = 0, "", ""
	server.Spec.Identity.SystemUUID = "00000000-0000-4000-8000-000000000001"
	for _, o := range []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: credNS}}, credential, server} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	config := networksConfig("198.51.100.0/24")
	config.Default()
	bmc := newFakeBMC()
	mgr, err := NewManager(config, admin, admin, scheme, bmc, func(o *manager.Options) { o.Controller.SkipNameValidation = ptr.To(true) })
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- mgr.Start(ctx) }()
	for deadline := time.Now().Add(30 * time.Second); server.Status.Discovery == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("discovery wrote no status")
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(server), server); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if err := <-exited; err != nil {
		t.Fatal(err)
	}
	refusedOutside(t, server.Status)
	if probes, reads := bmc.calls(); probes != 0 || reads != 0 {
		t.Fatalf("%d probes, %d credentialed reads", probes, reads)
	}
}
