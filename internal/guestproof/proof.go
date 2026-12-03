package guestproof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"go.datum.net/fleet/internal/runtimeproofv2"
)

const CommandPath = "/usr/local/libexec/fleet-runtime-proof"
const IdentitySchema = "fleet-runtime-identity/v3"

// Identity is retained by the installer; it is not admission authority.
type Identity struct {
	Schema                  string `json:"schema"`
	RootUUID                string `json:"rootUUID"`
	Disk                    string `json:"disk"`
	InstallationIncarnation string `json:"installationIncarnation"`
	ImageDigest             string `json:"imageDigest"`
	ConfigDigest            string `json:"configDigest"`
}

var challengePattern = regexp.MustCompile(`^` + regexp.QuoteMeta(runtimeproofv2.ChallengeCommand) + ` ([0-9a-f]{64})$`)
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var devicePattern = regexp.MustCompile(`^/dev/[A-Za-z0-9_.+-]+$`)

// Observe emits one newline-terminated v3 proof only after all observations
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
	osID, osVersionID, e := observeOS(o)
	if e != nil {
		return nil, e
	}
	architecture, e := command(ctx, o, "/usr/bin/uname", "-m")
	if e != nil || string(architecture) != "x86_64" {
		return nil, errors.New("architecture mismatch")
	}
	uefi, e := o.Exists("/sys/firmware/efi")
	if e != nil || !uefi {
		return nil, errors.New("UEFI boot required")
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
	diskType, e := command(ctx, o, "/usr/bin/lsblk", "-ndo", "TYPE", actual)
	if e != nil || string(diskType) != "disk" {
		return nil, errors.New("root parent is not a whole disk")
	}
	boot, e := read(o, "/proc/sys/kernel/random/boot_id")
	if e != nil {
		return nil, e
	}
	bootID := strings.TrimSpace(string(boot))
	if !uuidPattern.MatchString(bootID) {
		return nil, errors.New("invalid boot ID")
	}
	p := runtimeproofv2.Proof{Schema: runtimeproofv2.ProofSchema, Nonce: match[1], InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: id.ConfigDigest, BootID: bootID, InstalledDisk: id.Disk, EvidenceProfile: c.EvidenceProfile, OSID: osID, OSVersionID: osVersionID, Architecture: string(architecture), Firmware: "uefi", NetworkQualified: false, LocalConnectionAddress: fields[2]}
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
