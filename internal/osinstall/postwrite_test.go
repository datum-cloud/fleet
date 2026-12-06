package osinstall

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"go.datum.net/fleet/internal/httpsboot"
)

func TestMemberSignaturesOnTheTargetWriteNothing(t *testing.T) {
	types := []string{
		"LVM2_member", "linux_raid_member", "zfs_member", "ceph_bluestore", "crypto_LUKS", "bcache",
		"ddf_raid_member", "isw_raid_member", "lsi_mega_raid_member", "VMFS_volume_member", "drbd", "BitLocker",
	}
	for _, kind := range types {
		for _, device := range []string{"nvme0n1", "nvme0n1p3"} {
			t.Run(kind+" on "+device, func(t *testing.T) {
				f := newFixture(t)
				f.runner.blkid += fmt.Sprintf("\nDEVNAME=/dev/%s\nUUID=6b1e2f3a-1111-4222-8333-944455556666\nUUID_SUB=0c9f8e7d-1111-4222-8333-944455556666\nLABEL=host:0\nTYPE=%s\n", device, kind)
				f.assertFailed(f.run(), CodeDiskMember)
				f.assertNoWrite()
				if MayHaveWritten(CodeDiskMember) {
					t.Fatal("a member refusal is classed as after the write")
				}
			})
		}
	}
}

func TestMemberSignaturesElsewhereAndPlainFilesystemsOnTheTargetInstall(t *testing.T) {
	f := newFixture(t)
	f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p1\nTYPE=LVM2_member\n" +
		"\nDEVNAME=/dev/nvme0n1p2\nUUID=0d7c2a33-1111-4222-8333-944455556666\nTYPE=xfs\n" +
		"\nDEVNAME=/dev/nvme0n1p3\nUUID=1e7c2a33-1111-4222-8333-944455556666\nTYPE=swap\n" +
		"\nDEVNAME=/dev/nvme0n1p15\nUUID=ABCD-1234\nSEC_TYPE=msdos\nTYPE=vfat\n"
	if err := f.run(); err != nil {
		t.Fatalf("install: %v", err)
	}
}

func TestEveryCodeHasOneSideOfTheWrite(t *testing.T) {
	for code := range mayHaveWritten {
		if (httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: code}).Validate() != nil {
			t.Errorf("code %q is not a valid status code", code)
		}
	}
	if !MayHaveWritten("unknown-code") {
		t.Error("an unknown code is classed as before the write")
	}
}

// assertAfterWrite checks a failure that may follow the write: the code is
// classed after the write, failed was posted with it, and the machine
// stayed on.
func (f *fixture) assertAfterWrite(err error, code string) {
	f.t.Helper()
	f.assertFailed(err, code)
	if !MayHaveWritten(code) {
		f.t.Fatalf("%s is classed as before the write", code)
	}
	if f.host.poweroff != 0 {
		f.t.Fatal("powered off after a failure")
	}
}

func (f *fixture) reportPresent() bool {
	_, err := os.Lstat(filepath.Join(f.target, reportConfigPath))
	_, linkErr := os.Lstat(filepath.Join(f.target, reportUnitLink))
	return err == nil || linkErr == nil
}

// wiped reports whether the disk holds the image with exactly the root and
// ESP starts zeroed, false when it holds the image untouched, and fails
// the test when it holds anything else.
func (f *fixture) wiped() bool {
	f.t.Helper()
	intact := make([]byte, diskBytes)
	copy(intact, f.image)
	wiped := bytes.Clone(intact)
	clear(wiped[4096*sectorBytes : 4096*sectorBytes+1<<20])
	clear(wiped[2048*sectorBytes : 4096*sectorBytes])
	switch data := f.host.target.data; {
	case bytes.Equal(data, wiped):
		return true
	case bytes.Equal(data, intact):
		return false
	default:
		for i := range data {
			if data[i] != intact[i] && data[i] != wiped[i] {
				f.t.Fatalf("the disk differs at byte %d (sector %d) from both the image and the image with its partition starts wiped", i, i/sectorBytes)
			}
		}
		f.t.Fatal("the disk wiped some but not all of the root and ESP starts")
		return false
	}
}

func TestWipeStartsZeroesExactlyThePartitionStarts(t *testing.T) {
	cases := []struct {
		name      string
		root, esp gptPartition
	}{
		{"ESP smaller than a MiB, root larger", gptPartition{FirstLBA: 4096, LastLBA: 4096 + 2999}, gptPartition{FirstLBA: 2048, LastLBA: 2048 + 999}},
		{"root smaller than a MiB, ESP larger", gptPartition{FirstLBA: 8192, LastLBA: 8192 + 99}, gptPartition{FirstLBA: 2048, LastLBA: 2048 + 4095}},
		{"both exactly a MiB and adjacent", gptPartition{FirstLBA: 4096, LastLBA: 6143}, gptPartition{FirstLBA: 2048, LastLBA: 4095}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := make([]byte, 32<<20)
			for i := range before {
				before[i] = byte(0x5a ^ i ^ i>>9)
			}
			target := &memTarget{data: bytes.Clone(before), dev: "259:nvme0n1"}
			in := &Installer{Host: &fakeHost{target: target}}
			d := disk{Name: "nvme0n1", Dev: "259:nvme0n1", SizeBytes: int64(len(before))}
			if err := in.wipeStarts(d, stagedImage{Layout: imageLayout{Root: c.root, ESP: c.esp}}); err != nil {
				t.Fatal(err)
			}
			want := bytes.Clone(before)
			for _, p := range []gptPartition{c.root, c.esp} {
				start := int64(p.FirstLBA) * sectorBytes
				end := min(start+1<<20, int64(p.LastLBA+1)*sectorBytes)
				clear(want[start:end])
			}
			for i := range want {
				if target.data[i] != want[i] {
					t.Fatalf("byte %d (sector %d) is %#x; want %#x", i, i/sectorBytes, target.data[i], want[i])
				}
			}
			if !target.synced || !target.flushed || !target.closed {
				t.Fatalf("synced %v, flushed %v, closed %v", target.synced, target.flushed, target.closed)
			}
		})
	}
}

func TestFailuresBeforeSeedingLeaveNoToken(t *testing.T) {
	cases := []struct {
		name  string
		code  string
		setup func(*fixture)
	}{
		{"write fails", CodeWrite, func(f *fixture) { f.host.target.writeErr = errors.New("I/O error") }},
		{"read back differs", CodeReadback, func(f *fixture) { f.host.target.tamperAt = 4096*sectorBytes + 5000 }},
		{"sgdisk fails", CodePartitionTable, func(f *fixture) { f.runner.failOn = "sgdisk" }},
		{"partition never appears", CodePartitionTable, func(f *fixture) {
			f.host.target.onReread = func() { delete(f.sys, "dev/nvme0n1p15") }
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			f.assertAfterWrite(f.run(), c.code)
			if f.reportPresent() {
				t.Fatal("the report token is on the disk")
			}
		})
	}
}

func TestTargetRenamedAfterWriteIsNotTouchedAgain(t *testing.T) {
	f := newFixture(t)
	f.host.target.onReread = func() { f.sys["sys/block/nvme0n1/dev"] = &fstest.MapFile{Data: []byte("259:7\n")} }
	f.assertAfterWrite(f.run(), CodeDiskChangedWritten)
	for _, call := range f.runner.calls {
		if call[0] == "sgdisk" || call[0] == "mount" && call[2] != "tmpfs" {
			t.Fatalf("ran %v on a disk that changed", call)
		}
	}
	if len(f.host.opened) != 1 {
		t.Fatalf("opened the target %d times", len(f.host.opened))
	}
}

func TestFailuresAfterSeedingDisarmTheDisk(t *testing.T) {
	isCall := func(prefix string) func([]string) bool {
		return func(call []string) bool { return strings.HasPrefix(strings.Join(call, " "), prefix) }
	}
	cases := []struct {
		name  string
		code  string
		wiped bool
		setup func(*fixture)
	}{
		{"root does not mount", CodeSeed, true, func(f *fixture) { f.runner.fail = isCall("mount -t ext4") }},
		{"root is not Debian", CodeSeed, true, func(f *fixture) { os.Remove(filepath.Join(f.target, "etc/debian_version")) }},
		{"root does not unmount", CodeUnmount, false, func(f *fixture) { f.runner.fail = isCall("umount " + f.target) }},
		{"ESP does not mount", CodeBootEntry, false, func(f *fixture) { f.runner.fail = isCall("mount -t vfat") }},
		{"ESP has no loader", CodeBootEntry, false, func(f *fixture) { os.RemoveAll(filepath.Join(f.esp, "EFI")) }},
		{"boot entry not created", CodeBootEntry, false, func(f *fixture) { f.runner.fail = isCall("efibootmgr --create") }},
		{"BootNext not set", CodeBootEntry, false, func(f *fixture) { f.runner.fail = isCall("efibootmgr --bootnext") }},
		{"ESP does not unmount", CodeUnmount, false, func(f *fixture) { f.runner.fail = isCall("umount " + f.esp) }},
		{"disk renamed before the ESP is mounted", CodeDiskChangedWritten, false, func(f *fixture) {
			f.runner.fail = func(call []string) bool {
				if strings.Join(call, " ") == "umount "+f.target {
					f.sys["sys/block/nvme0n1/dev"] = &fstest.MapFile{Data: []byte("259:7\n")}
				}
				return false
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			err := f.run()
			f.runErr = fmt.Sprint(err)
			f.assertAfterWrite(err, c.code)
			if c.code == CodeDiskChangedWritten {
				if f.wiped() || len(f.host.opened) != 1 || !strings.Contains(f.runErr, "the disk may still be armed") {
					t.Fatal("touched a disk that changed, or did not say it was left armed")
				}
				for _, call := range f.runner.calls {
					if call[0] == "mount" && call[2] == "vfat" {
						t.Fatalf("mounted the ESP of a disk that changed: %v", call)
					}
				}
				return
			}
			if f.reportPresent() {
				t.Fatal("the report token or its unit link is still on the disk")
			}
			if f.runner.efi.created || f.runner.efi.next {
				t.Fatalf("boot entry present %v, BootNext set %v after disarming", f.runner.efi.created, f.runner.efi.next)
			}
			if f.wiped() != c.wiped {
				t.Fatalf("wiped %v; want %v\n%s", f.wiped(), c.wiped, f.log.String())
			}
		})
	}
}

func TestWrittenIsRetriedThroughABlip(t *testing.T) {
	f := newFixture(t)
	f.statusAnswers = []int{204, 503, 503, 503, 503, 503, 503, 503, 503, 204}
	if err := f.run(); err != nil {
		t.Fatalf("install: %v", err)
	}
	if f.host.poweroff != 1 || len(f.statuses) != 10 || !f.reportPresent() {
		t.Fatalf("powered off %d times after %d posts, report present %v", f.host.poweroff, len(f.statuses), f.reportPresent())
	}
}

func TestWrittenNotTakenDisarmsAndHalts(t *testing.T) {
	cases := map[string][]int{
		"endpoint unreachable":     {204, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503},
		"report window closed now": {204, 403},
	}
	for name, answers := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.statusAnswers = answers
			err := f.run()
			if RefusalCode(err) != CodeWrittenUnreachable || !MayHaveWritten(CodeWrittenUnreachable) {
				t.Fatalf("install returned %v", err)
			}
			if len(f.statuses) != len(answers) {
				t.Fatalf("posted %d times; want %d", len(f.statuses), len(answers))
			}
			if f.host.poweroff != 0 || f.reportPresent() || f.runner.efi.created || f.runner.efi.next {
				t.Fatalf("powered off %d times, report present %v, boot entry present %v, BootNext set %v", f.host.poweroff, f.reportPresent(), f.runner.efi.created, f.runner.efi.next)
			}
		})
	}
}

func TestOpenedDeviceMustBeTheCheckedOne(t *testing.T) {
	cases := map[string]func(*fixture){
		"other device number": func(f *fixture) { f.host.target.dev = "259:9" },
		"other size":          func(f *fixture) { f.host.target.size = diskBytes + 512 },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			setup(f)
			f.assertFailed(f.run(), CodeDiskChanged)
			if f.host.target.writes != 0 {
				t.Fatalf("wrote %d times", f.host.target.writes)
			}
		})
	}
}

func TestStatusOnAnotherEndpointIsRefused(t *testing.T) {
	f := newFixture(t)
	c := f.config
	c.Status = &httpsboot.StatusConfig{URL: "https://192.0.2.11" + httpsboot.WindowPath(capability, httpsboot.WindowStatusFile)}
	c.Report.URL = "https://192.0.2.11" + httpsboot.ReportPath(operation)
	if err := c.Validate(); err != nil {
		t.Fatalf("the config must pass the contract to reach the installer's own check: %v", err)
	}
	f.rawConfig, _ = json.Marshal(c)
	err := f.run()
	if !errors.Is(err, ErrNoStatus) || len(f.statuses) != 0 {
		t.Fatalf("install returned %v after %d posts", err, len(f.statuses))
	}
	f.assertNoWrite()
}

func TestTrustRootMustBeTheBakedOne(t *testing.T) {
	f := newFixture(t)
	c := f.config
	c.TrustPEM = string(newPKI(t, nil, nil).rootPEM)
	f.rawConfig, _ = json.Marshal(c)
	f.assertFailed(f.run(), CodeTrustMismatch)
	f.assertNoWrite()
}

func TestImageFromACompressingMirrorKeepsItsLength(t *testing.T) {
	f := newFixture(t)
	f.imageGzip = true
	if err := f.run(); err != nil {
		t.Fatalf("install: %v", err)
	}
}

func TestWrittenRepeatAfterALostAnswerIsTaken(t *testing.T) {
	f := newFixture(t)
	f.window = &windowModel{dropWritten: true}
	if err := f.run(); err != nil {
		t.Fatalf("install: %v", err)
	}
	if fmt.Sprint(f.window.answers) != "[204 0 204]" {
		t.Fatalf("the endpoint answered %v; want started 204, written recorded with no answer, written repeated 204", f.window.answers)
	}
	if f.host.poweroff != 1 || !f.reportPresent() || f.wiped() {
		t.Fatalf("powered off %d times, report present %v, wiped %v", f.host.poweroff, f.reportPresent(), f.wiped())
	}
}

func TestWrittenRefusedAfterAnAcceptedReportLeavesTheDiskAsWritten(t *testing.T) {
	f := newFixture(t)
	f.window = &windowModel{before: func(m *windowModel, status httpsboot.InstallerStatus) {
		if status.State == httpsboot.InstallerWritten {
			m.reported = true
		}
	}}
	err := f.run()
	if RefusalCode(err) != CodeWrittenConflict || !MayHaveWritten(CodeWrittenConflict) {
		t.Fatalf("install returned %v", err)
	}
	if fmt.Sprint(f.window.answers) != "[204 409]" {
		t.Fatalf("the endpoint answered %v; want one written post refused 409 and no retry", f.window.answers)
	}
	if !f.reportPresent() || f.wiped() || f.host.poweroff != 0 {
		t.Fatalf("report present %v, wiped %v, powered off %d times; want the disk as written and the machine on", f.reportPresent(), f.wiped(), f.host.poweroff)
	}
	if len(f.host.opened) != 1 {
		t.Fatalf("opened the target %d times; want only the write", len(f.host.opened))
	}
	mounts := 0
	for _, call := range f.runner.calls {
		if call[0] == "mount" && call[2] == "ext4" {
			mounts++
		}
	}
	if mounts != 1 {
		t.Fatalf("mounted the installed root %d times; want only the seeding", mounts)
	}
}

// renumberAfterBootEntry makes the target's device number change once the
// boot entry is verified, as a namespace that re-enumerates after seeding
// would, so every disk step of a disarm refuses.
func (f *fixture) renumberAfterBootEntry() {
	f.runner.fail = func(call []string) bool {
		if strings.Join(call, " ") == "efibootmgr -v" && f.runner.efi.next {
			f.sys["sys/block/nvme0n1/dev"] = &fstest.MapFile{Data: []byte("259:7\n")}
		}
		return false
	}
}

func TestDisarmWithTheDiskGoneRemovesTheBootEntry(t *testing.T) {
	f := newFixture(t)
	f.statusAnswers = []int{204, 403}
	f.renumberAfterBootEntry()
	err := f.run()
	if RefusalCode(err) != CodeWrittenUnreachable || !strings.Contains(err.Error(), "the disk may still be armed") {
		t.Fatalf("install returned %v; want written-unreachable saying the disk may still be armed", err)
	}
	if f.runner.efi.created || f.runner.efi.next {
		t.Fatalf("boot entry present %v, BootNext set %v; want both removed", f.runner.efi.created, f.runner.efi.next)
	}
	if !f.reportPresent() || f.wiped() || len(f.host.opened) != 1 {
		t.Fatalf("report present %v, wiped %v, opened %d times; want the renumbered disk left alone", f.reportPresent(), f.wiped(), len(f.host.opened))
	}
	if !strings.Contains(f.log.String(), "the disk may still be armed") || !strings.Contains(f.log.String(), "boot entry and BootNext were removed") {
		t.Fatalf("log does not say the disk may still be armed:\n%s", f.log.String())
	}
}

func TestDisarmWithTheDiskGoneAfterABootEntryFailureRemovesIt(t *testing.T) {
	f := newFixture(t)
	f.runner.fail = func(call []string) bool {
		if strings.Join(call, " ") == "efibootmgr --bootnext 0004" {
			f.sys["sys/block/nvme0n1/dev"] = &fstest.MapFile{Data: []byte("259:7\n")}
			return true
		}
		return false
	}
	err := f.run()
	f.assertAfterWrite(err, CodeBootEntry)
	if f.runner.efi.created || f.runner.efi.next {
		t.Fatalf("boot entry present %v, BootNext set %v; want both removed", f.runner.efi.created, f.runner.efi.next)
	}
	if !strings.Contains(err.Error(), "the disk may still be armed") {
		t.Fatalf("error does not say the disk may still be armed: %v", err)
	}
}

func TestDisarmThatCannotRemoveTheBootEntrySaysSo(t *testing.T) {
	f := newFixture(t)
	f.statusAnswers = []int{204, 403}
	f.runner.fail = func(call []string) bool {
		joined := strings.Join(call, " ")
		if joined == "efibootmgr -v" && f.runner.efi.next {
			f.sys["sys/block/nvme0n1/dev"] = &fstest.MapFile{Data: []byte("259:7\n")}
		}
		return strings.HasPrefix(joined, "efibootmgr --bootnum") || joined == "efibootmgr --delete-bootnext"
	}
	err := f.run()
	if RefusalCode(err) != CodeWrittenUnreachable || !strings.Contains(err.Error(), "the disk may still be armed and boots next") {
		t.Fatalf("install returned %v; want written-unreachable saying the disk may still be armed", err)
	}
	if !strings.Contains(f.log.String(), "the disk may still be armed and boots next") {
		t.Fatalf("log does not say the disk may still be armed:\n%s", f.log.String())
	}
}
