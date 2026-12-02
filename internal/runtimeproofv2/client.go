package runtimeproofv2

import (
	"bytes"
	"context"
	"errors"
	"golang.org/x/crypto/ssh"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"time"
)

type boundedOutput struct {
	bytes.Buffer
	overflow bool
}

func (output *boundedOutput) Write(raw []byte) (int, error) {
	if output.Len()+len(raw) > MaxBytes {
		output.overflow = true
		return 0, errors.New("SSH output limit exceeded")
	}
	return output.Buffer.Write(raw)
}

func Verify(ctx context.Context, accepted Accepted, config Config, address string, signer ssh.Signer) (Proof, error) {
	dialer := net.Dialer{}
	return verify(ctx, accepted, config, address, signer, dialer.DialContext)
}

func verify(ctx context.Context, accepted Accepted, config Config, address string, signer ssh.Signer, dial func(context.Context, string, string) (net.Conn, error)) (Proof, error) {
	var proof Proof
	if signer == nil || config.ProofPublicKey != strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) {
		return proof, errors.New("explicit SSH signer required")
	}
	parsedAddress, err := netip.ParseAddr(address)
	if err != nil || parsedAddress.IsUnspecified() || parsedAddress.IsMulticast() {
		return proof, errors.New("numeric IP target required")
	}
	if err := config.Validate(accepted.Expected); err != nil {
		return proof, err
	}
	target := false
	for _, binding := range config.Network.Bindings {
		for _, value := range binding.Addresses {
			prefix, err := netip.ParsePrefix(value)
			if err == nil && prefix.Addr() == parsedAddress {
				target = true
			}
		}
	}
	if !target {
		return proof, errors.New("SSH target is not an admitted static address")
	}
	receipt, err := ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || !reflect.DeepEqual(receipt, accepted.Receipt) || Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return proof, errors.New("invalid enrolled identity")
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(receipt.HostPublicKey))
	if err != nil {
		return proof, errors.New("invalid enrolled SSH key")
	}
	nonce, err := NewNonce()
	if err != nil {
		return proof, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	connection, err := dial(ctx, "tcp", net.JoinHostPort(address, "22"))
	if err != nil {
		return proof, errors.New("SSH connection unavailable")
	}
	defer connection.Close()
	deadline, _ := ctx.Deadline()
	if err := connection.SetDeadline(deadline); err != nil {
		return proof, err
	}
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	configuration := &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(key), HostKeyAlgorithms: []string{ssh.KeyAlgoED25519}, Timeout: 8 * time.Second}
	clientConnection, channels, requests, err := ssh.NewClientConn(connection, net.JoinHostPort(address, "22"), configuration)
	if err != nil {
		return proof, errors.New("pinned SSH authentication failed")
	}
	client := ssh.NewClient(clientConnection, channels, requests)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return proof, errors.New("SSH session unavailable")
	}
	defer session.Close()
	var output, diagnostics boundedOutput
	session.Stdout = &output
	session.Stderr = &diagnostics
	if err := session.Run(ChallengeCommand + " " + nonce); err != nil {
		return proof, errors.New("runtime proof command failed")
	}
	if output.overflow || diagnostics.overflow || diagnostics.Len() != 0 {
		return proof, errors.New("invalid runtime proof output")
	}
	return ValidateProof(accepted, config, address, nonce, output.Bytes())
}
