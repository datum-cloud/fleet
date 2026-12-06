package osinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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
// target, is refused before the download.
func (in *Installer) stageImage(ctx context.Context, imageURL, digest string, target disk) (stagedImage, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return stagedImage{}, refuse(CodeImageDownload, err)
	}
	response, err := in.Image.Do(request)
	if err != nil {
		return stagedImage{}, refuse(CodeImageDownload, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return stagedImage{}, refuse(CodeImageDownload, fmt.Errorf("the image server answered %s", response.Status))
	}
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
		return stagedImage{}, refuse(CodeImageDownload, err)
	}
	defer file.Close()
	hash := sha256.New()
	in.logf("downloading %d bytes from %s", size, imageURL)
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, size+1))
	if err != nil {
		return stagedImage{}, refuse(CodeImageDownload, err)
	}
	if n != size {
		return stagedImage{}, refuse(CodeImageDownload, fmt.Errorf("read %d bytes; Content-Length was %d", n, size))
	}
	if got := "sha256:" + hex.EncodeToString(hash.Sum(nil)); got != digest {
		return stagedImage{}, refuse(CodeImageDigest, fmt.Errorf("the image is %s, not %s", got, digest))
	}
	layout, err := readLayout(file, size)
	if err != nil {
		return stagedImage{}, refuse(CodeImageLayout, err)
	}
	return stagedImage{Path: path, Size: size, Layout: layout}, nil
}
