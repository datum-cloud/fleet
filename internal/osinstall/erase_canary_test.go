package osinstall

import (
	"bytes"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
)

// canaryDiskBytes holds 25 ranges of httpsboot.CanaryRangeBytes, the last one
// of 4096 bytes, so a check of 16 samples leaves ranges out.
const canaryDiskBytes = 24<<20 + 4096

// canaryLab plans an overwrite of the first disk and a block erase of the
// second, checked by samples Canary ranges. It records every write to the
// block erased disk and every read of it once the drive sanitized.
type canaryLab struct {
	*eraseLab
	drive *fakeDrive

	mu sync.Mutex
	// written and read are the offsets written before the sanitize and
	// read after it; late counts writes after the sanitize began.
	written, read []int64
	late          int
}

func newCanaryLab(t *testing.T, samples int32) *canaryLab {
	t.Helper()
	l := newEraseLab(t)
	l.second.data = bytes.Repeat([]byte("customer"), canaryDiskBytes/8)
	nvme(l.sys, "nvme1n1", otherSerial, canaryDiskBytes/512, 512)
	l.plan(httpsboot.EraseDisk{Serial: targetSerial, SizeBytes: eraseDiskBytes},
		httpsboot.EraseDisk{Serial: otherSerial, SizeBytes: canaryDiskBytes, Method: httpsboot.EraseBlockErase, Verify: httpsboot.EraseVerifyCanary, Samples: samples})
	c := &canaryLab{eraseLab: l, drive: l.host.drive(controllerDev("nvme1n1"))}
	c.drive.target = l.second
	// The hooks run under the target's lock, and the drive's state changes
	// only in the same goroutine as the disk's own erase.
	l.second.onWrite = func(offset int64) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.drive.sanitized == 0 {
			c.written = append(c.written, offset)
		} else {
			c.late++
		}
	}
	l.second.onRead = func(offset int64) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.drive.sanitized > 0 {
			c.read = append(c.read, offset)
		}
	}
	return c
}

// TestCanaryMarksSampledRangesBeforeTheBlockEraseAndReadsBackOnlyThose writes
// a marker to each sampled range before the drive is sent its sanitize, the
// first and last range of the disk among them, and afterwards reads exactly
// those ranges back.
func TestCanaryMarksSampledRangesBeforeTheBlockEraseAndReadsBackOnlyThose(t *testing.T) {
	for _, samples := range []int32{16, 20, 25} {
		c := newCanaryLab(t, samples)
		if err := c.install(); err != nil {
			t.Fatalf("%d samples: erase: %v\n%s", samples, err, c.log.String())
		}
		lastRange := int64(canaryDiskBytes/httpsboot.CanaryRangeBytes) * httpsboot.CanaryRangeBytes
		written := slices.Clone(c.written)
		slices.Sort(written)
		switch {
		case len(written) != int(samples) || len(slices.Compact(slices.Clone(written))) != int(samples):
			t.Fatalf("%d samples: wrote %d distinct markers at %v", samples, len(slices.Compact(slices.Clone(written))), written)
		case written[0] != 0 || written[len(written)-1] != lastRange:
			t.Fatalf("%d samples: the markers at %v miss the first or last range", samples, written)
		case c.late != 0:
			t.Fatalf("%d samples: the installer wrote %d times after the sanitize began", samples, c.late)
		}
		for _, offset := range written {
			if offset%httpsboot.CanaryRangeBytes != 0 {
				t.Fatalf("%d samples: a marker at %d is not at a range's start", samples, offset)
			}
		}
		if read := slices.Sorted(slices.Values(c.read)); !slices.Equal(read, written) {
			t.Fatalf("%d samples: read back %v after the erase; the markers are at %v", samples, read, written)
		}
		if !bytes.Equal(c.second.data, make([]byte, canaryDiskBytes)) {
			t.Fatalf("%d samples: the block erased disk does not hold the erased value", samples)
		}
		if want := []string{controllerDev("nvme1n1") + "/sanitize/2"}; !slices.Equal(c.host.admin, want) {
			t.Fatalf("%d samples: sanitize commands %v; want %v", samples, c.host.admin, want)
		}
		done := c.last()
		disk := done.Disks[1]
		if done.State != httpsboot.EraseDone || !done.Disks[0].Complete() || !disk.Complete() || disk.Verify != httpsboot.EraseVerifyCanary || disk.Samples != samples ||
			disk.VerifiedBytes != httpsboot.CanarySampleBytes(canaryDiskBytes, samples) || disk.VerifiedBytes == disk.SizeBytes && samples < 25 {
			t.Fatalf("%d samples: final post %+v", samples, done)
		}
		if c.host.poweroff != 1 {
			t.Fatalf("%d samples: powered off %d times", samples, c.host.poweroff)
		}
	}
}

// TestCanaryPicksItsRangesAtRandom draws the sampled ranges twice and finds
// that they differ, beyond the first and last range.
func TestCanaryPicksItsRangesAtRandom(t *testing.T) {
	const size = 1 << 40
	first, err := canaryRanges(size, 64)
	if err != nil {
		t.Fatal(err)
	}
	second, err := canaryRanges(size, 64)
	if err != nil {
		t.Fatal(err)
	}
	ranges := httpsboot.CanaryRanges(size)
	if len(first) != 64 || first[0] != 0 || first[63] != ranges-1 || slices.Equal(first, second) {
		t.Fatalf("ranges %v and %v", first, second)
	}
	if _, err := canaryRanges(16*httpsboot.CanaryRangeBytes-1, 17); RefusalCode(err) != CodeSanitizeUnverifiable {
		t.Fatalf("a disk with fewer ranges than samples: %v", err)
	}
}

// TestCanaryFailsWhatTheBlockEraseLeft fails a Canary check that finds a
// marker or any other byte that is not the erased value in a sampled range.
func TestCanaryFailsWhatTheBlockEraseLeft(t *testing.T) {
	for name, test := range map[string]struct {
		drive func(*fakeDrive)
		log   string
	}{
		"a drive that kept every marker": {func(d *fakeDrive) { d.keepData = true }, "still holds its canary marker"},
		"a drive that kept the marker of the last range": {func(d *fakeDrive) {
			d.afterErase = func(before, after []byte) { copy(after[len(after)-4096:], before[len(before)-4096:]) }
		}, "still holds its canary marker"},
		// A byte that is neither the erased value nor the marker's.
		"a byte that is not the erased value": {func(d *fakeDrive) {
			d.afterErase = func(before, after []byte) { after[7] = other(before[7], 0xA5, 0x5A) }
		}, "at 7 after the block erase, not 0x0"},
		"a drive whose erased blocks read as ones and one other byte": {func(d *fakeDrive) {
			d.dlfeat = 2
			d.afterErase = func(before, after []byte) { after[len(after)-1] = other(before[len(before)-1], 0x00, 0x01) }
		}, "not 0xff"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCanaryLab(t, 16)
			test.drive(c.drive)
			if err := c.install(); RefusalCode(err) != CodeEraseReadback || !MayHaveWritten(CodeEraseReadback) {
				t.Fatalf("erase: %v; want %s", err, CodeEraseReadback)
			}
			if !strings.Contains(c.log.String(), test.log) {
				t.Fatalf("the log does not say %q:\n%s", test.log, c.log.String())
			}
			last := c.last()
			if last.State != httpsboot.InstallerFailed || last.Code != CodeEraseReadback || last.Disks[1].Complete() {
				t.Fatalf("last post %+v", last)
			}
			if c.host.poweroff != 0 {
				t.Fatal("a failed erase powered the server off")
			}
		})
	}
}

// TestCanaryRefusesMarkersThatDoNotReadBack sends the drive no sanitize when a
// marker does not read back before it, because the check would prove nothing.
func TestCanaryRefusesMarkersThatDoNotReadBack(t *testing.T) {
	c := newCanaryLab(t, 16)
	c.second.dropWrites = true
	if err := c.install(); RefusalCode(err) != CodeEraseReadback {
		t.Fatalf("erase: %v; want %s", err, CodeEraseReadback)
	}
	if len(c.host.admin) != 0 || c.drive.sanitized != 0 {
		t.Fatalf("the drive was sent %v", c.host.admin)
	}
	if !strings.Contains(c.log.String(), "does not read back the canary marker") {
		t.Fatalf("log:\n%s", c.log.String())
	}
}

// TestCanaryWaitsOutAnEarlierSanitizeBeforeItWritesMarkers writes no marker
// while a sanitize an earlier start left still runs, so that sanitize cannot
// erase them and leave this erase's own check proving nothing about it.
func TestCanaryWaitsOutAnEarlierSanitizeBeforeItWritesMarkers(t *testing.T) {
	c := newCanaryLab(t, 16)
	c.drive.log, c.drive.runFor = sanitizeStatus{State: sanitizeRunning, Action: sanitizeBlockErase}, 4
	var duringEarlier int
	c.second.onWrite = func(int64) {
		if c.drive.log.State == sanitizeRunning {
			duringEarlier++
		}
	}
	if err := c.install(); err != nil {
		t.Fatalf("erase after an earlier sanitize: %v\n%s", err, c.log.String())
	}
	if duringEarlier != 0 || c.second.writes != 16 || c.drive.sanitized != 1 || !c.last().Disks[1].Complete() {
		t.Fatalf("%d markers written while a sanitize ran, %d writes, %d sanitizes; final post %+v", duringEarlier, c.second.writes, c.drive.sanitized, c.last())
	}
}

// TestCanaryRefusesADriveItCannotProveBeforeAnyMarker refuses, before any
// marker is written, a drive that does not say what an erased block reads
// as or cannot block erase.
func TestCanaryRefusesADriveItCannotProveBeforeAnyMarker(t *testing.T) {
	for name, test := range map[string]struct {
		drive func(*fakeDrive)
		code  string
	}{
		"a namespace that does not say what erased reads as": {func(d *fakeDrive) { d.dlfeat = 0 }, CodeSanitizeUnverifiable},
		"a controller without block erase":                   {func(d *fakeDrive) { d.noBlockErase = true }, CodeSanitizeUnsupported},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCanaryLab(t, 16)
			test.drive(c.drive)
			if err := c.install(); RefusalCode(err) != test.code {
				t.Fatalf("refused %v; want %s", err, test.code)
			}
			if c.second.writes != 0 || len(c.host.admin) != 0 || !c.untouched(c.first) {
				t.Fatalf("a refused erase wrote %d markers and sent %v", c.second.writes, c.host.admin)
			}
		})
	}
}

// other is a, unless the marker held a there, and then b.
func other(marker, a, b byte) byte {
	if marker == a {
		return b
	}
	return a
}
