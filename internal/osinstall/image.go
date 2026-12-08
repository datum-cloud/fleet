package osinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// MaxImageBytes bounds the OS image. The pinned Debian raw image is 3 GiB.
	MaxImageBytes int64 = 16 << 30
	// MemoryReserveBytes is the memory left free after the image is staged
	// in RAM, for the installer, the kernel and the copy to disk.
	MemoryReserveBytes int64 = 512 << 20
	stagedImageName          = "os.raw"
)

// stagedImage is the OS image held in RAM, verified against its digest.
type stagedImage struct {
	Path   string
	Size   int64
	Layout imageLayout
}

// stageImage downloads the image into a tmpfs sized for it and keeps it
// only if its sha256 equals digest. Nothing is written to any disk: the
// bytes go to RAM, and the target is written later from the verified copy.
// A server without the RAM to hold the image, or an image larger than the
// target, is refused before the download. A body cut short is resumed
// with range requests; only the size and digest of the whole staged file
// decide whether it is kept.
func (in *Installer) stageImage(ctx context.Context, imageURL, digest string, target disk) (stagedImage, error) {
	if err := in.checkLease(); err != nil {
		return stagedImage{}, err
	}
	if err := checkResolver(in.ResolvConf, imageURL); err != nil {
		return stagedImage{}, err
	}
	fetch := &imageFetch{in: in, url: imageURL, deadline: in.now().Add(imageBudget)}
	ctx, cancel := context.WithTimeout(ctx, imageBudget)
	defer cancel()
	response, err := fetch.first(ctx)
	if err != nil {
		return stagedImage{}, in.leaseOr(err)
	}
	defer response.Body.Close()
	size, err := strconv.ParseInt(response.Header.Get("Content-Length"), 10, 64)
	if err != nil || size <= 0 {
		return stagedImage{}, refuse(CodeImageSize, errors.New("the image server sent no Content-Length"))
	}
	if size > MaxImageBytes || size > target.SizeBytes {
		return stagedImage{}, refuse(CodeImageTooLarge, fmt.Errorf("the image is %d bytes; the target holds %d and the limit is %d", size, target.SizeBytes, MaxImageBytes))
	}
	available, err := memAvailable(in.Sys)
	if err != nil {
		return stagedImage{}, refuse(CodeMemory, err)
	}
	if available < size+MemoryReserveBytes {
		return stagedImage{}, refuse(CodeMemory, fmt.Errorf("staging a %d-byte image needs %d bytes of available memory; %d are available", size, size+MemoryReserveBytes, available))
	}
	if err := os.MkdirAll(in.StageDir, 0o700); err != nil {
		return stagedImage{}, refuse(CodeMemory, err)
	}
	tmpfsBytes := size + 1<<20
	if _, err := in.Run.Run(ctx, "mount", "-t", "tmpfs", "-o", "size="+strconv.FormatInt(tmpfsBytes, 10)+",mode=0700", "tmpfs", in.StageDir); err != nil {
		return stagedImage{}, refuse(CodeMemory, err)
	}
	path := filepath.Join(in.StageDir, stagedImageName)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return stagedImage{}, refuse(CodeImageStage, err)
	}
	defer file.Close()
	in.logf("downloading %d bytes from %s", size, imageURL)
	sum := sha256.New()
	if err := fetch.receive(ctx, response, file, sum, size); err != nil {
		return stagedImage{}, in.leaseOr(err)
	}
	if got := "sha256:" + hex.EncodeToString(sum.Sum(nil)); got != digest {
		return stagedImage{}, refuse(CodeImageDigest, fmt.Errorf("the image is %s, not %s", got, digest))
	}
	layout, err := readLayout(file, size)
	if err != nil {
		return stagedImage{}, refuse(CodeImageLayout, err)
	}
	return stagedImage{Path: path, Size: size, Layout: layout}, nil
}

// stageFile is where the image is staged: the tmpfs file in production.
type stageFile interface {
	WriteAt(p []byte, off int64) (int, error)
	Truncate(size int64) error
}

// receive reads the first response's body into file and sum, then resumes
// it until size bytes are staged, the attempts or the time run out, or a
// failure no retry can mend. A body still cut short when the retries end
// is refused with the quarter of the image the furthest attempt reached.
func (f *imageFetch) receive(ctx context.Context, first *http.Response, file stageFile, sum hash.Hash, size int64) error {
	f.size = size
	f.keepValidators(first)
	err := f.copyBody(first, file, sum)
	for attempt := 2; err != nil && attempt <= imageAttempts; attempt++ {
		var cut *bodyCutError
		if !errors.As(err, &cut) && !transient(err) {
			return err
		}
		f.in.logf("image download: %v; %d of %d bytes staged", err, f.offset, f.size)
		if leaseErr := f.in.checkLease(); leaseErr != nil {
			return leaseErr
		}
		pause := imageRetryPause(attempt - 1)
		if f.in.now().Add(pause).After(f.deadline) || f.in.sleep(ctx, pause) != nil {
			break
		}
		var next *http.Response
		if next, err = f.resume(ctx); err != nil {
			continue
		}
		if next.StatusCode == http.StatusOK {
			f.in.logf("image download: the server sent the whole image again; restarting from the first byte")
			if truncErr := file.Truncate(0); truncErr != nil {
				_ = next.Body.Close()
				return refuse(CodeImageStage, truncErr)
			}
			sum.Reset()
			f.offset = 0
			f.keepValidators(next)
		}
		err = f.copyBody(next, file, sum)
	}
	var cut *bodyCutError
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &cut) && !transient(err):
		return err
	case f.cut:
		quarter := min(f.furthest*4/f.size, 3)
		return refuse(CodeImageCut[quarter], fmt.Errorf("%w; at most %d of %d bytes arrived", err, f.furthest, f.size))
	}
	return err
}

// imageRetryPause is the wait before the nth resume: 2s doubling to 30s.
func imageRetryPause(n int) time.Duration {
	return min(2*time.Second<<(n-1), 30*time.Second)
}

func (in *Installer) now() time.Time {
	if in.Now != nil {
		return in.Now()
	}
	return time.Now()
}
