package redfish

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// tunnel copies a proxied connection to upstream until either side ends.
func tunnel(conn net.Conn, upstream string) {
	out, err := net.Dial("tcp", upstream)
	if err != nil {
		return
	}
	defer out.Close()
	go func() { _, _ = io.Copy(out, conn); _ = out.(*net.TCPConn).CloseWrite() }()
	_, _ = io.Copy(conn, out)
}

// proxies records the targets a test proxy was asked for.
type proxies struct {
	mu      sync.Mutex
	targets []string
}

func (p *proxies) asked(target string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.targets = append(p.targets, target)
}

func (p *proxies) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

// httpProxy is an HTTP proxy that answers every CONNECT with status and, on
// 200, tunnels to upstream whatever target was named.
func httpProxy(t *testing.T, upstream string, status int, after string) (string, *proxies) {
	t.Helper()
	seen := &proxies{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.asked(r.Method + " " + r.Host)
		if r.Method != http.MethodConnect || status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprint(conn, "HTTP/1.1 200 Connection established\r\n\r\n"+after)
		tunnel(conn, upstream)
	}))
	t.Cleanup(server.Close)
	return "http://" + server.Listener.Addr().String(), seen
}

// socksProxy is a SOCKS5 proxy without authentication that tunnels every
// CONNECT to upstream whatever target was named.
func socksProxy(t *testing.T, upstream string) (string, *proxies) {
	t.Helper()
	seen := &proxies{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	serve := func(conn net.Conn) {
		defer conn.Close()
		greeting := make([]byte, 2)
		if _, err := io.ReadFull(conn, greeting); err != nil || greeting[0] != 5 {
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, greeting[1])); err != nil {
			return
		}
		_, _ = conn.Write([]byte{5, 0})
		request := make([]byte, 4)
		if _, err := io.ReadFull(conn, request); err != nil || request[1] != 1 || request[3] != 1 {
			return
		}
		address := make([]byte, 6)
		if _, err := io.ReadFull(conn, address); err != nil {
			return
		}
		seen.asked(net.JoinHostPort(net.IP(address[:4]).String(), strconv.Itoa(int(binary.BigEndian.Uint16(address[4:])))))
		_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		tunnel(conn, upstream)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return "socks5://" + listener.Addr().String(), seen
}

// A proxied client reaches the BMC through the site's proxy, names the
// BMC's own endpoint to it, and still accepts only the approved key: the
// proxy carries bytes and ends no TLS.
func TestPinnedClientDialsThroughAProxy(t *testing.T) {
	bmc := newInventoryBMC()
	server := httptest.NewTLSServer(bmc)
	defer server.Close()
	pin := PublicKeySHA256(server.Certificate())
	// Nothing answers at the endpoint: a reply came through the proxy.
	const endpoint = "https://192.0.2.31:443"
	for name, start := range map[string]func() (string, *proxies){
		"http":   func() (string, *proxies) { return httpProxy(t, server.Listener.Addr().String(), http.StatusOK, "") },
		"socks5": func() (string, *proxies) { return socksProxy(t, server.Listener.Addr().String()) },
	} {
		t.Run(name, func(t *testing.T) {
			address, seen := start()
			dial, err := ProxyDial(address, 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			client, err := NewPinnedClientDial(endpoint, "operator", "synthetic-secret", pin, 10*time.Second, dial)
			if err != nil {
				t.Fatal(err)
			}
			inventory, err := client.Inventory(t.Context())
			if err != nil || len(inventory.Systems) != 1 {
				t.Fatalf("inventory through the proxy = %+v, %v", inventory, err)
			}
			for _, target := range seen.seen() {
				if !strings.HasSuffix(target, "192.0.2.31:443") {
					t.Fatalf("the proxy was asked for %q", target)
				}
			}
			if len(seen.seen()) == 0 {
				t.Fatal("the proxy was not used")
			}
			bmc.mu.Lock()
			served := len(bmc.requests)
			bmc.mu.Unlock()
			other, err := NewPinnedClientDial(endpoint, "operator", "synthetic-secret", strings.Repeat("1", 64), 10*time.Second, dial)
			if err != nil {
				t.Fatal(err)
			}
			_, err = other.Inventory(t.Context())
			bmc.mu.Lock()
			defer bmc.mu.Unlock()
			if !errors.Is(err, ErrPinMismatch) || len(bmc.requests) != served {
				t.Fatalf("another key through the proxy = %v, %d requests sent", err, len(bmc.requests)-served)
			}
		})
	}
}

// A proxy that refuses the tunnel, or speaks after granting it, reaches no
// BMC, and no request or credential is written to it.
func TestAProxyThatRefusesReachesNoBMC(t *testing.T) {
	bmc := newInventoryBMC()
	server := httptest.NewTLSServer(bmc)
	defer server.Close()
	for name, start := range map[string]func() (string, *proxies){
		"forbidden": func() (string, *proxies) {
			return httpProxy(t, server.Listener.Addr().String(), http.StatusForbidden, "")
		},
		"needs-authentication": func() (string, *proxies) {
			return httpProxy(t, server.Listener.Addr().String(), http.StatusProxyAuthRequired, "")
		},
		"talkative": func() (string, *proxies) {
			return httpProxy(t, server.Listener.Addr().String(), http.StatusOK, "extra")
		},
	} {
		t.Run(name, func(t *testing.T) {
			address, _ := start()
			dial, err := ProxyDial(address, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			client, err := NewPinnedClientDial("https://192.0.2.31:443", "operator", "synthetic-secret", PublicKeySHA256(server.Certificate()), 5*time.Second, dial)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Inventory(t.Context()); err == nil {
				t.Fatal("a refusing proxy reached the BMC")
			}
			bmc.mu.Lock()
			defer bmc.mu.Unlock()
			if len(bmc.requests) != 0 {
				t.Fatalf("the BMC served %v", bmc.requests)
			}
		})
	}
}

// A proxy that accepts the connection and never answers the CONNECT is
// abandoned when the caller's context ends, well before the dial timeout.
func TestAProxyHandshakeEndsWithItsContext(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	held := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			held <- conn
		}
	}()
	defer func() {
		select {
		case conn := <-held:
			conn.Close()
		default:
		}
	}()
	dial, err := ProxyDial("http://"+listener.Addr().String(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	started := time.Now()
	conn, err := dial(ctx, "tcp", "192.0.2.31:443")
	if err == nil {
		conn.Close()
		t.Fatal("a silent proxy opened a tunnel")
	}
	if waited := time.Since(started); waited > 10*time.Second {
		t.Fatalf("the handshake outlived its context by %s", waited)
	}
	// A context that already ended sends the proxy nothing to wait on.
	if conn, err := dial(ctx, "tcp", "192.0.2.31:443"); err == nil {
		conn.Close()
		t.Fatal("a cancelled context opened a tunnel")
	}
}

func TestProxyDialAddress(t *testing.T) {
	if dial, err := ProxyDial("", time.Second); dial != nil || err != nil {
		t.Fatalf("no proxy = %v", err)
	}
	for _, address := range []string{"http://proxy.example:3128", "socks5://192.0.2.9:1080"} {
		if dial, err := ProxyDial(address, time.Second); dial == nil || err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{"proxy.example:3128", "https://proxy.example:3128", "socks4://192.0.2.9:1080", "http://proxy.example", "http://user:secret@proxy.example:3128",
		"http://proxy.example:3128/path", "http://proxy.example:3128?x=1", "socks5://192.0.2.9:0"} {
		if _, err := ProxyDial(address, time.Second); err == nil {
			t.Errorf("accepted %s", address)
		}
	}
	if _, err := ProxyDial("http://proxy.example:3128", 0); err == nil {
		t.Error("accepted no timeout")
	}
}
