package osinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/protocoltest"
)

func TestInstallWritesSeedsAndBootsTheTargetOnly(t *testing.T) {
	f := newFixture(t)
	if err := f.run(); err != nil {
		t.Fatalf("install: %v\n%s", err, f.log.String())
	}
	want := []httpsboot.InstallerStatus{{State: httpsboot.InstallerStarted}, {State: httpsboot.InstallerWritten}}
	if fmt.Sprint(f.statuses) != fmt.Sprint(want) {
		t.Fatalf("statuses %v; want %v", f.statuses, want)
	}
	if f.host.poweroff != 1 {
		t.Fatalf("powered off %d times; want once", f.host.poweroff)
	}
	if fmt.Sprint(f.host.opened) != "[/dev/nvme0n1]" {
		t.Fatalf("opened %v; want only the target", f.host.opened)
	}
	target := f.host.target
	if !bytes.Equal(target.data[:len(f.image)], f.image) || !target.synced || !target.flushed || !target.reread || !target.closed {
		t.Fatalf("target holds the image %v, synced %v, flushed %v, reread %v, closed %v", bytes.Equal(target.data[:len(f.image)], f.image), target.synced, target.flushed, target.reread, target.closed)
	}
	wantCreate := fmt.Sprintf(`--create --disk /dev/nvme0n1 --part 15 --label %s --loader \EFI\debian\shimx64.efi`, BootLabel)
	if f.runner.efiCreate != wantCreate {
		t.Fatalf("efibootmgr %q; want %q", f.runner.efiCreate, wantCreate)
	}
	var sequence []string
	for _, call := range f.runner.calls {
		sequence = append(sequence, strings.Join(call, " "))
	}
	var probes []string
	for _, dev := range []string{"/dev/nvme0n1", "/dev/nvme0n1p1", "/dev/nvme0n1p15"} {
		probes = append(probes, "wipefs --no-act --noheadings --output TYPE "+dev, "blkid -p -o export "+dev)
	}
	checkTarget := append(append([]string{"lsblk --tree -J -o PATH,TYPE,MOUNTPOINTS /dev/nvme0n1"}, probes...), "blkid -c /dev/null -o export")
	wantSequence := append([]string{"efibootmgr -v"}, checkTarget...)
	wantSequence = append(wantSequence,
		"mount -t tmpfs -o size="+fmt.Sprint(len(f.image)+1<<20)+",mode=0700 tmpfs "+f.stage,
		"blkid -c /dev/null -o export")
	wantSequence = append(wantSequence, checkTarget...)
	wantSequence = append(wantSequence,
		"sgdisk -e /dev/nvme0n1",
		"mount -t ext4 /dev/nvme0n1p1 "+f.target,
		"umount "+f.target,
		"mount -t vfat -o ro /dev/nvme0n1p15 "+f.esp,
		"umount "+f.esp,
		"efibootmgr "+wantCreate,
		"efibootmgr -v",
		"efibootmgr --bootnext 0004",
		"efibootmgr -v",
	)
	if strings.Join(sequence, "\n") != strings.Join(wantSequence, "\n") {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(sequence, "\n"), strings.Join(wantSequence, "\n"))
	}

	var report ReportConfig
	data, err := os.ReadFile(filepath.Join(f.target, "etc/fleet/report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report != (ReportConfig{URL: f.config.Report.URL, Token: f.config.Report.Token, CA: f.config.TrustPEM, ImageDigest: f.config.Image.Digest}) {
		t.Fatalf("report.json %+v", report)
	}
	modes := map[string]os.FileMode{
		"etc/fleet":             0o700 | os.ModeDir,
		"etc/fleet/report.json": 0o600,
		"usr/local/libexec/fleet-first-boot-report":     0o755,
		"etc/systemd/system/" + reportUnitName:          0o644,
		"var/lib/cloud/seed/nocloud":                    0o700 | os.ModeDir,
		"var/lib/cloud/seed/nocloud/meta-data":          0o644,
		"var/lib/cloud/seed/nocloud/user-data":          0o600,
		"var/lib/cloud/seed/nocloud/network-config":     0o644,
		"etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg": 0o644,
	}
	for name, mode := range modes {
		info, err := os.Stat(filepath.Join(f.target, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != mode {
			t.Errorf("%s mode %v; want %v", name, info.Mode(), mode)
		}
	}
	link, err := os.Readlink(filepath.Join(f.target, reportUnitLink))
	if err != nil || link != "/"+reportUnitPath {
		t.Fatalf("unit link %q, %v", link, err)
	}
	network, _ := os.ReadFile(filepath.Join(f.target, "var/lib/cloud/seed/nocloud/network-config"))
	if !strings.Contains(string(network), `macaddress: "`+bootMAC+`"`) {
		t.Fatalf("network-config does not match the boot MAC:\n%s", network)
	}
	if f.configGets != 1 {
		t.Fatalf("config fetched %d times", f.configGets)
	}
}

// Every installation names its host after the Device when the worker sends
// a hostname, limits cloud-init to the seed, keeps user-data root-only, and
// carries the report window's end into report.json when the config has one.
func TestInstallSeedsHostnameAndDatasource(t *testing.T) {
	cases := []struct {
		name         string
		hostname     string
		expires      string
		wantMetaData string
	}{
		{"a Device name that is a hostname", "server-example-001", "2026-12-05T13:00:00Z",
			"instance-id: fleet-" + operation + "\nlocal-hostname: \"server-example-001\"\n"},
		{"a dotted Device name", "server-example-001.rack-4", "",
			"instance-id: fleet-" + operation + "\nlocal-hostname: \"server-example-001.rack-4\"\n"},
		{"no hostname sent", "", "", "instance-id: fleet-" + operation + "\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.config.Hostname = c.hostname
			f.config.Report.Expires = c.expires
			if err := f.run(); err != nil {
				t.Fatalf("install: %v\n%s", err, f.log.String())
			}
			if want := []httpsboot.InstallerStatus{{State: httpsboot.InstallerStarted}, {State: httpsboot.InstallerWritten}}; fmt.Sprint(f.statuses) != fmt.Sprint(want) {
				t.Fatalf("statuses %v; want %v", f.statuses, want)
			}
			read := func(name string) (string, os.FileMode) {
				t.Helper()
				full := filepath.Join(f.target, name)
				data, err := os.ReadFile(full)
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(full)
				if err != nil {
					t.Fatal(err)
				}
				return string(data), info.Mode()
			}
			if got, mode := read(seedDir + "/meta-data"); got != c.wantMetaData || mode != 0o644 {
				t.Errorf("meta-data %q mode %v; want %q mode 0644", got, mode, c.wantMetaData)
			}
			if got, mode := read(seedDir + "/user-data"); got != "#cloud-config\n{}\n" || mode != 0o600 {
				t.Errorf("user-data %q mode %v; want the empty cloud-config, mode 0600", got, mode)
			}
			if info, err := os.Stat(filepath.Join(f.target, seedDir)); err != nil || info.Mode() != 0o700|os.ModeDir {
				t.Errorf("seed directory %v, %v; want mode 0700", info, err)
			}
			if got, mode := read("etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg"); got != "datasource_list:\n  - NoCloud\n" || mode != 0o644 {
				t.Errorf("datasource file %q mode %v; want NoCloud only, mode 0644", got, mode)
			}
			raw, _ := read(reportConfigPath)
			var report map[string]any
			if err := json.Unmarshal([]byte(raw), &report); err != nil {
				t.Fatal(err)
			}
			if got, ok := report["expires"]; c.expires == "" && ok || c.expires != "" && got != c.expires {
				t.Errorf("report.json expires %v (present %v); want %q", got, ok, c.expires)
			}
		})
	}
}

func TestRefusalsWriteNothing(t *testing.T) {
	cases := []struct {
		name  string
		code  string
		setup func(*fixture)
	}{
		{"system UUID mismatch", CodeWrongServer, func(f *fixture) {
			f.sys["sys/class/dmi/id/product_uuid"] = &fstest.MapFile{Data: []byte("00000000-0000-0000-0000-000000000001\n")}
		}},
		{"system UUID unreadable", CodeSystemUUID, func(f *fixture) {
			delete(f.sys, "sys/class/dmi/id/product_uuid")
		}},
		{"not booted in UEFI mode", CodeNotUEFI, func(f *fixture) {
			delete(f.sys, "sys/firmware/efi/efivars")
		}},
		{"EFI variables unreadable", CodeEFIVars, func(f *fixture) { f.runner.failOn = "efibootmgr" }},
		{"target serial absent", CodeDiskAbsent, func(f *fixture) {
			nvme(f.sys, "nvme0n1", "S5XXNA0R000000", diskBytes/512, 512)
		}},
		{"target serial on two controllers", CodeDiskAmbiguous, func(f *fixture) {
			nvme(f.sys, "nvme1n1", targetSerial, diskBytes/512, 512)
		}},
		{"target serial on two namespaces", CodeDiskAmbiguous, func(f *fixture) {
			nvme(f.sys, "nvme0n2", targetSerial, diskBytes/512, 512)
		}},
		{"target read-only", CodeDiskReadOnly, func(f *fixture) {
			f.sys["sys/block/nvme0n1/ro"] = &fstest.MapFile{Data: []byte("1\n")}
		}},
		{"target with 4K logical blocks", CodeDiskSectorSize, func(f *fixture) {
			nvme(f.sys, "nvme0n1", targetSerial, diskBytes/512, 4096)
		}},
		{"target partition mounted", CodeDiskInUse, func(f *fixture) {
			f.runner.lsblk["/dev/nvme0n1"] = lsblkJSON("/dev/nvme0n1", `{"path":"/dev/nvme0n1p1","type":"part","mountpoints":["/"]}`)
		}},
		{"target used as swap", CodeDiskInUse, func(f *fixture) {
			f.runner.lsblk["/dev/nvme0n1"] = `{"blockdevices":[{"path":"/dev/nvme0n1","type":"disk","mountpoints":["[SWAP]"]}]}`
		}},
		{"target holds an LVM volume", CodeDiskInUse, func(f *fixture) {
			f.runner.lsblk["/dev/nvme0n1"] = lsblkJSON("/dev/nvme0n1", `{"path":"/dev/nvme0n1p1","type":"part","mountpoints":[null],"children":[{"path":"/dev/mapper/vg-root","type":"lvm","mountpoints":[null]}]}`)
		}},
		{"target is a RAID member", CodeDiskInUse, func(f *fixture) {
			f.runner.lsblk["/dev/nvme0n1"] = lsblkJSON("/dev/nvme0n1", `{"path":"/dev/md0","type":"raid1","mountpoints":[null]}`)
		}},
		{"lsblk describes another disk", CodeDiskProbe, func(f *fixture) {
			f.runner.lsblk["/dev/nvme0n1"] = lsblkJSON("/dev/nvme1n1")
		}},
		{"target smaller than minBytes", CodeDiskTooSmall, func(f *fixture) {
			nvme(f.sys, "nvme0n1", targetSerial, (8<<20)/512, 512)
		}},
		{"image digest mismatch", CodeImageDigest, func(f *fixture) {
			f.image = append([]byte(nil), f.image...)
			f.image[len(f.image)-1] ^= 1
		}},
		{"image without Content-Length", CodeImageSize, func(f *fixture) { f.imageLength = "none" }},
		{"image larger than the target", CodeImageTooLarge, func(f *fixture) {
			nvme(f.sys, "nvme0n1", targetSerial, (16<<20)/512, 512)
			f.config.TargetDisk.MinBytes = 4 << 20
			f.image = append(f.image, make([]byte, 16<<20)...)
			f.config.Image.Digest = digestOf(f.image)
		}},
		{"not enough memory to stage the image", CodeMemory, func(f *fixture) {
			f.sys["proc/meminfo"] = &fstest.MapFile{Data: []byte("MemTotal: 1000000 kB\nMemAvailable: 500000 kB\n")}
		}},
		{"root filesystem UUID on another disk", CodeFSUUIDCollision, func(f *fixture) {
			f.targetHoldsAnotherOS()
			f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p1\nUUID=" + strings.ToUpper(rootFSUUID) + "\nTYPE=ext4\n"
		}},
		{"ESP serial on another disk", CodeFSUUIDCollision, func(f *fixture) {
			f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p15\nUUID=" + espSerial + "\nTYPE=vfat\n"
		}},
		{"ESP partition GUID on another disk", CodePartUUIDCollision, func(f *fixture) {
			f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p15\nPARTUUID=" + espGUID + "\n"
		}},
		{"disk GUID on another disk", CodePartUUIDCollision, func(f *fixture) {
			f.runner.blkid += "\nDEVNAME=/dev/nvme1n1\nPTUUID=" + diskGUID + "\nPTTYPE=gpt\n"
		}},
		{"blkid scan fails", CodeDiskProbe, func(f *fixture) {
			f.runner.fail = func(call []string) bool { return call[0] == "blkid" && call[1] == "-c" }
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			err := f.run()
			f.assertFailed(err, c.code)
			f.assertNoWrite()
			if MayHaveWritten(c.code) {
				t.Fatalf("%s is classed as after the write", c.code)
			}
		})
	}
}

func TestTargetChangedDuringDownloadWritesNothing(t *testing.T) {
	f := newFixture(t)
	calls := 0
	original := f.runner.lsblk["/dev/nvme0n1"]
	f.runner.lsblk = nil
	f.runner.lsblkFunc = func(path string) (string, bool) {
		if path != "/dev/nvme0n1" {
			return "", false
		}
		calls++
		if calls == 1 {
			return original, true
		}
		return lsblkJSON("/dev/nvme0n1", `{"path":"/dev/nvme0n1p1","type":"part","mountpoints":["/mnt"]}`), true
	}
	err := f.run()
	f.assertFailed(err, CodeDiskInUse)
	f.assertNoWrite()
}

func TestExclusiveOpenRefusedWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.host.openErr = errors.New("device or resource busy")
	err := f.run()
	f.assertFailed(err, CodeDiskInUse)
	if f.host.target.writes != 0 {
		t.Fatalf("wrote %d times", f.host.target.writes)
	}
}

func TestReadbackMismatchFails(t *testing.T) {
	f := newFixture(t)
	f.host.target.tamperAt = 4096*sectorBytes + 5000
	err := f.run()
	f.assertFailed(err, CodeReadback)
	if wrote := f.runner.wrote(); len(wrote) != 0 {
		t.Fatalf("ran %v after a bad read back", wrote)
	}
	if f.host.poweroff != 0 {
		t.Fatal("powered off")
	}
}

func TestConfigRefusalsPostNothingAndWriteNothing(t *testing.T) {
	cases := []struct {
		name string
		body func(*fixture) []byte
	}{
		{"malformed", func(*fixture) []byte { return []byte(`{"version":`) }},
		{"unknown field", func(f *fixture) []byte {
			data, _ := json.Marshal(f.config)
			return append(data[:len(data)-1], []byte(`,"extra":true}`)...)
		}},
		{"oversized", func(f *fixture) []byte {
			data, _ := json.Marshal(f.config)
			return append(data, bytes.Repeat([]byte(" "), httpsboot.MaxInstallConfigBytes)...)
		}},
		{"trailing data", func(f *fixture) []byte {
			data, _ := json.Marshal(f.config)
			return append(data, []byte(`{}`)...)
		}},
		{"uppercase system UUID", func(f *fixture) []byte {
			c := f.config
			c.SystemUUID = strings.ToUpper(c.SystemUUID)
			data, _ := json.Marshal(c)
			return data
		}},
		{"status on another capability", func(f *fixture) []byte {
			c := f.config
			c.Status = &httpsboot.StatusConfig{URL: "https://" + endpointIP + httpsboot.WindowPath(strings.Repeat("d", 64), httpsboot.WindowStatusFile)}
			data, _ := json.Marshal(c)
			return data
		}},
		{"hostname with a label over 63 characters", func(f *fixture) []byte {
			c := f.config
			c.Hostname = strings.Repeat("a", 64)
			data, _ := json.Marshal(c)
			return data
		}},
		{"no status URL", func(f *fixture) []byte {
			c := f.config
			c.Status = nil
			data, _ := json.Marshal(c)
			return data
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.rawConfig = c.body(f)
			err := f.run()
			if !errors.Is(err, ErrNoStatus) {
				t.Fatalf("install returned %v; want a refusal before any status", err)
			}
			if len(f.statuses) != 0 || f.imageGets != 0 || len(f.runner.calls) != 0 {
				t.Fatalf("posted %v, fetched the image %d times, ran %v", f.statuses, f.imageGets, f.runner.calls)
			}
			f.assertNoWrite()
		})
	}
}

func TestConfigFetchTrustsOnlyTheBakedRoot(t *testing.T) {
	f := newFixture(t)
	installer := f.installer()
	installer.BootRoot = newPKI(t, nil, nil).rootPEM
	err := installer.Install(t.Context(), f.cmdline())
	if !errors.Is(err, ErrNoStatus) || f.configGets != 0 {
		t.Fatalf("install returned %v after %d config reads; want a TLS refusal", err, f.configGets)
	}
	f.assertNoWrite()
}

func TestImageFetchUsesTheSystemCABundle(t *testing.T) {
	f := newFixture(t)
	installer := f.installer()
	installer.Image = newClient(newPKI(t, nil, nil).pool, f.dial, 0)
	err := installer.Install(t.Context(), f.cmdline())
	f.assertFailed(err, CodeImageTLS)
	f.assertNoWrite()
}

func TestCommandLineRefusal(t *testing.T) {
	f := newFixture(t)
	err := f.installer().Install(t.Context(), "fleet.mac="+bootMAC)
	if !errors.Is(err, ErrNoStatus) || f.configGets != 0 {
		t.Fatalf("install returned %v; want a command line refusal", err)
	}
}

// A config whose answer is cut on the way is fetched again, and the install
// goes on with the config the second answer carried.
func TestAConfigWhoseAnswerWasCutIsFetchedAgain(t *testing.T) {
	f := newFixture(t)
	f.cutConfigs = 2
	if err := f.run(); err != nil {
		t.Fatal(err)
	}
	if f.configGets != 3 || len(f.statuses) == 0 || f.statuses[len(f.statuses)-1].State != httpsboot.InstallerWritten {
		t.Fatalf("the config was fetched %d times and the statuses are %+v", f.configGets, f.statuses)
	}
}

// During a rollout an endpoint process that does not hold the window's
// installer answers 503 for the config for as long as it stays in service.
// The installer asks for longer than that, 40 times with 185 seconds of
// pauses, and then gives up without writing anything.
func TestTheConfigIsFetchedForLongerThanARolloutKeepsAnOlderProcess(t *testing.T) {
	run := func(refused int) (*fixture, time.Duration, error) {
		f := newFixture(t)
		f.refusedConfigs = refused
		in := f.installer()
		var waited time.Duration
		in.Sleep = func(_ context.Context, d time.Duration) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.statuses) == 0 {
				waited += d
			}
			return nil
		}
		err := in.Install(context.Background(), f.cmdline())
		return f, waited, err
	}
	f, waited, err := run(39)
	if err != nil || f.configGets != 40 || waited != 185*time.Second || waited <= httpsboot.RolloutSkew {
		t.Fatalf("a config refused 39 times: %v after %d fetches and %s of pauses; the fetches must outlast a rollout's %s", err, f.configGets, waited, httpsboot.RolloutSkew)
	}
	if f.statuses[len(f.statuses)-1].State != httpsboot.InstallerWritten {
		t.Fatalf("the statuses are %+v", f.statuses)
	}
	f, waited, err = run(40)
	if err == nil || f.configGets != 40 || waited != 185*time.Second || len(f.statuses) != 0 {
		t.Fatalf("a config refused 40 times: %v after %d fetches, %s of pauses and %d statuses", err, f.configGets, waited, len(f.statuses))
	}
	f.assertNoWrite()
}

func TestStartedStatusUnreachableWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.statusAnswers = []int{503, 503, 503, 503, 503}
	err := f.run()
	if RefusalCode(err) != CodeStatusUnreachable || len(f.statuses) != 5 {
		t.Fatalf("install returned %v after %d posts; want %s after 5", err, len(f.statuses), CodeStatusUnreachable)
	}
	f.assertNoWrite()
}

func TestBootEntryFallsBackToGRUBThenRemovablePath(t *testing.T) {
	if _, err := findLoader(t.TempDir()); err == nil {
		t.Fatal("found a loader on an empty ESP")
	}
	cases := []struct {
		files []string
		want  string
	}{
		{[]string{"efi/boot/bootx64.efi"}, `\efi\boot\bootx64.efi`},
		{[]string{"EFI/BOOT/BOOTX64.EFI", "EFI/debian/grubx64.efi"}, `\EFI\debian\grubx64.efi`},
		{[]string{"EFI/BOOT/BOOTX64.EFI", "EFI/debian/grubx64.efi", "EFI/debian/shimx64.efi"}, `\EFI\debian\shimx64.efi`},
	}
	for _, c := range cases {
		esp := t.TempDir()
		for _, name := range c.files {
			mustWrite(t, filepath.Join(esp, name))
		}
		if got, err := findLoader(esp); err != nil || got != c.want {
			t.Errorf("%v: loader %q, %v; want %q", c.files, got, err, c.want)
		}
	}
}

func TestBootEntryVerification(t *testing.T) {
	good := "BootNext: 0004\nBootOrder: 0004,0001\nBoot0001* Other\tHD(1,GPT,x)\nBoot0004* " + BootLabel + "\tHD(15,GPT," + strings.ToUpper(espGUID) + ",0x800,0x800)/File(\\EFI\\debian\\shimx64.efi)\n"
	if err := verifyBootEntry(parseEFI([]byte(good)), "0004", espGUID, `\EFI\debian\shimx64.efi`, BootLabel); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"inactive":     strings.Replace(good, "Boot0004*", "Boot0004 ", 1),
		"not first":    strings.Replace(good, "BootOrder: 0004,0001", "BootOrder: 0001,0004", 1),
		"no BootNext":  strings.Replace(good, "BootNext: 0004\n", "", 1),
		"other ESP":    strings.Replace(good, strings.ToUpper(espGUID), rootGUID, 1),
		"other loader": strings.Replace(good, "shimx64", "grubx64", 1),
		"other label":  strings.Replace(good, BootLabel, "debian", 1),
	}
	for name, out := range bad {
		if err := verifyBootEntry(parseEFI([]byte(out)), "0004", espGUID, `\EFI\debian\shimx64.efi`, BootLabel); RefusalCode(err) != CodeBootEntry {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReadLayoutOfDebianStyleImage(t *testing.T) {
	image := buildImage(t)
	layout, err := readLayout(bytes.NewReader(image), int64(len(image)))
	if err != nil {
		t.Fatal(err)
	}
	if layout.Root.Number != rootNumber || layout.ESP.Number != espNumber || layout.Root.Unique != rootGUID || layout.ESP.Unique != espGUID ||
		layout.Table.DiskGUID != diskGUID || layout.RootUUID != rootFSUUID || layout.ESPSerial != espSerial {
		t.Fatalf("layout %+v", layout)
	}
	corrupt := append([]byte(nil), image...)
	corrupt[2*sectorBytes+40] ^= 1
	if _, err := readLayout(bytes.NewReader(corrupt), int64(len(corrupt))); err == nil {
		t.Fatal("read a GPT whose partition array CRC is wrong")
	}
}

func TestSerialMatchIsExactAfterTrimming(t *testing.T) {
	sys := fstest.MapFS{}
	nvme(sys, "nvme0n1", strings.ToLower(targetSerial), diskBytes/512, 512)
	sys["sys/block/nvme0c0n1/device/serial"] = &fstest.MapFile{Data: []byte(targetSerial)}
	if _, err := selectTarget(sys, targetSerial); RefusalCode(err) != CodeDiskAbsent {
		t.Fatalf("case-folded serial or hidden path matched: %v", err)
	}
	delete(sys, "sys/block/nvme0n1/device/serial")
	if _, err := selectTarget(sys, targetSerial); RefusalCode(err) != CodeDiskProbe {
		t.Fatalf("an unreadable serial did not refuse: %v", err)
	}
}

func mustWrite(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTargetReplacedDuringDownloadWritesNothing(t *testing.T) {
	f := newFixture(t)
	calls := 0
	original := f.runner.lsblk["/dev/nvme0n1"]
	f.runner.lsblkFunc = func(path string) (string, bool) {
		if path != "/dev/nvme0n1" {
			return "", false
		}
		calls++
		if calls == 1 {
			f.sys["sys/block/nvme0n1/dev"] = &fstest.MapFile{Data: []byte("259:99\n")}
		}
		return original, true
	}
	err := f.run()
	f.assertFailed(err, CodeDiskChanged)
	f.assertNoWrite()
}

// The installer of one generation is served by endpoints of later builds,
// for as many generations as an image carries. This pins every request an
// installer and the first-boot report it leaves on the disk send. The
// endpoint's own test answers exactly these.
func TestTheInstallerSendsWhatEarlierGenerationsSend(t *testing.T) {
	passing := newFixture(t)
	if err := passing.run(); err != nil {
		t.Fatal(err)
	}
	failing := newFixture(t)
	failing.sys["proc/meminfo"] = &fstest.MapFile{Data: []byte("MemTotal: 1000000 kB\nMemAvailable: 500000 kB\n")}
	if err := failing.run(); err == nil {
		t.Fatal("the install that was to fail succeeded")
	}
	conflicting := newFixture(t)
	conflicting.runner.blkid += "\nDEVNAME=/dev/nvme1n1p15\nUUID=" + espSerial + "\nTYPE=vfat\n"
	if err := conflicting.run(); RefusalCode(err) != CodeFSUUIDCollision {
		t.Fatalf("the install that was to collide: %v", err)
	}
	stale := newFixture(t)
	stale.targetPartition(3, "LVM2_member", dashedPV(pvA), lvmPVBytes(pvA, vgText("vg0", pvA)))
	if err := stale.run(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runReportScript(t, []int{http.StatusOK}); err != nil {
		t.Fatal(err)
	}
	protocoltest.Compare(t, filepath.Join("testdata", "requests.golden"), protocoltest.Format([]protocoltest.Section{
		{Name: "an install that succeeds", Lines: passing.requests},
		{Name: "an install that fails before it writes", Lines: failing.requests},
		{Name: "an install refused for a disk that conflicts with the target", Lines: conflicting.requests},
		{Name: "an install that overwrites stale members on the target", Lines: stale.requests},
		{Name: "the installed OS reports its first boot", Lines: []string{reportRequest}},
	}))
}

// Entries an earlier install or another OS left. Boot0004 is the number the
// fake gives the entry the install creates, so an earlier entry there tests
// a new entry that takes a deleted entry's number.
const (
	oldDebianEntry = BootLabel + "\tHD(15,GPT,0e3a1f52-7c1d-4a51-9a3b-000000000001,0x800,0x800)/File(\\EFI\\debian\\shimx64.efi)"
	oldTalosEntry  = TalosBootLabel + "\tHD(1,GPT,0e3a1f52-7c1d-4a51-9a3b-000000000002,0x800,0x1000)/File(\\EFI\\boot\\BOOTX64.efi)"
	ubuntuEntry    = "ubuntu\tHD(1,GPT,0e3a1f52-7c1d-4a51-9a3b-000000000003,0x800,0x100000)/File(\\EFI\\ubuntu\\shimx64.efi)"
	notFleetEntry  = "Debian Fleet Talos\tHD(1,GPT,0e3a1f52-7c1d-4a51-9a3b-000000000004,0x800,0x100000)/File(\\EFI\\debian\\grubx64.efi)"
)

func efibootmgrCalls(f *fixture, flag string) []string {
	var out []string
	for _, call := range f.runner.calls {
		if call[0] == "efibootmgr" && slices.Contains(call, flag) {
			out = append(out, strings.Join(call[1:], " "))
		}
	}
	return out
}

func TestInstallRemovesEarlierFleetBootEntries(t *testing.T) {
	cases := []struct {
		name        string
		fixture     func(*testing.T) *fixture
		old         map[string]string
		oldNext     string
		wantDeleted []string
		wantLeft    []string
		wantNext    bool
	}{
		{name: "no earlier entries", fixture: newFixture},
		{
			name:    "earlier Debian and Talos entries",
			fixture: newFixture,
			old:     map[string]string{"0002": oldDebianEntry, "0003": oldTalosEntry, "0004": oldDebianEntry, "0005": ubuntuEntry},
			wantDeleted: []string{
				"--bootnum 0002 --delete-bootnum", "--bootnum 0003 --delete-bootnum",
				"--bootnum 0004 --delete-bootnum",
			},
			wantLeft: []string{"0005"},
		},
		{
			name:        "Talos install over Debian",
			fixture:     newTalosFixture,
			old:         map[string]string{"0002": oldDebianEntry, "0003": oldTalosEntry, "0005": ubuntuEntry},
			wantDeleted: []string{"--bootnum 0002 --delete-bootnum", "--bootnum 0003 --delete-bootnum"},
			wantLeft:    []string{"0005"},
		},
		{
			name:        "BootNext names an earlier entry",
			fixture:     newFixture,
			old:         map[string]string{"0003": oldDebianEntry},
			oldNext:     "0003",
			wantDeleted: []string{"--bootnum 0003 --delete-bootnum"},
			wantNext:    true,
		},
		{
			name:     "entries Fleet did not create",
			fixture:  newFixture,
			old:      map[string]string{"0005": ubuntuEntry, "0007": notFleetEntry},
			oldNext:  "0005",
			wantLeft: []string{"0005", "0007"},
		},
		{
			// foreignEntries holds a longer label, one in another case and
			// network entries with a Fleet label.
			name:        "entries that look like Fleet's",
			fixture:     newFixture,
			old:         entries(map[string]string{"0002": oldDebianEntry}),
			oldNext:     "0011",
			wantDeleted: []string{"--bootnum 0002 --delete-bootnum"},
			wantLeft:    slices.Sorted(maps.Keys(foreignEntries())),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := c.fixture(t)
			f.runner.efiOld, f.runner.efiOldNext = maps.Clone(c.old), c.oldNext
			if err := f.run(); err != nil {
				t.Fatalf("install: %v\n%s", err, f.log.String())
			}
			if got := efibootmgrCalls(f, "--delete-bootnum"); !slices.Equal(got, c.wantDeleted) {
				t.Fatalf("deleted %q; want %q", got, c.wantDeleted)
			}
			if got := efibootmgrCalls(f, "--delete-bootnext"); c.wantNext != (len(got) == 1) || len(got) > 1 {
				t.Fatalf("cleared BootNext %d times; want it cleared %v", len(got), c.wantNext)
			}
			if got := slices.Sorted(maps.Keys(f.runner.efiOld)); !slices.Equal(got, c.wantLeft) {
				t.Fatalf("entries left %v; want %v", got, c.wantLeft)
			}
			if !f.runner.efi.created || !f.runner.efi.next || f.host.poweroff != 1 {
				t.Fatalf("new entry present %v, BootNext set %v, powered off %d times", f.runner.efi.created, f.runner.efi.next, f.host.poweroff)
			}
			for _, number := range c.wantDeleted {
				number = strings.Fields(number)[1]
				if !strings.Contains(f.log.String(), "removed the earlier boot entry Boot"+number+" ") {
					t.Errorf("log does not record removing Boot%s:\n%s", number, f.log.String())
				}
			}
		})
	}
}

// A failure while removing the earlier entries, or after, disarms the disk
// and leaves no entry the install added. The disarm deletes only the new
// entry, even where it took an earlier entry's number, and never restores
// or deletes an earlier one again.
func TestEarlierBootEntryCleanupFailuresDisarm(t *testing.T) {
	cases := []struct {
		name        string
		setup       func(*fixture)
		wantDeleted []string
		wantOld     []string
		wantCreate  bool
	}{
		{
			name: "delete fails",
			setup: func(f *fixture) {
				f.runner.fail = func(call []string) bool {
					return slices.Equal(call, []string{"efibootmgr", "--bootnum", "0003", "--delete-bootnum"})
				}
			},
			wantDeleted: []string{"--bootnum 0002 --delete-bootnum", "--bootnum 0003 --delete-bootnum"},
			wantOld:     []string{"0003", "0004", "0005"},
		},
		{
			name:        "delete leaves the entry",
			setup:       func(f *fixture) { f.runner.efiKeep = map[string]bool{"0003": true} },
			wantDeleted: []string{"--bootnum 0002 --delete-bootnum", "--bootnum 0003 --delete-bootnum", "--bootnum 0004 --delete-bootnum"},
			wantOld:     []string{"0003", "0005"},
		},
		{
			name: "BootNext naming an earlier entry is not cleared",
			setup: func(f *fixture) {
				f.runner.efiOldNext = "0002"
				f.runner.fail = func(call []string) bool { return slices.Equal(call, []string{"efibootmgr", "--delete-bootnext"}) }
			},
			wantDeleted: []string{"--bootnum 0002 --delete-bootnum", "--bootnum 0003 --delete-bootnum", "--bootnum 0004 --delete-bootnum"},
			wantOld:     []string{"0005"},
		},
		{
			name: "BootNext not set after the cleanup",
			setup: func(f *fixture) {
				f.runner.fail = func(call []string) bool { return len(call) > 1 && call[1] == "--bootnext" }
			},
			wantDeleted: []string{
				"--bootnum 0002 --delete-bootnum", "--bootnum 0003 --delete-bootnum", "--bootnum 0004 --delete-bootnum",
				"--bootnum 0004 --delete-bootnum",
			},
			wantOld:    []string{"0005"},
			wantCreate: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.runner.efiOld = map[string]string{"0002": oldDebianEntry, "0003": oldTalosEntry, "0004": oldDebianEntry, "0005": ubuntuEntry}
			c.setup(f)
			err := f.run()
			f.assertAfterWrite(err, CodeBootEntry)
			if f.reportPresent() {
				t.Fatal("the report token or its unit link is still on the disk")
			}
			if got := efibootmgrCalls(f, "--delete-bootnum"); !slices.Equal(got, c.wantDeleted) {
				t.Fatalf("deleted %q; want %q", got, c.wantDeleted)
			}
			if got := slices.Sorted(maps.Keys(f.runner.efiOld)); !slices.Equal(got, c.wantOld) {
				t.Fatalf("earlier entries left %v; want %v", got, c.wantOld)
			}
			if created := f.runner.efiCreate != ""; created != c.wantCreate {
				t.Fatalf("ran efibootmgr --create %v; want %v", created, c.wantCreate)
			}
			if f.runner.efi.created || f.runner.efi.next {
				t.Fatalf("new entry present %v, BootNext set %v after disarming", f.runner.efi.created, f.runner.efi.next)
			}
			if strings.Contains(f.log.String(), "removing the boot entry failed") {
				t.Fatalf("the disarm could not remove its boot entry:\n%s", f.log.String())
			}
		})
	}
}

// A written status the endpoint does not take disarms an install that
// removed earlier entries: the new entry goes, the earlier ones stay gone,
// and the entry Fleet did not create stays.
func TestWrittenNotTakenAfterCleanupRemovesOnlyTheNewEntry(t *testing.T) {
	f := newFixture(t)
	f.runner.efiOld = map[string]string{"0004": oldDebianEntry, "0005": ubuntuEntry}
	f.statusAnswers = []int{204, 403}
	if err := f.run(); RefusalCode(err) != CodeWrittenUnreachable {
		t.Fatalf("install returned %v", err)
	}
	want := []string{"--bootnum 0004 --delete-bootnum", "--bootnum 0004 --delete-bootnum"}
	if got := efibootmgrCalls(f, "--delete-bootnum"); !slices.Equal(got, want) {
		t.Fatalf("deleted %q; want %q", got, want)
	}
	if f.runner.efi.created || f.runner.efi.next || fmt.Sprint(slices.Sorted(maps.Keys(f.runner.efiOld))) != "[0005]" {
		t.Fatalf("new entry present %v, BootNext set %v, earlier entries %v", f.runner.efi.created, f.runner.efi.next, f.runner.efiOld)
	}
	if !strings.Contains(f.log.String(), "disarm: removed boot entries [0004] and BootNext") {
		t.Fatalf("log does not record the disarm removing the new entry:\n%s", f.log.String())
	}
}
