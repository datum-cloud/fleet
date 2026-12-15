package osinstall

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
)

const bootstrapMarker = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBootstrapMarker"

var bootstrapUserDataText = "#cloud-config\nusers:\n  - name: ops\n    ssh_authorized_keys:\n      - " + bootstrapMarker + "\n"

func sealBootstrap(t *testing.T, data []byte) *httpsboot.BootstrapConfig {
	t.Helper()
	salt := bytes.Repeat([]byte{0x5c, 0xa1, 0x7e, 0x42}, httpsboot.BootstrapSaltBytes/4)
	return &httpsboot.BootstrapConfig{Digest: digestOf(append(bytes.Clone(salt), data...)), Salt: salt, Data: data}
}

func encodePayload(t *testing.T, payload any) []byte {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// withBootstrap gives the fixture's config bootstrap data and its installed
// root a cloud-init.
func (f *fixture) withBootstrap(bootstrap *httpsboot.BootstrapConfig) {
	f.t.Helper()
	f.config.Bootstrap = bootstrap
	if err := f.config.Validate(); err != nil {
		f.t.Fatalf("the config must pass the contract to reach the installer's own check: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(f.target, "usr/bin"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.target, cloudInitPath), []byte("#!/usr/bin/python3\n"), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) readSeed(name string) (string, os.FileMode) {
	f.t.Helper()
	full := filepath.Join(f.target, name)
	data, err := os.ReadFile(full)
	if err != nil {
		f.t.Fatal(err)
	}
	info, err := os.Stat(full)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data), info.Mode()
}

// assertNoBootstrapLeak fails if the user-data or the salt reached the
// console log, a status post or the returned error.
func (f *fixture) assertNoBootstrapLeak(err error) {
	f.t.Helper()
	bootstrap := f.config.Bootstrap
	secrets := []string{bootstrapMarker, "BootstrapMarker"}
	if bootstrap != nil {
		secrets = append(secrets, hex.EncodeToString(bootstrap.Salt), base64.StdEncoding.EncodeToString(bootstrap.Salt), string(bootstrap.Salt),
			base64.StdEncoding.EncodeToString(bootstrap.Data))
	}
	seen := f.log.String() + "\n" + fmt.Sprintf("%v %+v %#v", f.statuses, f.statuses, f.statuses) + "\n" + fmt.Sprint(err)
	for _, secret := range secrets {
		if strings.Contains(seen, secret) {
			f.t.Fatalf("the bootstrap data or salt appears in the log, a status or the error:\n%s", seen)
		}
	}
}

func TestBootstrapData(t *testing.T) {
	valid := encodePayload(t, map[string]string{"userData": bootstrapUserDataText})
	mismatched := sealBootstrap(t, valid)
	mismatched.Digest = digestOf([]byte("other content"))
	tampered := sealBootstrap(t, valid)
	tampered.Data = encodePayload(t, map[string]string{"userData": bootstrapUserDataText + "runcmd: [reboot]\n"})
	cases := []struct {
		name      string
		bootstrap *httpsboot.BootstrapConfig
		code      string
		userData  string
	}{
		{"present and valid", sealBootstrap(t, valid), "", bootstrapUserDataText},
		{"absent", nil, "", defaultUserData},
		{"digest does not match", mismatched, CodeBootstrapDigest, ""},
		{"data changed after sealing", tampered, CodeBootstrapDigest, ""},
		{"not JSON", sealBootstrap(t, []byte("#cloud-config\n"+bootstrapMarker+"\n")), CodeBootstrapUndecodable, ""},
		{"empty user-data", sealBootstrap(t, []byte(`{"userData":""}`)), CodeBootstrapUndecodable, ""},
		{"a key beside user-data", sealBootstrap(t, encodePayload(t, map[string]string{"userData": bootstrapUserDataText, "sshAuthorizedKeys": bootstrapMarker})),
			CodeBootstrapUndecodable, ""},
		{"trailing bytes", sealBootstrap(t, append(bytes.Clone(valid), []byte(" {}")...)), CodeBootstrapUndecodable, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if c.bootstrap != nil {
				f.withBootstrap(c.bootstrap)
			}
			err := f.run()
			f.assertNoBootstrapLeak(err)
			if c.code != "" {
				f.assertFailed(err, c.code)
				f.assertNoWrite()
				if MayHaveWritten(c.code) {
					t.Fatalf("%s is classed as after the write", c.code)
				}
				return
			}
			if err != nil {
				t.Fatalf("install: %v\n%s", err, f.log.String())
			}
			want := []httpsboot.InstallerStatus{{State: httpsboot.InstallerStarted}, {State: httpsboot.InstallerWritten}}
			if c.bootstrap != nil {
				want[1].Bootstrap = c.bootstrap.Digest
			}
			if fmt.Sprint(f.statuses) != fmt.Sprint(want) {
				t.Fatalf("statuses %v; want %v", f.statuses, want)
			}
			if got, mode := f.readSeed(userDataPath); got != c.userData || mode != 0o600 {
				t.Fatalf("user-data %q mode %v; want %q mode 0600", got, mode, c.userData)
			}
			readOnly := 0
			for _, call := range f.runner.calls {
				if strings.Join(call, " ") == "mount -t ext4 -o ro /dev/nvme0n1p1 "+f.target {
					readOnly++
				}
			}
			if wantRO := map[bool]int{true: 1, false: 0}[c.bootstrap != nil]; readOnly != wantRO {
				t.Fatalf("mounted the root read-only %d times; want %d", readOnly, wantRO)
			}
		})
	}
}

// An installation with no bootstrap data writes exactly the seed it wrote
// before bootstrap data existed.
func TestNoBootstrapSeedIsUnchanged(t *testing.T) {
	f := newFixture(t)
	f.config.Hostname = "server-example-001"
	if err := f.run(); err != nil {
		t.Fatalf("install: %v\n%s", err, f.log.String())
	}
	want := map[string]struct {
		data string
		mode os.FileMode
	}{
		seedDir + "/meta-data":                          {"instance-id: fleet-" + operation + "\nlocal-hostname: \"server-example-001\"\n", 0o644},
		seedDir + "/user-data":                          {"#cloud-config\n{}\n", 0o600},
		seedDir + "/network-config":                     {"version: 2\nethernets:\n  boot:\n    match:\n      macaddress: \"" + bootMAC + "\"\n    dhcp4: true\n", 0o644},
		"etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg": {"datasource_list:\n  - NoCloud\n", 0o644},
	}
	entries, err := os.ReadDir(filepath.Join(f.target, seedDir))
	if err != nil || len(entries) != 3 {
		t.Fatalf("seed directory holds %v (%v); want meta-data, user-data and network-config", entries, err)
	}
	for name, w := range want {
		if got, mode := f.readSeed(name); got != w.data || mode != w.mode {
			t.Errorf("%s is %q mode %v; want %q mode %v", name, got, mode, w.data, w.mode)
		}
	}
	if _, err := os.Stat(filepath.Join(f.target, cloudInitPath)); !os.IsNotExist(err) {
		t.Fatalf("the fixture root has a cloud-init (%v); an install without bootstrap data must not need one", err)
	}
}

// Every failure once the seed may hold the user's data leaves the seed's
// user-data as the empty default.
func TestFailuresAfterBootstrapSeedingClearTheUserData(t *testing.T) {
	isCall := func(prefix string) func([]string) bool {
		return func(call []string) bool { return strings.HasPrefix(strings.Join(call, " "), prefix) }
	}
	cases := []struct {
		name  string
		code  string
		setup func(*fixture)
	}{
		{"no cloud-init on the installed root", CodeBootstrapNoCloudInit, func(f *fixture) { os.Remove(filepath.Join(f.target, cloudInitPath)) }},
		{"user-data differs on read back", CodeBootstrapReadback, func(f *fixture) {
			f.runner.fail = func(call []string) bool {
				if strings.Join(call, " ") == "mount -t ext4 -o ro /dev/nvme0n1p1 "+f.target {
					_ = os.WriteFile(filepath.Join(f.target, userDataPath), []byte(bootstrapUserDataText+"# changed\n"), 0o600)
				}
				return false
			}
		}},
		{"read-only mount fails", CodeSeed, func(f *fixture) { f.runner.fail = isCall("mount -t ext4 -o ro") }},
		{"boot entry not created", CodeBootEntry, func(f *fixture) { f.runner.fail = isCall("efibootmgr --create") }},
		{"written never taken", CodeWrittenUnreachable, func(f *fixture) { f.statusAnswers = []int{204, 403} }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.withBootstrap(sealBootstrap(t, encodePayload(t, map[string]string{"userData": bootstrapUserDataText})))
			c.setup(f)
			err := f.run()
			f.assertNoBootstrapLeak(err)
			if c.code == CodeWrittenUnreachable {
				if RefusalCode(err) != c.code {
					t.Fatalf("install returned %v; want %s", err, c.code)
				}
			} else {
				f.assertAfterWrite(err, c.code)
			}
			if f.reportPresent() || f.wiped() {
				t.Fatalf("report present %v, wiped %v; want the token removed from a mounted root", f.reportPresent(), f.wiped())
			}
			got, err := os.ReadFile(filepath.Join(f.target, userDataPath))
			if err != nil && !os.IsNotExist(err) || err == nil && string(got) != defaultUserData {
				t.Fatalf("user-data %q (%v) after the failure; want the empty default or none", got, err)
			}
		})
	}
}

func TestDisarmWithoutBootstrapLeavesUserDataAlone(t *testing.T) {
	const sentinel = "#cloud-config\n# untouched\n"
	f := newFixture(t)
	f.runner.fail = func(call []string) bool {
		if strings.HasPrefix(strings.Join(call, " "), "efibootmgr --create") {
			_ = os.WriteFile(filepath.Join(f.target, userDataPath), []byte(sentinel), 0o600)
			return true
		}
		return false
	}
	f.assertAfterWrite(f.run(), CodeBootEntry)
	if f.reportPresent() || f.wiped() {
		t.Fatalf("report present %v, wiped %v; want the token removed from a mounted root", f.reportPresent(), f.wiped())
	}
	if got, _ := f.readSeed(userDataPath); got != sentinel {
		t.Fatalf("user-data %q; want the disarm to leave it unwritten", got)
	}
}
