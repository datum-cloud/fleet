// Package connector is the customer side of a BMC management session. It
// makes the session key in memory, creates the session, reaches the site
// gateway through the relay with the gateway's certificate pinned, and
// serves Redfish on a loopback address with throwaway local credentials.
// It signs every request it forwards, and deletes the session when it
// exits.
package connector

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.datum.net/fleet/internal/bmcsession/gateway"
	"go.datum.net/fleet/internal/bmcsession/proof"
	"go.datum.net/fleet/internal/bmcsession/relay"
)

// Request is what the connector asks for when it creates a session.
type Request struct {
	Namespace string
	Machine   string
	// Profile is Observe, Power or Boot.
	Profile string
	// PublicKey is the session key in proof.FormatPublicKey form.
	PublicKey string
	TTL       time.Duration
}

// Session is a ready session's connection details.
type Session struct {
	Name string
	// RelayURLs are tried in order. Each is tls://host:port or
	// https://host[:port]; both mean outer TLS to that address.
	RelayURLs []string
	RouteID   string
	// GatewayPin is the gateway certificate's pin, from gateway.Pin.
	GatewayPin string
	// Audience is the gateway identity the proof names. Empty means
	// GatewayPin.
	Audience  string
	ExpiresAt time.Time
}

// Sessions creates, waits for and deletes MachineManagementSessions. The
// session API supplies the implementation.
type Sessions interface {
	// Create creates a session and returns its name.
	Create(ctx context.Context, req Request) (string, error)
	// WaitReady waits until the session is ready to connect, or fails.
	WaitReady(ctx context.Context, namespace, name string) (Session, error)
	// Delete deletes the session.
	Delete(ctx context.Context, namespace, name string) error
}

// Local is the loopback Redfish endpoint the connector serves.
type Local struct {
	// Endpoint is the service root URL.
	Endpoint string
	Username string
	Password string
	// CA is the PEM certificate the endpoint presents.
	CA        []byte
	Session   string
	ExpiresAt time.Time
}

// Options configure Run.
type Options struct {
	Sessions Sessions
	// Request names the Machine, profile and lifetime. Run sets its
	// PublicKey.
	Request Request
	// Listen is the loopback address to serve on. Empty means
	// 127.0.0.1:0.
	Listen string
	// RelayRoots verify the relay's outer TLS. Nil means the system roots.
	RelayRoots *x509.CertPool
	// Dialer, when set, replaces the relay client built from the session's
	// relay URLs.
	Dialer relay.Dialer
	// Ready is called once the local endpoint serves.
	Ready func(Local)
	// RequestTimeout bounds one forwarded request. Zero means three
	// minutes, longer than a gateway command's own limit.
	RequestTimeout time.Duration
}

// ErrStreamClosed is returned when the gateway ends the session's stream.
var ErrStreamClosed = errors.New("connector: the session's stream closed")

// Run creates a session and serves it until ctx ends or the stream closes.
// It deletes the session before it returns, whatever happened.
func Run(ctx context.Context, opts Options) (err error) {
	if opts.Sessions == nil {
		return errors.New("connector: no session API")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	defer clear(priv)
	req := opts.Request
	req.PublicKey = proof.FormatPublicKey(pub)
	name, err := opts.Sessions.Create(ctx, req)
	if err != nil {
		return fmt.Errorf("create the session: %w", err)
	}
	defer func() {
		deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if derr := opts.Sessions.Delete(deleteCtx, req.Namespace, name); derr != nil {
			err = errors.Join(err, fmt.Errorf("delete the session %s: %w", name, derr))
		}
	}()
	session, err := opts.Sessions.WaitReady(ctx, req.Namespace, name)
	if err != nil {
		return fmt.Errorf("wait for the session: %w", err)
	}
	if session.Name == "" {
		session.Name = name
	}
	stream, err := Connect(ctx, opts.Dialer, opts.RelayRoots, session)
	if err != nil {
		return err
	}
	return Serve(ctx, stream, priv, session, opts)
}

// Connect reaches the session's gateway through the relay and completes the
// inner TLS with the gateway's pinned certificate.
func Connect(ctx context.Context, dialer relay.Dialer, roots *x509.CertPool, session Session) (*tls.Conn, error) {
	inner, err := gateway.ClientTLS(session.GatewayPin)
	if err != nil {
		return nil, err
	}
	var raw net.Conn
	if dialer != nil {
		raw, err = dialer.Dial(ctx, session.RouteID)
	} else {
		raw, err = dialRelays(ctx, roots, session)
	}
	if err != nil {
		return nil, fmt.Errorf("reach the relay: %w", err)
	}
	conn := tls.Client(raw, inner)
	handshakeCtx, cancel := context.WithTimeout(ctx, gateway.HandshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(handshakeCtx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("authenticate the gateway: %w", err)
	}
	return conn, nil
}

func dialRelays(ctx context.Context, roots *x509.CertPool, session Session) (net.Conn, error) {
	if len(session.RelayURLs) == 0 {
		return nil, errors.New("the session names no relay")
	}
	var errs []error
	for _, raw := range session.RelayURLs {
		address, host, err := RelayAddress(raw)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		client := &relay.Client{Address: address, TLS: relay.ClientTLS(host, roots)}
		conn, err := client.Dial(ctx, session.RouteID)
		if err == nil {
			return conn, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", raw, err))
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.Join(errs...)
}

// RelayAddress parses a relay URL into a dial address and a TLS server
// name.
func RelayAddress(raw string) (address, host string, err error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "tls" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return "", "", fmt.Errorf("unsupported relay URL %q", raw)
	}
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(host, port), host, nil
}

// Serve serves the loopback Redfish endpoint over an established gateway
// stream until ctx ends or the stream closes. It closes the stream.
func Serve(ctx context.Context, stream net.Conn, key ed25519.PrivateKey, session Session, opts Options) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watched := &watchedConn{Conn: stream, closed: func() { cancel(ErrStreamClosed) }}
	defer watched.Close()

	listen := opts.Listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	if !loopback(listener.Addr()) {
		_ = listener.Close()
		return errors.New("the local Redfish endpoint must listen on a loopback address")
	}
	cert, caPEM, err := localCertificate()
	if err != nil {
		_ = listener.Close()
		return err
	}
	local := Local{
		Endpoint:  "https://" + listener.Addr().String() + "/redfish/v1/",
		Username:  "fleet",
		Password:  randomHex(24),
		CA:        caPEM,
		Session:   session.Name,
		ExpiresAt: session.ExpiresAt,
	}
	audience := session.Audience
	if audience == "" {
		audience = session.GatewayPin
	}
	fwd := &forwarder{
		key:      key,
		route:    session.RouteID,
		audience: audience,
		timeout:  opts.RequestTimeout,
		transport: &http.Transport{
			DialTLSContext:      singleDialer(watched),
			MaxConnsPerHost:     1,
			MaxIdleConnsPerHost: 1,
			IdleConnTimeout:     0,
			DisableCompression:  true,
			ForceAttemptHTTP2:   false,
			TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		},
	}
	server := &http.Server{
		Handler:           newLocalAuth(local.Username, local.Password, fwd),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(tls.NewListener(listener, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}))
	}()
	if opts.Ready != nil {
		opts.Ready(local)
	}
	select {
	case <-ctx.Done():
	case err := <-served:
		cancel(err)
	}
	// The session is over either way. Stop taking local requests and close
	// idle connections, but let a reply already in flight reach the local
	// client before its connection closes.
	closing, stopClosing := context.WithTimeout(context.Background(), localShutdownTimeout)
	defer stopClosing()
	if err := server.Shutdown(closing); err != nil {
		_ = server.Close()
	}
	fwd.transport.CloseIdleConnections()
	if cause := context.Cause(ctx); errors.Is(cause, ErrStreamClosed) {
		return ErrStreamClosed
	}
	return nil
}

// localShutdownTimeout bounds how long a reply already in flight may take
// to reach the local client after the session's stream closes.
const localShutdownTimeout = 5 * time.Second

// forwarder signs and forwards a local request to the gateway.
type forwarder struct {
	key       ed25519.PrivateKey
	route     string
	audience  string
	timeout   time.Duration
	transport *http.Transport
}

// forwardedHeaders are the only request headers passed to the gateway.
var forwardedHeaders = []string{"Accept", "Content-Type", "OData-Version", "If-Match", "If-None-Match"}

func (f *forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, gateway.MaxBody+1))
	if err != nil || len(body) > gateway.MaxBody {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	target := &url.URL{Scheme: "https", Host: gateway.ServerName, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
	timeout := f.timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	// A local client that gives up must not cut the request short: closing
	// the one gateway connection would end the session.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	for _, h := range forwardedHeaders {
		if v := r.Header.Values(h); len(v) > 0 {
			out.Header[h] = v
		}
	}
	p, err := proof.Sign(f.key, proof.Request{Method: out.Method, Target: out.URL.RequestURI(), Body: body, Route: f.route, Audience: f.audience}, time.Now())
	if err != nil {
		http.Error(w, "could not sign the request", http.StatusInternalServerError)
		return
	}
	out.Header.Set(proof.HeaderTimestamp, p.Timestamp)
	out.Header.Set(proof.HeaderNonce, p.Nonce)
	out.Header.Set(proof.HeaderSignature, p.Signature)
	resp, err := f.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "the session's gateway is unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "OData-Version", "Location", "Allow", "ETag", "Link"} {
		if v := resp.Header.Values(h); len(v) > 0 {
			w.Header()[h] = v
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		// Drain, so the gateway connection stays usable.
		_, _ = io.Copy(io.Discard, resp.Body)
	}
}

// singleDialer hands the transport the one gateway stream, once.
func singleDialer(conn net.Conn) func(context.Context, string, string) (net.Conn, error) {
	var mu sync.Mutex
	used := false
	return func(context.Context, string, string) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		if used {
			return nil, ErrStreamClosed
		}
		used = true
		return conn, nil
	}
}

// watchedConn reports when the stream is closed or fails.
type watchedConn struct {
	net.Conn
	once   sync.Once
	closed func()
}

func (c *watchedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.once.Do(c.closed)
	}
	return n, err
}

func (c *watchedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.closed)
	return err
}

// newLocalAuth serves the local login and requires the local credentials
// on everything it forwards, except the service root, which Redfish
// clients read before they log in.
func newLocalAuth(user, password string, next http.Handler) http.Handler {
	var mu sync.Mutex
	tokens := map[string]string{} // token to session ID
	const sessions = "/redfish/v1/SessionService/Sessions"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			http.Error(w, "only loopback Host names are accepted", http.StatusBadRequest)
			return
		}
		r.Header.Del(proof.HeaderTimestamp)
		r.Header.Del(proof.HeaderNonce)
		r.Header.Del(proof.HeaderSignature)
		path := r.URL.Path
		if r.Method == http.MethodGet && (path == "/redfish/v1" || path == "/redfish/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && path == "/redfish" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"v1":"/redfish/v1/"}`)
			return
		}
		if r.Method == http.MethodPost && (path == sessions || path == sessions+"/") {
			var in struct {
				UserName string `json:"UserName"`
				Password string `json:"Password"`
			}
			if decodeJSON(r.Body, &in) != nil || !equalString(in.UserName, user) || !equalString(in.Password, password) {
				localError(w, http.StatusUnauthorized, "The local Redfish credentials are not valid.")
				return
			}
			token, id := randomHex(24), randomHex(8)
			mu.Lock()
			tokens[token] = id
			mu.Unlock()
			location := sessions + "/" + id
			w.Header().Set("X-Auth-Token", token)
			w.Header().Set("Location", location)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"@odata.type":"#Session.v1_1_8.Session","@odata.id":%q,"Id":%q,"Name":"Local session","UserName":%q}`, location, id, user)
			return
		}
		authorized := false
		token := r.Header.Get("X-Auth-Token")
		mu.Lock()
		id, tokenOK := tokens[token]
		mu.Unlock()
		if tokenOK {
			authorized = true
		} else if u, p, ok := r.BasicAuth(); ok && equalString(u, user) && equalString(p, password) {
			authorized = true
		}
		if !authorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="Fleet BMC session"`)
			localError(w, http.StatusUnauthorized, "Log in with the local Redfish credentials.")
			return
		}
		if rest, ok := strings.CutPrefix(path, sessions+"/"); ok {
			if !tokenOK || rest != id {
				localError(w, http.StatusNotFound, "Session not found.")
				return
			}
			switch r.Method {
			case http.MethodDelete:
				mu.Lock()
				delete(tokens, token)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			case http.MethodGet:
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"@odata.type":"#Session.v1_1_8.Session","@odata.id":%q,"Id":%q,"Name":"Local session","UserName":%q}`, path, id, user)
			default:
				localError(w, http.StatusMethodNotAllowed, "Method not allowed.")
			}
			return
		}
		r.Header.Del("Authorization")
		r.Header.Del("X-Auth-Token")
		r.Header.Del("Cookie")
		next.ServeHTTP(w, r)
	})
}

func decodeJSON(body io.Reader, v any) error {
	data, err := io.ReadAll(io.LimitReader(body, 4096))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func localError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":"Fleet.1.0.LocalAuthentication","message":%q}}`, message)
}

func equalString(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func loopback(addr net.Addr) bool {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// localCertificate makes the loopback endpoint's self-signed certificate.
func localCertificate() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Fleet BMC session (local)"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(25 * time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		DNSNames:              []string{"localhost"},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
