package acceptancevm

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"time"

	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
)

func verifyManagementAccess(ctx context.Context, accepted v2.Accepted, config v2.Config, signer ssh.Signer, endpoint string) error {
	if signer == nil || config.Validate(accepted.Expected) != nil {
		return errors.New("management identity invalid")
	}
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	allowed := false
	for _, key := range config.ManagementPublicKeys {
		allowed = allowed || key == public
	}
	if !allowed || public == config.ProofPublicKey {
		return errors.New("distinct admitted management signer required")
	}
	receipt, err := v2.ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || !reflect.DeepEqual(receipt, accepted.Receipt) || v2.Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return errors.New("management receipt invalid")
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil || host != "127.0.0.1" {
		return errors.New("management loopback forward required")
	}
	target := false
	for _, binding := range config.Network.Bindings {
		for _, address := range binding.Addresses {
			prefix, err := netip.ParsePrefix(address)
			target = target || (err == nil && prefix.Addr().String() == "10.0.2.15")
		}
	}
	if !target {
		return errors.New("management address not admitted")
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(receipt.HostPublicKey))
	if err != nil {
		return errors.New("invalid management host pin")
	}
	nonce, err := v2.NewNonce()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return err
	}
	defer connection.Close()
	deadline, _ := ctx.Deadline()
	connection.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { connection.Close() })
	defer stop()
	clientConnection, channels, requests, err := ssh.NewClientConn(connection, endpoint, &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(key), HostKeyAlgorithms: []string{ssh.KeyAlgoED25519}})
	if err != nil {
		return err
	}
	client := ssh.NewClient(clientConnection, channels, requests)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	var output, diagnostics proofBuffer
	session.Stdout, session.Stderr = &output, &diagnostics
	if err := session.Run("printf '%s\\n' '" + nonce + "' \"$SSH_CONNECTION\""); err != nil || diagnostics.Len() != 0 {
		return errors.New("management nonce command failed")
	}
	lines := strings.Split(output.String(), "\n")
	if len(lines) != 3 || lines[0] != nonce || lines[2] != "" {
		return errors.New("management nonce response mismatch")
	}
	connectionFields := strings.Fields(lines[1])
	if len(connectionFields) != 4 || connectionFields[2] != "10.0.2.15" || connectionFields[3] != "22" {
		return errors.New("management local address mismatch")
	}
	return ctx.Err()
}
