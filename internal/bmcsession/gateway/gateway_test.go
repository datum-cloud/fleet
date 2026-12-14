package gateway

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bmcsession/proof"
	"go.datum.net/fleet/internal/bmcsession/relay"
)

// pipeRelay is an in-memory relay: Dial hands one end of a pipe to the
// route's Accept.
type pipeRelay struct {
	conns  chan net.Conn
	routes atomic.Int32
}

func newPipeRelay() *pipeRelay { return &pipeRelay{conns: make(chan net.Conn, 1)} }

func (p *pipeRelay) Listen(context.Context, string) (relay.Route, error) {
	p.routes.Add(1)
	return &pipeRoute{p: p}, nil
}

func (p *pipeRelay) Dial() net.Conn {
	a, b := net.Pipe()
	p.conns <- b
	return a
}

type pipeRoute struct{ p *pipeRelay }

func (r *pipeRoute) Accept(ctx context.Context) (net.Conn, error) {
	select {
	case c := <-r.p.conns:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *pipeRoute) Close() error { return nil }

type session struct {
	pub   ed25519.PublicKey
	priv  ed25519.PrivateKey
	cert  *Certificate
	route string
}

func newSession(t *testing.T) session {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := NewCertificate(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return session{pub: pub, priv: priv, cert: cert, route: NewRouteID()}
}

// client speaks HTTP/1.1 over one pinned TLS stream and signs each request.
type client struct {
	t    *testing.T
	conn *tls.Conn
	r    *bufio.Reader
	s    session
}

func dialGateway(t *testing.T, relay *pipeRelay, s session) *client {
	t.Helper()
	cfg, err := ClientTLS(s.cert.Pin)
	if err != nil {
		t.Fatal(err)
	}
	conn := tls.Client(relay.Dial(), cfg)
	if err := conn.Handshake(); err != nil {
		t.Fatal(err)
	}
	return &client{t: t, conn: conn, r: bufio.NewReader(conn), s: s}
}

func (c *client) send(method, target, body string, sign func(*http.Request)) *http.Response {
	c.t.Helper()
	req, _ := http.NewRequest(method, "https://"+ServerName+target, strings.NewReader(body))
	if sign != nil {
		sign(req)
	}
	if err := req.Write(c.conn); err != nil {
		c.t.Fatal(err)
	}
	resp, err := http.ReadResponse(c.r, req)
	if err != nil {
		c.t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func (s session) signer(method, target, body string) func(*http.Request) {
	p, _ := proof.Sign(s.priv, proof.Request{Method: method, Target: target, Body: []byte(body), Route: s.route, Audience: s.cert.Pin}, time.Now())
	return func(r *http.Request) { setProof(r, p) }
}

func setProof(r *http.Request, p proof.Proof) {
	r.Header.Set(proof.HeaderTimestamp, p.Timestamp)
	r.Header.Set(proof.HeaderNonce, p.Nonce)
	r.Header.Set(proof.HeaderSignature, p.Signature)
}

func echo() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Seen", r.Method+" "+r.URL.Path+" "+string(body))
		w.WriteHeader(http.StatusOK)
	})
}

func serve(t *testing.T, ctx context.Context, r *pipeRelay, s session, h http.Handler, cfg Config) chan error {
	t.Helper()
	cfg.Certificate, cfg.ClientKey = s.cert, s.pub
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, r, s.route, h, cfg) }()
	return done
}

func TestCertificatePin(t *testing.T) {
	c, err := NewCertificate(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pin != Pin(c.TLS.Certificate[0]) || len(c.Pin) != 64 {
		t.Fatalf("pin = %q", c.Pin)
	}
	other, _ := NewCertificate(time.Hour)
	if other.Pin == c.Pin {
		t.Fatal("two sessions share a certificate")
	}
	if _, err := ClientTLS("not-hex"); err == nil {
		t.Fatal("malformed pin accepted")
	}
}

func TestNewRouteIDIsValidAndRandom(t *testing.T) {
	a, b := NewRouteID(), NewRouteID()
	if !relay.ValidRoute(a) || a == b {
		t.Fatalf("route IDs %q %q", a, b)
	}
}

func TestServeSignedRequests(t *testing.T) {
	r, s := newPipeRelay(), newSession(t)
	var ready, connected atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := serve(t, ctx, r, s, echo(), Config{Ready: func() { ready.Store(true) }, Connected: func() { connected.Store(true) }})
	c := dialGateway(t, r, s)
	body := `{"ResetType":"On"}`
	resp := c.send("POST", "/redfish/v1/x", body, s.signer("POST", "/redfish/v1/x", body))
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Seen") != "POST /redfish/v1/x "+body {
		t.Fatalf("signed request = %d %q", resp.StatusCode, resp.Header.Get("X-Seen"))
	}
	// The one stream carries many requests.
	for range 3 {
		if resp := c.send("GET", "/redfish/v1/", "", s.signer("GET", "/redfish/v1/", "")); resp.StatusCode != http.StatusOK {
			t.Fatalf("second request = %d", resp.StatusCode)
		}
	}
	if !ready.Load() || !connected.Load() {
		t.Fatal("Ready or Connected was not called")
	}
	_ = c.conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve after the client left = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the client left")
	}
}

func TestProofTamperingAndReplay(t *testing.T) {
	r, s := newPipeRelay(), newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serve(t, ctx, r, s, echo(), Config{})
	c := dialGateway(t, r, s)
	body := `{"ResetType":"ForceOff"}`
	target := "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset"
	cases := []struct {
		name                 string
		method, target, body string
	}{
		{"method", "PATCH", target, body},
		{"path", "POST", "/redfish/v1/Systems/2/Actions/ComputerSystem.Reset", body},
		{"body", "POST", target, `{"ResetType":"PowerCycle"}`},
	}
	for _, tc := range cases {
		sign := s.signer("POST", target, body)
		if resp := c.send(tc.method, tc.target, tc.body, sign); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s tampered = %d", tc.name, resp.StatusCode)
		}
	}
	if resp := c.send("POST", target, body, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unsigned = %d", resp.StatusCode)
	}
	// Another route's or audience's proof.
	other := s
	other.route = NewRouteID()
	if resp := c.send("POST", target, body, other.signer("POST", target, body)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("other route = %d", resp.StatusCode)
	}
	p, _ := proof.Sign(s.priv, proof.Request{Method: "POST", Target: target, Body: []byte(body), Route: s.route, Audience: "another-gateway"}, time.Now())
	if resp := c.send("POST", target, body, func(r *http.Request) { setProof(r, p) }); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("other audience = %d", resp.StatusCode)
	}
	// Another key.
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	p, _ = proof.Sign(otherKey, proof.Request{Method: "POST", Target: target, Body: []byte(body), Route: s.route, Audience: s.cert.Pin}, time.Now())
	if resp := c.send("POST", target, body, func(r *http.Request) { setProof(r, p) }); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("other key = %d", resp.StatusCode)
	}
	// Replay.
	sign := s.signer("POST", target, body)
	if resp := c.send("POST", target, body, sign); resp.StatusCode != http.StatusOK {
		t.Fatalf("genuine = %d", resp.StatusCode)
	}
	if resp := c.send("POST", target, body, sign); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replay = %d", resp.StatusCode)
	}
}

func TestRequireProofBodyLimit(t *testing.T) {
	s := newSession(t)
	h := RequireProof(s.pub, s.route, s.cert.Pin, nil, echo())
	body := strings.Repeat("x", MaxBody+1)
	req := httptest.NewRequest("POST", "/redfish/v1/x", strings.NewReader(body))
	s.signer("POST", "/redfish/v1/x", body)(req)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d", w.Code)
	}
}

func TestWrongPinRefusedByClient(t *testing.T) {
	r, s := newPipeRelay(), newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serve(t, ctx, r, s, echo(), Config{})
	impostor, _ := NewCertificate(time.Hour)
	cfg, _ := ClientTLS(impostor.Pin)
	conn := tls.Client(r.Dial(), cfg)
	defer conn.Close()
	if err := conn.Handshake(); err == nil {
		t.Fatal("client accepted a gateway with another certificate")
	}
}

func TestContextStopClosesStreamAtOnce(t *testing.T) {
	r, s := newPipeRelay(), newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	started, release := make(chan struct{}), make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	done := serve(t, ctx, r, s, slow, Config{})
	c := dialGateway(t, r, s)
	go func() {
		req, _ := http.NewRequest("GET", "https://"+ServerName+"/slow", nil)
		s.signer("GET", "/slow", "")(req)
		_ = req.Write(c.conn)
	}()
	<-started
	cancel()
	// The stream closes at once, while the command still runs.
	closed := make(chan error, 1)
	go func() { _, err := c.r.ReadByte(); closed <- err }()
	select {
	case err := <-closed:
		if err == nil {
			t.Fatal("stream sent data after the stop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream stayed open after the context ended")
	}
	// Serve waits for the running command before it returns.
	select {
	case err := <-done:
		t.Fatalf("Serve returned while a command ran: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func TestContextStopBeforeConnector(t *testing.T) {
	r, s := newPipeRelay(), newSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := serve(t, ctx, r, s, echo(), Config{})
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func TestOneConn(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	l := OneConn(a)
	first, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() { _, err := l.Accept(); second <- err }()
	select {
	case <-second:
		t.Fatal("second Accept returned while the first connection was open")
	case <-time.After(50 * time.Millisecond):
	}
	_ = first.Close()
	if err := <-second; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("second Accept = %v", err)
	}
}

func TestServeRequiresKeyAndCertificate(t *testing.T) {
	if err := Serve(context.Background(), newPipeRelay(), NewRouteID(), echo(), Config{}); err == nil {
		t.Fatal("Serve without a key or certificate")
	}
}
