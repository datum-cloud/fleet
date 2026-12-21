package osinstall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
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
// it to end, and then reads every byte of the disk back as the value an
// erased block holds. It holds the disk open exclusively from before the
// sanitize to the end of the read back, as the overwrite does from its first
// write, so a disk that is mounted, held or swapped is refused before the
// drive is sent anything. A sanitize an earlier start left running is
// waited out first, so this erase's own sanitize always runs. Each wait is
// bounded by the erase's lease and time limit, as the overwrite is.
func (e *eraseRun) blockErase(ctx context.Context, index int, named disk) (err error) {
	in, progress := e.in, &e.disks[index]
	drive, err := in.checkBlockErase(named)
	if err != nil {
		return err
	}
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
			progress.WrittenBytes = min(int64(float64(named.SizeBytes)*float64(status.Progress)/65536), named.SizeBytes-1)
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
	progress.WrittenBytes = named.SizeBytes
	in.logf("disk %s: block erase done; reading it back", named.Serial)
	return e.readBackErased(ctx, device, progress, named, drive.value)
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
func (e *eraseRun) readBackErased(ctx context.Context, device Target, progress *httpsboot.ErasedDisk, named disk, value byte) error {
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
		progress.VerifiedBytes = offset
	}
	if err := device.RereadPartitions(); err != nil {
		in.logf("reread the partitions of %s: %v", named.Path(), err)
	}
	return nil
}
