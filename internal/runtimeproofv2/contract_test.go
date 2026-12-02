package runtimeproofv2

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	v1 "go.datum.net/fleet/internal/runtimeproof"
	"golang.org/x/crypto/ssh"
)

func signer(t *testing.T, seed byte) ssh.Signer {
	t.Helper()
	s, e := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32)))
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func fixture(t *testing.T) (Config, Expected, []byte) {
	t.Helper()
	raw, e := os.ReadFile("testdata/config.json")
	if e != nil {
		t.Fatal(e)
	}
	var c Config
	raw = bytes.TrimSpace(raw)
	if e = decode(raw, &c); e != nil {
		t.Fatal(e)
	}
	canonical, e := c.Canonical()
	if e != nil || !bytes.Equal(canonical, raw) {
		t.Fatalf("Python/Go canonical mismatch: %v", e)
	}
	expected := Expected{OperationUID: "synthetic-operation", Fence: "7", InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: Hash(raw), Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware}
	r := Receipt{Schema: ReceiptSchema, InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: expected.ConfigDigest, Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware, RootUUID: "12345678-1234-1234-1234-123456789abc", HostPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer(t, 3).PublicKey()))), Installation: "flushed-unmounted", NextPowerAction: "Off"}
	receipt, _ := json.Marshal(r)
	return c, expected, receipt
}
func store(t *testing.T) *FileStore {
	t.Helper()
	s, e := NewFileStore(filepath.Join(t.TempDir(), "v2"))
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func accept(t *testing.T, s *FileStore, e Expected, raw []byte) Accepted {
	t.Helper()
	a, err := s.AcceptGuarded(context.Background(), e, raw, func(commit func() (Accepted, error)) (Accepted, error) { return commit() })
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestCanonicalVersionAndBinding(t *testing.T) {
	c, e, raw := fixture(t)
	if err := c.Validate(e); err != nil {
		t.Fatal(err)
	}
	old := v1.Expected{OperationUID: e.OperationUID, Fence: e.Fence, InstallationIncarnation: e.InstallationIncarnation, ImageDigest: e.ImageDigest, ConfigDigest: e.ConfigDigest, Disk: e.Disk, NICMAC: e.BootPermanentMAC, Firmware: e.Firmware}
	if _, err := v1.ParseReceipt(old, raw); err == nil {
		t.Fatal("v1 accepted v3 receipt")
	}
	for _, mutate := range []func(*Config){func(c *Config) { c.Disk += "x" }, func(c *Config) { c.ImageDigest = Hash([]byte("other")) }, func(c *Config) { c.Network.Bindings[0].Addresses[0] = "192.0.2.88/24" }, func(c *Config) { c.RenderedFiles["20-fleet-bond0.network"] = Hash([]byte("other")) }, func(c *Config) { c.NetworkDigest = Hash([]byte("new claim")) }, func(c *Config) { c.ProofPublicKey = c.ManagementPublicKeys[0] }, func(c *Config) { c.InstallationIncarnation += "x" }} {
		c, _, _ := fixture(t)
		mutate(&c)
		if c.Validate(e) == nil {
			t.Fatal("mutation escaped digest")
		}
	}
	malformed := bytes.Replace(raw, []byte(`"schema":`), []byte(`"schema":"fleet-installer-receipt/v3","schema":`), 1)
	if _, err := ParseReceipt(e, malformed); err == nil {
		t.Fatal("duplicate field accepted")
	}
}

func TestDurableConcurrentCommitFence(t *testing.T) {
	_, e, raw := fixture(t)
	s := store(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.AcceptGuarded(context.Background(), e, raw, func(commit func() (Accepted, error)) (Accepted, error) { return commit() })
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	again, err := NewFileStore(s.directory)
	if err != nil {
		t.Fatal(err)
	}
	a, err := again.Load(context.Background(), e.OperationUID)
	if err != nil || a.Expected != e || !bytes.Equal(a.RawReceipt, raw) {
		t.Fatalf("lost retained enrollment: %v", err)
	}
	if _, err = s.AcceptGuarded(context.Background(), e, append(raw, '\n'), func(commit func() (Accepted, error)) (Accepted, error) { return commit() }); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed receipt accepted %v", err)
	}
	denied := store(t)
	if _, err = denied.AcceptGuarded(context.Background(), e, raw, func(commit func() (Accepted, error)) (Accepted, error) {
		return Accepted{}, errors.New("revoked at commit")
	}); err == nil {
		t.Fatal("revocation accepted")
	}
	if _, err = denied.Load(context.Background(), e.OperationUID); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked identity persisted")
	}
}

func TestTLSBearerCurrentAndMandatoryCommitGuard(t *testing.T) {
	_, e, raw := fixture(t)
	s := store(t)
	path := EnrollmentPathPrefix + strings.TrimPrefix(Hash([]byte(e.OperationUID)), "sha256:")[:16]
	currentCalls := 0
	auth := BearerAuthorizer{EndpointPath: path, Token: strings.Repeat("a", 64), Expected: e, Current: func(context.Context, Expected) error { currentCalls++; return nil }}
	h := Handler{Store: s, Authorize: auth.Authorize}
	req := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "https://synthetic.invalid"+path, bytes.NewReader(raw))
		r.TLS = &tls.ConnectionState{}
		r.Header.Set("Authorization", "Bearer "+auth.Token)
		return r
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, req())
	if response.Code != http.StatusServiceUnavailable {
		t.Fatal("missing commit fence accepted")
	}
	h.CommitGuard = func(r *http.Request, e Expected, commit func() (Accepted, error)) (Accepted, error) { return commit() }
	for _, mutate := range []func(*http.Request){func(r *http.Request) { r.TLS = nil }, func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong") }, func(r *http.Request) { r.URL.Path = strings.ReplaceAll(r.URL.Path, "-v3", "-v2") }, func(r *http.Request) { r.URL.RawQuery = "token=x" }} {
		r := req()
		mutate(r)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusOK {
			t.Fatal("unprotected enrollment accepted")
		}
	}
	response = httptest.NewRecorder()
	h.ServeHTTP(response, req())
	if response.Code != http.StatusOK || currentCalls != 2 {
		t.Fatalf("guarded authorization %d calls=%d", response.Code, currentCalls)
	}
	var ack Ack
	if json.Unmarshal(response.Body.Bytes(), &ack) != nil || ack.Schema != AckSchema || !ack.Durable {
		t.Fatal("wrong acknowledgement")
	}
	// A revocation that arrives inside the serial commit guard cannot persist.
	s = store(t)
	h.Store = s
	h.CommitGuard = func(r *http.Request, e Expected, commit func() (Accepted, error)) (Accepted, error) {
		return Accepted{}, errors.New("custody fence revoked")
	}
	response = httptest.NewRecorder()
	h.ServeHTTP(response, req())
	if response.Code == http.StatusOK {
		t.Fatal("revoked commit acknowledged")
	}
	if _, err := s.Load(context.Background(), e.OperationUID); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("revoked commit persisted")
	}
}

func proofBytes(t *testing.T, c Config, a Accepted, nonce, address string) []byte {
	t.Helper()
	p := Proof{Schema: "fleet-runtime-proof/v3", Nonce: nonce, InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: a.Expected.ConfigDigest, BootID: "23456789-1234-1234-1234-123456789abc", InstalledDisk: c.Disk, EvidenceProfile: EvidenceProfile, OSID: "debian", OSVersionID: "12", Architecture: "x86_64", Firmware: "uefi", LocalConnectionAddress: address}
	p.Root.Source = "/dev/synthetic3"
	p.Root.UUID = a.Receipt.RootUUID
	p.Root.FSType = "ext4"
	p.Root.Options = "rw,relatime"
	raw, _ := json.Marshal(p)
	return append(raw, '\n')
}
func TestProofBootIdentityAndNoNetworkClaim(t *testing.T) {
	c, e, raw := fixture(t)
	a := accept(t, store(t), e, raw)
	nonce := strings.Repeat("c", 64)
	address := strings.Split(c.Network.Bindings[0].Addresses[0], "/")[0]
	proof := proofBytes(t, c, a, nonce, address)
	if _, err := ValidateProof(a, c, address, nonce, proof); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"network", "renderedFiles", "dhcp", "nonce"} {
		var obj map[string]any
		_ = json.Unmarshal(proof, &obj)
		if field == "dhcp" {
			obj[field] = map[string]any{"lifetimeSeconds": 3600}
		} else {
			obj[field] = nil
		}
		changed, _ := json.Marshal(obj)
		if _, err := ValidateProof(a, c, address, nonce, append(changed, '\n')); err == nil {
			t.Fatalf("accepted drift %s", field)
		}
	}
	if _, err := ValidateProof(a, c, "192.0.2.254", nonce, proof); err == nil {
		t.Fatal("unassigned target accepted")
	}
}

func TestPinnedSSHAndProofKeySeparation(t *testing.T) {
	for _, wrongHost := range []bool{false, true} {
		c, e, raw := fixture(t)
		proofSigner := signer(t, 4)
		c.ProofPublicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(proofSigner.PublicKey())))
		canonical, _ := c.Canonical()
		e.ConfigDigest = Hash(canonical)
		var r Receipt
		_ = json.Unmarshal(raw, &r)
		r.ConfigDigest = e.ConfigDigest
		raw, _ = json.Marshal(r)
		a := accept(t, store(t), e, raw)
		address := strings.Split(c.Network.Bindings[0].Addresses[0], "/")[0]
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			server := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
				if !bytes.Equal(k.Marshal(), proofSigner.PublicKey().Marshal()) {
					return nil, errors.New("wrong proof key")
				}
				return nil, nil
			}}
			host := signer(t, 3)
			if wrongHost {
				host = signer(t, 5)
			}
			server.AddHostKey(host)
			_, channels, requests, err := ssh.NewServerConn(conn, server)
			if err != nil {
				return
			}
			go ssh.DiscardRequests(requests)
			for incoming := range channels {
				channel, requests, err := incoming.Accept()
				if err != nil {
					return
				}
				for request := range requests {
					if request.Type != "exec" {
						_ = request.Reply(false, nil)
						continue
					}
					var payload struct{ Command string }
					_ = ssh.Unmarshal(request.Payload, &payload)
					nonce := strings.TrimPrefix(payload.Command, "fleet-runtime-proof-v3 ")
					_ = request.Reply(true, nil)
					_, _ = io.Copy(channel, bytes.NewReader(proofBytes(t, c, a, nonce, address)))
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					_ = channel.Close()
					return
				}
			}
		}()
		dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
		}
		_, err = verify(context.Background(), a, c, address, proofSigner, dial)
		_ = listener.Close()
		<-done
		if (err != nil) != wrongHost {
			t.Fatalf("host pin wrong=%v err=%v", wrongHost, err)
		}
		called := false
		_, err = verify(context.Background(), a, c, address, signer(t, 6), func(context.Context, string, string) (net.Conn, error) {
			called = true
			return nil, errors.New("unexpected dial")
		})
		if err == nil || called {
			t.Fatal("management/unapproved key used as proof signer")
		}
	}
}
