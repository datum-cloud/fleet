package redfish

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/proxy"
)

// ProxyDial returns a Dial that reaches every BMC through one proxy:
// http://host:port, which is asked to CONNECT, or socks5://host:port. The
// proxy carries bytes only and is given no credential: TLS, and so the pin,
// runs end to end with the BMC. An empty address returns nil, a direct dial.
func ProxyDial(address string, timeout time.Duration) (Dial, error) {
	if address == "" {
		return nil, nil
	}
	invalid := errors.New("redfish: a BMC proxy is http://host:port or socks5://host:port")
	u, err := url.Parse(address)
	if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || ValidateTCPGateway(u.Host) != nil || timeout <= 0 {
		return nil, invalid
	}
	dialer := &net.Dialer{Timeout: timeout}
	unavailable := errors.New("redfish: the BMC proxy is unavailable or refused the connection")
	switch u.Scheme {
	case "socks5":
		socks, err := proxy.SOCKS5("tcp", u.Host, nil, dialer)
		if err != nil {
			return nil, invalid
		}
		return func(ctx context.Context, network, target string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			conn, err := socks.(proxy.ContextDialer).DialContext(ctx, network, target)
			if err != nil {
				return nil, unavailable
			}
			return conn, nil
		}, nil
	case "http":
		return func(ctx context.Context, network, target string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, u.Host)
			if err != nil {
				return nil, unavailable
			}
			if err := connect(conn, target, timeout); err != nil {
				conn.Close()
				return nil, unavailable
			}
			return conn, nil
		}, nil
	}
	return nil, invalid
}

// connect asks an HTTP proxy for a tunnel to target and returns once the
// proxy granted it. The TLS client speaks first, so a proxy that sends
// anything after its answer is refused.
func connect(conn net.Conn, target string, timeout time.Duration) error {
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{}}
	if err := request.Write(conn); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return err
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK || reader.Buffered() != 0 {
		return errors.New("the proxy did not open the tunnel")
	}
	return conn.SetDeadline(time.Time{})
}
