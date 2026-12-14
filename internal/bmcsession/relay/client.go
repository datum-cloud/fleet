package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"
)

// Client reaches the relay over outer TLS. It is both a Listener, for a
// site gateway, and a Dialer, for a connector.
type Client struct {
	// Address is the relay's host:port.
	Address string
	// TLS is the outer TLS configuration. Use ClientTLS.
	TLS *tls.Config
	// Site and Token identify a site gateway. A connector leaves them
	// empty.
	Site  string
	Token string
	// DialTimeout bounds the connection and the preface exchange. Zero
	// means ten seconds.
	DialTimeout time.Duration
}

var (
	_ Listener = (*Client)(nil)
	_ Dialer   = (*Client)(nil)
)

func (c *Client) open(ctx context.Context, preface, want string) (net.Conn, error) {
	timeout := durationOr(c.DialTimeout, 10*time.Second)
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: timeout}, Config: c.TLS}
	conn, err := dialer.DialContext(ctx, "tcp", c.Address)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := reply(conn, preface); err != nil {
		_ = conn.Close()
		return nil, contextOr(ctx, err)
	}
	line, err := readLine(conn)
	if err != nil {
		_ = conn.Close()
		return nil, contextOr(ctx, err)
	}
	if err := parseReply(line, want); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// Dial connects to a route.
func (c *Client) Dial(ctx context.Context, routeID string) (net.Conn, error) {
	if !ValidRoute(routeID) {
		return nil, errors.New("relay: malformed route ID")
	}
	return c.open(ctx, "CONNECT "+routeID, "PAIRED")
}

// Listen registers a route for the client's site.
func (c *Client) Listen(ctx context.Context, routeID string) (Route, error) {
	if !ValidRoute(routeID) {
		return nil, errors.New("relay: malformed route ID")
	}
	if !ValidSite(c.Site) || !tokenPattern.MatchString(c.Token) {
		return nil, errors.New("relay: a site name and a well-formed token are required to listen")
	}
	conn, err := c.open(ctx, "REGISTER "+c.Site+" "+routeID+" "+c.Token, "WAIT")
	if err != nil {
		return nil, err
	}
	return &route{conn: conn}, nil
}

type route struct {
	conn     net.Conn
	mu       sync.Mutex
	accepted bool
}

func (r *route) Accept(ctx context.Context) (net.Conn, error) {
	r.mu.Lock()
	if r.accepted {
		r.mu.Unlock()
		return nil, errors.New("relay: a route admits one connector")
	}
	r.accepted = true
	r.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { _ = r.conn.Close() })
	line, err := readLine(r.conn)
	if !stop() {
		_ = r.conn.Close()
		return nil, context.Cause(ctx)
	}
	if err != nil {
		_ = r.conn.Close()
		return nil, err
	}
	if err := parseReply(line, "PAIRED"); err != nil {
		_ = r.conn.Close()
		return nil, err
	}
	return r.conn, nil
}

func (r *route) Close() error { return r.conn.Close() }

func contextOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}
