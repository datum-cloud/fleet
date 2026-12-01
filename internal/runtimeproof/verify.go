package runtimeproof

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

type Proof struct {
	Schema                  string `json:"schema"`
	Nonce                   string `json:"nonce"`
	InstallationIncarnation string `json:"installationIncarnation"`
	ImageDigest             string `json:"imageDigest"`
	ConfigDigest            string `json:"configDigest"`
	BootID                  string `json:"bootID"`
	Root                    struct {
		Source  string `json:"source"`
		UUID    string `json:"uuid"`
		FSType  string `json:"fstype"`
		Options string `json:"options"`
	} `json:"root"`
	InstalledDisk string `json:"installedDisk"`
	NIC           struct {
		Name    string `json:"name"`
		MAC     string `json:"mac"`
		IfIndex int    `json:"ifindex"`
	} `json:"nic"`
	DHCP struct {
		Address         string          `json:"address"`
		PrefixLength    int             `json:"prefixLength"`
		ServerAddress   string          `json:"serverAddress"`
		LifetimeSeconds json.RawMessage `json:"lifetimeSeconds"`
	} `json:"dhcp"`
	Routes                 []map[string]json.RawMessage `json:"routes"`
	LocalConnectionAddress string                       `json:"localConnectionAddress"`
}

var noncePattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func NewNonce() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func ValidateProof(accepted Accepted, address, nonce string, raw []byte) (Proof, error) {
	var proof Proof
	receipt, err := ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || receipt != accepted.Receipt || Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return proof, errors.New("invalid enrolled identity")
	}
	parsedAddress, err := netip.ParseAddr(address)
	if err != nil || !parsedAddress.Is4() || parsedAddress.IsUnspecified() || parsedAddress.IsMulticast() || !noncePattern.MatchString(nonce) {
		return proof, errors.New("invalid verification target")
	}
	if len(raw) == 0 || len(raw) > MaxBytes || bytes.Count(raw, []byte("\n")) != 1 || raw[len(raw)-1] != '\n' {
		return proof, errors.New("proof must be one bounded JSON line")
	}
	if err := decode(raw, &proof); err != nil {
		return proof, err
	}
	if proof.Schema != "fleet-runtime-proof/v1" || proof.Nonce != nonce || proof.InstallationIncarnation != accepted.Expected.InstallationIncarnation || proof.ImageDigest != accepted.Expected.ImageDigest || proof.ConfigDigest != accepted.Expected.ConfigDigest || !uuidPattern.MatchString(proof.BootID) || proof.Root.UUID != receipt.RootUUID || proof.Root.FSType != "ext4" || !strings.HasPrefix(proof.Root.Source, "/dev/") || strings.Contains(proof.Root.Source, "..") || !strings.Contains(","+proof.Root.Options+",", ",rw,") || proof.InstalledDisk != receipt.Disk || proof.NIC.MAC != receipt.NICMAC || proof.NIC.Name == "" || proof.NIC.IfIndex <= 0 || proof.DHCP.Address != address || proof.LocalConnectionAddress != address || proof.DHCP.PrefixLength < 1 || proof.DHCP.PrefixLength > 32 {
		return proof, errors.New("runtime identity or network mismatch")
	}
	server, err := netip.ParseAddr(proof.DHCP.ServerAddress)
	if err != nil || !server.Is4() || server.IsUnspecified() || server.IsMulticast() {
		return proof, errors.New("invalid DHCP server evidence")
	}
	lifetimeText := string(proof.DHCP.LifetimeSeconds)
	if strings.HasPrefix(lifetimeText, `"`) {
		if json.Unmarshal(proof.DHCP.LifetimeSeconds, &lifetimeText) != nil {
			return proof, errors.New("invalid DHCP lifetime")
		}
	}
	lifetime, err := strconv.ParseUint(lifetimeText, 10, 32)
	if err != nil || lifetime == 0 {
		return proof, errors.New("DHCP lease is not live")
	}
	if len(proof.Routes) == 0 {
		return proof, errors.New("missing runtime routes")
	}
	for _, route := range proof.Routes {
		var device string
		if json.Unmarshal(route["dev"], &device) != nil || device != proof.NIC.Name {
			return proof, errors.New("route does not use selected NIC")
		}
		var destination string
		if json.Unmarshal(route["dst"], &destination) != nil {
			return proof, errors.New("invalid route destination")
		}
		if destination != "default" {
			if _, err := netip.ParsePrefix(destination); err != nil {
				if _, err := netip.ParseAddr(destination); err != nil {
					return proof, errors.New("invalid route destination")
				}
			}
		}
	}
	return proof, nil
}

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

func Verify(ctx context.Context, accepted Accepted, address string, signer ssh.Signer) (Proof, error) {
	dialer := net.Dialer{}
	return verify(ctx, accepted, address, signer, dialer.DialContext)
}

func verify(ctx context.Context, accepted Accepted, address string, signer ssh.Signer, dial func(context.Context, string, string) (net.Conn, error)) (Proof, error) {
	var proof Proof
	if signer == nil {
		return proof, errors.New("explicit SSH signer required")
	}
	parsedAddress, err := netip.ParseAddr(address)
	if err != nil || !parsedAddress.Is4() || parsedAddress.IsUnspecified() || parsedAddress.IsMulticast() {
		return proof, errors.New("numeric IPv4 target required")
	}
	receipt, err := ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || receipt != accepted.Receipt || Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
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
	if err := session.Run("fleet-runtime-proof " + nonce); err != nil {
		return proof, errors.New("runtime proof command failed")
	}
	if output.overflow || diagnostics.overflow || diagnostics.Len() != 0 {
		return proof, errors.New("invalid runtime proof output")
	}
	return ValidateProof(accepted, address, nonce, output.Bytes())
}
