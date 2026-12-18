package osinstall

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"go.datum.net/fleet/internal/httpsboot"
)

func (f *fixture) mirroredOldOS() {
	f.sys["sys/block/nvme1n1/nvme1n1p2"] = &fstest.MapFile{Mode: 0o755 | fs.ModeDir}
	f.sys["sys/block/nvme1n1/nvme1n1p2/dev"] = &fstest.MapFile{Data: []byte("259:5\n")}
	f.sys["sys/block/nvme1n1/nvme1n1p2/partition"] = &fstest.MapFile{Data: []byte("2\n")}
	f.sys["dev/nvme1n1p2"] = &fstest.MapFile{}
	f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + poolUUID + "\nTYPE=btrfs\n"}
	f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p2\nUUID=" + poolUUID + "\nUUID_SUB=0b0b0b0b-1111-4222-8333-944455556666\nTYPE=btrfs\n"
	f.runner.wipefs["/dev/nvme1n1"] = "gpt\ngpt\nPMBR\n"
	f.runner.wipefs["/dev/nvme1n1p2"] = "btrfs\n"
	f.runner.probe["/dev/nvme1n1"] = probeAnswer{out: "DEVNAME=/dev/nvme1n1\nPTUUID=11111111-2222-3333-4444-555555555555\nPTTYPE=gpt\n"}
	f.sys["sys/block/nvme1n1/dev"] = &fstest.MapFile{Data: []byte("259:4\n")}
	other := &memTarget{data: make([]byte, diskBytes), dev: "259:4"}
	other.onReread = func() {
		delete(f.sys, "sys/block/nvme1n1/nvme1n1p2")
		delete(f.sys, "sys/block/nvme1n1/nvme1n1p2/dev")
		delete(f.sys, "sys/block/nvme1n1/nvme1n1p2/partition")
		delete(f.sys, "dev/nvme1n1p2")
	}
	f.host.targets = map[string]*memTarget{"/dev/nvme1n1": other}
}

func (f *fixture) wipeConfig(disks ...string) {
	config := httpsboot.WipeConfig{Version: httpsboot.WipeConfigVersion, Operation: operation, SystemUUID: testUUID, InstallTarget: targetSerial, Disks: disks,
		Status: f.config.Status, TrustPEM: f.config.TrustPEM}
	f.rawConfig, _ = json.Marshal(config)
}

func (f *fixture) erased() []string {
	var out []string
	for _, call := range f.runner.calls {
		if call[0] == "wipefs" && call[1] == "--all" {
			out = append(out, call[len(call)-1])
		}
	}
	return out
}

func TestAWipedDiskLetsTheNextInstallPassTheDiskMemberCheck(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	f.assertFailed(f.run(), CodeDiskMember)

	f.statuses, f.configGets = nil, 0
	f.wipeConfig(otherSerial)
	if err := f.run(); err != nil {
		t.Fatalf("wipe: %v\n%s", err, f.log.String())
	}
	if len(f.statuses) != 2 || f.statuses[1].State != httpsboot.InstallerWritten || len(f.statuses[1].Wiped) != 1 {
		t.Fatalf("statuses %+v", f.statuses)
	}
	wiped := f.statuses[1].Wiped[0]
	if wiped.Serial != otherSerial || wiped.Device != "259:4" || wiped.SizeBytes != diskBytes ||
		!slices.Equal(wiped.Found, []string{"gpt", "PMBR", "btrfs"}) || !slices.Equal(wiped.Removed, []string{"btrfs", "gpt", "PMBR"}) {
		t.Fatalf("wiped %+v", wiped)
	}
	if erased := f.erased(); !slices.Equal(erased, []string{"/dev/block/259:5", "/dev/block/259:4"}) {
		t.Fatalf("erased %v; want the other disk's partition, then the disk", erased)
	}
	if last := f.host.opened[len(f.host.opened)-1]; last != "/dev/block/259:4" {
		t.Fatalf("the partition re-read after the wipe opened %s, not the disk's device number node", last)
	}
	if f.host.target.writes != 0 || !bytes0(f.host.target.data) || slices.Contains(f.host.opened, "/dev/nvme0n1") {
		t.Fatal("the wipe opened or wrote the install target")
	}
	if f.host.poweroff != 1 {
		t.Fatalf("powered off %d times", f.host.poweroff)
	}

	f.statuses, f.configGets, f.rawConfig, f.host.poweroff = nil, 0, nil, 0
	if err := f.run(); err != nil {
		t.Fatalf("the install after the wipe: %v\n%s", err, f.log.String())
	}
	if last := f.statuses[len(f.statuses)-1]; last.State != httpsboot.InstallerWritten {
		t.Fatalf("statuses %+v", f.statuses)
	}
}

func bytes0(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

func TestWipeRefusesWithoutWiping(t *testing.T) {
	for name, test := range map[string]struct {
		setup func(*fixture)
		disks []string
		code  string
	}{
		"a disk not on the server": {func(*fixture) {}, []string{"S5XXNA0R000000"}, CodeWipeDiskAbsent},
		"two disks with the serial": {func(f *fixture) {
			nvme(f.sys, "nvme2n1", otherSerial, diskBytes/512, 512)
		}, []string{otherSerial}, CodeWipeDiskAmbiguous},
		"a mounted partition": {func(f *fixture) {
			f.runner.lsblk["/dev/nvme1n1"] = lsblkJSON("/dev/nvme1n1", `{"path":"/dev/nvme1n1p2","type":"part","mountpoints":["/mnt"]}`)
		}, []string{otherSerial}, CodeWipeDiskInUse},
		"swap": {func(f *fixture) {
			f.runner.lsblk["/dev/nvme1n1"] = lsblkJSON("/dev/nvme1n1", `{"path":"/dev/nvme1n1p2","type":"part","mountpoints":["[SWAP]"]}`)
		}, []string{otherSerial}, CodeWipeDiskInUse},
		"a stacked device": {func(f *fixture) {
			f.runner.lsblk["/dev/nvme1n1"] = lsblkJSON("/dev/nvme1n1", `{"path":"/dev/nvme1n1p2","type":"part","mountpoints":[null],"children":[{"path":"/dev/md0","type":"raid1","mountpoints":[null]}]}`)
		}, []string{otherSerial}, CodeWipeDiskInUse},
		"a holder": {func(f *fixture) {
			f.sys["sys/block/nvme1n1/holders/dm-0"] = &fstest.MapFile{Mode: 0o755 | fs.ModeDir}
		}, []string{otherSerial}, CodeWipeDiskInUse},
		"open in a process": {func(f *fixture) {
			f.sys["proc/412/fd/3"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("/dev/nvme1n1p2")}
		}, []string{otherSerial}, CodeWipeDiskInUse},
		"refused an exclusive open": {func(f *fixture) {
			f.host.targets["/dev/nvme1n1"].dev = "259:busy"
		}, []string{otherSerial}, CodeWipeDiskChanged},
		"another server's system UUID": {func(f *fixture) {
			f.sys["sys/class/dmi/id/product_uuid"] = &fstest.MapFile{Data: []byte("11111111-2222-4333-8444-555555555555\n")}
		}, []string{otherSerial}, CodeWrongServer},
		"another boot root": {func(f *fixture) {
			f.config.TrustPEM = string(f.mirror.rootPEM)
		}, []string{otherSerial}, CodeTrustMismatch},
		"a read-only disk": {func(f *fixture) {
			f.sys["sys/block/nvme1n1/ro"] = &fstest.MapFile{Data: []byte("1\n")}
		}, []string{otherSerial}, CodeWipeDiskReadOnly},
		"removable media": {func(f *fixture) {
			f.sys["sys/block/nvme1n1/removable"] = &fstest.MapFile{Data: []byte("1\n")}
		}, []string{otherSerial}, CodeWipeBootMedia},
		"the install target under another serial": {func(f *fixture) {
			f.sys["sys/block/nvme1n1/dev"] = &fstest.MapFile{Data: []byte("259:nvme0n1\n")}
		}, []string{otherSerial}, CodeWipeInstallTarget},
		"no install target on the server": {func(f *fixture) {
			delete(f.sys, "sys/block/nvme0n1/device/serial")
			nvme(f.sys, "nvme0n1", "S5XXNA0R555555", diskBytes/512, 512)
		}, []string{otherSerial}, CodeWipeInstallTarget},
		"a disk that changes before its wipe": {func(f *fixture) {
			f.runner.fail = func(call []string) bool {
				if call[0] == "wipefs" && call[len(call)-1] == "/dev/block/259:5" {
					f.sys["sys/block/nvme1n1/size"] = &fstest.MapFile{Data: []byte("4096\n")}
				}
				return false
			}
		}, []string{otherSerial}, CodeWipeDiskChanged},
		"the second disk is in use": {func(f *fixture) {
			nvme(f.sys, "nvme2n1", "S5XXNA0R888888", diskBytes/512, 512)
			f.runner.lsblk["/dev/nvme2n1"] = lsblkJSON("/dev/nvme2n1", `{"path":"/dev/nvme2n1p1","type":"part","mountpoints":["/"]}`)
		}, []string{otherSerial, "S5XXNA0R888888"}, CodeWipeDiskInUse},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.mirroredOldOS()
			test.setup(f)
			f.wipeConfig(test.disks...)
			err := f.run()
			if got := RefusalCode(err); err == nil || got != test.code {
				t.Fatalf("refused %s (%v); want %s", got, err, test.code)
			}
			if erased := f.erased(); len(erased) != 0 {
				t.Fatalf("erased %v", erased)
			}
			if len(f.statuses) != 2 || f.statuses[1].State != httpsboot.InstallerFailed || f.statuses[1].Code != test.code || len(f.statuses[1].Wiped) != 0 {
				t.Fatalf("statuses %+v", f.statuses)
			}
			if f.host.poweroff != 0 || MayHaveWritten(test.code) {
				t.Fatalf("a refusal before the wipe powered off %d times or counts as written", f.host.poweroff)
			}
		})
	}
}

func TestWipeFailsWhenSignaturesRemain(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	f.runner.keepOnErase = map[string]string{"/dev/nvme1n1": "PMBR\n"}
	f.wipeConfig(otherSerial)
	err := f.run()
	if RefusalCode(err) != CodeWipeRemaining || !strings.Contains(err.Error(), "PMBR") || !MayHaveWritten(CodeWipeRemaining) {
		t.Fatalf("%v", err)
	}
	if len(f.statuses) != 2 || f.statuses[1].Code != CodeWipeRemaining {
		t.Fatalf("statuses %+v", f.statuses)
	}
}

func TestWipeConfigNeverNamesTheInstallTargetOrAKernelName(t *testing.T) {
	for _, disks := range [][]string{{targetSerial}, {"/dev/nvme1n1"}, {"nvme1n1p2 "}} {
		f := newFixture(t)
		f.mirroredOldOS()
		f.wipeConfig(disks...)
		if err := f.run(); err == nil || len(f.statuses) != 0 || len(f.erased()) != 0 {
			t.Fatalf("%v: %v, statuses %+v", disks, err, f.statuses)
		}
	}
}

func TestADiskThatTurnsBusyAfterAnotherIsWipedReportsTheWipedDisk(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	const second = "S5XXNA0R888888"
	nvme(f.sys, "nvme2n1", second, diskBytes/512, 512)
	f.runner.lsblk["/dev/nvme2n1"] = lsblkJSON("/dev/nvme2n1")
	f.host.targets["/dev/nvme2n1"] = &memTarget{data: make([]byte, diskBytes), dev: "259:nvme2n1"}
	f.runner.fail = func(call []string) bool {
		if call[0] == "wipefs" && call[1] == "--all" && call[len(call)-1] == "/dev/block/259:4" {
			f.runner.lsblk["/dev/nvme2n1"] = lsblkJSON("/dev/nvme2n1", `{"path":"/dev/nvme2n1p1","type":"part","mountpoints":["/mnt"]}`)
		}
		return false
	}
	f.wipeConfig(otherSerial, second)
	err := f.run()
	if RefusalCode(err) != CodeWipeRefusedAfterWipe || !MayHaveWritten(CodeWipeRefusedAfterWipe) {
		t.Fatalf("refused %s (%v); want %s", RefusalCode(err), err, CodeWipeRefusedAfterWipe)
	}
	if erased := f.erased(); !slices.Equal(erased, []string{"/dev/block/259:5", "/dev/block/259:4"}) {
		t.Fatalf("erased %v; want only the first disk", erased)
	}
	if len(f.statuses) != 2 {
		t.Fatalf("statuses %+v", f.statuses)
	}
	failed := f.statuses[1]
	if failed.State != httpsboot.InstallerFailed || failed.Code != CodeWipeRefusedAfterWipe || len(failed.Wiped) != 1 || failed.Wiped[0].Serial != otherSerial ||
		!slices.Equal(failed.Wiped[0].Removed, []string{"btrfs", "gpt", "PMBR"}) {
		t.Fatalf("failed status %+v", failed)
	}
	if f.host.poweroff != 0 {
		t.Fatalf("powered off %d times", f.host.poweroff)
	}
}

func TestAWipeThatFailsBeforeAnyDiskKeepsItsCode(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	f.runner.fail = func(call []string) bool { return call[0] == "wipefs" && call[1] == "--all" }
	f.wipeConfig(otherSerial)
	if err := f.run(); RefusalCode(err) != CodeWipeFailed || len(f.statuses) != 2 || len(f.statuses[1].Wiped) != 0 {
		t.Fatalf("%v, statuses %+v", err, f.statuses)
	}
}

func TestAWipeClearsADiskWith4096ByteBlocks(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	f.sys["sys/block/nvme1n1/queue/logical_block_size"] = &fstest.MapFile{Data: []byte("4096\n")}
	f.wipeConfig(otherSerial)
	if err := f.run(); err != nil {
		t.Fatalf("wipe: %v\n%s", err, f.log.String())
	}
	if len(f.statuses) != 2 || f.statuses[1].State != httpsboot.InstallerWritten || len(f.statuses[1].Wiped) != 1 || f.statuses[1].Wiped[0].Serial != otherSerial {
		t.Fatalf("statuses %+v", f.statuses)
	}
	if erased := f.erased(); !slices.Equal(erased, []string{"/dev/block/259:5", "/dev/block/259:4"}) {
		t.Fatalf("erased %v", erased)
	}
}

func TestAWipeAddressesEachDiskByItsDeviceNumber(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	const newcomer = "S5XXNA0R888888"
	opens := 0
	f.host.beforeOpen = func(device string) {
		if device != "/dev/nvme1n1" {
			return
		}
		if opens++; opens != 2 {
			return
		}
		for name, file := range maps.Clone(f.sys) {
			if strings.HasPrefix(name, "sys/block/nvme1n1/") || name == "dev/nvme1n1" || name == "dev/nvme1n1p2" {
				delete(f.sys, name)
				f.sys[strings.ReplaceAll(name, "nvme1n1", "nvme3n1")] = file
			}
		}
		for name, kinds := range maps.Clone(f.runner.wipefs) {
			if strings.HasPrefix(name, "/dev/nvme1n1") {
				delete(f.runner.wipefs, name)
				f.runner.wipefs[strings.ReplaceAll(name, "nvme1n1", "nvme3n1")] = kinds
			}
		}
		nvme(f.sys, "nvme1n1", newcomer, diskBytes/512, 512)
		f.sys["sys/block/nvme1n1/nvme1n1p1/dev"] = &fstest.MapFile{Data: []byte("259:8\n")}
		f.sys["sys/block/nvme1n1/nvme1n1p1/partition"] = &fstest.MapFile{Data: []byte("1\n")}
		f.runner.wipefs["/dev/nvme1n1"] = "gpt\nPMBR\n"
		f.runner.wipefs["/dev/nvme1n1p1"] = "xfs\n"
	}
	f.wipeConfig(otherSerial)
	err := f.run()
	if opens < 2 {
		t.Fatalf("the disk was opened %d times; the rename never happened", opens)
	}
	if RefusalCode(err) != CodeWipeFailed || !MayHaveWritten(CodeWipeFailed) || !strings.Contains(err.Error(), "during its wipe") {
		t.Fatalf("refused %s (%v); want %s for a disk renamed between its re-check and its wipe", RefusalCode(err), err, CodeWipeFailed)
	}
	if erased := f.erased(); !slices.Equal(erased, []string{"/dev/block/259:5", "/dev/block/259:4"}) {
		t.Fatalf("erased %v; want only the checked disk's device numbers", erased)
	}
	if f.runner.wipefs["/dev/nvme1n1"] != "gpt\nPMBR\n" || f.runner.wipefs["/dev/nvme1n1p1"] != "xfs\n" {
		t.Fatalf("the wipe reached the disk that took the kernel name: %v", f.runner.wipefs)
	}
	if f.runner.wipefs["/dev/nvme3n1"] != "" || f.runner.wipefs["/dev/nvme3n1p2"] != "" {
		t.Fatalf("the wipe missed the checked disk under its new name: %v", f.runner.wipefs)
	}
	if len(f.statuses) != 2 || f.statuses[1].Code != CodeWipeFailed || len(f.statuses[1].Wiped) != 0 {
		t.Fatalf("statuses %+v; a disk whose identity changed is not reported wiped", f.statuses)
	}
}

func diskBootEntry(number, mark, guid string) string {
	return "Boot" + number + mark + "debian\tPciRoot(0x0)/Pci(0x1,0x1)/NVMe(0x1,00-00-00-00-00-00-00-00)/HD(1,GPT," + strings.ToUpper(guid) + ",0x800,0x100000)/File(\\EFI\\debian\\shimx64.efi)\n"
}

const (
	oldOSESP   = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	staleEntry = "12345678-1234-4234-8234-123456789abc"
)

func TestAWipeOfAMirroredOldOSRecordsItsBootEntry(t *testing.T) {
	f := newFixture(t)
	f.mirroredOldOS()
	f.runner.efiOrder = "0001,0003,0002"
	f.runner.efiDisks = diskBootEntry("0003", "* ", oldOSESP) + diskBootEntry("0002", "* ", rootGUID)
	f.wipeConfig(otherSerial)
	if err := f.run(); err != nil {
		t.Fatalf("wipe: %v\n%s", err, f.log.String())
	}
	if len(f.statuses) != 2 || f.statuses[1].State != httpsboot.InstallerWritten || len(f.statuses[1].Wiped) != 1 {
		t.Fatalf("statuses %+v", f.statuses)
	}
	if wiped := f.statuses[1].Wiped[0]; wiped.Serial != otherSerial || wiped.BootEntry != "0003" {
		t.Fatalf("wiped %+v; want the old OS disk with Boot0003, the first disk entry", wiped)
	}
	if erased := f.erased(); !slices.Equal(erased, []string{"/dev/block/259:5", "/dev/block/259:4"}) {
		t.Fatalf("erased %v", erased)
	}
}

func TestAWipeReadsARealServersBootEntries(t *testing.T) {
	captured, err := os.ReadFile("testdata/efibootmgr-supermicro.txt")
	if err != nil {
		t.Fatal(err)
	}
	const otherPartition = "ffffffff-bbbb-cccc-dddd-eeeeeeeeeeee"
	for name, test := range map[string]struct {
		replace []string
		want    string
	}{
		"the first entry is on the wiped disk":                          {want: "0008"},
		"the first two entries are stale and the third is on that disk": {replace: []string{oldOSESP, otherPartition, staleEntry, oldOSESP}, want: "0000"},
		"CRLF line endings": {replace: []string{"\n", "\r\n"}, want: "0008"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.mirroredOldOS()
			f.runner.efiCapture = strings.NewReplacer(test.replace...).Replace(string(captured))
			f.wipeConfig(otherSerial)
			if err := f.run(); err != nil {
				t.Fatalf("wipe: %v\n%s", err, f.log.String())
			}
			if len(f.statuses) != 2 || len(f.statuses[1].Wiped) != 1 || f.statuses[1].Wiped[0].BootEntry != test.want {
				t.Fatalf("statuses %+v; want boot entry %q", f.statuses, test.want)
			}
		})
	}
}

func TestARealServersBootEntriesParse(t *testing.T) {
	captured, err := os.ReadFile("testdata/efibootmgr-supermicro.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := parseEFI(captured)
	if order := strings.Join(want.Order, ","); order != "0008,0005,0000,0004,0002,0003,0006,0007,0001" {
		t.Fatalf("boot order %s", order)
	}
	if len(want.Entries) != 10 || want.Next != "" || slices.Contains(want.Order, "0009") {
		t.Fatalf("parsed %+v; want ten entries, with Boot0009 outside the order and no BootNext", want)
	}
	for number := range want.Entries {
		if !want.Active[number] {
			t.Errorf("Boot%s reads as inactive", number)
		}
	}
	if got := parseEFI([]byte(strings.ReplaceAll(string(captured), "\n", "\r\n"))); !reflect.DeepEqual(got, want) {
		t.Fatalf("with CRLF line endings the entries parse as %+v; want %+v", got, want)
	}
}

func TestAWipeRecordsTheFirstDiskBootEntryOnlyAsInformation(t *testing.T) {
	for name, test := range map[string]struct {
		order, entries string
		fail           bool
		want           string
	}{
		"a stale entry first, then the wiped disk":        {order: "0005,0003,0002", entries: diskBootEntry("0005", "* ", staleEntry) + diskBootEntry("0003", "* ", oldOSESP) + diskBootEntry("0002", "* ", rootGUID), want: "0003"},
		"the install target boots first":                  {order: "0001,0002,0003", entries: diskBootEntry("0002", "* ", rootGUID) + diskBootEntry("0003", "* ", oldOSESP)},
		"an inactive entry on the wiped disk":             {order: "0003,0002", entries: diskBootEntry("0003", " ", oldOSESP) + diskBootEntry("0002", "* ", rootGUID)},
		"no disk in the boot order, as on a blank server": {order: "0001,0000"},
		"an unreadable boot order":                        {fail: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.mirroredOldOS()
			f.runner.efiOrder, f.runner.efiDisks = test.order, test.entries
			if test.fail {
				f.runner.fail = func(call []string) bool { return call[0] == "efibootmgr" }
			}
			f.wipeConfig(otherSerial)
			if err := f.run(); err != nil {
				t.Fatalf("wipe: %v\n%s", err, f.log.String())
			}
			if len(f.statuses) != 2 || len(f.statuses[1].Wiped) != 1 || f.statuses[1].Wiped[0].BootEntry != test.want {
				t.Fatalf("statuses %+v; want boot entry %q", f.statuses, test.want)
			}
		})
	}
}

func TestEightDisksShareTheStatusSignatureCap(t *testing.T) {
	var kinds []string
	for kind := range httpsboot.MaxWipeSignatures {
		kinds = append(kinds, fmt.Sprintf("kind%d", kind))
	}
	if got, dropped := bounded(kinds, httpsboot.WipeSignatureLimit(1)); len(got) != httpsboot.MaxWipeSignatures || *dropped != 0 {
		t.Fatalf("one disk keeps %d signatures", len(got))
	}
	if got, dropped := bounded(kinds, httpsboot.WipeSignatureLimit(httpsboot.MaxWipeDisks)); len(got) != httpsboot.MaxWipeStatusSignatures/(2*httpsboot.MaxWipeDisks) || int(*dropped) != len(kinds)-len(got) {
		t.Fatalf("each of eight disks keeps %d signatures and drops %d", len(got), *dropped)
	}
}

func TestAWipeCountsTheSignaturesItsRecordDrops(t *testing.T) {
	for name, test := range map[string]struct {
		extra   int
		dropped int32
	}{
		"a full list":    {extra: httpsboot.MaxWipeSignatures - 2},
		"a trimmed list": {extra: httpsboot.MaxWipeSignatures + 3, dropped: 5},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.mirroredOldOS()
			var kinds strings.Builder
			for kind := range test.extra {
				fmt.Fprintf(&kinds, "kind%d\nkind%d\n", kind, kind)
			}
			f.runner.wipefs["/dev/nvme1n1p2"] = kinds.String()
			f.wipeConfig(otherSerial)
			if err := f.run(); err != nil {
				t.Fatalf("wipe: %v\n%s", err, f.log.String())
			}
			wiped := f.statuses[1].Wiped[0]
			if len(wiped.Found) != httpsboot.MaxWipeSignatures || len(wiped.Removed) != httpsboot.MaxWipeSignatures ||
				wiped.FoundDropped == nil || *wiped.FoundDropped != test.dropped || wiped.RemovedDropped == nil || *wiped.RemovedDropped != test.dropped {
				t.Fatalf("wiped %+v; want %d kinds dropped from each list", wiped, test.dropped)
			}
		})
	}
}
