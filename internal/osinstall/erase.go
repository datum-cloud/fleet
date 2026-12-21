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
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	erasePoll       = 5 * time.Second
	erasePostWithin = 15 * time.Second
)

type eraseRun struct {
	in       *Installer
	client   *http.Client
	config   httpsboot.EraseConfig
	run      string
	stopAt   time.Time
	accepted time.Time
	posted   time.Time
	disks    []httpsboot.ErasedDisk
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
			if postErr := e.deliver(ctx, httpsboot.ErasePost{Run: e.run, State: httpsboot.InstallerFailed, Code: code, Disks: e.disks}); postErr != nil {
				in.logf("post failed erase: %v", postErr)
			}
		}
		return err
	}
	if err := e.deliver(ctx, httpsboot.ErasePost{Run: e.run, State: httpsboot.EraseDone, Disks: e.disks}); err != nil {
		return refuse(CodeWrittenUnreachable, err)
	}
	in.logf("operation %s: erased; powering off", config.Operation)
	return in.Host.PowerOff()
}

func (e *eraseRun) erase(ctx context.Context) error {
	in := e.in
	if err := sameRoot(in.BootRoot, e.config.TrustPEM); err != nil {
		return refuse(CodeTrustMismatch, err)
	}
	checked, err := e.plannedDisks(ctx)
	if err != nil {
		return err
	}
	for index, named := range checked {
		e.disks = append(e.disks, httpsboot.ErasedDisk{Serial: named.Serial, SizeBytes: named.SizeBytes, Method: e.config.Disks[index].Method})
	}
	if err := e.awaitAuthorization(ctx); err != nil {
		return err
	}
	for index, named := range checked {
		again, err := e.plannedDisks(ctx)
		if err != nil {
			return err
		}
		if !slices.Equal(again, checked) {
			return refuse(CodeWipeDiskChanged, fmt.Errorf("the disks changed from %+v to %+v before disk %s was erased", checked, again, named.Serial))
		}
		if err := e.within(ctx, 0); err != nil {
			return err
		}
		wipe := e.eraseDisk
		if e.config.Disks[index].Method == httpsboot.EraseBlockErase {
			wipe = e.blockErase
		}
		if err := wipe(ctx, index, named); err != nil {
			return err
		}
		in.logf("erased and read back %s, serial %s, %d bytes", named.Path(), named.Serial, named.SizeBytes)
	}
	after, err := e.plannedDisks(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(after, checked) {
		return refuse(CodeWipeDiskChanged, fmt.Errorf("the disks changed from %+v to %+v during the erase", checked, after))
	}
	return nil
}

func (e *eraseRun) plannedDisks(ctx context.Context) ([]disk, error) {
	in := e.in
	uuid, err := systemUUID(in.Sys)
	if err != nil {
		return nil, refuse(CodeSystemUUID, err)
	}
	if uuid != e.config.SystemUUID {
		return nil, refuse(CodeWrongServer, fmt.Errorf("this server is %s, not %s", uuid, e.config.SystemUUID))
	}
	planned := map[string]int64{}
	for _, wanted := range e.config.Disks {
		planned[wanted.Serial] = wanted.SizeBytes
	}
	if err := onlyPlanned(in.Sys, planned); err != nil {
		return nil, err
	}
	found := make([]disk, 0, len(e.config.Disks))
	for _, wanted := range e.config.Disks {
		named, err := in.wipeDisk(ctx, wanted.Serial, disk{})
		if err != nil {
			return nil, err
		}
		if named.SizeBytes != wanted.SizeBytes {
			return nil, refuse(CodeEraseDiskSize, fmt.Errorf("disk %s holds %d bytes; the plan says %d", wanted.Serial, named.SizeBytes, wanted.SizeBytes))
		}
		if err := in.checkWholeDrive(named); err != nil {
			return nil, err
		}
		if wanted.Method == httpsboot.EraseBlockErase {
			if _, err := in.checkBlockErase(named); err != nil {
				return nil, err
			}
		}
		found = append(found, named)
	}
	return found, nil
}

var virtualBlock = regexp.MustCompile(`^(loop|ram|zram|dm-|md|nbd|sr|fd)[0-9]`)

func onlyPlanned(sys fs.FS, planned map[string]int64) error {
	disks, err := nvmeDisks(sys)
	if err != nil {
		return refuse(CodeWipeDiskUnreadable, err)
	}
	for _, found := range disks {
		if _, ok := planned[found.Serial]; !ok {
			return refuse(CodeEraseUnplanned, fmt.Errorf("%s has serial %q, which the plan does not name", found.Name, found.Serial))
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
			return refuse(CodeEraseUnplanned, fmt.Errorf("%s is a disk the plan does not name", name))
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
			return refuse(CodeEraseUnplanned, fmt.Errorf("NVMe controller %s has serial %q, which the plan does not name", controller.Name(), serial))
		}
	}
	return nil
}

func (e *eraseRun) awaitAuthorization(ctx context.Context) error {
	until := e.in.now().Add(httpsboot.EraseSilence)
	for {
		sent := e.in.now()
		code, err := e.send(ctx, httpsboot.ErasePost{Run: e.run, State: httpsboot.EraseReady, Disks: e.disks})
		switch {
		case err == nil && code == http.StatusNoContent:
			e.accepted, e.posted = sent, time.Time{}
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

func (e *eraseRun) post(ctx context.Context) error {
	sent := e.in.now()
	code, err := e.send(ctx, httpsboot.ErasePost{Run: e.run, State: httpsboot.EraseRunning, Disks: slices.Clone(e.disks)})
	e.posted = sent
	switch {
	case err == nil && code == http.StatusNoContent:
		e.accepted = sent
	case err == nil && refusedForGood(code):
		return refuse(CodeEraseRevoked, fmt.Errorf("the endpoint answered %d, so this erase no longer holds the server", code))
	case err != nil:
		e.in.logf("post progress: %v", err)
	default:
		e.in.logf("post progress: the endpoint answered %d", code)
	}
	return nil
}

func (e *eraseRun) mayContinue(ctx context.Context) error {
	return e.within(ctx, httpsboot.EraseLease)
}

func (e *eraseRun) within(ctx context.Context, lease time.Duration) error {
	asked := e.in.now()
	for {
		if err := ctx.Err(); err != nil {
			return refuse(CodeEraseFailed, err)
		}
		now := e.in.now()
		if !now.Before(e.stopAt) {
			return refuse(CodeEraseLimit, errors.New("the erase reached its time limit"))
		}
		silent := now.Sub(e.accepted)
		if silent >= httpsboot.EraseSilence {
			return refuse(CodeEraseSilent, fmt.Errorf("the endpoint accepted no post for %s", httpsboot.EraseSilence))
		}
		due := lease == 0 || (silent >= httpsboot.EraseHeartbeat && now.Sub(e.posted) >= erasePoll)
		if silent < lease && !due {
			return nil
		}
		if due {
			if err := e.post(ctx); err != nil {
				return err
			}
			if (lease == 0 && !e.accepted.Before(asked)) || e.in.now().Sub(e.accepted) < lease {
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

func (e *eraseRun) eraseDisk(ctx context.Context, index int, named disk) (err error) {
	in, progress := e.in, &e.disks[index]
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
		progress.WrittenBytes = min(offset, named.SizeBytes-1)
	}
	if err := device.Sync(); err != nil {
		return refuse(CodeEraseFailed, err)
	}
	if err := device.FlushBuffers(); err != nil {
		return refuse(CodeEraseFailed, err)
	}
	progress.WrittenBytes = named.SizeBytes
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
		progress.VerifiedBytes = offset
	}
	if err := device.RereadPartitions(); err != nil {
		in.logf("reread the partitions of %s: %v", named.Path(), err)
	}
	return nil
}

func (e *eraseRun) deliver(ctx context.Context, post httpsboot.ErasePost) error {
	until := e.in.now().Add(httpsboot.EraseSilence)
	for {
		code, err := e.send(ctx, post)
		switch {
		case err == nil && code == http.StatusNoContent:
			return nil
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
