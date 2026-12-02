package acceptancevm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
)

func TestManagementAuthenticationAndChallenge(t *testing.T) {
	for _, scenario := range []string{"valid", "proof-key", "unknown-key", "wrong-host", "rejected-key", "wrong-nonce", "wrong-address", "stderr", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			config, signers, err := syntheticConfig(strings.Repeat("a", 64), "management-test")
			if err != nil {
				t.Fatal(err)
			}
			newSigner := func() ssh.Signer {
				_, private, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				signer, err := ssh.NewSignerFromKey(private)
				if err != nil {
					t.Fatal(err)
				}
				return signer
			}
			host := newSigner()
			canonical, _ := config.Canonical()
			expected := v2.Expected{OperationUID: "synthetic-management", Fence: "1", InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: v2.Hash(canonical), Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware}
			receipt := v2.Receipt{Schema: v2.ReceiptSchema, InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: expected.ConfigDigest, HostPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(host.PublicKey()))), RootUUID: "12345678-1234-1234-1234-123456789abc", Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware, Installation: v2.InstallationFlushedUnmounted, NextPowerAction: "Off"}
			raw, _ := json.Marshal(receipt)
			accepted := v2.Accepted{Expected: expected, Receipt: receipt, RawReceipt: raw, ReceiptSHA256: v2.Hash(raw)}
			signer := signers.management
			if scenario == "proof-key" {
				signer = signers.Signer
			}
			if scenario == "unknown-key" {
				signer = newSigner()
			}
			if scenario == "wrong-host" {
				host = newSigner()
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				defer connection.Close()
				connection.SetDeadline(time.Now().Add(3 * time.Second))
				serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
					if scenario == "rejected-key" || string(key.Marshal()) != string(signers.management.PublicKey().Marshal()) {
						return nil, os.ErrPermission
					}
					return nil, nil
				}}
				serverConfig.AddHostKey(host)
				server, channels, requests, err := ssh.NewServerConn(connection, serverConfig)
				if err != nil {
					return
				}
				defer server.Close()
				go ssh.DiscardRequests(requests)
				incoming, ok := <-channels
				if !ok {
					return
				}
				channel, requests, err := incoming.Accept()
				if err != nil {
					return
				}
				defer channel.Close()
				for request := range requests {
					var payload struct{ Command string }
					if request.Type != "exec" || ssh.Unmarshal(request.Payload, &payload) != nil {
						request.Reply(false, nil)
						continue
					}
					prefix, suffix := "printf '%s\\n' '", "' \"$SSH_CONNECTION\""
					if !strings.HasPrefix(payload.Command, prefix) || !strings.HasSuffix(payload.Command, suffix) {
						request.Reply(false, nil)
						return
					}
					nonce := strings.TrimSuffix(strings.TrimPrefix(payload.Command, prefix), suffix)
					if len(nonce) != 64 || strings.Trim(nonce, "0123456789abcdef") != "" {
						request.Reply(false, nil)
						return
					}
					request.Reply(true, nil)
					if scenario == "wrong-nonce" {
						nonce = "replayed"
					}
					address := "10.0.2.15"
					if scenario == "wrong-address" {
						address = "10.0.2.16"
					}
					if scenario == "stderr" {
						fmt.Fprintln(channel.Stderr(), "diagnostic")
					}
					fmt.Fprintf(channel, "%s\n10.0.2.2 43210 %s 22\n", nonce, address)
					channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					return
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			if scenario == "cancelled" {
				cancel()
			}
			err = verifyManagementAccess(ctx, accepted, config, signer, listener.Addr().String())
			cancel()
			listener.Close()
			<-done
			if (scenario == "valid") != (err == nil) {
				t.Fatalf("unexpected management result: %v", err)
			}
		})
	}
}
