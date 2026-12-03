package guestproof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/runtimeproofv2"
)

type fixtureObserver struct {
	files    map[string][]byte
	exists   map[string]bool
	resolved map[string]string
	commands map[string][]byte
	calls    int
}

func (f *fixtureObserver) ReadFile(p string) ([]byte, error) {
	b, ok := f.files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}
func (f *fixtureObserver) Exists(p string) (bool, error) { return f.exists[p], nil }
func (f *fixtureObserver) Resolve(p string) (string, error) {
	s, ok := f.resolved[p]
	if !ok {
		return "", os.ErrNotExist
	}
	return s, nil
}
func (f *fixtureObserver) Command(ctx context.Context, p string, args ...string) ([]byte, error) {
	f.calls++
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	b, ok := f.commands[strings.Join(append([]string{p}, args...), " ")]
	if !ok {
		return nil, errors.New("unexpected command")
	}
	return b, nil
}
func js(v any) []byte {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	return b
}

const rootUUID = "12345678-1234-1234-1234-123456789abc"

func fixture(t *testing.T) (*fixtureObserver, runtimeproofv2.Config) {
	t.Helper()
	raw, e := os.ReadFile("../runtimeproofv2/testdata/config.json")
	if e != nil {
		t.Fatal(e)
	}
	var c runtimeproofv2.Config
	raw = bytes.TrimSpace(raw)
	if e = json.Unmarshal(raw, &c); e != nil {
		t.Fatal(e)
	}
	f := &fixtureObserver{files: map[string][]byte{}, exists: map[string]bool{}, resolved: map[string]string{c.Disk: "/dev/sda", "/dev/sda": "/dev/sda"}, commands: map[string][]byte{}}
	f.files["/etc/fleet-runtime-proof/config.json"] = raw
	f.files["/etc/fleet-runtime-proof/identity.json"] = js(Identity{IdentitySchema, rootUUID, c.Disk, c.InstallationIncarnation, c.ImageDigest, runtimeproofv2.Hash(raw)})
	f.files["/proc/sys/kernel/random/boot_id"] = []byte(rootUUID + "\n")
	f.files["/etc/os-release"] = []byte("ID=debian\nVERSION_ID=\"12\"\n")
	f.exists["/sys/firmware/efi"] = true
	f.commands["/usr/bin/uname -m"] = []byte("x86_64\n")
	f.commands["/usr/bin/lsblk -ndo TYPE /dev/sda"] = []byte("disk\n")
	f.commands["/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /"] = []byte(`{"filesystems":[{"source":"/dev/sda2","uuid":"` + rootUUID + `","fstype":"ext4","options":"rw,relatime"}]}`)
	f.commands["/usr/bin/lsblk -ndo PKNAME /dev/sda2"] = []byte("sda\n")
	return f, c
}
func run(f *fixtureObserver) ([]byte, error) {
	return Observe(context.Background(), f, "fleet-runtime-proof-v3 "+strings.Repeat("a", 64), "192.0.2.100 34567 192.0.2.10 22")
}
func TestObserveBootIdentity(t *testing.T) {
	f, c := fixture(t)
	raw, e := run(f)
	if e != nil {
		t.Fatal(e)
	}
	var p runtimeproofv2.Proof
	if e = json.Unmarshal(raw, &p); e != nil {
		t.Fatal(e)
	}
	if p.NetworkQualified || p.OSID != "debian" || p.OSVersionID != "12" || p.Architecture != "x86_64" || p.Firmware != "uefi" || p.Root.UUID != rootUUID || p.InstalledDisk != c.Disk || p.ConfigDigest != runtimeproofv2.Hash(f.files["/etc/fleet-runtime-proof/config.json"]) || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatal("incorrect witness")
	}
}
func TestRejectDrift(t *testing.T) {
	tests := map[string]func(*fixtureObserver){
		"wrong OS":             func(f *fixtureObserver) { f.files["/etc/os-release"] = []byte("ID=ubuntu\nVERSION_ID=12") },
		"wrong version":        func(f *fixtureObserver) { f.files["/etc/os-release"] = []byte("ID=debian\nVERSION_ID=13") },
		"duplicate OS ID":      func(f *fixtureObserver) { f.files["/etc/os-release"] = []byte("ID=debian\nID=debian\nVERSION_ID=12") },
		"oversize OS identity": func(f *fixtureObserver) { f.files["/etc/os-release"] = bytes.Repeat([]byte("#"), 16385) },
		"missing OS":           func(f *fixtureObserver) { delete(f.files, "/etc/os-release") },
		"wrong architecture":   func(f *fixtureObserver) { f.commands["/usr/bin/uname -m"] = []byte("aarch64") },
		"legacy boot":          func(f *fixtureObserver) { f.exists["/sys/firmware/efi"] = false },
		"partition parent":     func(f *fixtureObserver) { f.commands["/usr/bin/lsblk -ndo TYPE /dev/sda"] = []byte("part") },
		"wrong root UUID": func(f *fixtureObserver) {
			f.commands["/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /"] = bytes.ReplaceAll(f.commands["/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /"], []byte(rootUUID), []byte("wrong"))
		},
		"readonly root": func(f *fixtureObserver) {
			f.commands["/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /"] = bytes.ReplaceAll(f.commands["/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /"], []byte("rw,relatime"), []byte("ro,rw"))
		},
		"root disk":          func(f *fixtureObserver) { f.resolved["/dev/sda"] = "/dev/sdb" },
		"ambiguous ancestry": func(f *fixtureObserver) { f.commands["/usr/bin/lsblk -ndo PKNAME /dev/sda2"] = []byte("sda\nsdb") },
		"boot ID":            func(f *fixtureObserver) { f.files["/proc/sys/kernel/random/boot_id"] = []byte("unknown") },
		"identity unknown field": func(f *fixtureObserver) {
			f.files["/etc/fleet-runtime-proof/identity.json"] = bytes.Replace(f.files["/etc/fleet-runtime-proof/identity.json"], []byte(`"schema":`), []byte(`"unknown":1,"schema":`), 1)
		},
		"identity version": func(f *fixtureObserver) {
			f.files["/etc/fleet-runtime-proof/identity.json"] = bytes.ReplaceAll(f.files["/etc/fleet-runtime-proof/identity.json"], []byte("identity/v3"), []byte("identity/v1"))
		},
		"oversize command": func(f *fixtureObserver) {
			f.commands["/usr/bin/uname -m"] = bytes.Repeat([]byte(" "), MaxBytes+1)
		},
		"duplicate native field": func(f *fixtureObserver) {
			f.commands["/usr/bin/findmnt -J -o SOURCE,UUID,FSTYPE,OPTIONS /"] = []byte(`{"filesystems":[],"filesystems":[]}`)
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			f, _ := fixture(t)
			mutate(f)
			if raw, e := run(f); e == nil || len(raw) > 0 {
				t.Fatal("drift produced proof")
			}
		})
	}
}
func TestChallengeAndConnectionFailBeforeObservation(t *testing.T) {
	for i, original := range []string{"", "fleet-runtime-proof-v2 " + strings.Repeat("a", 64), "fleet-runtime-proof-v1 " + strings.Repeat("a", 64), "fleet-runtime-proof-v3 " + strings.Repeat("a", 64) + "\n", "fleet-runtime-proof-v3 " + strings.Repeat("A", 64)} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			f, _ := fixture(t)
			if _, e := Observe(context.Background(), f, original, "192.0.2.1 1 192.0.2.10 22"); e == nil || f.calls != 0 {
				t.Fatal("invalid challenge accepted")
			}
		})
	}
	f, _ := fixture(t)
	for _, connection := range []string{"", "192.0.2.1 0 192.0.2.10 22", "192.0.2.1 1 192.0.2.99 22"} {
		if _, e := Observe(context.Background(), f, "fleet-runtime-proof-v3 "+strings.Repeat("a", 64), connection); e == nil {
			t.Fatal("invalid connection accepted")
		}
	}
}
func TestCancelledObservation(t *testing.T) {
	f, _ := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if raw, e := Observe(ctx, f, "fleet-runtime-proof-v3 "+strings.Repeat("a", 64), "192.0.2.1 1 192.0.2.10 22"); e == nil || raw != nil {
		t.Fatal("cancelled observation succeeded")
	}
}

func TestProofMatchesExistingVerifier(t *testing.T) {
	f, c := fixture(t)
	raw, e := run(f)
	if e != nil {
		t.Fatal(e)
	}
	expected := runtimeproofv2.Expected{OperationUID: "synthetic-op", Fence: "1", InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: runtimeproofv2.Hash(f.files["/etc/fleet-runtime-proof/config.json"]), Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware}
	receipt := runtimeproofv2.Receipt{Schema: "fleet-installer-receipt/v3", InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: expected.ConfigDigest, HostPublicKey: c.ProofPublicKey, RootUUID: rootUUID, Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware, Installation: "flushed-unmounted", NextPowerAction: "Off"}
	receiptBytes := js(receipt)
	accepted := runtimeproofv2.Accepted{Expected: expected, Receipt: receipt, RawReceipt: receiptBytes, ReceiptSHA256: runtimeproofv2.Hash(receiptBytes)}
	if _, e = runtimeproofv2.ValidateProof(accepted, c, "192.0.2.10", strings.Repeat("a", 64), raw); e != nil {
		t.Fatal(e)
	}
}
func TestBoundsAndStrictJSON(t *testing.T) {
	var b boundedBuffer
	if _, e := b.Write(make([]byte, MaxBytes)); e != nil {
		t.Fatal(e)
	}
	if _, e := b.Write([]byte("x")); e == nil || b.Len() != MaxBytes {
		t.Fatal("output bound not enforced")
	}
	for _, raw := range []string{`{"schema":"x","schema":"y"}`, `{"schema":"x"} {}`, `{"unknown":1}`, `null trailing`} {
		var id Identity
		if e := decode([]byte(raw), &id, true); e == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	f, _ := fixture(t)
	f.files["/etc/fleet-runtime-proof/config.json"] = bytes.Repeat([]byte(" "), MaxBytes+1)
	if _, e := run(f); e == nil {
		t.Fatal("oversize file accepted")
	}
}

func TestV3DoesNotClaimInstalledNetworkIntegrity(t *testing.T) {
	observer, _ := fixture(t)
	observer.files["/etc/systemd/network/20-fleet-bond0.network"] = []byte("not approved network configuration")
	observer.files["/etc/unrelated-installed-file"] = []byte("modified")
	raw, err := run(observer)
	if err != nil {
		t.Fatal(err)
	}
	var proof map[string]any
	if err := json.Unmarshal(raw, &proof); err != nil {
		t.Fatal(err)
	}
	if proof["networkQualified"] != false || proof["network"] != nil || proof["renderedFiles"] != nil {
		t.Fatal("boot proof claimed network or filesystem integrity")
	}
}

func TestV3RejectsRetainedOldAndMixedConfig(t *testing.T) {
	for name, mutate := range map[string]func([]byte) []byte{
		"old config": func(raw []byte) []byte {
			return bytes.ReplaceAll(raw, []byte("fleet-runtime-config/v3"), []byte("fleet-runtime-config/v2"))
		},
		"old identity": func(raw []byte) []byte {
			return bytes.ReplaceAll(raw, []byte(IdentitySchema), []byte("fleet-runtime-identity/v2"))
		},
		"unknown config field": func(raw []byte) []byte {
			return bytes.Replace(raw, []byte(`"evidenceProfile":`), []byte(`"readback":"verified","evidenceProfile":`), 1)
		},
		"missing profile": func(raw []byte) []byte {
			return bytes.ReplaceAll(raw, []byte(`"evidenceProfile":"debian12-amd64-uefi-boot/v1",`), nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			observer, _ := fixture(t)
			for _, path := range []string{"/etc/fleet-runtime-proof/config.json", "/etc/fleet-runtime-proof/identity.json"} {
				observer.files[path] = mutate(observer.files[path])
			}
			if raw, err := run(observer); err == nil || raw != nil {
				t.Fatal("old or mixed evidence produced proof")
			}
		})
	}
}
