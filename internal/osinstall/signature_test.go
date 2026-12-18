package osinstall

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
)

func TestMembersOnlyTheExplicitProbeSeesWriteNothing(t *testing.T) {
	cases := []struct {
		name   string
		device string
		wipefs string
		probe  probeAnswer
	}{
		{"md 0.90 at the end of a partitioned disk", "/dev/nvme0n1", "linux_raid_member\ngpt\ngpt\nPMBR\n", probeAnswer{out: "DEVNAME=/dev/nvme0n1\nVERSION=0.90.0\nTYPE=linux_raid_member\nUSAGE=raid\n"}},
		{"Intel firmware RAID on a partitioned disk", "/dev/nvme0n1", "isw_raid_member\ngpt\ngpt\nPMBR\n", probeAnswer{out: "DEVNAME=/dev/nvme0n1\nTYPE=isw_raid_member\nUSAGE=raid\n"}},
		{"DDF firmware RAID only blkid reports", "/dev/nvme0n1", "gpt\ngpt\nPMBR\n", probeAnswer{out: "DEVNAME=/dev/nvme0n1\nTYPE=ddf_raid_member\nUSAGE=raid\n"}},
		{"LUKS under a filesystem only wipefs lists", "/dev/nvme0n1p1", "ext4\ncrypto_LUKS\n", probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nTYPE=ext4\nUSAGE=filesystem\n"}},
		{"md 1.0 on the ESP partition", "/dev/nvme0n1p15", "linux_raid_member\n", probeAnswer{out: "DEVNAME=/dev/nvme0n1p15\nVERSION=1.0\nTYPE=linux_raid_member\nUSAGE=raid\n"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			for _, record := range strings.Split(f.runner.blkid, "\n\n") {
				if strings.HasPrefix(record, "DEVNAME=/dev/nvme0n1\n") {
					t.Fatal("the scan fixture holds a record for the partitioned target disk")
				}
			}
			f.runner.wipefs[c.device] = c.wipefs
			f.runner.probe[c.device] = c.probe
			f.assertFailed(f.run(), CodeDiskMember)
			f.assertNoWrite()
			f.assertNoDownload()
		})
	}
}

func TestSignatureProbeRefusalsWriteNothing(t *testing.T) {
	cases := []struct {
		name  string
		code  string
		setup func(*fixture)
	}{
		{"ambivalent whole disk", CodeSignatureAmbiguous, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1"] = probeAnswer{code: 8, stderr: "blkid: /dev/nvme0n1: ambivalent result (probably more filesystems on the device, use wipefs(8) to see more details)"}
		}},
		{"ambivalent partition", CodeSignatureAmbiguous, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1p15"] = probeAnswer{code: 8}
		}},
		{"blkid usage error", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1"] = probeAnswer{code: 4, stderr: "blkid: The low-level probing mode requires a device"}
		}},
		{"blkid cannot open the device", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{code: 2, stderr: "blkid: error: /dev/nvme0n1p1: No such device or address"}
		}},
		{"blkid exits 2 with output", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1p15"] = probeAnswer{code: 2, out: "DEVNAME=/dev/nvme0n1p15\nTYPE=linux_raid_member\n"}
		}},
		{"blkid exits 0 with no output", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1"] = probeAnswer{}
		}},
		{"blkid exits 0 with no values", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1\n"}
		}},
		{"blkid prints garbage", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.probe["/dev/nvme0n1"] = probeAnswer{out: "TYPE linux_raid_member\n"}
		}},
		{"blkid fails", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.fail = func(call []string) bool { return call[0] == "blkid" && call[1] == "-p" }
		}},
		{"wipefs fails", CodeSignatureUnreadable, func(f *fixture) {
			f.runner.fail = func(call []string) bool { return call[0] == "wipefs" && call[len(call)-1] == "/dev/nvme0n1p15" }
		}},
		{"partition device node missing", CodeSignatureUnreadable, func(f *fixture) { delete(f.sys, "dev/nvme0n1p15") }},
		{"disk device node missing", CodeSignatureUnreadable, func(f *fixture) { delete(f.sys, "dev/nvme0n1") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			f.assertFailed(f.run(), c.code)
			f.assertNoWrite()
			f.assertNoDownload()
			if MayHaveWritten(c.code) {
				t.Fatalf("%s is classed as after the write", c.code)
			}
		})
	}
}

func TestMemberSignatureAppearingDuringDownloadWritesNothing(t *testing.T) {
	f := newFixture(t)
	probes := 0
	f.runner.fail = func(call []string) bool {
		if call[0] == "blkid" && call[1] == "-p" && call[len(call)-1] == "/dev/nvme0n1" {
			probes++
			if probes == 2 {
				f.runner.probe["/dev/nvme0n1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1\nTYPE=linux_raid_member\n"}
			}
		}
		return false
	}
	f.assertFailed(f.run(), CodeDiskMember)
	f.assertNoWrite()
	if probes != 2 {
		t.Fatalf("probed the whole disk %d times; want once before the download and once before the write", probes)
	}
}

func (f *fixture) assertNoDownload() {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.imageGets != 0 {
		f.t.Errorf("fetched the image %d times before refusing", f.imageGets)
	}
}

// targetHoldsAnotherOS puts a filesystem with its own UUID, not the
// image's, on the target's first partition.
func (f *fixture) targetHoldsAnotherOS() {
	const other = "7a1b2c3d-1111-4222-8333-944455556666"
	f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + other + "\nTYPE=ext4\nUSAGE=filesystem\n"}
	f.runner.blkid = strings.ReplaceAll(f.runner.blkid, "DEVNAME=/dev/nvme0n1p1\nUUID="+rootFSUUID, "DEVNAME=/dev/nvme0n1p1\nUUID="+other)
}

const poolUUID = "5e2f9a10-1111-4222-8333-944455556666"

func TestFilesystemSpanningTheTargetAndAnotherDiskWritesNothing(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(*fixture)
		conflict httpsboot.DiskConflict
	}{
		{"btrfs RAID1 over two whole disks", func(f *fixture) {
			delete(f.sys, "sys/block/nvme0n1/nvme0n1p1")
			delete(f.sys, "sys/block/nvme0n1/nvme0n1p15")
			f.runner.wipefs["/dev/nvme0n1"] = "btrfs\n"
			f.runner.probe["/dev/nvme0n1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1\nUUID=" + poolUUID + "\nUUID_SUB=0a0a0a0a-1111-4222-8333-944455556666\nTYPE=btrfs\nUSAGE=filesystem\n"}
			f.runner.blkid = "DEVNAME=/dev/nvme0n1\nUUID=" + poolUUID + "\nUUID_SUB=0a0a0a0a-1111-4222-8333-944455556666\nTYPE=btrfs\n\n" +
				"DEVNAME=/dev/nvme1n1\nUUID=" + poolUUID + "\nUUID_SUB=0b0b0b0b-1111-4222-8333-944455556666\nTYPE=btrfs\n"
		}, httpsboot.DiskConflict{Target: "nvme0n1", Device: "nvme1n1", Serial: otherSerial, UUID: poolUUID, Type: "btrfs"}},
		{"btrfs RAID0 over a partition on each disk", func(f *fixture) {
			f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + strings.ToUpper(poolUUID) + "\nUUID_SUB=0a0a0a0a-1111-4222-8333-944455556666\nTYPE=btrfs\n"}
			f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p2\nUUID=" + poolUUID + "\nUUID_SUB=0b0b0b0b-1111-4222-8333-944455556666\nTYPE=btrfs\n"
		}, httpsboot.DiskConflict{Target: "nvme0n1p1", Device: "nvme1n1p2", Serial: otherSerial, UUID: poolUUID, Type: "btrfs"}},
		{"bcachefs seen only by the scan of the target", func(f *fixture) {
			f.runner.blkid += "\nDEVNAME=/dev/nvme0n1p15\nUUID=" + poolUUID + "\nTYPE=bcachefs\n" +
				"\nDEVNAME=/dev/nvme1n1p1\nUUID=" + poolUUID + "\nTYPE=bcachefs\n"
		}, httpsboot.DiskConflict{Target: "nvme0n1p15", Device: "nvme1n1p1", Serial: otherSerial, UUID: poolUUID, Type: "bcachefs"}},
		{"a copy of the image on another disk and on the target", func(f *fixture) {
			f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p3\nUUID=" + rootFSUUID + "\nTYPE=ext4\n"
		}, httpsboot.DiskConflict{Target: "nvme0n1p1", Device: "nvme1n1p3", Serial: otherSerial, UUID: rootFSUUID, Type: "ext4"}},
		{"a device on no NVMe disk, with a type outside the contract", func(f *fixture) {
			f.runner.blkid += "\nDEVNAME=/dev/mapper/old-root\nUUID=" + rootFSUUID + "\nTYPE=Weird FS\n"
		}, httpsboot.DiskConflict{Target: "nvme0n1p1", Device: "mapper/old-root", UUID: rootFSUUID}},
		{"a device name outside the contract", func(f *fixture) {
			f.runner.blkid += "\nDEVNAME=/dev/odd name\nUUID=" + rootFSUUID + "\nTYPE=ext4\n"
		}, httpsboot.DiskConflict{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			err := f.run()
			f.assertFailed(err, CodeDiskMember)
			f.assertNoWrite()
			f.assertNoDownload()
			if got := f.statuses[1].Conflict; got != c.conflict || got.Validate() != nil && got != (httpsboot.DiskConflict{}) {
				t.Fatalf("posted conflict %+v; want %+v", got, c.conflict)
			}
			if c.conflict.Serial != "" && !strings.Contains(err.Error(), "disk serial "+c.conflict.Serial) {
				t.Fatalf("the refusal does not name the other disk's serial: %v", err)
			}
		})
	}
}

func TestFilesystemSpanningAppearingBeforeTheWriteWritesNothing(t *testing.T) {
	f := newFixture(t)
	scans := 0
	f.runner.fail = func(call []string) bool {
		if call[0] == "blkid" && call[1] == "-c" {
			scans++
			switch scans {
			case 2:
				f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + poolUUID + "\nTYPE=btrfs\n"}
			case 3:
				f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p3\nUUID=" + poolUUID + "\nTYPE=btrfs\n"
			}
		}
		return false
	}
	f.assertFailed(f.run(), CodeDiskMember)
	f.assertNoWrite()
	if scans != 3 {
		t.Fatalf("scanned %d times; want before the download, for collisions, and before the write", scans)
	}
}

func TestSingleDiskBtrfsOnTheTargetInstalls(t *testing.T) {
	f := newFixture(t)
	f.runner.wipefs["/dev/nvme0n1p1"] = "btrfs\n"
	f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + poolUUID + "\nUUID_SUB=0a0a0a0a-1111-4222-8333-944455556666\nTYPE=btrfs\nUSAGE=filesystem\n"}
	f.runner.blkid += "\nDEVNAME=/dev/nvme1n1p2\nUUID=9c9c9c9c-1111-4222-8333-944455556666\nUUID_SUB=0b0b0b0b-1111-4222-8333-944455556666\nTYPE=btrfs\n"
	if err := f.run(); err != nil {
		t.Fatalf("install: %v", err)
	}
}

const mirrorUUID = "0a1b2c3d-1111-4222-8333-944455556666"

func TestAMemberOfAMirroredOldOSIsNamedInTheStatus(t *testing.T) {
	f := newFixture(t)
	f.runner.wipefs["/dev/nvme0n1p1"] = "linux_raid_member\n"
	f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + mirrorUUID + "\nUUID_SUB=0b0b0b0b-1111-4222-8333-944455556666\nLABEL=old:0\nVERSION=1.2\nTYPE=linux_raid_member\nUSAGE=raid\n"}
	err := f.run()
	f.assertFailed(err, CodeDiskMember)
	f.assertNoWrite()
	want := httpsboot.DiskConflict{Target: "nvme0n1p1", Device: "nvme0n1p1", Serial: targetSerial, UUID: mirrorUUID, Type: "linux_raid_member", Reason: httpsboot.ConflictUntraceable}
	if got := f.statuses[1].Conflict; got != want {
		t.Fatalf("posted conflict %+v; want %+v", got, want)
	}
	golden, readErr := os.ReadFile(filepath.Join("..", "httpsboot", "testdata", "target-disk-member-status.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	posted, _ := json.Marshal(f.statuses[1])
	if strings.TrimSpace(string(golden)) != string(posted) {
		t.Fatalf("the installer posts %s; the site's test reads %s", posted, golden)
	}
}

func TestAMemberTheScanFindsIsNamedInTheStatus(t *testing.T) {
	const pv = "Ab3dEf-gH12-iJ34-kL56-mN78-oP90-qR12st"
	f := newFixture(t)
	f.runner.blkid += "\nDEVNAME=/dev/nvme0n1p15\nUUID=" + pv + "\nTYPE=LVM2_member\n"
	err := f.run()
	f.assertFailed(err, CodeDiskMember)
	want := httpsboot.DiskConflict{Target: "nvme0n1p15", Device: "nvme0n1p15", Serial: targetSerial, UUID: pv, Type: "LVM2_member"}
	if got := f.statuses[1].Conflict; got != want {
		t.Fatalf("posted conflict %+v; want %+v", got, want)
	}
}

func TestAnLVMPhysicalVolumeOnTheTargetWithTheOtherDiskBlankIsNamed(t *testing.T) {
	const pv = "Zx9yW8-vU76-tS54-rQ32-pO10-nM98-lK76ji"
	f := newFixture(t)
	var kept []string
	for _, record := range strings.Split(strings.TrimSpace(f.runner.blkid), "\n\n") {
		if !strings.HasPrefix(record, "DEVNAME=/dev/nvme1n1") {
			kept = append(kept, record)
		}
	}
	f.runner.blkid = strings.Join(kept, "\n\n") + "\n"
	f.runner.wipefs["/dev/nvme0n1p1"] = "LVM2_member\n"
	f.runner.probe["/dev/nvme0n1p1"] = probeAnswer{out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + pv + "\nVERSION=LVM2 001\nTYPE=LVM2_member\nUSAGE=raid\n"}
	err := f.run()
	f.assertFailed(err, CodeDiskMember)
	f.assertNoWrite()
	want := httpsboot.DiskConflict{Target: "nvme0n1p1", Device: "nvme0n1p1", Serial: targetSerial, UUID: pv, Type: "LVM2_member", Reason: httpsboot.ConflictUntraceable}
	if got := f.statuses[1].Conflict; got != want {
		t.Fatalf("posted conflict %+v; want %+v", got, want)
	}
	if !strings.Contains(err.Error(), "nvme0n1p1 (disk serial "+targetSerial+") is a LVM2_member with UUID "+pv) {
		t.Fatalf("the console error does not name the member: %v", err)
	}
}
