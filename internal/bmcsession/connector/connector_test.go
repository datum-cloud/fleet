package connector

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRelayAddress(t *testing.T) {
	cases := map[string]string{
		"tls://relay.example.invalid:7443":  "relay.example.invalid:7443",
		"https://relay.example.invalid":     "relay.example.invalid:443",
		"https://relay.example.invalid/":    "relay.example.invalid:443",
		"tls://[2001:db8::1]:7443":          "[2001:db8::1]:7443",
		"tls://192.0.2.10:7443":             "192.0.2.10:7443",
		"http://relay.example.invalid:7443": "",
		"tls://relay.example.invalid/path":  "",
		"tls://user@relay.example.invalid":  "",
		"tls://relay.example.invalid?x=1":   "",
		"relay.example.invalid:7443":        "",
		"tls://":                            "",
	}
	for raw, want := range cases {
		got, _, err := RelayAddress(raw)
		if want == "" {
			if err == nil {
				t.Errorf("RelayAddress(%q) = %q, want an error", raw, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("RelayAddress(%q) = %q, %v, want %q", raw, got, err, want)
		}
	}
}

func TestLocalAuthRefusesOtherHosts(t *testing.T) {
	forwarded := false
	h := newLocalAuth("fleet", "secret", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded = true }))
	for _, host := range []string{"bmc.example.invalid", "192.0.2.10:443", "[2001:db8::1]:443"} {
		r := httptest.NewRequest("GET", "/redfish/v1/", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Host %q = %d", host, w.Code)
		}
	}
	for _, host := range []string{"127.0.0.1:8443", "localhost:8443", "[::1]:8443"} {
		r := httptest.NewRequest("GET", "/redfish/v1/", nil)
		r.Host = host
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if !forwarded {
		t.Fatal("loopback Host was not served")
	}
}

func TestLocalAuthStripsCredentialsAndProofHeaders(t *testing.T) {
	var seen http.Header
	h := newLocalAuth("fleet", "secret", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r.Header.Clone() }))
	r := httptest.NewRequest("GET", "/redfish/v1/Systems/1", nil)
	r.Host = "127.0.0.1"
	r.SetBasicAuth("fleet", "secret")
	r.Header.Set("X-Fleet-Session-Signature", "forged")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if seen == nil {
		t.Fatal("authorized request was not forwarded")
	}
	for _, name := range []string{"Authorization", "X-Fleet-Session-Signature"} {
		if seen.Get(name) != "" {
			t.Errorf("forwarded %s", name)
		}
	}
}

func TestServeRefusesNonLoopbackListen(t *testing.T) {
	ifaces, _ := net.InterfaceAddrs()
	var addr string
	for _, a := range ifaces {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			addr = net.JoinHostPort(ipnet.IP.String(), "0")
			break
		}
	}
	if addr == "" {
		t.Skip("no non-loopback address")
	}
	a, b := net.Pipe()
	defer b.Close()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	err := Serve(context.Background(), a, priv, Session{RouteID: "route-0123456789abcdef", GatewayPin: strings.Repeat("0", 64)}, Options{Listen: addr})
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("Serve on %s = %v", addr, err)
	}
}
