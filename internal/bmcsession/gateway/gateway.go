// Package gateway is the site side of a BMC management session's data path.
// It registers the session's route with a relay, accepts the one connector
// the route admits, terminates the inner TLS with a certificate made for the
// session, checks every request's proof, and serves the session's handler.
//
// The site worker that runs a session calls Serve. It owns the session's
// lifetime: ending Serve's context closes the stream at once.
package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"sync"
	"time"

	"go.datum.net/fleet/internal/bmcsession/proof"
	"go.datum.net/fleet/internal/bmcsession/relay"
)

const (
	// ALPN is the protocol the inner TLS negotiates.
	ALPN = "fleet-bmc-redfish/1"
	// ServerName is the name in every session certificate, and the name a
	// connector sends.
	ServerName = "fleet-bmc-gateway"
	// MaxBody bounds a request body.
	MaxBody = 64 << 10
	// HandshakeTimeout bounds the inner TLS handshake.
	HandshakeTimeout = 10 * time.Second
)

// Certificate is a session's self-signed gateway certificate.
type Certificate struct {
	TLS tls.Certificate
	// Pin is the lowercase hex SHA-256 of the certificate's DER. The
	// connector accepts only this certificate.
	Pin string
}

// NewCertificate makes a self-signed Ed25519 certificate for one session.
// It lives only in memory.
func NewCertificate(lifetime time.Duration) (*Certificate, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: ServerName},
		DNSNames:     []string{ServerName},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(lifetime + time.Minute),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, err
	}
	return &Certificate{TLS: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, Pin: Pin(der)}, nil
}

// Pin returns the pin of a DER certificate.
func Pin(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// NewRouteID returns a random relay route ID.
func NewRouteID() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ClientTLS is the inner TLS configuration a connector uses: TLS 1.3, and
// only the certificate with the given pin.
func ClientTLS(pin string) (*tls.Config, error) {
	want, err := hex.DecodeString(pin)
	if err != nil || len(want) != sha256.Size {
		return nil, errors.New("gateway certificate pin must be 64 hex digits")
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: ServerName,
		NextProtos: []string{ALPN},
		// The pin, checked below, replaces chain verification: the
		// certificate is self-signed for this session.
		InsecureSkipVerify: true, //nolint:gosec
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) != 1 {
				return errors.New("gateway must present exactly one certificate")
			}
			got := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(got[:], want) != 1 {
				return errors.New("gateway certificate does not match the session's pin")
			}
			if cs.NegotiatedProtocol != ALPN {
				return errors.New("gateway did not negotiate the session protocol")
			}
			return nil
		},
	}, nil
}

// OneConn returns a listener that yields conn once, then blocks until conn
// is closed or the listener is.
func OneConn(conn net.Conn) net.Listener {
	l := &oneConn{done: make(chan struct{})}
	l.conn = &notifyConn{Conn: conn, closed: l.finish}
	return l
}

type oneConn struct {
	mu       sync.Mutex
	conn     net.Conn
	accepted bool
	done     chan struct{}
	once     sync.Once
}

func (l *oneConn) finish() { l.once.Do(func() { close(l.done) }) }

func (l *oneConn) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.accepted {
		l.accepted = true
		l.mu.Unlock()
		return l.conn, nil
	}
	l.mu.Unlock()
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConn) Close() error {
	l.finish()
	l.mu.Lock()
	accepted := l.accepted
	l.mu.Unlock()
	if !accepted {
		return l.conn.Close()
	}
	return nil
}

func (l *oneConn) Addr() net.Addr { return l.conn.LocalAddr() }

type notifyConn struct {
	net.Conn
	closed func()
}

func (c *notifyConn) Close() error {
	err := c.Conn.Close()
	c.closed()
	return err
}

// RequireProof wraps a handler so it serves only requests that carry a
// valid proof from the session's key, for this route and audience. Each
// nonce is accepted once. The body is read, bounded, and passed on.
func RequireProof(key ed25519.PublicKey, route, audience string, now func() time.Time, next http.Handler) http.Handler {
	if now == nil {
		now = time.Now
	}
	nonces := &proof.Nonces{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
		_ = r.Body.Close()
		if err != nil || len(body) > MaxBody {
			deny(w, http.StatusRequestEntityTooLarge, "The request body is too large or unreadable.")
			return
		}
		p := proof.Proof{
			Timestamp: r.Header.Get(proof.HeaderTimestamp),
			Nonce:     r.Header.Get(proof.HeaderNonce),
			Signature: r.Header.Get(proof.HeaderSignature),
		}
		req := proof.Request{Method: r.Method, Target: r.RequestURI, Body: body, Route: route, Audience: audience}
		if err := proof.Verify(key, req, p, now(), nonces); err != nil {
			deny(w, http.StatusUnauthorized, "The request does not carry a valid proof of the session key.")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		next.ServeHTTP(w, r)
	})
}

func deny(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code":    "Fleet.1.0.SessionProofRequired",
		"message": message,
	}})
}

// Config is a session's gateway configuration.
type Config struct {
	// Certificate is the session's certificate, from NewCertificate.
	Certificate *Certificate
	// ClientKey is the session's public key.
	ClientKey ed25519.PublicKey
	// Audience is the gateway identity a proof must name. Empty means the
	// certificate's pin.
	Audience string
	// Ready, when set, is called once the relay holds the route. The site
	// then publishes the route, pin and audience to the connector.
	Ready func()
	// Connected, when set, is called once the connector completes the inner
	// TLS handshake.
	Connected func()
	Now       func() time.Time
}

// audience is the configured audience, or the certificate's pin.
func (c Config) audience() string {
	if c.Audience != "" {
		return c.Audience
	}
	return c.Certificate.Pin
}

// Serve registers the route with the relay, waits for the session's one
// connector, and serves handler to it behind the inner TLS and the proof
// check. It returns nil when the connector disconnects, and the context's
// error when ctx ends. Ending ctx closes the stream at once; Serve then waits
// for any request still running, which a command handler bounds with its own
// time limit, before it returns.
func Serve(ctx context.Context, l relay.Listener, routeID string, handler http.Handler, cfg Config) error {
	if cfg.Certificate == nil || len(cfg.ClientKey) != ed25519.PublicKeySize {
		return errors.New("gateway: a certificate and an Ed25519 client key are required")
	}
	route, err := l.Listen(ctx, routeID)
	if err != nil {
		return err
	}
	defer route.Close()
	if cfg.Ready != nil {
		cfg.Ready()
	}
	conn, err := route.Accept(ctx)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer conn.Close()

	tlsConn := tls.Server(conn, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cfg.Certificate.TLS},
		NextProtos:   []string{ALPN},
	})
	handshakeCtx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	err = tlsConn.HandshakeContext(handshakeCtx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return err
	}
	if tlsConn.ConnectionState().NegotiatedProtocol != ALPN {
		return errors.New("gateway: the connector did not negotiate the session protocol")
	}
	if cfg.Connected != nil {
		cfg.Connected()
	}

	var inflight sync.WaitGroup
	protected := RequireProof(cfg.ClientKey, routeID, cfg.audience(), cfg.Now, handler)
	tracked := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inflight.Add(1)
		defer inflight.Done()
		protected.ServeHTTP(w, r)
	})
	server := &http.Server{
		Handler:           tracked,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// The one connection carries the whole session, and is not
		// replaced if it is closed, so it has no idle timeout. The
		// session's deadline bounds it.
		IdleTimeout: 0,
		ErrorLog:    log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	closeServer := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer closeServer()
	_ = server.Serve(OneConn(tlsConn))
	_ = server.Close()
	inflight.Wait()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return nil
}
