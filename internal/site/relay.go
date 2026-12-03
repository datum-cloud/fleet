package site

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// SSHRelay opens TCP connections from a host the site reaches over SSH, for
// a site with no route of its own to its BMCs. The relay carries bytes only:
// the Redfish client still accepts nothing but the BMC's pinned key, so the
// relay sees neither the credential nor the session.
//
// It holds one SSH connection and opens every destination as a channel of
// it, so a host that limits new SSH connections sees one.
type SSHRelay struct {
	// Endpoint is the relay's SSH address, "host:port".
	Endpoint string
	// HostKey is the relay's host key fingerprint, "SHA256:...".
	HostKey string
	User    string
	Signer  func(context.Context) (ssh.Signer, error)

	mu     sync.Mutex
	client *ssh.Client
}

// Dial connects to address from the relay.
func (r *SSHRelay) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" || r.Signer == nil {
		return nil, errors.New("site: the relay carries TCP for an enrolled identity")
	}
	// A held connection may have died while idle. Then the first attempt
	// fails without reaching the destination, and one reconnect follows.
	for range 2 {
		client, err := r.connection(ctx)
		if err != nil {
			return nil, err
		}
		conn, err := client.DialContext(ctx, network, address)
		if err == nil {
			return relayed{conn}, nil
		}
		var refused *ssh.OpenChannelError
		if errors.As(err, &refused) || ctx.Err() != nil {
			// The relay answered, or the caller gave up: reconnecting
			// would only add a connection.
			if ctx.Err() != nil {
				r.drop(client)
			}
			return nil, errors.New("site: the relay could not reach the destination")
		}
		r.drop(client)
	}
	return nil, errors.New("site: the relay is unavailable")
}

func (r *SSHRelay) connection(ctx context.Context) (*ssh.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client != nil {
		return r.client, nil
	}
	signer, err := r.Signer(ctx)
	if err != nil {
		return nil, errors.New("site: the relay identity is unavailable")
	}
	client, err := DialSSH(ctx, r.Endpoint, r.User, r.HostKey, signer)
	if err != nil {
		return nil, err
	}
	r.client = client
	return client, nil
}

// drop closes client and forgets it, unless a newer connection replaced it.
func (r *SSHRelay) drop(client *ssh.Client) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == client {
		r.client = nil
	}
	client.Close()
}

// DialSSH opens an SSH connection that accepts only the pinned host key,
// "SHA256:..." as ssh-keygen prints it.
func DialSSH(ctx context.Context, endpoint, user, hostKey string, signer ssh.Signer) (*ssh.Client, error) {
	// The enrollment pins one fingerprint, so the host's key type must not
	// depend on negotiation defaults: Ed25519 when the host has one.
	config := &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyAlgorithms: []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}, HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if hostKey == "" || ssh.FingerprintSHA256(key) != hostKey {
			return errors.New("SSH host key mismatch")
		}
		return nil
	}}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	raw, err := dialer.DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return nil, errors.New("site: SSH endpoint unavailable")
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	raw.SetDeadline(time.Now().Add(15 * time.Second))
	network, channels, requests, err := ssh.NewClientConn(raw, endpoint, config)
	if err != nil {
		raw.Close()
		return nil, errors.New("site: pinned SSH authentication failed")
	}
	raw.SetDeadline(time.Time{})
	return ssh.NewClient(network, channels, requests), nil
}

// relayed is one relayed connection. An SSH channel keeps no deadlines; the
// HTTP client's own timeout closes it.
type relayed struct{ net.Conn }

func (relayed) SetDeadline(time.Time) error      { return nil }
func (relayed) SetReadDeadline(time.Time) error  { return nil }
func (relayed) SetWriteDeadline(time.Time) error { return nil }
