package osinstall

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	erasePoll       = 5 * time.Second
	erasePostWithin = 15 * time.Second
)

// eraseRun is one start of the installer in an erase window. The planned
// disks are erased at once, one goroutine each, so its progress and the
// times of its posts are shared between them.
type eraseRun struct {
	in     *Installer
	client *http.Client
	config httpsboot.EraseConfig
	run    string
	stopAt time.Time

	// lease serializes the lease check and the progress post it makes, so
	// the disks' erases post one at a time and each one goes on only once
	// it has seen what the endpoint last accepted.
	lease sync.Mutex
	// mu guards accepted, posted and disks.
	mu       sync.Mutex
	accepted time.Time
	posted   time.Time
	disks    []httpsboot.ErasedDisk
}

// progress changes the progress of one disk.
func (e *eraseRun) progress(index int, change func(*httpsboot.ErasedDisk)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change(&e.disks[index])
}

// reported is a copy of every disk's progress.
func (e *eraseRun) reported() []httpsboot.ErasedDisk {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.disks)
}

func (e *eraseRun) postTimes() (accepted, posted time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.accepted, e.posted
}

func (in *Installer) runErase(ctx context.Context, client *http.Client, configURL string, body []byte, asked time.Time) error {
	config, err := httpsboot.DecodeEraseConfig(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	if _, err := sameWindow(configURL, config.Status.URL); err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	name, err := httpsboot.NewEraseRun()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	e := &eraseRun{in: in, client: client, config: config, run: name, accepted: in.now(), stopAt: asked.Add(time.Duration(config.LimitSeconds) * time.Second)}
	in.logf("operation %s: erase started", config.Operation)
	if err := e.erase(ctx); err != nil {
		code := RefusalCode(err)
		in.logf("operation %s: erase failed %s: %v", config.Operation, code, err)
		if code != CodeEraseRevoked {
			if postErr := e.deliverFailed(ctx, code, RefusalUnplanned(err)); postErr != nil {
				in.logf("post failed erase: %v", postErr)
			}
		}
		return err
	}
	// Every planned disk is erased and checked by here. What becomes of the
	// boot entries never changes that, so no failure of theirs ends the erase.
	entries := e.removeBootEntries(ctx)
	if err := e.deliverErased(ctx, entries); err != nil {
		return refuse(CodeWrittenUnreachable, err)
	}
	in.logf("operation %s: erased; powering off", config.Operation)
	return in.Host.PowerOff()
}

// erase checks the planned disks, waits for the site's authorization, checks
// them again, and then erases every one at once. It checks the disks a last
// time once every erase ended. The first erase to fail stops the others, and
// its refusal is the erase's.
func (e *eraseRun) erase(ctx context.Context) error {
	in := e.in
	if err := sameRoot(in.BootRoot, e.config.TrustPEM); err != nil {
		return refuse(CodeTrustMismatch, err)
	}
	checked, _, err := e.plannedDisks(ctx)
	if err != nil {
		return err
	}
	disks := make([]httpsboot.ErasedDisk, 0, len(checked))
	for index, named := range checked {
		planned := e.config.Disks[index]
		disks = append(disks, httpsboot.ErasedDisk{Serial: named.Serial, SizeBytes: named.SizeBytes, Method: planned.Method, Verify: planned.Verify, Samples: planned.Samples})
	}
	e.mu.Lock()
	e.disks = disks
	e.mu.Unlock()
	if err := e.awaitAuthorization(ctx); err != nil {
		return err
	}
	again, drives, err := e.plannedDisks(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(again, checked) {
		return refuse(CodeWipeDiskChanged, fmt.Errorf("the disks changed from %+v to %+v before the erase", checked, again))
	}
	if err := e.within(ctx, 0); err != nil {
		return err
	}
	if err := e.eraseAll(ctx, checked, drives); err != nil {
		return err
	}
	after, _, err := e.plannedDisks(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(after, checked) {
		return refuse(CodeWipeDiskChanged, fmt.Errorf("the disks changed from %+v to %+v during the erase", checked, after))
	}
	return nil
}

// eraseAll erases every checked disk in its own goroutine and returns once
// all of them ended. The first refusal cancels the others and is returned;
// what they report after it is only their stop.
func (e *eraseRun) eraseAll(ctx context.Context, checked []disk, drives []blockErasable) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wait  sync.WaitGroup
		once  sync.Once
		first error
	)
	for index, named := range checked {
		wipe := e.eraseDisk
		if e.config.Disks[index].Method == httpsboot.EraseBlockErase {
			wipe = e.blockErase
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			if err := wipe(ctx, index, named, drives[index]); err != nil {
				once.Do(func() { first = err; cancel() })
				return
			}
			e.in.logf("erased and checked %s, serial %s, %d bytes", named.Path(), named.Serial, named.SizeBytes)
		}()
	}
	wait.Wait()
	return first
}

// plannedDisks checks that this server is the planned one and holds the
// planned disks and no other, and returns each with, for a block erase, what
// its drive answered.
func (e *eraseRun) plannedDisks(ctx context.Context) ([]disk, []blockErasable, error) {
	in := e.in
	uuid, err := systemUUID(in.Sys)
	if err != nil {
		return nil, nil, refuse(CodeSystemUUID, err)
	}
	if uuid != e.config.SystemUUID {
		return nil, nil, refuse(CodeWrongServer, fmt.Errorf("this server is %s, not %s", uuid, e.config.SystemUUID))
	}
	planned := map[string]int64{}
	for _, wanted := range e.config.Disks {
		planned[wanted.Serial] = wanted.SizeBytes
	}
	if err := onlyPlanned(in.Sys, planned); err != nil {
		return nil, nil, err
	}
	found := make([]disk, 0, len(e.config.Disks))
	drives := make([]blockErasable, 0, len(e.config.Disks))
	for _, wanted := range e.config.Disks {
		named, err := in.wipeDisk(ctx, wanted.Serial, disk{})
		if err != nil {
			return nil, nil, err
		}
		if named.SizeBytes != wanted.SizeBytes {
			return nil, nil, refuse(CodeEraseDiskSize, fmt.Errorf("disk %s holds %d bytes; the plan says %d", wanted.Serial, named.SizeBytes, wanted.SizeBytes))
		}
		if err := in.checkWholeDrive(named); err != nil {
			return nil, nil, err
		}
		var drive blockErasable
		if wanted.Method == httpsboot.EraseBlockErase {
			if drive, err = in.checkBlockErase(named); err != nil {
				return nil, nil, err
			}
		}
		found, drives = append(found, named), append(drives, drive)
	}
	return found, drives, nil
}

var virtualBlock = regexp.MustCompile(`^(loop|ram|zram|dm-|md|nbd|sr|fd)[0-9]`)

func onlyPlanned(sys fs.FS, planned map[string]int64) error {
	disks, err := nvmeDisks(sys)
	if err != nil {
		return refuse(CodeWipeDiskUnreadable, err)
	}
	for _, found := range disks {
		if _, ok := planned[found.Serial]; !ok {
			return refuseUnplanned(fmt.Errorf("%s has serial %q, which the plan does not name", found.Name, found.Serial), unplannedNamespace(sys, found))
		}
	}
	entries, err := fs.ReadDir(sys, "sys/block")
	if err != nil {
		return refuse(CodeWipeDiskUnreadable, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if virtualBlock.MatchString(name) || nvmeNamespace.MatchString(name) || hiddenNVMePath.MatchString(name) {
			continue
		}
		sectors, err := readInt(sys, path.Join("sys/block", name, "size"))
		if err != nil {
			return refuse(CodeWipeDiskUnreadable, fmt.Errorf("%s has no readable size: %w", name, err))
		}
		if sectors != 0 {
			found := unplannedBlock(sys, name, sectors)
			return refuseUnplanned(fmt.Errorf("%s is a disk the plan does not name", found.Describe()), found)
		}
	}
	controllers, err := fs.ReadDir(sys, "sys/class/nvme")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return refuse(CodeWipeDiskUnreadable, err)
	}
	for _, controller := range controllers {
		serial, err := readTrimmed(sys, path.Join("sys/class/nvme", controller.Name(), "serial"))
		if err != nil {
			return refuse(CodeWipeDiskUnreadable, fmt.Errorf("%s has no readable serial: %w", controller.Name(), err))
		}
		if _, ok := planned[serial]; !ok {
			found := httpsboot.UnplannedDisk{Device: controller.Name(), Serial: httpsboot.UnplannedText(serial), Transport: httpsboot.TransportNVMe,
				Model: unplannedRead(sys, path.Join("sys/class/nvme", controller.Name(), "model"))}
			return refuseUnplanned(fmt.Errorf("NVMe controller %s has serial %q, which the plan does not name", controller.Name(), serial), found)
		}
	}
	return nil
}

// refuseUnplanned refuses erase-disk-unplanned, naming found when its form is
// one the endpoint takes. The error names the device either way.
func refuseUnplanned(err error, found httpsboot.UnplannedDisk) error {
	if found.Validate() != nil {
		found = httpsboot.UnplannedDisk{}
	}
	return &Refusal{Code: CodeEraseUnplanned, Err: err, Unplanned: found}
}

// unplannedNamespace describes an NVMe namespace the plan does not name. Its
// device link leads to the controller, which holds the model.
func unplannedNamespace(sys fs.FS, found disk) httpsboot.UnplannedDisk {
	return httpsboot.UnplannedDisk{Device: found.Name, SizeBytes: found.SizeBytes, Serial: httpsboot.UnplannedText(found.Serial), Transport: httpsboot.TransportNVMe,
		Model: unplannedRead(sys, path.Join("sys/block", found.Name, "device/model"))}
}

var ataBus = regexp.MustCompile(`/ata[0-9]+/`)

// unplannedBlock describes a block device of another kind than NVMe, such as
// a SATA, SAS or USB disk, from what sysfs shows of it. A part it does not
// show stays empty.
func unplannedBlock(sys fs.FS, name string, sectors int64) httpsboot.UnplannedDisk {
	dir := path.Join("sys/block", name)
	found := httpsboot.UnplannedDisk{Device: name, SizeBytes: sectors * 512,
		Model: unplannedRead(sys, path.Join(dir, "device/model")), Vendor: unplannedRead(sys, path.Join(dir, "device/vendor"))}
	// Virtio and some other drivers show the serial in the device; SCSI and
	// ATA disks show it only in the Unit Serial Number page of their VPD.
	for _, file := range []string{"device/serial", "serial"} {
		if found.Serial = unplannedRead(sys, path.Join(dir, file)); found.Serial != "" {
			break
		}
	}
	if found.Serial == "" {
		found.Serial = unitSerial(sys, path.Join(dir, "device/vpd_pg80"))
	}
	if device, err := fs.ReadLink(sys, dir); err == nil {
		switch {
		case usbBus.MatchString(device):
			found.Transport = httpsboot.TransportUSB
		case ataBus.MatchString(device):
			found.Transport = httpsboot.TransportSATA
		}
	}
	return found
}

// unplannedRead is the sysfs attribute at name as an UnplannedDisk carries
// it, or empty.
func unplannedRead(sys fs.FS, name string) string {
	value, err := readTrimmed(sys, name)
	if err != nil {
		return ""
	}
	return httpsboot.UnplannedText(value)
}

// unitSerial reads the serial from a SCSI Unit Serial Number VPD page (80h):
// a four-byte header whose last two bytes are the length of the serial that
// follows.
func unitSerial(sys fs.FS, name string) string {
	page, err := fs.ReadFile(sys, name)
	if err != nil || len(page) < 4 || page[1] != 0x80 {
		return ""
	}
	length := int(binary.BigEndian.Uint16(page[2:4]))
	if len(page) < 4+length {
		return ""
	}
	return httpsboot.UnplannedText(strings.TrimRight(string(page[4:4+length]), "\x00"))
}

func (e *eraseRun) awaitAuthorization(ctx context.Context) error {
	until := e.in.now().Add(httpsboot.EraseSilence)
	for {
		sent := e.in.now()
		code, err := e.send(ctx, httpsboot.ErasePost{Run: e.run, State: httpsboot.EraseReady, Disks: e.reported()})
		switch {
		case err == nil && code == http.StatusNoContent:
			e.mu.Lock()
			e.accepted, e.posted = sent, time.Time{}
			e.mu.Unlock()
			return nil
		case err == nil && code != http.StatusAccepted && refusedForGood(code):
			return refuse(CodeEraseRevoked, fmt.Errorf("the endpoint answered %d before the erase was authorized", code))
		case !e.in.now().Before(until) || !e.in.now().Before(e.stopAt):
			return refuse(CodeEraseUnauthorized, errors.New("the site did not authorize the erase in time"))
		}
		if err := e.in.sleep(ctx, erasePoll); err != nil {
			return refuse(CodeEraseUnauthorized, err)
		}
	}
}

func refusedForGood(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

func (e *eraseRun) send(ctx context.Context, post httpsboot.ErasePost) (int, error) {
	if err := post.Validate(); err != nil {
		return 0, err
	}
	body, err := json.Marshal(post)
	if err != nil {
		return 0, err
	}
	return postOnce(ctx, e.client, e.config.Status.URL, body, erasePostWithin)
}

// post sends the progress of every disk and reports whether the endpoint
// accepted it. Only within and holdsServer call it, holding the lease, so posts
// never overlap.
func (e *eraseRun) post(ctx context.Context) (bool, error) {
	sent := e.in.now()
	code, err := e.send(ctx, httpsboot.ErasePost{Run: e.run, State: httpsboot.EraseRunning, Disks: e.reported()})
	e.mu.Lock()
	e.posted = sent
	taken := err == nil && code == http.StatusNoContent
	if taken {
		e.accepted = sent
	}
	e.mu.Unlock()
	switch {
	case taken:
	case err == nil && refusedForGood(code):
		return false, refuse(CodeEraseRevoked, fmt.Errorf("the endpoint answered %d, so this erase no longer holds the server", code))
	case err != nil:
		e.in.logf("post progress: %v", err)
	default:
		e.in.logf("post progress: the endpoint answered %d", code)
	}
	return taken, nil
}

func (e *eraseRun) mayContinue(ctx context.Context) error {
	return e.within(ctx, httpsboot.EraseLease)
}

// within returns once the erase may go on: before its time limit, and
// within lease of the endpoint's last accepted post, posting the progress
// when a heartbeat is due. A zero lease posts and waits for that post to be
// accepted. The disks' erases call it at once; the lease mutex lets one of
// them post or wait at a time, and each that follows sees the post the one
// before it made.
func (e *eraseRun) within(ctx context.Context, lease time.Duration) error {
	e.lease.Lock()
	defer e.lease.Unlock()
	asked := e.in.now()
	for {
		if err := ctx.Err(); err != nil {
			return refuse(CodeEraseFailed, err)
		}
		now := e.in.now()
		if !now.Before(e.stopAt) {
			return refuse(CodeEraseLimit, errors.New("the erase reached its time limit"))
		}
		accepted, posted := e.postTimes()
		silent := now.Sub(accepted)
		if silent >= httpsboot.EraseSilence {
			return refuse(CodeEraseSilent, fmt.Errorf("the endpoint accepted no post for %s", httpsboot.EraseSilence))
		}
		due := lease == 0 || (silent >= httpsboot.EraseHeartbeat && now.Sub(posted) >= erasePoll)
		if silent < lease && !due {
			return nil
		}
		if due {
			if _, err := e.post(ctx); err != nil {
				return err
			}
			accepted, _ = e.postTimes()
			if (lease == 0 && !accepted.Before(asked)) || e.in.now().Sub(accepted) < lease {
				return nil
			}
		}
		if err := e.in.sleep(ctx, erasePoll); err != nil {
			return refuse(CodeEraseFailed, err)
		}
	}
}

type erasePattern struct{ block cipher.Block }

func newErasePattern() (erasePattern, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return erasePattern{}, err
	}
	block, err := aes.NewCipher(key[:])
	return erasePattern{block}, err
}

func (p erasePattern) fill(buffer []byte, offset int64) {
	var counter [aes.BlockSize]byte
	binary.BigEndian.PutUint64(counter[8:], uint64(offset/aes.BlockSize))
	clear(buffer)
	cipher.NewCTR(p.block, counter[:]).XORKeyStream(buffer, buffer)
}

// eraseDisk overwrites every byte of the disk with a random pattern and
// reads every byte back.
func (e *eraseRun) eraseDisk(ctx context.Context, index int, named disk, _ blockErasable) (err error) {
	in := e.in
	pattern, err := newErasePattern()
	if err != nil {
		return refuse(CodeEraseFailed, err)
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
	wrote, read := make([]byte, copyChunk), make([]byte, copyChunk)
	for offset := int64(0); offset < named.SizeBytes; {
		if err := e.mayContinue(ctx); err != nil {
			return err
		}
		chunk := wrote[:min(int64(copyChunk), named.SizeBytes-offset)]
		pattern.fill(chunk, offset)
		if n, err := device.WriteAt(chunk, offset); err != nil || n != len(chunk) {
			return refuse(CodeEraseFailed, fmt.Errorf("write disk %s at %d: %d of %d bytes: %v", named.Serial, offset, n, len(chunk), err))
		}
		offset += int64(len(chunk))
		e.progress(index, func(d *httpsboot.ErasedDisk) { d.WrittenBytes = min(offset, named.SizeBytes-1) })
	}
	if err := device.Sync(); err != nil {
		return refuse(CodeEraseFailed, err)
	}
	if err := device.FlushBuffers(); err != nil {
		return refuse(CodeEraseFailed, err)
	}
	e.progress(index, func(d *httpsboot.ErasedDisk) { d.WrittenBytes = named.SizeBytes })
	for offset := int64(0); offset < named.SizeBytes; {
		if err := e.mayContinue(ctx); err != nil {
			return err
		}
		size := min(int64(copyChunk), named.SizeBytes-offset)
		if n, err := device.ReadAt(read[:size], offset); int64(n) != size || (err != nil && !errors.Is(err, io.EOF)) {
			return refuse(CodeEraseReadback, fmt.Errorf("read disk %s at %d: %d of %d bytes: %v", named.Serial, offset, n, size, err))
		}
		pattern.fill(wrote[:size], offset)
		if !bytes.Equal(read[:size], wrote[:size]) {
			return refuse(CodeEraseReadback, fmt.Errorf("disk %s does not read back what was written at %d", named.Serial, offset))
		}
		offset += size
		e.progress(index, func(d *httpsboot.ErasedDisk) { d.VerifiedBytes = offset })
	}
	if err := device.RereadPartitions(); err != nil {
		in.logf("reread the partitions of %s: %v", named.Path(), err)
	}
	return nil
}

// deliverErased posts the finished erase with what became of the boot
// entries. An endpoint process from before that field refuses the post with
// 400 and records nothing, and is then sent the erase alone.
func (e *eraseRun) deliverErased(ctx context.Context, entries httpsboot.BootEntries) error {
	post := httpsboot.ErasePost{Run: e.run, State: httpsboot.EraseDone, Disks: e.reported(), BootEntries: &entries}
	err := e.deliver(ctx, post)
	if !errors.Is(err, errStatusInvalid) {
		return err
	}
	e.in.logf("the endpoint does not take the boot entries, so the erase is posted without them: %v", err)
	post.BootEntries = nil
	return e.deliver(ctx, post)
}

// deliverFailed posts the failed erase with the device that stopped it, if
// one did. An endpoint process from before that field refuses the post with
// 400 and records nothing, and is then sent the failure alone.
func (e *eraseRun) deliverFailed(ctx context.Context, code string, unplanned *httpsboot.UnplannedDisk) error {
	post := httpsboot.ErasePost{Run: e.run, State: httpsboot.InstallerFailed, Code: code, Disks: e.reported(), UnplannedDisk: unplanned}
	err := e.deliver(ctx, post)
	if unplanned == nil || !errors.Is(err, errStatusInvalid) {
		return err
	}
	e.in.logf("the endpoint does not take the unplanned disk, so the failure is posted without it: %v", err)
	post.UnplannedDisk = nil
	return e.deliver(ctx, post)
}

func (e *eraseRun) deliver(ctx context.Context, post httpsboot.ErasePost) error {
	until := e.in.now().Add(httpsboot.EraseSilence)
	for {
		code, err := e.send(ctx, post)
		switch {
		case err == nil && code == http.StatusNoContent:
			return nil
		case err == nil && code == http.StatusBadRequest:
			return fmt.Errorf("%w: %w: %d %s", errStatusRefused, errStatusInvalid, code, http.StatusText(code))
		case err == nil && refusedForGood(code):
			return fmt.Errorf("%w: %d %s", errStatusRefused, code, http.StatusText(code))
		case err == nil:
			err = fmt.Errorf("the endpoint answered %d %s", code, http.StatusText(code))
		}
		if !e.in.now().Before(until) {
			return err
		}
		e.in.logf("post %s: %v", strings.ToLower(post.State), err)
		if err := e.in.sleep(ctx, erasePoll); err != nil {
			return err
		}
	}
}
