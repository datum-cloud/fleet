package site

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

// relayHost is an SSH host that opens direct-tcpip channels to allowed.
type relayHost struct {
	listener    net.Listener
	signer      ssh.Signer
	allowed     string
	connections atomic.Int64
	// held are the accepted connections, so a test can cut them.
	held chan net.Conn
}

func newRelayHost(t *testing.T, allowed string) *relayHost {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host := &relayHost{listener: listener, signer: signer, allowed: allowed, held: make(chan net.Conn, 8)}
	t.Cleanup(func() { listener.Close() })
	go host.serve()
	return host
}

func (h *relayHost) serve() {
	for {
		raw, err := h.listener.Accept()
		if err != nil {
			return
		}
		h.connections.Add(1)
		h.held <- raw
		go func() {
			config := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				if meta.User() != "root" || !bytes.Equal(key.Marshal(), h.signer.PublicKey().Marshal()) {
					return nil, errors.New("wrong credential")
				}
				return nil, nil
			}}
			config.AddHostKey(h.signer)
			_, channels, requests, err := ssh.NewServerConn(raw, config)
			if err != nil {
				return
			}
			go ssh.DiscardRequests(requests)
			for incoming := range channels {
				var target struct {
					Address    string
					Port       uint32
					Originator string
					OriginPort uint32
				}
				if incoming.ChannelType() != "direct-tcpip" || ssh.Unmarshal(incoming.ExtraData(), &target) != nil || net.JoinHostPort(target.Address, itoa(target.Port)) != h.allowed {
					incoming.Reject(ssh.ConnectionFailed, "refused")
					continue
				}
				upstream, err := net.Dial("tcp", h.allowed)
				if err != nil {
					incoming.Reject(ssh.ConnectionFailed, "unreachable")
					continue
				}
				channel, requests, err := incoming.Accept()
				if err != nil {
					upstream.Close()
					continue
				}
				go ssh.DiscardRequests(requests)
				go func() { io.Copy(upstream, channel); upstream.Close() }()
				go func() { io.Copy(channel, upstream); channel.Close() }()
			}
		}()
	}
}

func itoa(port uint32) string {
	const digits = "0123456789"
	if port == 0 {
		return "0"
	}
	var out []byte
	for ; port > 0; port /= 10 {
		out = append([]byte{digits[port%10]}, out...)
	}
	return string(out)
}

// echo answers every connection with what it reads.
func echo(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(conn, conn); conn.Close() }()
		}
	}()
	return listener.Addr().String()
}

func roundTrip(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "ping" {
		t.Fatalf("relayed %q, %v", reply, err)
	}
}

func TestSSHRelay(t *testing.T) {
	destination := echo(t)
	host := newRelayHost(t, destination)
	relay := &SSHRelay{Endpoint: host.listener.Addr().String(), HostKey: ssh.FingerprintSHA256(host.signer.PublicKey()), User: "root", Signer: func(context.Context) (ssh.Signer, error) { return host.signer, nil }}
	ctx := context.Background()

	// Every destination is a channel of one SSH connection.
	for range 3 {
		conn, err := relay.Dial(ctx, "tcp", destination)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip(t, conn)
	}
	if got := host.connections.Load(); got != 1 {
		t.Fatalf("the relay opened %d SSH connections, want 1", got)
	}

	// A destination the relay refuses costs no reconnect.
	if _, err := relay.Dial(ctx, "tcp", "127.0.0.1:1"); err == nil {
		t.Fatal("a refused destination connected")
	}
	if got := host.connections.Load(); got != 1 {
		t.Fatalf("a refused destination opened SSH connection %d", got)
	}

	// A connection that died while idle is replaced once.
	(<-host.held).Close()
	conn, err := relay.Dial(ctx, "tcp", destination)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, conn)
	if got := host.connections.Load(); got != 2 {
		t.Fatalf("after a dead connection the relay holds SSH connection %d, want 2", got)
	}

	// Another host's key is never accepted.
	wrong := &SSHRelay{Endpoint: relay.Endpoint, HostKey: "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", User: "root", Signer: relay.Signer}
	if _, err := wrong.Dial(ctx, "tcp", destination); err == nil {
		t.Fatal("a relay with another host key was accepted")
	}
	if _, err := relay.Dial(ctx, "udp", destination); err == nil {
		t.Fatal("the relay carried a non-TCP network")
	}
}
