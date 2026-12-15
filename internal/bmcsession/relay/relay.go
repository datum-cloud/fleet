// Package relay pairs a site gateway's outbound connection with one
// connector, then copies bytes between them. The bytes are the inner TLS
// stream between connector and gateway, which the relay cannot read.
//
// Both sides reach the relay over an outer TLS connection and send one
// preface line:
//
//	REGISTER <site> <route> <token>   a site holds a route open
//	CONNECT <route>                   a connector asks for a route
//
// The relay answers a site with "WAIT" once it holds the route, and both
// sides with "PAIRED" when it splices them. Any refusal is "ERROR <code>",
// after which the relay closes the connection. The first connector consumes
// a route; a second is refused.
//
// The gateway and connector use the Listener and Dialer interfaces, so
// another relay that pairs the same way can replace this one.
package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
)

// ALPN is the protocol the relay negotiates on its outer TLS.
const ALPN = "fleet-bmc-relay/1"

// Listener is a gateway's side of a relay.
type Listener interface {
	// Listen registers a route and returns once the relay holds it, so the
	// gateway can then publish the route to the connector.
	Listen(ctx context.Context, routeID string) (Route, error)
}

// Route is a route the relay holds for a gateway.
type Route interface {
	// Accept waits for the one connector the route admits and returns the
	// spliced stream. Ending ctx closes the route.
	Accept(ctx context.Context) (net.Conn, error)
	// Close releases the route.
	Close() error
}

// Dialer is a connector's side of a relay.
type Dialer interface {
	// Dial connects to a route and returns the spliced stream.
	Dial(ctx context.Context, routeID string) (net.Conn, error)
}

// Refusal codes the relay sends after "ERROR".
const (
	CodeBadPreface       = "bad-preface"
	CodeUnauthorized     = "unauthorized"
	CodeRouteUnavailable = "route-unavailable"
	CodeRouteExists      = "route-exists"
	CodeLimit            = "limit"
	CodeShuttingDown     = "shutting-down"
)

// RefusedError is a refusal from the relay.
type RefusedError struct{ Code string }

func (e *RefusedError) Error() string { return "relay refused: " + e.Code }

// ErrRouteUnavailable matches a refusal of a route that is not held, or was
// already consumed.
var ErrRouteUnavailable = &RefusedError{Code: CodeRouteUnavailable}

// Is matches refusals by code.
func (e *RefusedError) Is(target error) bool {
	var other *RefusedError
	return errors.As(target, &other) && other.Code == e.Code
}

var (
	routePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	sitePattern  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	tokenPattern = regexp.MustCompile(`^[\x21-\x7e]{16,512}$`)
)

// ValidRoute reports whether s is a well-formed route ID.
func ValidRoute(s string) bool { return routePattern.MatchString(s) }

// ValidSite reports whether s is a well-formed site name.
func ValidSite(s string) bool { return sitePattern.MatchString(s) }

const maxLine = 768

// readLine reads one preface or reply line without reading past it, so the
// stream that follows is untouched.
func readLine(c net.Conn) (string, error) {
	var buf []byte
	one := make([]byte, 1)
	for len(buf) <= maxLine {
		n, err := c.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				return string(buf), nil
			}
			buf = append(buf, one[0])
			continue
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("relay line too long")
}

func reply(c net.Conn, line string) error {
	_, err := fmt.Fprintf(c, "%s\n", line)
	return err
}

func parseReply(line, want string) error {
	if line == want {
		return nil
	}
	if code, ok := strings.CutPrefix(line, "ERROR "); ok {
		return &RefusedError{Code: code}
	}
	return fmt.Errorf("relay sent an unexpected reply %q", line)
}

// ClientTLS returns the outer TLS configuration for a relay client: TLS 1.3,
// the relay's ALPN, and the given roots. Nil roots means the system roots.
func ClientTLS(serverName string, roots *x509.CertPool) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{ALPN}, ServerName: serverName, RootCAs: roots}
}

// ServerTLS returns the outer TLS configuration for the relay listener.
func ServerTLS(getCertificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{ALPN}, GetCertificate: getCertificate}
}
