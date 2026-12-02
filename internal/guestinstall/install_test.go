package guestinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v2 "go.datum.net/fleet/internal/runtimeproofv2"
)

func temporary(t *testing.T) string {
	t.Helper()
	p, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func archive(t *testing.T, headers ...*tar.Header) string {
	t.Helper()
	p := filepath.Join(temporary(t), "rootfs.tar.gz")
	f, e := os.Create(p)
	if e != nil {
		t.Fatal(e)
	}
	gz := gzip.NewWriter(f)
	tr := tar.NewWriter(gz)
	for _, h := range headers {
		if e = tr.WriteHeader(h); e != nil {
			t.Fatal(e)
		}
		if h.Size > 0 {
			if _, e = tr.Write(bytes.Repeat([]byte{'x'}, int(h.Size))); e != nil {
				t.Fatal(e)
			}
		}
	}
	for _, close := range []func() error{tr.Close, gz.Close, f.Close} {
		if e = close(); e != nil {
			t.Fatal(e)
		}
	}
	return p
}
func fixture(t *testing.T) (Document, Bootstrap) {
	t.Helper()
	raw, e := os.ReadFile("../runtimeproofv2/testdata/config.json")
	if e != nil {
		t.Fatal(e)
	}
	var c v2.Config
	if e = Decode(raw, &c); e != nil {
		t.Fatal(e)
	}
	raw, e = c.Canonical()
	if e != nil {
		t.Fatal(e)
	}
	expected := v2.Expected{OperationUID: "synthetic-operation", Fence: "7", InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: v2.Hash(raw), Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware}
	b := Bootstrap{Origin: "https://localhost", OperationKey: strings.TrimPrefix(v2.Hash([]byte(expected.OperationUID)), "sha256:")[:16], Token: strings.Repeat("a", 64), CAFile: "/run/ca.pem"}
	return Document{Schema: "fleet-runtime-install/v3", Expected: expected, Config: c, EnrollmentURL: b.Origin + "/runtime-enroll-v3/" + b.OperationKey}, b
}
func TestInstallerRejectsUnsupportedFirmwareBeforeEffects(t *testing.T) {
	for _, firmware := range []string{"bios", "unknown", "", "UEFI"} {
		t.Run(firmware, func(t *testing.T) {
			doc, _ := fixture(t)
			doc.Config.Firmware = firmware
			doc.Expected.Firmware = firmware
			unexpected := func() {
				t.Fatal("unsupported firmware reached installer effects")
			}
			installer := Installer{
				Exec: func(context.Context, []byte, string, ...string) ([]byte, error) {
					unexpected()
					return nil, nil
				},
				ResolveDisk: func(string) (string, error) {
					unexpected()
					return "", nil
				},
				AuthorizeExecution: func(context.Context) error { unexpected(); return nil },
				Enroll:             func(context.Context, []byte) error { unexpected(); return nil },
			}
			actions := &observedActions{InstallationActions: debianActions{exec: installer.Exec}}
			installer.Actions = actions
			base := temporary(t)
			err := installer.Install(context.Background(), doc, filepath.Join(base, "absent.tar.gz"), filepath.Join(base, "target"))
			if err == nil || err.Error() != "unsupported installation firmware: UEFI required" {
				t.Fatalf("expected early firmware refusal, got %v", err)
			}
			if len(actions.calls) != 0 {
				t.Fatalf("unsupported firmware reached backend: %v", actions.calls)
			}
			entries, err := os.ReadDir(base)
			if err != nil || len(entries) != 0 {
				t.Fatalf("unsupported firmware created target or receipt: entries=%v err=%v", entries, err)
			}
		})
	}
}

func TestStrictDocuments(t *testing.T) {
	for _, raw := range []string{`{"origin":"a","origin":"b"}`, `{"unknown":1}`, `{} {}`, `{"origin":null,"token":false}`, strings.Repeat(" ", v2.MaxBytes+1)} {
		var b Bootstrap
		if Decode([]byte(raw), &b) == nil {
			t.Fatalf("accepted %q", raw[:min(len(raw), 80)])
		}
	}
	d, b := fixture(t)
	if _, e := d.Validate(b); e != nil {
		t.Fatal(e)
	}
	d.Expected.Fence = "0"
	if _, e := d.Validate(b); e == nil {
		t.Fatal("invalid fence accepted")
	}
}
func TestBootstrapRejectsDestinations(t *testing.T) {
	_, b := fixture(t)
	for _, origin := range []string{"http://localhost", "https://user@localhost", "https://localhost/", "https://localhost?", "https://localhost#x", "https://localhost:0", "https://localhost\n"} {
		b.Origin = origin
		if b.Validate() == nil {
			t.Fatalf("accepted %q", origin)
		}
	}
}
func TestArchivePreflight(t *testing.T) {
	for _, headers := range [][]*tar.Header{
		{{Name: "../escape", Mode: 0644, Typeflag: tar.TypeReg}},
		{{Name: "etc", Typeflag: tar.TypeSymlink, Linkname: "/etc"}},
		{{Name: "usr/lib/systemd/network/vendor.network", Typeflag: tar.TypeReg}},
		{{Name: "other", Typeflag: tar.TypeSymlink, Linkname: "/tmp"}, {Name: "other/file", Typeflag: tar.TypeReg}},
		{{Name: "hard", Typeflag: tar.TypeLink, Linkname: "etc/passwd"}},
		{{Name: "node", Typeflag: tar.TypeChar}},
	} {
		if PreflightArchive(archive(t, headers...)) == nil {
			t.Fatal("unsafe archive accepted")
		}
	}
	if e := PreflightArchive(archive(t, &tar.Header{Name: "etc/hostname", Mode: 0644, Typeflag: tar.TypeReg, Size: 1})); e != nil {
		t.Fatal(e)
	}
}
func TestConfigureSeparatesKeysAndRefusesConflicts(t *testing.T) {
	d, _ := fixture(t)
	root := temporary(t)
	if e := Configure(root, d.Config, "12345678-1234-1234-1234-123456789abc"); e != nil {
		t.Fatal(e)
	}
	keys, e := os.ReadFile(filepath.Join(root, "root/.ssh/authorized_keys"))
	if e != nil {
		t.Fatal(e)
	}
	want := strings.Join(d.Config.ManagementPublicKeys, "\n") + "\nrestrict,command=\"/usr/local/libexec/fleet-runtime-proof\" " + d.Config.ProofPublicKey + "\n"
	if string(keys) != want {
		t.Fatal("key authority changed")
	}
	raw, e := os.ReadFile(filepath.Join(root, "etc/fleet-runtime-proof/identity.json"))
	if e != nil {
		t.Fatal(e)
	}
	var identity map[string]string
	if e = json.Unmarshal(raw, &identity); e != nil {
		t.Fatal(e)
	}
	if identity["schema"] != "fleet-runtime-identity/v3" || identity["configDigest"] != d.Expected.ConfigDigest {
		t.Fatal("identity differs")
	}
	if e = Configure(root, d.Config, "12345678-1234-1234-1234-123456789abc"); e == nil {
		t.Fatal("existing network policy accepted")
	}
	root = temporary(t)
	if e = os.MkdirAll(filepath.Join(root, "etc/ssh"), 0755); e != nil {
		t.Fatal(e)
	}
	outside := filepath.Join(temporary(t), "outside")
	if e = os.WriteFile(outside, []byte("safe"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink(outside, filepath.Join(root, "etc/ssh/sshd_config")); e != nil {
		t.Fatal(e)
	}
	if e = Configure(root, d.Config, "12345678-1234-1234-1234-123456789abc"); e == nil {
		t.Fatal("output symlink accepted")
	}
	raw, _ = os.ReadFile(outside)
	if string(raw) != "safe" {
		t.Fatal("outside modified")
	}
}
func TestDeliveryTLSOriginRedirectAndAck(t *testing.T) {
	doc, b := fixture(t)
	mode := "config"
	requests := 0
	var receipt []byte
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Authorization") != "Bearer "+b.Token {
			t.Error("missing capability")
		}
		switch mode {
		case "redirect":
			http.Redirect(w, r, "https://example.invalid/", 302)
		case "large":
			_, _ = w.Write(bytes.Repeat([]byte{' '}, v2.MaxBytes+1))
		case "ack", "badack":
			ack := v2.Ack{Schema: "fleet-enrollment-ack/v3", OperationUID: doc.Expected.OperationUID, InstallationIncarnation: doc.Expected.InstallationIncarnation, ReceiptSHA256: v2.Hash(receipt), Durable: mode == "ack"}
			_ = json.NewEncoder(w).Encode(ack)
		default:
			_ = json.NewEncoder(w).Encode(doc)
		}
	}))
	defer server.Close()
	b.Origin = server.URL
	doc.EnrollmentURL = b.Origin + "/runtime-enroll-v3/" + b.OperationKey
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, e := NewDelivery(b, ca)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = client.Config(context.Background()); e != nil {
		t.Fatal(e)
	}
	before := requests
	if _, e = client.request(context.Background(), b.Origin+".evil/config", nil); e == nil || requests != before {
		t.Fatal("cross-origin request allowed")
	}
	for _, m := range []string{"redirect", "large"} {
		mode = m
		if _, e = client.Config(context.Background()); e == nil {
			t.Fatalf("accepted %s", m)
		}
	}
	r := v2.Receipt{Schema: "fleet-installer-receipt/v3", InstallationIncarnation: doc.Expected.InstallationIncarnation, ImageDigest: doc.Expected.ImageDigest, ConfigDigest: doc.Expected.ConfigDigest, HostPublicKey: doc.Config.ProofPublicKey, RootUUID: "12345678-1234-1234-1234-123456789abc", Disk: doc.Expected.Disk, BootPermanentMAC: doc.Expected.BootPermanentMAC, Firmware: doc.Expected.Firmware, Installation: v2.InstallationFlushedUnmounted, NextPowerAction: "Off"}
	receipt, _ = json.Marshal(r)
	mode = "badack"
	if client.Enroll(context.Background(), doc, receipt) == nil {
		t.Fatal("nondurable ack accepted")
	}
	mode = "ack"
	if e = client.Enroll(context.Background(), doc, receipt); e != nil {
		t.Fatal(e)
	}
}
func TestInstallerEffectBoundaries(t *testing.T) {
	for _, failure := range []string{"digest", "artifact-digest", "unsafe-archive", "NIC", "mounted", "late-mounted", "late-active", "late-size", "late-resolver-error", "late-lsblk-error", "late-lsblk-json", "late-size-error", "late-size-invalid", "mapping", "stale", "missing-actions", "prepare-action", "cancel-action", "extract-action", "bootloader-action", "flush", "completion-sync", "completion-unmount", "enrollment", "mount-uncertain", "unmount-busy", "none", "prepared"} {
		t.Run(failure, func(t *testing.T) {
			withPreparation := failure == "prepared"
			if withPreparation {
				failure = "none"
			}
			doc, _ := fixture(t)
			artifact := archive(t)
			if failure == "unsafe-archive" {
				artifact = archive(t, &tar.Header{Name: "../outside-target", Mode: 0644, Typeflag: tar.TypeReg})
			}
			digest, _ := digestFile(artifact)
			doc.Config.ImageDigest = digest
			doc.Expected.ImageDigest = digest
			var devices *mockPreparation
			if withPreparation {
				_, plan, backend := preparationFixture()
				devices = backend
				observation := devices.observations[plan.Targets[0].ByID]
				observation.Path = "/dev/fake"
				devices.observations[plan.Targets[0].ByID] = observation
				doc.Config.DiskPreparation = plan
				doc.Config.Disk = plan.Targets[0].ByID
				doc.Expected.Disk = doc.Config.Disk
				doc.Expected.PreparationEvidenceDigest = v2.PreparationEvidenceDigest(plan.Completions())
			}
			canonical, e := doc.Config.Canonical()
			if e != nil {
				t.Fatal(e)
			}
			doc.Expected.ConfigDigest = v2.Hash(canonical)
			if failure == "artifact-digest" {
				if err := os.WriteFile(artifact, []byte("wrong artifact"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "digest" {
				doc.Expected.ImageDigest = v2.Hash([]byte("other"))
			}
			base := temporary(t)
			root := filepath.Join(base, "target")
			mountFailure := failure == "mount-uncertain" || failure == "unmount-busy"
			sentinel := filepath.Join(root, "sentinel")
			sysnet := filepath.Join(base, "net")
			if e = os.Mkdir(sysnet, 0755); e != nil {
				t.Fatal(e)
			}
			for _, p := range doc.Config.Network.PhysicalLinks {
				if e = os.MkdirAll(filepath.Join(sysnet, p.Name, "device"), 0755); e != nil {
					t.Fatal(e)
				}
			}
			var commands []string
			enrolled := false
			authorizations := 0
			resolves := 0
			diskChecks := 0
			injectedErr := errors.New("injected disk observation failure")
			installer := Installer{SysNet: sysnet, ResolveDisk: func(string) (string, error) {
				resolves++
				if failure == "late-resolver-error" && resolves > 1 {
					return "", injectedErr
				}
				if failure == "mapping" && resolves > 1 {
					return "/dev/changed", nil
				}
				return "/dev/fake", nil
			}, AuthorizeExecution: func(context.Context) error {
				authorizations++
				if authorizations > 1 {
					t.Fatal("execution authorization repeated")
				}
				if failure == "stale" {
					return errors.New("stale")
				}
				return nil
			}, Enroll: func(_ context.Context, raw []byte) error {
				if _, e := v2.ParseReceipt(doc.Expected, raw); e != nil {
					return e
				}
				enrolled = true
				if failure == "enrollment" {
					return errors.New("unacknowledged")
				}
				return nil
			}}
			installer.Exec = func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
				commands = append(commands, name)
				switch name {
				case "mount":
					if mountFailure {
						if err := os.WriteFile(sentinel, []byte("preserved"), 0600); err != nil {
							return nil, err
						}
						if failure == "mount-uncertain" {
							return nil, errors.New("mount completion unknown")
						}
					}
				case "sync":
					if failure == "completion-sync" {
						return nil, errors.New("sync failed")
					}
				case "umount":
					if failure == "completion-unmount" {
						return nil, errors.New("unmount failed")
					}
					if mountFailure {
						return nil, errors.New("device busy")
					}
				case "ethtool":
					for _, p := range doc.Config.Network.PhysicalLinks {
						if args[1] == p.Name {
							mac := p.PermanentMAC
							if failure == "NIC" {
								mac = "missing"
							}
							return []byte("Permanent address: " + mac), nil
						}
					}
				case "lsblk":
					diskChecks++
					if diskChecks > 1 {
						switch failure {
						case "late-lsblk-error":
							return nil, injectedErr
						case "late-lsblk-json":
							return []byte(`{"blockdevices":`), nil
						}
					}
					mounts := "[null]"
					if failure == "mounted" || (failure == "late-mounted" && diskChecks > 1) {
						mounts = `["/"]`
					}
					if failure == "late-active" && diskChecks > 1 {
						return []byte(`{"blockdevices":[{"path":"/dev/fake","type":"disk","mountpoints":[null],"children":[{"type":"crypt","mountpoints":[null]}]}]}`), nil
					}
					return []byte(`{"blockdevices":[{"path":"/dev/fake","type":"disk","mountpoints":` + mounts + `}]}`), nil
				case "blockdev":
					if failure == "flush" && args[0] == "--flushbufs" {
						return nil, errors.New("disk flush failed")
					}
					if args[0] == "--getsize64" {
						if diskChecks > 1 {
							switch failure {
							case "late-size-error":
								return nil, injectedErr
							case "late-size-invalid":
								return []byte("unknown"), nil
							}
						}
						if failure == "late-size" && diskChecks > 1 {
							return []byte("1024"), nil
						}
						return []byte("8589934592"), nil
					}
				case "blkid":
					return []byte("12345678-1234-1234-1234-123456789abc"), nil
				case "chroot":
					if failure == "unmount-busy" && args[1] == "update-initramfs" {
						return nil, errors.New("injected installation failure after bind mounts")
					}
					if args[1] == "ssh-keygen" {
						return nil, os.WriteFile(filepath.Join(root, "etc/ssh/ssh_host_ed25519_key.pub"), []byte(doc.Config.ProofPublicKey+" generated\n"), 0644)
					}
				}
				return nil, nil
			}
			actionFailure := strings.HasSuffix(failure, "-action")
			actionErr := errors.New("injected action failure")
			if failure == "cancel-action" {
				actionErr = context.Canceled
			}
			actions := &observedActions{InstallationActions: debianActions{exec: installer.Exec}, failure: failure, err: actionErr}
			if failure != "missing-actions" {
				installer.Actions = actions
			}
			if withPreparation {
				installer.Preparation = devices
				installer.ResolveDisk = func(path string) (string, error) { return devices.observations[path].Path, nil }
				installer.Actions = debianActions{exec: installer.Exec}
			}
			e = installer.Install(context.Background(), doc, artifact, root)
			if failure == "none" && authorizations != 1 {
				t.Fatalf("authorization count: %d", authorizations)
			}
			if failure == "artifact-digest" || failure == "unsafe-archive" {
				if err := doc.Config.Validate(doc.Expected); err != nil {
					t.Fatalf("fixture rejected before artifact validation: %v", err)
				}
				if failure == "artifact-digest" && (e == nil || e.Error() != "artifact digest mismatch") {
					t.Fatalf("expected artifact hash refusal, got %v", e)
				}
				if failure == "unsafe-archive" {
					actual, err := digestFile(artifact)
					if err != nil || actual != doc.Expected.ImageDigest || PreflightArchive(artifact) == nil {
						t.Fatalf("unsafe archive fixture did not reach archive validation: digest=%s err=%v", actual, err)
					}
				}
			}
			if actionFailure {
				if !errors.Is(e, actionErr) || enrolled {
					t.Fatalf("action failure was hidden or enrolled: err=%v enrolled=%t", e, enrolled)
				}
				wantCalls := 1
				if failure == "extract-action" {
					wantCalls = 2
				} else if failure == "bootloader-action" {
					wantCalls = 3
				}
				if len(actions.calls) != wantCalls {
					t.Fatalf("action retried or continued after failure: %v", actions.calls)
				}
			}
			if mountFailure {
				removeEmptyWorkDirectory(base)
				contents, err := os.ReadFile(sentinel)
				if err != nil || string(contents) != "preserved" || !strings.Contains(strings.Join(commands, ","), "umount") {
					t.Fatalf("uncertain mount cleanup lost data or skipped unmount: contents=%q err=%v commands=%v", contents, err, commands)
				}
				if enrolled {
					t.Fatal("uncertain mount enrolled")
				}
			}
			if (e == nil) != (failure == "none") {
				t.Fatalf("failure=%s err=%v commands=%v", failure, e, commands)
			}
			if (failure == "late-lsblk-error" || failure == "late-size-error") && !errors.Is(e, injectedErr) {
				t.Fatalf("disk observation error not propagated: %v", e)
			}
			if strings.HasPrefix(failure, "late-") {
				wantChecks := 2
				if failure == "late-resolver-error" {
					wantChecks = 1
				}
				if resolves != 2 || diskChecks != wantChecks {
					t.Fatalf("late guard not reached: resolves=%d diskChecks=%d", resolves, diskChecks)
				}
			}
			destructive := false
			off := false
			for _, name := range commands {
				destructive = destructive || name == "sfdisk"
				off = off || name == "systemctl"
			}
			if failure != "none" && off {
				t.Fatal("failure powered off")
			}
			if failure == "none" && (!off || !enrolled) {
				t.Fatal("success missing acknowledgment or off")
			}
			if failure != "none" && failure != "flush" && failure != "completion-sync" && failure != "completion-unmount" && failure != "enrollment" && !mountFailure && !actionFailure && destructive {
				t.Fatal("preflight failure reached disk writes")
			}
			if failure != "none" && failure != "flush" && failure != "completion-sync" && failure != "completion-unmount" && failure != "enrollment" && !mountFailure && !actionFailure {
				if len(actions.calls) != 0 {
					t.Fatalf("preflight failure reached installation action: %v", actions.calls)
				}
				if enrolled {
					t.Fatal("preflight failure enrolled")
				}
				for _, name := range commands {
					switch name {
					case "ethtool", "lsblk", "blockdev":
					default:
						t.Fatalf("preflight failure reached effect command: %s", name)
					}
				}
			}
			if (failure == "flush" || failure == "completion-sync" || failure == "completion-unmount") && enrolled {
				t.Fatal("failed flush/sync/unmount enrolled")
			}
		})
	}
}

func TestTrustedBootstrapAndEraseGate(t *testing.T) {
	p := filepath.Join(temporary(t), "bootstrap.json")
	if e := os.WriteFile(p, []byte(`{}`), 0600); e != nil {
		t.Fatal(e)
	}
	// A private leaf beneath the shared writable temp hierarchy is not trusted.
	if _, e := TrustedFile(p, true, v2.MaxBytes); e == nil {
		t.Fatal("writable ancestor accepted")
	}
	if _, e := TrustedFile("relative.json", true, v2.MaxBytes); e == nil {
		t.Fatal("relative path accepted")
	}
	if e := Run(context.Background(), p, false); e == nil {
		t.Fatal("erase gate bypassed")
	}
}
