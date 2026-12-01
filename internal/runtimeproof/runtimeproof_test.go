package runtimeproof

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func fixture(t *testing.T) (Expected, []byte, ssh.Signer) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	expected := Expected{OperationUID: "operation-synthetic", Fence: "fence-7", InstallationIncarnation: "installation-synthetic", ImageDigest: Hash([]byte("synthetic-image")), ConfigDigest: Hash([]byte("synthetic-config\n")), Disk: "/dev/disk/by-id/synthetic-disk", NICMAC: "02:00:00:00:00:01", Firmware: "uefi"}
	receipt := Receipt{Schema: "fleet-installer-receipt/v1", InstallationIncarnation: expected.InstallationIncarnation, ImageDigest: expected.ImageDigest, ConfigDigest: expected.ConfigDigest, HostPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), RootUUID: "12345678-1234-1234-1234-123456789abc", Disk: expected.Disk, NICMAC: expected.NICMAC, Firmware: expected.Firmware, Readback: "verified", NextPowerAction: "Off"}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return expected, raw, signer
}

func newStore(t *testing.T) *FileStore {
	t.Helper()
	store, err := NewFileStore(filepath.Join(t.TempDir(), "receipts"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestDurableAcceptanceConcurrentRetryAndRestart(t *testing.T) {
	expected, raw, _ := fixture(t)
	store := newStore(t)
	var wait sync.WaitGroup
	for range 12 {
		wait.Go(func() {
			other, err := NewFileStore(store.directory)
			if err != nil {
				t.Error(err)
				return
			}
			accepted, err := other.Accept(context.Background(), expected, raw)
			if err != nil || accepted.ReceiptSHA256 != Hash(raw) {
				t.Errorf("accept: %v", err)
			}
		})
	}
	wait.Wait()
	reopened, err := NewFileStore(store.directory)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := reopened.Load(context.Background(), expected.OperationUID)
	if err != nil || !bytes.Equal(accepted.RawReceipt, raw) {
		t.Fatalf("restart lost identity: %v", err)
	}
	if _, err := reopened.Accept(context.Background(), expected, append(raw, '\n')); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed bytes accepted: %v", err)
	}
	changed := expected
	changed.Fence = "fence-8"
	if _, err := reopened.Accept(context.Background(), changed, raw); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed fence accepted: %v", err)
	}
	changedReceipt := accepted.Receipt
	changedReceipt.RootUUID = "87654321-1234-1234-1234-123456789abc"
	changedRaw, _ := json.Marshal(changedReceipt)
	if _, err := reopened.Accept(context.Background(), expected, changedRaw); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed identity accepted: %v", err)
	}
	after, err := reopened.Load(context.Background(), expected.OperationUID)
	if err != nil || !bytes.Equal(after.RawReceipt, raw) {
		t.Fatalf("conflict changed identity: %v", err)
	}
}

func TestCorruptionAndUnsafeStorageRefused(t *testing.T) {
	expected, raw, _ := fixture(t)
	store := newStore(t)
	if _, err := store.Accept(context.Background(), expected, raw); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.path(expected.OperationUID), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Accept(context.Background(), expected, raw); err == nil {
		t.Fatal("corrupt identity silently replaced")
	}
	if err := os.Chmod(store.directory, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(store.directory); err == nil {
		t.Fatal("public store accepted")
	}
}

func TestEnrollmentTLSAuthorizationAndExactAck(t *testing.T) {
	expected, raw, _ := fixture(t)
	store := newStore(t)
	authorizer := BearerAuthorizer{EndpointPath: "/operations/operation-synthetic/enroll", Token: "synthetic-token", Expected: expected, Current: func(context.Context, Expected) error { return nil }}
	server := httptest.NewTLSServer(Handler{Store: store, Authorize: authorizer.Authorize})
	defer server.Close()
	config := ClientConfig{Endpoint: server.URL + authorizer.EndpointPath, Token: authorizer.Token, CAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})), Expected: expected}
	if err := Enroll(context.Background(), config, raw); err != nil {
		t.Fatal(err)
	}
	if err := Enroll(context.Background(), config, raw); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if err := Enroll(context.Background(), config, append(raw, '\n')); err == nil {
		t.Fatal("conflicting bytes accepted")
	}
	wrong := config
	wrong.Token = "wrong"
	if Enroll(context.Background(), wrong, raw) == nil {
		t.Fatal("wrong credential accepted")
	}
	wrong = config
	wrong.Endpoint += "/other"
	if Enroll(context.Background(), wrong, raw) == nil {
		t.Fatal("wrong operation endpoint accepted")
	}
	wrong = config
	wrong.CAPEM = ""
	if Enroll(context.Background(), wrong, raw) == nil {
		t.Fatal("missing trust accepted")
	}
	wrong = config
	wrong.Endpoint = strings.Replace(config.Endpoint, "https:", "http:", 1)
	if Enroll(context.Background(), wrong, raw) == nil {
		t.Fatal("cleartext enrollment accepted")
	}
}

func TestAuthorizationBeforeBodyAndClosedAdmission(t *testing.T) {
	expected, _, _ := fixture(t)
	calls := 0
	authorizer := BearerAuthorizer{EndpointPath: "/enroll", Token: "synthetic-token", Expected: expected, Current: func(context.Context, Expected) error { calls++; return errors.New("closed") }}
	handler := Handler{Store: newStore(t), Authorize: authorizer.Authorize}
	for _, token := range []string{"wrong", "synthetic-token"} {
		request := httptest.NewRequest(http.MethodPost, "https://example.test/enroll", strings.NewReader(strings.Repeat("x", MaxBytes+1)))
		request.TLS = &tls.ConnectionState{}
		request.Header.Set("Authorization", "Bearer "+token)
		writer := httptest.NewRecorder()
		handler.ServeHTTP(writer, request)
		if writer.Code != http.StatusUnauthorized {
			t.Fatalf("got %d", writer.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("admission accessed before authentication: %d", calls)
	}
}

func TestClientRejectsFalseAckAndRedirect(t *testing.T) {
	expected, raw, _ := fixture(t)
	for _, mode := range []string{"wrong-hash", "not-durable", "wrong-operation", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if mode == "redirect" {
					http.Redirect(writer, request, "/different", http.StatusTemporaryRedirect)
					return
				}
				ack := Ack{Schema: "fleet-enrollment-ack/v1", OperationUID: expected.OperationUID, InstallationIncarnation: expected.InstallationIncarnation, ReceiptSHA256: Hash(raw), Durable: true}
				switch mode {
				case "wrong-hash":
					ack.ReceiptSHA256 = Hash(nil)
				case "not-durable":
					ack.Durable = false
				case "wrong-operation":
					ack.OperationUID = "other"
				}
				_ = json.NewEncoder(writer).Encode(ack)
			}))
			defer server.Close()
			config := ClientConfig{Endpoint: server.URL + "/enroll", Token: "synthetic", Expected: expected, CAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))}
			if err := Enroll(context.Background(), config, raw); err == nil {
				t.Fatal("false acknowledgement accepted")
			}
		})
	}
}

func proofBytes(t *testing.T, accepted Accepted, nonce string) []byte {
	t.Helper()
	proof := Proof{Schema: "fleet-runtime-proof/v1", Nonce: nonce, InstallationIncarnation: accepted.Expected.InstallationIncarnation, ImageDigest: accepted.Expected.ImageDigest, ConfigDigest: accepted.Expected.ConfigDigest, BootID: "12345678-1234-1234-1234-123456789abc", InstalledDisk: accepted.Receipt.Disk, LocalConnectionAddress: "192.0.2.10"}
	proof.Root.Source = "/dev/sda2"
	proof.Root.UUID = accepted.Receipt.RootUUID
	proof.Root.FSType = "ext4"
	proof.Root.Options = "rw,relatime"
	proof.NIC.Name = "eth0"
	proof.NIC.MAC = accepted.Receipt.NICMAC
	proof.NIC.IfIndex = 2
	proof.DHCP.Address = "192.0.2.10"
	proof.DHCP.PrefixLength = 24
	proof.DHCP.ServerAddress = "192.0.2.1"
	proof.DHCP.LifetimeSeconds = json.RawMessage(`"60"`)
	proof.Routes = []map[string]json.RawMessage{{"dst": json.RawMessage(`"default"`), "dev": json.RawMessage(`"eth0"`), "gateway": json.RawMessage(`"192.0.2.1"`)}}
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	return append(raw, '\n')
}

func TestProofValidation(t *testing.T) {
	expected, raw, _ := fixture(t)
	accepted, err := newStore(t).Accept(context.Background(), expected, raw)
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	proof := proofBytes(t, accepted, nonce)
	if _, err := ValidateProof(accepted, "192.0.2.10", nonce, proof); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []struct{ before, after string }{{nonce, strings.Repeat("0", 64)}, {expected.NICMAC, "02:00:00:00:00:02"}, {accepted.Receipt.RootUUID, "87654321-1234-1234-1234-123456789abc"}, {"192.0.2.10", "192.0.2.11"}, {`"60"`, `"0"`}, {`"ext4"`, `"tmpfs"`}, {expected.Disk, "/dev/disk/by-id/other"}, {expected.ImageDigest, Hash(nil)}} {
		changed := bytes.ReplaceAll(proof, []byte(mutation.before), []byte(mutation.after))
		if _, err := ValidateProof(accepted, "192.0.2.10", nonce, changed); err == nil {
			t.Errorf("accepted mutated %s", mutation.before)
		}
	}
	for _, invalid := range [][]byte{bytes.TrimSpace(proof), append(append([]byte(nil), proof...), proof...), bytes.Repeat([]byte("x"), MaxBytes+1)} {
		if _, err := ValidateProof(accepted, "192.0.2.10", nonce, invalid); err == nil {
			t.Fatal("invalid output accepted")
		}
	}
}

func TestPinnedSSH(t *testing.T) {
	for _, mode := range []string{"valid", "wrong-host", "oversized", "stale-nonce", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			expected, raw, host := fixture(t)
			accepted, err := newStore(t).Accept(context.Background(), expected, raw)
			if err != nil {
				t.Fatal(err)
			}
			_, _, clientKey := fixture(t)
			if mode == "wrong-host" {
				_, _, host = fixture(t)
			}
			serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(metadata ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				if metadata.User() != "root" || !bytes.Equal(key.Marshal(), clientKey.PublicKey().Marshal()) {
					return nil, errors.New("unauthorized")
				}
				return nil, nil
			}}
			serverConfig.AddHostKey(host)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				defer connection.Close()
				_ = connection.SetDeadline(time.Now().Add(2 * time.Second))
				server, channels, requests, err := ssh.NewServerConn(connection, serverConfig)
				if err != nil {
					return
				}
				defer server.Close()
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					channel, requests, err := incoming.Accept()
					if err != nil {
						return
					}
					defer channel.Close()
					for request := range requests {
						if request.Type != "exec" {
							_ = request.Reply(false, nil)
							continue
						}
						var command struct{ Command string }
						if ssh.Unmarshal(request.Payload, &command) != nil {
							return
						}
						parts := strings.Split(command.Command, " ")
						if len(parts) != 2 || parts[0] != "fleet-runtime-proof" || !noncePattern.MatchString(parts[1]) {
							t.Error("unsafe SSH command")
							return
						}
						_ = request.Reply(true, nil)
						if mode == "timeout" {
							<-time.After(150 * time.Millisecond)
							return
						}
						output := proofBytes(t, accepted, parts[1])
						if mode == "oversized" {
							output = bytes.Repeat([]byte("x"), MaxBytes+1)
						}
						if mode == "stale-nonce" {
							output = proofBytes(t, accepted, strings.Repeat("0", 64))
						}
						_, _ = channel.Write(output)
						_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
						return
					}
				}
			}()
			dial := func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != "192.0.2.10:22" {
					t.Errorf("wrong target %s", address)
				}
				return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
			}
			ctx := context.Background()
			if mode == "timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			_, err = verify(ctx, accepted, "192.0.2.10", clientKey, dial)
			if (mode == "valid") != (err == nil) {
				t.Fatalf("unexpected verification result: %v", err)
			}
			<-done
		})
	}
}

func TestPrivateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrivateFile(path, 10); err != nil {
		t.Fatal(err)
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := PrivateFile(link, 10); err == nil {
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := PrivateFile(path, 10); err == nil {
		t.Fatal("public file accepted")
	}
}
