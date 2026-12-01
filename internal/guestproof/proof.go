package guestproof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.datum.net/fleet/internal/networkd"
	"go.datum.net/fleet/internal/runtimeproofv2"
)

const CommandPath = "/usr/local/libexec/fleet-runtime-proof"
const IdentitySchema = "fleet-runtime-identity/v2"

// Identity is retained by the installer; it is not admission authority.
type Identity struct {
	Schema                  string `json:"schema"`
	RootUUID                string `json:"rootUUID"`
	Disk                    string `json:"disk"`
	InstallationIncarnation string `json:"installationIncarnation"`
	ImageDigest             string `json:"imageDigest"`
	ConfigDigest            string `json:"configDigest"`
}

var challengePattern = regexp.MustCompile(`^fleet-runtime-proof-v2 ([0-9a-f]{64})$`)
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var devicePattern = regexp.MustCompile(`^/dev/[A-Za-z0-9_.+-]+$`)

// Observe emits one newline-terminated v2 proof only after all observations
// agree. The caller must provide a bounded context. SSH supplies both strings.
func Observe(ctx context.Context, o Observer, original, connection string) ([]byte, error) {
	match := challengePattern.FindStringSubmatch(original)
	if match == nil {
		return nil, errors.New("invalid challenge")
	}
	if len(connection) > 1024 {
		return nil, errors.New("invalid SSH connection")
	}
	fields := strings.Fields(connection)
	if len(fields) != 4 {
		return nil, errors.New("invalid SSH connection")
	}
	for _, i := range []int{0, 2} {
		a, e := netip.ParseAddr(fields[i])
		if e != nil || a.IsUnspecified() || a.IsMulticast() || a.Zone() != "" {
			return nil, errors.New("invalid SSH address")
		}
	}
	for _, i := range []int{1, 3} {
		p, e := strconv.Atoi(fields[i])
		if e != nil || p < 1 || p > 65535 {
			return nil, errors.New("invalid SSH port")
		}
	}
	raw, e := read(o, "/etc/fleet-runtime-proof/config.json")
	if e != nil {
		return nil, e
	}
	var c runtimeproofv2.Config
	if e = decode(raw, &c, true); e != nil {
		return nil, e
	}
	canonical, e := c.Canonical()
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(raw, canonical) {
		return nil, errors.New("noncanonical retained config")
	}
	rendered, e := networkd.Render(c.Network)
	if e != nil {
		return nil, e
	}
	if len(rendered) != len(c.RenderedFiles) {
		return nil, errors.New("native rendered files mismatch")
	}
	for name, content := range rendered {
		if runtimeproofv2.Hash(content) != c.RenderedFiles[name] {
			return nil, errors.New("native rendered file hash mismatch")
		}
	}
	local := false
	for _, b := range c.Network.Bindings {
		for _, s := range b.Addresses {
			p, e := netip.ParsePrefix(s)
			if e == nil && p.Addr().String() == fields[2] {
				local = true
			}
		}
	}
	if !local {
		return nil, errors.New("SSH local address outside retained network")
	}
	var id Identity
	b, e := read(o, "/etc/fleet-runtime-proof/identity.json")
	if e != nil {
		return nil, e
	}
	if e = decode(b, &id, true); e != nil {
		return nil, e
	}
	var identityJSON any
	if e = decode(b, &identityJSON, false); e != nil {
		return nil, e
	}
	identityCanonical, _ := runtimeproofv2.Canonical(identityJSON)
	typedCanonical, _ := runtimeproofv2.Canonical(id)
	if !bytes.Equal(identityCanonical, typedCanonical) {
		return nil, errors.New("non-exact identity fields")
	}
	if id.Schema != IdentitySchema || !uuidPattern.MatchString(id.RootUUID) || id.Disk != c.Disk || id.InstallationIncarnation != c.InstallationIncarnation || id.ImageDigest != c.ImageDigest || id.ConfigDigest != runtimeproofv2.Hash(raw) {
		return nil, errors.New("retained identity mismatch")
	}
	if e = observeNetwork(ctx, o, c.Network); e != nil {
		return nil, e
	}
	files, e := observeFiles(o, c.RenderedFiles)
	if e != nil {
		return nil, e
	}
	var mounts struct {
		Filesystems []struct {
			Source  string `json:"source"`
			UUID    string `json:"uuid"`
			FSType  string `json:"fstype"`
			Options string `json:"options"`
		} `json:"filesystems"`
	}
	if e = commandJSON(ctx, o, &mounts, "/usr/bin/findmnt", "-J", "-o", "SOURCE,UUID,FSTYPE,OPTIONS", "/"); e != nil {
		return nil, e
	}
	if len(mounts.Filesystems) != 1 {
		return nil, errors.New("ambiguous root mount")
	}
	root := mounts.Filesystems[0]
	if root.UUID != id.RootUUID || root.FSType != "ext4" || !devicePattern.MatchString(root.Source) || !contains(strings.Split(root.Options, ","), "rw") || contains(strings.Split(root.Options, ","), "ro") {
		return nil, errors.New("root filesystem mismatch")
	}
	parent, e := command(ctx, o, "/usr/bin/lsblk", "-ndo", "PKNAME", root.Source)
	if e != nil {
		return nil, e
	}
	parentPath := "/dev/" + string(parent)
	if !devicePattern.MatchString(parentPath) {
		return nil, errors.New("ambiguous root disk ancestry")
	}
	actual, e := o.Resolve(parentPath)
	if e != nil {
		return nil, e
	}
	want, e := o.Resolve(id.Disk)
	if e != nil {
		return nil, e
	}
	if actual != want || !devicePattern.MatchString(actual) {
		return nil, errors.New("root disk mismatch")
	}
	boot, e := read(o, "/proc/sys/kernel/random/boot_id")
	if e != nil {
		return nil, e
	}
	bootID := strings.TrimSpace(string(boot))
	if !uuidPattern.MatchString(bootID) {
		return nil, errors.New("invalid boot ID")
	}
	p := runtimeproofv2.Proof{Schema: "fleet-runtime-proof/v2", Nonce: match[1], InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: id.ConfigDigest, BootID: bootID, InstalledDisk: id.Disk, Network: c.Network, RenderedFiles: files, LocalConnectionAddress: fields[2]}
	p.Root.Source = root.Source
	p.Root.UUID = root.UUID
	p.Root.FSType = root.FSType
	p.Root.Options = root.Options
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	out, e := json.Marshal(p)
	if e != nil {
		return nil, e
	}
	if len(out)+1 > MaxBytes {
		return nil, errors.New("proof exceeds bound")
	}
	return append(out, '\n'), nil
}
func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
func observeFiles(o Observer, want map[string]string) (map[string]string, error) {
	found := map[string]bool{}
	for _, dir := range []string{"/etc/systemd/network", "/run/systemd/network", "/usr/lib/systemd/network", "/usr/local/lib/systemd/network"} {
		names, e := o.ReadDir(dir)
		if e != nil {
			return nil, e
		}
		if len(names) > 4096 {
			return nil, errors.New("network directory exceeds bound")
		}
		for _, name := range names {
			if filepath.Base(name) != name {
				return nil, errors.New("invalid directory entry")
			}
			if strings.HasSuffix(name, ".network.d") || strings.HasSuffix(name, ".netdev.d") {
				return nil, errors.New("unexpected network drop-in")
			}
			if filepath.Ext(name) != ".network" && filepath.Ext(name) != ".netdev" {
				continue
			}
			if dir != "/etc/systemd/network" || want[name] == "" || found[name] {
				return nil, errors.New("competing network configuration")
			}
			found[name] = true
		}
	}
	if len(found) != len(want) {
		return nil, errors.New("missing network configuration")
	}
	got := map[string]string{}
	for name, digest := range want {
		b, e := read(o, "/etc/systemd/network/"+name)
		if e != nil {
			return nil, e
		}
		got[name] = runtimeproofv2.Hash(b)
		if got[name] != digest {
			return nil, errors.New("rendered file hash mismatch")
		}
	}
	return got, nil
}
