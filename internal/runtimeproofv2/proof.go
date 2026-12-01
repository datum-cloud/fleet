package runtimeproofv2

import (
	"bytes"
	"errors"
	"go.datum.net/fleet/internal/hostnetwork"
	"net/netip"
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
	InstalledDisk          string               `json:"installedDisk"`
	Network                hostnetwork.Resolved `json:"network"`
	RenderedFiles          map[string]string    `json:"renderedFiles"`
	LocalConnectionAddress string               `json:"localConnectionAddress"`
}

func ValidateProof(accepted Accepted, c Config, address, nonce string, raw []byte) (Proof, error) {
	var p Proof
	r, err := ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || r != accepted.Receipt || Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 || c.Validate(accepted.Expected) != nil {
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
	want, _ := Canonical(c.Network)
	got, _ := Canonical(p.Network)
	wf, _ := Canonical(c.RenderedFiles)
	gf, _ := Canonical(p.RenderedFiles)
	if p.Schema != "fleet-runtime-proof/v2" || p.Nonce != nonce || p.InstallationIncarnation != c.InstallationIncarnation || p.ImageDigest != c.ImageDigest || p.ConfigDigest != accepted.Expected.ConfigDigest || !uuidPattern.MatchString(p.BootID) || p.Root.UUID != r.RootUUID || p.Root.FSType != "ext4" || !strings.HasPrefix(p.Root.Source, "/dev/") || strings.Contains(p.Root.Source, "..") || !strings.Contains(","+p.Root.Options+",", ",rw,") || p.InstalledDisk != r.Disk || p.LocalConnectionAddress != address || !bytes.Equal(want, got) || !bytes.Equal(wf, gf) {
		return p, errors.New("static runtime evidence mismatch")
	}
	return p, nil
}
