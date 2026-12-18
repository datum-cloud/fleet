package relay

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	siteA  = "site-a"
	siteB  = "site-b"
	tokenA = "token-for-site-a-0123456789"
	tokenB = "token-for-site-b-0123456789"
	route1 = "route-0123456789abcdef"
	route2 = "route-fedcba9876543210"
)

type testRelay struct {
	server *Server
	addr   string
	roots  *x509.CertPool
}

func relayCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay.test"},
		DNSNames: []string{"relay.test"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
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

func startRelay(t *testing.T, s *Server) *testRelay {
	t.Helper()
	cert, roots := relayCert(t)
	if s.Tokens == nil {
		s.Tokens = StaticTokens{siteA: tokenA, siteB: tokenB}
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", ServerTLS(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil }))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return &testRelay{server: s, addr: l.Addr().String(), roots: roots}
}

func (r *testRelay) site(name, token string) *Client {
	return &Client{Address: r.addr, TLS: ClientTLS("relay.test", r.roots), Site: name, Token: token}
}

func (r *testRelay) connector() *Client {
	return &Client{Address: r.addr, TLS: ClientTLS("relay.test", r.roots)}
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPairAndSplice(t *testing.T) {
	r := startRelay(t, &Server{})
	ctx := context.Background()
	held, err := r.site(siteA, tokenA).Listen(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := held.Accept(ctx)
		if err != nil {
			t.Error(err)
		}
		accepted <- c
	}()
	client, err := r.connector().Dial(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	gw := <-accepted
	defer gw.Close()
	if _, err := client.Write([]byte("hello gateway")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 13)
	if _, err := io.ReadFull(gw, buf); err != nil || string(buf) != "hello gateway" {
		t.Fatalf("gateway read %q, %v", buf, err)
	}
	if _, err := gw.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, buf[:2]); err != nil || string(buf[:2]) != "hi" {
		t.Fatalf("client read %q, %v", buf[:2], err)
	}
	_ = client.Close()
	if _, err := gw.Read(buf); err == nil {
		t.Fatal("gateway stream stayed open after the client closed")
	}
}

func TestSecondConnectorRefused(t *testing.T) {
	r := startRelay(t, &Server{})
	ctx := context.Background()
	held, err := r.site(siteA, tokenA).Listen(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	go func() { c, _ := held.Accept(ctx); _ = c }()
	first, err := r.connector().Dial(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := r.connector().Dial(ctx, route1); !errors.Is(err, ErrRouteUnavailable) {
		t.Fatalf("second connector = %v, want route unavailable", err)
	}
}

func TestUnknownRouteRefused(t *testing.T) {
	r := startRelay(t, &Server{})
	if _, err := r.connector().Dial(context.Background(), route2); !errors.Is(err, ErrRouteUnavailable) {
		t.Fatalf("unknown route = %v", err)
	}
}

func TestTokensArePerSite(t *testing.T) {
	r := startRelay(t, &Server{})
	ctx := context.Background()
	cases := []struct{ site, token string }{
		{siteA, tokenB},
		{siteB, tokenA},
		{"site-c", tokenA},
		{siteA, tokenA + "x"},
	}
	for _, c := range cases {
		_, err := r.site(c.site, c.token).Listen(ctx, route1)
		var refused *RefusedError
		if !errors.As(err, &refused) || refused.Code != CodeUnauthorized {
			t.Errorf("site %s with another token = %v", c.site, err)
		}
	}
	for site, token := range map[string]string{siteA: tokenA, siteB: tokenB} {
		route := route1
		if site == siteB {
			route = route2
		}
		held, err := r.site(site, token).Listen(ctx, route)
		if err != nil {
			t.Fatalf("site %s = %v", site, err)
		}
		defer held.Close()
	}
}

func TestDirTokens(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, siteA), []byte(tokenA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokens := DirTokens(dir)
	if got, ok, err := tokens.Token(siteA); err != nil || !ok || got != tokenA {
		t.Fatalf("Token(site-a) = %q %v %v", got, ok, err)
	}
	for _, site := range []string{siteB, "../" + siteA, "..", "", "Site-A"} {
		if _, ok, err := tokens.Token(site); ok || err != nil {
			t.Fatalf("Token(%q) = %v %v", site, ok, err)
		}
	}
	r := startRelay(t, &Server{Tokens: tokens})
	if _, err := r.site(siteB, tokenB).Listen(context.Background(), route1); err == nil {
		t.Fatal("site without a token file registered")
	}
	// A rotated token applies at the next registration.
	if err := os.WriteFile(filepath.Join(dir, siteB), []byte(tokenB), 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := r.site(siteB, tokenB).Listen(context.Background(), route1)
	if err != nil {
		t.Fatalf("rotated token = %v", err)
	}
	_ = held.Close()
}

func TestDuplicateRouteRefused(t *testing.T) {
	r := startRelay(t, &Server{})
	ctx := context.Background()
	held, err := r.site(siteA, tokenA).Listen(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	_, err = r.site(siteB, tokenB).Listen(ctx, route1)
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Code != CodeRouteExists {
		t.Fatalf("duplicate route = %v", err)
	}
}

func TestRouteBounds(t *testing.T) {
	r := startRelay(t, &Server{MaxRoutes: 2, MaxRoutesPerSite: 1})
	ctx := context.Background()
	a, err := r.site(siteA, tokenA).Listen(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	_, err = r.site(siteA, tokenA).Listen(ctx, route2)
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Code != CodeLimit {
		t.Fatalf("second route for one site = %v", err)
	}
	b, err := r.site(siteB, tokenB).Listen(ctx, route2)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_, err = r.site("site-c", tokenA).Listen(ctx, "route-cccccccccccccccc")
	if !errors.As(err, &refused) {
		t.Fatalf("over the route bound = %v", err)
	}
}

func TestConnectionBound(t *testing.T) {
	r := startRelay(t, &Server{MaxConns: 1})
	ctx := context.Background()
	held, err := r.site(siteA, tokenA).Listen(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	_, err = r.connector().Dial(ctx, route1)
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Code != CodeLimit {
		t.Fatalf("over the connection bound = %v", err)
	}
}

func TestSiteDisconnectReleasesRoute(t *testing.T) {
	r := startRelay(t, &Server{})
	held, err := r.site(siteA, tokenA).Listen(context.Background(), route1)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return r.server.Routes() == 1 })
	_ = held.Close()
	eventually(t, func() bool { return r.server.Routes() == 0 })
	// The site can register the route again.
	again, err := r.site(siteA, tokenA).Listen(context.Background(), route1)
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Close()
}

func TestAcceptContextClosesRoute(t *testing.T) {
	r := startRelay(t, &Server{})
	held, err := r.site(siteA, tokenA).Listen(context.Background(), route1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := held.Accept(ctx); done <- err }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Accept = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return when its context ended")
	}
	eventually(t, func() bool { return r.server.Routes() == 0 })
}

func TestBadPrefaceAndSlowPreface(t *testing.T) {
	r := startRelay(t, &Server{PrefaceTimeout: 200 * time.Millisecond})
	conn, err := tls.Dial("tcp", r.addr, ClientTLS("relay.test", r.roots))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("HELLO\n"))
	line, _ := readLine(conn)
	if line != "ERROR "+CodeBadPreface {
		t.Fatalf("bad preface reply = %q", line)
	}
	slow, err := tls.Dial("tcp", r.addr, ClientTLS("relay.test", r.roots))
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	_ = slow.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := slow.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("slow preface was not closed by the relay: %v", err)
	}
}

func TestOuterTLSRequired(t *testing.T) {
	r := startRelay(t, &Server{})
	conn, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("CONNECT " + route1 + "\n"))
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	if strings.Contains(string(buf[:n]), "PAIRED") || strings.Contains(string(buf[:n]), "ERROR") {
		t.Fatalf("relay spoke its protocol without TLS: %q", buf[:n])
	}
}

func TestShutdownReleasesRoutesAndDrainsStreams(t *testing.T) {
	cert, roots := relayCert(t)
	s := &Server{Tokens: StaticTokens{siteA: tokenA}}
	l, err := tls.Listen("tcp", "127.0.0.1:0", ServerTLS(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil }))
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	site := &Client{Address: l.Addr().String(), TLS: ClientTLS("relay.test", roots), Site: siteA, Token: tokenA}
	ctx := context.Background()
	// One spliced stream and one held route.
	busy, err := site.Listen(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 1)
	go func() { c, _ := busy.Accept(ctx); accepted <- c }()
	client, err := (&Client{Address: site.Address, TLS: site.TLS}).Dial(ctx, route1)
	if err != nil {
		t.Fatal(err)
	}
	gw := <-accepted
	idle, err := site.Listen(ctx, route2)
	if err != nil {
		t.Fatal(err)
	}
	shutdownCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	shut := make(chan error, 1)
	go func() { shut <- s.Shutdown(shutdownCtx) }()
	// The held route is released at once.
	if _, err := idle.Accept(ctx); err == nil {
		t.Fatal("held route survived shutdown")
	}
	// The spliced stream keeps working during the grace period.
	if _, err := client.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	one := make([]byte, 1)
	if _, err := io.ReadFull(gw, one); err != nil {
		t.Fatalf("stream ended before the grace period: %v", err)
	}
	if err := <-shut; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v", err)
	}
	if _, err := gw.Read(one); err == nil {
		t.Fatal("stream outlived the grace period")
	}
	if err := <-served; !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Serve = %v", err)
	}
	_ = client.Close()
}

func writePair(t *testing.T, dir string, cert tls.Certificate, mod time.Time) (string, string) {
	t.Helper()
	certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{certPath, keyPath} {
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	return certPath, keyPath
}

func TestCertificateFilesReload(t *testing.T) {
	dir := t.TempDir()
	first, _ := relayCert(t)
	certPath, keyPath := writePair(t, dir, first, time.Unix(1_800_000_000, 0))
	files := &CertificateFiles{Cert: certPath, Key: keyPath}
	if err := files.Load(); err != nil {
		t.Fatal(err)
	}
	got, _ := files.GetCertificate(nil)
	if !bytes.Equal(got.Certificate[0], first.Certificate[0]) {
		t.Fatal("first certificate not served")
	}
	second, _ := relayCert(t)
	writePair(t, dir, second, time.Unix(1_800_000_100, 0))
	got, _ = files.GetCertificate(nil)
	if !bytes.Equal(got.Certificate[0], second.Certificate[0]) {
		t.Fatal("renewed certificate not served")
	}
	// A missing file keeps the loaded certificate.
	_ = os.Remove(certPath)
	if got, err := files.GetCertificate(nil); err != nil || !bytes.Equal(got.Certificate[0], second.Certificate[0]) {
		t.Fatalf("missing file = %v", err)
	}
	if err := (&CertificateFiles{Cert: certPath, Key: keyPath}).Load(); err == nil {
		t.Fatal("missing certificate loaded")
	}
}
