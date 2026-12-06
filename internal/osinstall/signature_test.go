package osinstall

import (
	"strings"
	"testing"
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
