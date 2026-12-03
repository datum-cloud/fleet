package acceptancevm

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
)

func collectDiagnostics(ctx context.Context, accepted v2.Accepted, config v2.Config, signer ssh.Signer, endpoint, directory string) error {
	if signer == nil || config.Validate(accepted.Expected) != nil {
		return errors.New("diagnostic identity invalid")
	}
	public := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	allowed := false
	for _, key := range config.ManagementPublicKeys {
		allowed = allowed || key == public
	}
	if !allowed || public == config.ProofPublicKey {
		return errors.New("distinct synthetic management signer required")
	}
	receipt, err := v2.ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || !reflect.DeepEqual(receipt, accepted.Receipt) || v2.Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return errors.New("diagnostic receipt invalid")
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil || host != "127.0.0.1" {
		return errors.New("diagnostic loopback forward required")
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(receipt.HostPublicKey))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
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
	commands := []string{"/usr/sbin/ip -d -j link show", "/usr/sbin/ip -j address show", "/usr/sbin/ip -j -4 route show table all", "/usr/sbin/ip -j -6 route show table all", "/usr/sbin/ip -j -4 rule show", "/usr/sbin/ip -j -6 rule show", "/usr/bin/resolvectl status", "/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /", "/usr/bin/journalctl --boot --no-pager --unit=ssh --unit=systemd-networkd --unit=systemd-resolved --lines=80"}
	type result struct {
		Command     string `json:"command"`
		Output      string `json:"output"`
		Diagnostics string `json:"diagnostics"`
		Failed      bool   `json:"failed"`
	}
	results := []result{}
	for _, command := range commands {
		session, err := client.NewSession()
		if err != nil {
			return err
		}
		var output, diagnostics proofBuffer
		session.Stdout, session.Stderr = &output, &diagnostics
		err = session.Run(command)
		session.Close()
		results = append(results, result{Command: command, Output: output.String(), Diagnostics: diagnostics.String(), Failed: err != nil})
	}
	return writeEvidence(filepath.Join(directory, "runtime-diagnostics.json"), results)
}
