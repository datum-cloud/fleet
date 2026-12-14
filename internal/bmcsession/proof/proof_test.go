package proof

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func baseRequest() Request {
	return Request{
		Method:   "POST",
		Target:   "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset",
		Body:     []byte(`{"ResetType":"ForceOff"}`),
		Route:    "route-a",
		Audience: "gateway-a",
	}
}

func TestSignVerify(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	req := baseRequest()
	p, err := Sign(priv, req, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, req, p, now.Add(5*time.Second), &Nonces{}); err != nil {
		t.Fatalf("valid proof refused: %v", err)
	}
}

func TestTamperingIsRefused(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	req := baseRequest()
	p, err := Sign(priv, req, now)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Request){
		"method":   func(r *Request) { r.Method = "PATCH" },
		"path":     func(r *Request) { r.Target = "/redfish/v1/Systems/2/Actions/ComputerSystem.Reset" },
		"query":    func(r *Request) { r.Target += "?x=1" },
		"body":     func(r *Request) { r.Body = []byte(`{"ResetType":"ForceRestart"}`) },
		"no body":  func(r *Request) { r.Body = nil },
		"route":    func(r *Request) { r.Route = "route-b" },
		"audience": func(r *Request) { r.Audience = "gateway-b" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			tampered := req
			mutate(&tampered)
			if err := Verify(pub, tampered, p, now, nil); err == nil {
				t.Fatal("tampered request verified")
			}
		})
	}
	t.Run("timestamp", func(t *testing.T) {
		q := p
		q.Timestamp = "1800000001"
		if err := Verify(pub, req, q, now, nil); err == nil {
			t.Fatal("changed timestamp verified")
		}
	})
	t.Run("nonce", func(t *testing.T) {
		q := p
		q.Nonce = "other"
		if err := Verify(pub, req, q, now, nil); err == nil {
			t.Fatal("changed nonce verified")
		}
	})
	t.Run("other key", func(t *testing.T) {
		other, _ := testKey(t)
		if err := Verify(other, req, p, now, nil); err == nil {
			t.Fatal("proof verified under another key")
		}
	})
}

func TestReplayIsRefused(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	req := baseRequest()
	p, _ := Sign(priv, req, now)
	nonces := &Nonces{}
	if err := Verify(pub, req, p, now, nonces); err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, req, p, now.Add(time.Second), nonces); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("replay = %v, want already used", err)
	}
}

func TestBadSignatureDoesNotConsumeNonce(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	req := baseRequest()
	p, _ := Sign(priv, req, now)
	nonces := &Nonces{}
	other := req
	other.Body = []byte(`{"ResetType":"On"}`)
	q, _ := Sign(priv, other, now)
	forged := p
	forged.Signature = q.Signature
	if err := Verify(pub, req, forged, now, nonces); err == nil {
		t.Fatal("forged signature verified")
	}
	if err := Verify(pub, req, p, now, nonces); err != nil {
		t.Fatalf("genuine proof refused after a forgery with its nonce: %v", err)
	}
}

func TestClockSkew(t *testing.T) {
	pub, priv := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	req := baseRequest()
	p, _ := Sign(priv, req, now)
	for _, d := range []time.Duration{ClockSkew + time.Second, -ClockSkew - time.Second} {
		if err := Verify(pub, req, p, now.Add(d), nil); err == nil {
			t.Fatalf("proof verified %s away", d)
		}
	}
}

func TestNoncesForgetOldEntries(t *testing.T) {
	n := &Nonces{}
	start := time.Unix(1_800_000_000, 0)
	if !n.Use("a", start, start) {
		t.Fatal("first use refused")
	}
	n.Use("b", start.Add(3*ClockSkew), start.Add(3*ClockSkew))
	if _, ok := n.seen["a"]; ok {
		t.Fatal("expired nonce kept")
	}
}

func TestPublicKeyText(t *testing.T) {
	pub, _ := testKey(t)
	text := FormatPublicKey(pub)
	if !strings.HasPrefix(text, KeyPrefix) {
		t.Fatalf("text %q lacks prefix", text)
	}
	got, err := ParsePublicKey(text)
	if err != nil || !got.Equal(pub) {
		t.Fatalf("round trip = %v, %v", got, err)
	}
	for _, bad := range []string{"", "ed25519:", "ed25519:not-base64!", "rsa:AAAA", "ed25519:AAAA"} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Fatalf("ParsePublicKey(%q) accepted", bad)
		}
	}
}
