package site

import (
	"context"
	"errors"
	"net"
	"time"

	"golang.org/x/crypto/ssh"
)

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
