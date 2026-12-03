package runtimeproofv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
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
	InstalledDisk          string `json:"installedDisk"`
	EvidenceProfile        string `json:"evidenceProfile"`
	OSID                   string `json:"osID"`
	OSVersionID            string `json:"osVersionID"`
	Architecture           string `json:"architecture"`
	Firmware               string `json:"firmware"`
	NetworkQualified       bool   `json:"networkQualified"`
	LocalConnectionAddress string `json:"localConnectionAddress"`
}

func ValidateProof(accepted Accepted, c Config, address, nonce string, raw []byte) (Proof, error) {
	var p Proof
	r, err := ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || !reflect.DeepEqual(r, accepted.Receipt) || Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 || c.Validate(accepted.Expected) != nil {
		return p, errors.New("invalid enrolled static identity")
	}
	a, err := netip.ParseAddr(address)
	if err != nil || a.IsUnspecified() || a.IsMulticast() || !noncePattern.MatchString(nonce) {
		return p, errors.New("invalid challenge target")
	}
	target := false
	for _, b := range c.Network.Bindings {
		for _, s := range b.Addresses {
			prefix, e := netip.ParsePrefix(s)
			if e == nil && prefix.Addr() == a {
				target = true
			}
		}
	}
	if !target || len(raw) == 0 || len(raw) > MaxBytes || bytes.Count(raw, []byte("\n")) != 1 || raw[len(raw)-1] != '\n' {
		return p, errors.New("invalid static proof")
	}
	if err := decode(raw, &p); err != nil {
		return p, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || string(bytes.TrimSpace(fields["networkQualified"])) != "false" {
		return p, errors.New("networkQualified must be explicitly false")
	}
	if p.Schema != ProofSchema || p.EvidenceProfile != c.EvidenceProfile || p.OSID != "debian" || p.OSVersionID != "12" || p.Architecture != "x86_64" || p.Firmware != "uefi" || p.NetworkQualified || p.Nonce != nonce || p.InstallationIncarnation != c.InstallationIncarnation || p.ImageDigest != c.ImageDigest || p.ConfigDigest != accepted.Expected.ConfigDigest || !uuidPattern.MatchString(p.BootID) || p.Root.UUID != r.RootUUID || p.Root.FSType != "ext4" || !regexp.MustCompile(`^/dev/[A-Za-z0-9_.+-]+$`).MatchString(p.Root.Source) || strings.Contains(p.Root.Source, "..") || !strings.Contains(","+p.Root.Options+",", ",rw,") || strings.Contains(","+p.Root.Options+",", ",ro,") || p.InstalledDisk != r.Disk || p.LocalConnectionAddress != address {
		return p, errors.New("static runtime evidence mismatch")
	}
	return p, nil
}
