package osinstall

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"path"
	"slices"
	"strconv"

	"go.datum.net/fleet/internal/httpsboot"
)

// blockErasable is what a planned disk's drive must show before the
// installer lets the site authorize a block erase: a controller that
// supports one, and a namespace that says what an erased block reads as.
type blockErasable struct {
	controller string
	nsid       uint32
	value      byte
}

// checkBlockErase reads, without changing anything, whether the drive of
// the planned disk can be block erased and the result read back.
func (in *Installer) checkBlockErase(named disk) (blockErasable, error) {
	dir := path.Join("sys/block", named.Name)
	controllers, err := namespaceControllers(in.Sys, dir)
	if err != nil {
		return blockErasable{}, refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s names no readable NVMe controller: %w", named.Serial, err))
	}
	nsidText, err := readTrimmed(in.Sys, path.Join(dir, "nsid"))
	if err != nil {
		return blockErasable{}, refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s has no readable namespace ID: %w", named.Serial, err))
	}
	nsid, err := strconv.ParseUint(nsidText, 10, 32)
	if err != nil || nsid == 0 {
		return blockErasable{}, refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s has namespace ID %q", named.Serial, nsidText))
	}
	// A sanitize covers the whole drive, so one controller is enough.
	found := blockErasable{controller: controllers[0], nsid: uint32(nsid)}
	page, err := identify(in.Host, found.controller, IdentifyController, 0)
	if err != nil {
		return blockErasable{}, refuse(CodeEraseDriveUnread, fmt.Errorf("identify the controller of disk %s: %w", named.Serial, err))
	}
	if !supportsBlockErase(page) {
		return blockErasable{}, refuse(CodeSanitizeUnsupported, fmt.Errorf("the controller of disk %s does not support a sanitize block erase", named.Serial))
	}
	if page, err = identify(in.Host, found.controller, IdentifyNamespace, found.nsid); err != nil {
		return blockErasable{}, refuse(CodeEraseDriveUnread, fmt.Errorf("identify namespace %d of disk %s: %w", found.nsid, named.Serial, err))
	}
	value, ok := erasedValue(page)
	if !ok {
		return blockErasable{}, refuse(CodeSanitizeUnverifiable, fmt.Errorf("namespace %d of disk %s does not say what an erased block reads as, so a read back cannot prove the erase", found.nsid, named.Serial))
	}
	found.value = value
	return found, nil
}

// blockErase has the drive sanitize itself with a block erase, waits for
// it to end, and then checks the disk as its plan says: a Full check reads
// every byte back as the value an erased block holds, and a Canary check
// reads back the sampled ranges it marked before the sanitize. It holds the
// disk open exclusively from before the first write, a marker's or the
// sanitize's, to the end of the read back, as the overwrite does, so a disk
// that is mounted, held or swapped is refused before the drive is sent
// anything. A sanitize an earlier start left running is waited out first, so
// the markers are written after it and this erase's own sanitize always
// runs. Each wait is bounded by the erase's lease and time limit, as the
// overwrite is. drive is what the drive answered when the disks were
// checked, just before every erase began.
func (e *eraseRun) blockErase(ctx context.Context, index int, named disk, drive blockErasable) (err error) {
	in, planned := e.in, e.config.Disks[index]
	device, err := in.openTarget(named)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := device.Close(); err == nil && closeErr != nil {
			err = refuse(CodeEraseFailed, closeErr)
		}
	}()
	status, err := e.sanitizeEnded(ctx, drive, named)
	if err != nil {
		return err
	}
	in.logf("disk %s: sanitize status before the erase is %d", named.Serial, status.State)
	var canary *canaryMarks
	if planned.Verify == httpsboot.EraseVerifyCanary {
		if canary, err = e.markCanaries(ctx, device, named, planned.Samples); err != nil {
			return err
		}
		in.logf("disk %s: wrote and read back %d canary markers", named.Serial, len(canary.ranges))
	}
	if _, err := in.Host.NVMeAdmin(drive.controller, AdminCommand{Opcode: nvmeOpcodeSanitize, CDW10: sanitizeBlockErase}); err != nil {
		return refuse(CodeSanitizeFailed, fmt.Errorf("start the sanitize of disk %s: %w", named.Serial, err))
	}
	in.logf("disk %s: block erase started", named.Serial)
	for {
		if err := e.mayContinue(ctx); err != nil {
			return err
		}
		status, err := readSanitizeStatus(in.Host, drive.controller)
		if err != nil {
			return refuse(CodeSanitizeFailed, fmt.Errorf("read the sanitize status of disk %s: %w", named.Serial, err))
		}
		switch status.State {
		case sanitizeRunning:
			e.progress(index, func(d *httpsboot.ErasedDisk) {
				d.WrittenBytes = min(int64(float64(named.SizeBytes)*float64(status.Progress)/65536), named.SizeBytes-1)
			})
			if err := e.in.sleep(ctx, erasePoll); err != nil {
				return refuse(CodeEraseFailed, err)
			}
			continue
		case sanitizeDone, sanitizeDoneNoDeal:
			if status.Action != sanitizeBlockErase {
				return refuse(CodeSanitizeFailed, fmt.Errorf("the most recent sanitize of disk %s was action %d, not a block erase", named.Serial, status.Action))
			}
		default:
			return refuse(CodeSanitizeFailed, fmt.Errorf("the sanitize of disk %s ended in state %d", named.Serial, status.State))
		}
		break
	}
	e.progress(index, func(d *httpsboot.ErasedDisk) { d.WrittenBytes = named.SizeBytes })
	if canary != nil {
		in.logf("disk %s: block erase done; reading its %d canary ranges back", named.Serial, len(canary.ranges))
		return e.readBackCanaries(ctx, device, index, named, canary, drive.value)
	}
	in.logf("disk %s: block erase done; reading it back", named.Serial)
	return e.readBackErased(ctx, device, index, named, drive.value)
}

// sanitizeEnded waits while the drive runs a sanitize, and returns the
// status once none runs.
func (e *eraseRun) sanitizeEnded(ctx context.Context, drive blockErasable, named disk) (sanitizeStatus, error) {
	for {
		status, err := readSanitizeStatus(e.in.Host, drive.controller)
		if err != nil {
			return sanitizeStatus{}, refuse(CodeEraseDriveUnread, fmt.Errorf("read the sanitize status of disk %s: %w", named.Serial, err))
		}
		if status.State != sanitizeRunning {
			return status, nil
		}
		e.in.logf("disk %s: an earlier sanitize still runs; waiting", named.Serial)
		if err := e.mayContinue(ctx); err != nil {
			return sanitizeStatus{}, err
		}
		if err := e.in.sleep(ctx, erasePoll); err != nil {
			return sanitizeStatus{}, refuse(CodeEraseFailed, err)
		}
	}
}

// readBackErased reads every byte of the open disk past the page cache and
// requires each to be value.
func (e *eraseRun) readBackErased(ctx context.Context, device Target, index int, named disk, value byte) error {
	in := e.in
	if err := device.FlushBuffers(); err != nil {
		return refuse(CodeEraseFailed, err)
	}
	read := make([]byte, copyChunk)
	for offset := int64(0); offset < named.SizeBytes; {
		if err := e.mayContinue(ctx); err != nil {
			return err
		}
		size := min(int64(copyChunk), named.SizeBytes-offset)
		if n, err := device.ReadAt(read[:size], offset); int64(n) != size || (err != nil && !errors.Is(err, io.EOF)) {
			return refuse(CodeEraseReadback, fmt.Errorf("read disk %s at %d: %d of %d bytes: %v", named.Serial, offset, n, size, err))
		}
		for i, b := range read[:size] {
			if b != value {
				return refuse(CodeEraseReadback, fmt.Errorf("disk %s reads %#x at %d after the block erase, not %#x", named.Serial, b, offset+int64(i), value))
			}
		}
		offset += size
		e.progress(index, func(d *httpsboot.ErasedDisk) { d.VerifiedBytes = offset })
	}
	if err := device.RereadPartitions(); err != nil {
		in.logf("reread the partitions of %s: %v", named.Path(), err)
	}
	return nil
}

// canaryMarks is what a Canary check wrote before the block erase: the
// sampled ranges, by index in ranges of httpsboot.CanaryRangeBytes, and the
// pattern each holds.
type canaryMarks struct {
	ranges  []int64
	pattern erasePattern
}

// canaryRanges picks samples distinct ranges of a disk of size bytes: its
// first and its last, and the rest at random from crypto/rand. It refuses a
// disk with fewer ranges than samples, which no check can sample.
func canaryRanges(size int64, samples int32) ([]int64, error) {
	ranges := httpsboot.CanaryRanges(size)
	if samples < 2 || ranges < int64(samples) {
		return nil, refuse(CodeSanitizeUnverifiable, fmt.Errorf("a disk of %d bytes has fewer than %d ranges to sample", size, samples))
	}
	chosen := map[int64]bool{0: true, ranges - 1: true}
	limit := big.NewInt(ranges)
	for len(chosen) < int(samples) {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return nil, refuse(CodeEraseFailed, fmt.Errorf("pick a canary range: %w", err))
		}
		chosen[n.Int64()] = true
	}
	return slices.Sorted(maps.Keys(chosen)), nil
}

// markCanaries writes a random marker over each sampled range of the open
// disk, flushes it to the drive, and reads every marker back past the page
// cache. A marker that does not read back would leave the check proving
// nothing, so it is a failure. The markers are the key stream of AES-256 in
// counter mode under a key from crypto/rand, which lets the installer
// recognize a surviving marker without holding all of them in memory.
func (e *eraseRun) markCanaries(ctx context.Context, device Target, named disk, samples int32) (*canaryMarks, error) {
	ranges, err := canaryRanges(named.SizeBytes, samples)
	if err != nil {
		return nil, err
	}
	pattern, err := newErasePattern()
	if err != nil {
		return nil, refuse(CodeEraseFailed, err)
	}
	marks := &canaryMarks{ranges: ranges, pattern: pattern}
	wrote := make([]byte, httpsboot.CanaryRangeBytes)
	for _, index := range ranges {
		if err := e.mayContinue(ctx); err != nil {
			return nil, err
		}
		offset, size := httpsboot.CanaryRange(named.SizeBytes, index)
		pattern.fill(wrote[:size], offset)
		if n, err := device.WriteAt(wrote[:size], offset); err != nil || int64(n) != size {
			return nil, refuse(CodeEraseFailed, fmt.Errorf("write the canary marker of disk %s at %d: %d of %d bytes: %v", named.Serial, offset, n, size, err))
		}
	}
	if err := device.Sync(); err != nil {
		return nil, refuse(CodeEraseFailed, err)
	}
	if err := device.FlushBuffers(); err != nil {
		return nil, refuse(CodeEraseFailed, err)
	}
	read := make([]byte, httpsboot.CanaryRangeBytes)
	for _, index := range ranges {
		if err := e.mayContinue(ctx); err != nil {
			return nil, err
		}
		offset, size := httpsboot.CanaryRange(named.SizeBytes, index)
		if n, err := device.ReadAt(read[:size], offset); int64(n) != size || (err != nil && !errors.Is(err, io.EOF)) {
			return nil, refuse(CodeEraseReadback, fmt.Errorf("read the canary marker of disk %s at %d: %d of %d bytes: %v", named.Serial, offset, n, size, err))
		}
		pattern.fill(wrote[:size], offset)
		if !bytes.Equal(read[:size], wrote[:size]) {
			return nil, refuse(CodeEraseReadback, fmt.Errorf("disk %s does not read back the canary marker written at %d, so no check of it after the erase could prove anything", named.Serial, offset))
		}
	}
	return marks, nil
}

// readBackCanaries reads exactly the marked ranges of the open disk back past
// the page cache and requires every byte to be value, the drive's erased
// value. A surviving marker, or any other byte, fails the check.
func (e *eraseRun) readBackCanaries(ctx context.Context, device Target, index int, named disk, marks *canaryMarks, value byte) error {
	in := e.in
	if err := device.FlushBuffers(); err != nil {
		return refuse(CodeEraseFailed, err)
	}
	read, marker := make([]byte, httpsboot.CanaryRangeBytes), make([]byte, httpsboot.CanaryRangeBytes)
	var verified int64
	for _, sampled := range marks.ranges {
		if err := e.mayContinue(ctx); err != nil {
			return err
		}
		offset, size := httpsboot.CanaryRange(named.SizeBytes, sampled)
		if n, err := device.ReadAt(read[:size], offset); int64(n) != size || (err != nil && !errors.Is(err, io.EOF)) {
			return refuse(CodeEraseReadback, fmt.Errorf("read the canary range of disk %s at %d: %d of %d bytes: %v", named.Serial, offset, n, size, err))
		}
		for i, b := range read[:size] {
			if b == value {
				continue
			}
			marks.pattern.fill(marker[:size], offset)
			if b == marker[i] {
				return refuse(CodeEraseReadback, fmt.Errorf("disk %s still holds its canary marker at %d after the block erase", named.Serial, offset+int64(i)))
			}
			return refuse(CodeEraseReadback, fmt.Errorf("disk %s reads %#x at %d after the block erase, not %#x", named.Serial, b, offset+int64(i), value))
		}
		verified += size
		e.progress(index, func(d *httpsboot.ErasedDisk) { d.VerifiedBytes = verified })
	}
	if verified != httpsboot.CanarySampleBytes(named.SizeBytes, int32(len(marks.ranges))) {
		return refuse(CodeEraseReadback, fmt.Errorf("disk %s read back %d bytes of canary ranges, not the %d its check reads", named.Serial, verified, httpsboot.CanarySampleBytes(named.SizeBytes, int32(len(marks.ranges)))))
	}
	if err := device.RereadPartitions(); err != nil {
		in.logf("reread the partitions of %s: %v", named.Path(), err)
	}
	return nil
}
