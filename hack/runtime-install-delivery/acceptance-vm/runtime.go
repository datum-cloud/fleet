package acceptancevm

import (
	"bytes"
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"time"

	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
)

type proofBuffer struct{ bytes.Buffer }

var errProofUnavailable = errors.New("proof transport not ready")

func (buffer *proofBuffer) Write(raw []byte) (int, error) {
	if buffer.Len()+len(raw) > v2.MaxBytes {
		return 0, errors.New("proof output exceeds bound")
	}
	return buffer.Buffer.Write(raw)
}

func verifyForwardedProof(ctx context.Context, accepted v2.Accepted, config v2.Config, signer ssh.Signer, endpoint, nonce string) (v2.Proof, error) {
	var empty v2.Proof
	if signer == nil || strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) != config.ProofPublicKey || config.Validate(accepted.Expected) != nil {
		return empty, errors.New("proof signer or config mismatch")
	}
	receipt, err := v2.ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || !reflect.DeepEqual(receipt, accepted.Receipt) || v2.Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return empty, errors.New("untrusted receipt")
	}
	if len(nonce) != 64 || strings.Trim(nonce, "0123456789abcdef") != "" {
		return empty, errors.New("invalid proof nonce")
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil || host != "127.0.0.1" {
		return empty, errors.New("loopback forward required")
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(receipt.HostPublicKey))
	if err != nil {
		return empty, errors.New("invalid enrolled host key")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return empty, errProofUnavailable
	}
	defer connection.Close()
	deadline, _ := ctx.Deadline()
	connection.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { connection.Close() })
	defer stop()
	clientConnection, channels, requests, err := ssh.NewClientConn(connection, endpoint, &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(key), HostKeyAlgorithms: []string{ssh.KeyAlgoED25519}})
	if err != nil {
		return empty, errProofUnavailable
	}
	client := ssh.NewClient(clientConnection, channels, requests)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return empty, errors.New("proof session unavailable")
	}
	defer session.Close()
	var output, diagnostics proofBuffer
	session.Stdout, session.Stderr = &output, &diagnostics
	if session.Run(v2.ChallengeCommand+" "+nonce) != nil || diagnostics.Len() != 0 {
		return empty, errors.New("proof command failed")
	}
	return v2.ValidateProof(accepted, config, "10.0.2.15", nonce, output.Bytes())
}
