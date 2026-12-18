package connector_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/bmcsession/gateway"
	"go.datum.net/fleet/internal/bmcsession/proof"
	"go.datum.net/fleet/internal/bmcsession/redfishview"
	"go.datum.net/fleet/internal/bmcsession/relay"
	"go.datum.net/fleet/internal/redfish"
)

const (
	site      = "site-a"
	siteToken = "synthetic-site-a-token-0123456789"
)

// fakeBMC implements redfishview.Connection.
type fakeBMC struct {
	mu     sync.Mutex
	power  redfish.Power
	resets []string
	boots  []string
}

func (f *fakeBMC) Observe(context.Context) (redfish.Power, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.power, nil
}

func (f *fakeBMC) Reset(_ context.Context, kind string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets = append(f.resets, kind)
	if kind == "ForceOff" {
		f.power.State = "Off"
	}
	return nil
}

func (f *fakeBMC) SetBootOnce(_ context.Context, target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boots = append(f.boots, target)
	f.power.OverrideEnabled, f.power.OverrideTarget = "Once", target
	return nil
}

// world is a relay and a site that starts a gateway for each session.
type world struct {
	t         *testing.T
	relayAddr string
	roots     *x509.CertPool
	bmc       *fakeBMC

	mu       sync.Mutex
	sessions map[string]*siteSession
	deleted  []string
}

type siteSession struct {
	route   string
	ready   chan connector.Session
	failed  chan error
	stop    context.CancelFunc
	served  chan error
	handler *redfishview.Handler
}

func relayCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay.test"},
		DNSNames: []string{"relay.test"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	cert, roots := relayCert(t)
	server := &relay.Server{Tokens: relay.StaticTokens{site: siteToken}}
	l, err := tls.Listen("tcp", "127.0.0.1:0", relay.ServerTLS(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil }))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})
	return &world{
		t: t, relayAddr: l.Addr().String(), roots: roots,
		bmc:      &fakeBMC{power: redfish.Power{State: "On", OverrideEnabled: "Disabled", OverrideTarget: "None"}},
		sessions: map[string]*siteSession{},
	}
}

func (w *world) relayURL() string { return "tls://" + w.relayAddr }

// Create plays the session API and the site: it starts a gateway for the
// session, which publishes its connection details once the relay holds
// the route.
func (w *world) Create(_ context.Context, req connector.Request) (string, error) {
	key, err := proof.ParsePublicKey(req.PublicKey)
	if err != nil {
		return "", err
	}
	cert, err := gateway.NewCertificate(req.TTL)
	if err != nil {
		return "", err
	}
	name := "session-" + gateway.NewRouteID()[:8]
	route := gateway.NewRouteID()
	ctx, stop := context.WithCancel(context.Background())
	s := &siteSession{route: route, ready: make(chan connector.Session, 1), failed: make(chan error, 1), stop: stop, served: make(chan error, 1)}
	s.handler = &redfishview.Handler{
		Connection:   w.bmc,
		Profile:      redfishview.Profile(req.Profile),
		Capabilities: redfishview.Capabilities{ResetTypes: []string{"On", "ForceOff", "PowerCycle"}, BootTargets: []string{"Pxe", "Hdd"}},
		SessionID:    name,
	}
	w.mu.Lock()
	w.sessions[name] = s
	w.mu.Unlock()
	listener := &relay.Client{Address: w.relayAddr, TLS: relay.ClientTLS("relay.test", w.roots), Site: site, Token: siteToken}
	go func() {
		err := gateway.Serve(ctx, listener, route, s.handler, gateway.Config{
			Certificate: cert,
			ClientKey:   key,
			Ready: func() {
				s.ready <- connector.Session{Name: name, RelayURLs: []string{w.relayURL()}, RouteID: route, GatewayPin: cert.Pin, ExpiresAt: time.Now().Add(req.TTL)}
			},
		})
		s.failed <- err
		s.served <- err
	}()
	return name, nil
}

func (w *world) WaitReady(ctx context.Context, _, name string) (connector.Session, error) {
	s := w.session(name)
	select {
	case ready := <-s.ready:
		return ready, nil
	case err := <-s.failed:
		return connector.Session{}, err
	case <-ctx.Done():
		return connector.Session{}, ctx.Err()
	}
}

func (w *world) Delete(_ context.Context, _, name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deleted = append(w.deleted, name)
	if s := w.sessions[name]; s != nil {
		s.stop()
	}
	return nil
}

func (w *world) session(name string) *siteSession {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sessions[name]
}

func (w *world) deletedNames() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.deleted...)
}

type running struct {
	local connector.Local
	done  chan error
	stop  context.CancelFunc
	http  *http.Client
}

func start(t *testing.T, w *world, profile string) *running {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	ready := make(chan connector.Local, 1)
	done := make(chan error, 1)
	go func() {
		done <- connector.Run(ctx, connector.Options{
			Sessions:   w,
			Request:    connector.Request{Namespace: "default", Machine: "machine-a", Profile: profile, TTL: 15 * time.Minute},
			RelayRoots: w.roots,
			Ready:      func(l connector.Local) { ready <- l },
		})
	}()
	var local connector.Local
	select {
	case local = <-ready:
	case err := <-done:
		t.Fatalf("connector ended before it was ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("connector was not ready")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(local.CA) {
		t.Fatal("local CA is not PEM")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}, Timeout: 10 * time.Second}
	t.Cleanup(func() { stop(); <-done })
	return &running{local: local, done: done, stop: stop, http: client}
}

func (r *running) do(t *testing.T, method, path, token, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, strings.TrimSuffix(r.local.Endpoint, "/redfish/v1/")+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.http.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	// Read and close the body now, so the local connection goes idle.
	body2, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body2))
	return resp
}

func (r *running) login(t *testing.T) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"UserName": r.local.Username, "Password": r.local.Password})
	resp := r.do(t, "POST", "/redfish/v1/SessionService/Sessions", "", string(body))
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("X-Auth-Token") == "" {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	return resp.Header.Get("X-Auth-Token")
}

func TestEndToEnd(t *testing.T) {
	w := newWorld(t)
	r := start(t, w, "Boot")

	if !strings.HasPrefix(r.local.Endpoint, "https://127.0.0.1:") {
		t.Fatalf("endpoint %q is not loopback", r.local.Endpoint)
	}
	// The service root needs no login; the rest does.
	if resp := r.do(t, "GET", "/redfish/v1/", "", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("service root = %d", resp.StatusCode)
	}
	if resp := r.do(t, "GET", "/redfish/v1/Systems/1", "", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("system without login = %d", resp.StatusCode)
	}
	bad, _ := json.Marshal(map[string]string{"UserName": r.local.Username, "Password": "wrong"})
	if resp := r.do(t, "POST", "/redfish/v1/SessionService/Sessions", "", string(bad)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad login = %d", resp.StatusCode)
	}
	token := r.login(t)

	resp := r.do(t, "GET", "/redfish/v1/Systems/1", token, "")
	var sys struct {
		PowerState string
		Actions    struct {
			Reset struct {
				Types []string `json:"ResetType@Redfish.AllowableValues"`
			} `json:"#ComputerSystem.Reset"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&sys); err != nil || resp.StatusCode != http.StatusOK || sys.PowerState != "On" {
		t.Fatalf("system = %d %+v %v", resp.StatusCode, sys, err)
	}
	if got := sys.Actions.Reset.Types; strings.Join(got, ",") != "On,ForceOff,PowerCycle" {
		t.Fatalf("reset types = %v", got)
	}
	if resp := r.do(t, "POST", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", token, `{"ResetType":"ForceOff"}`); resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("reset = %d %s", resp.StatusCode, b)
	}
	if resp := r.do(t, "PATCH", "/redfish/v1/Systems/1", token, `{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("boot = %d", resp.StatusCode)
	}
	if resp := r.do(t, "GET", "/redfish/v1/Managers", token, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("managers = %d", resp.StatusCode)
	}
	if resp := r.do(t, "POST", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", token, `{"ResetType":"Nmi"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Nmi = %d", resp.StatusCode)
	}
	// Basic authentication works too.
	req, _ := http.NewRequest("GET", strings.TrimSuffix(r.local.Endpoint, "/redfish/v1/")+"/redfish/v1/TaskService/Tasks", nil)
	req.SetBasicAuth(r.local.Username, r.local.Password)
	basic, err := r.http.Do(req)
	if err != nil || basic.StatusCode != http.StatusOK {
		t.Fatalf("basic auth = %v %v", basic, err)
	}
	_ = basic.Body.Close()

	w.bmc.mu.Lock()
	resets, boots := strings.Join(w.bmc.resets, ","), strings.Join(w.bmc.boots, ",")
	w.bmc.mu.Unlock()
	if resets != "ForceOff" || boots != "Pxe" {
		t.Fatalf("BMC saw resets %q boots %q", resets, boots)
	}

	// Concurrent requests share the one stream.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("GET", strings.TrimSuffix(r.local.Endpoint, "/redfish/v1/")+"/redfish/v1/Systems/1", nil)
			req.Header.Set("X-Auth-Token", token)
			resp, err := r.http.Do(req)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Errorf("concurrent read = %v %v", resp, err)
				return
			}
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	// Logging out ends the local token.
	if resp := r.do(t, "DELETE", "/redfish/v1/SessionService/Sessions/nope", token, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete another session = %d", resp.StatusCode)
	}

	// Ending the connector ends the stream and deletes the session.
	r.stop()
	if err := <-r.done; err != nil {
		t.Fatalf("connector = %v", err)
	}
	r.done <- nil
	names := w.deletedNames()
	if len(names) != 1 {
		t.Fatalf("deleted = %v", names)
	}
	select {
	case err := <-w.session(names[0]).served:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("gateway = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not end")
	}
}

func TestSecondConnectorRefused(t *testing.T) {
	w := newWorld(t)
	start(t, w, "Observe")
	// The route is consumed: a second connector cannot reach it, even with
	// the session's connection details.
	var route string
	w.mu.Lock()
	for _, s := range w.sessions {
		route = s.route
	}
	w.mu.Unlock()
	dialer := &relay.Client{Address: w.relayAddr, TLS: relay.ClientTLS("relay.test", w.roots)}
	if _, err := dialer.Dial(context.Background(), route); !errors.Is(err, relay.ErrRouteUnavailable) {
		t.Fatalf("second connector = %v", err)
	}
}

func TestGatewayStopEndsConnector(t *testing.T) {
	w := newWorld(t)
	r := start(t, w, "Power")
	token := r.login(t)
	if resp := r.do(t, "GET", "/redfish/v1/Systems/1", token, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("system = %d", resp.StatusCode)
	}
	w.mu.Lock()
	for _, s := range w.sessions {
		s.stop()
	}
	w.mu.Unlock()
	select {
	case err := <-r.done:
		if !errors.Is(err, connector.ErrStreamClosed) {
			t.Fatalf("connector = %v, want stream closed", err)
		}
		r.done <- err
	case <-time.After(10 * time.Second):
		t.Fatal("connector did not end when the gateway stopped")
	}
	if len(w.deletedNames()) != 1 {
		t.Fatal("session was not deleted")
	}
}

func TestProfileGatedEndToEnd(t *testing.T) {
	w := newWorld(t)
	r := start(t, w, "Observe")
	token := r.login(t)
	if resp := r.do(t, "POST", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", token, `{"ResetType":"On"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Observe reset = %d", resp.StatusCode)
	}
	w.bmc.mu.Lock()
	defer w.bmc.mu.Unlock()
	if len(w.bmc.resets) != 0 {
		t.Fatal("Observe session reset the system")
	}
}

func TestSessionFailureDeletesSession(t *testing.T) {
	w := newWorld(t)
	failing := &failingReady{world: w}
	err := connector.Run(context.Background(), connector.Options{
		Sessions: failing,
		Request:  connector.Request{Namespace: "default", Machine: "machine-a", Profile: "Observe", TTL: time.Minute},
	})
	if err == nil || !strings.Contains(err.Error(), "not admitted") {
		t.Fatalf("Run = %v", err)
	}
	if len(w.deletedNames()) != 1 {
		t.Fatal("a session that never became ready was not deleted")
	}
}

type failingReady struct{ *world }

func (f *failingReady) Create(context.Context, connector.Request) (string, error) {
	return "session-x", nil
}

func (f *failingReady) WaitReady(context.Context, string, string) (connector.Session, error) {
	return connector.Session{}, errors.New("not admitted")
}
