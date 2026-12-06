package osinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"time"
)

const copyChunk = 4 << 20

// writeImage copies the verified image onto the target, flushes it, reads
// it back past the buffer cache and compares the digest, re-reads the
// partition table, and moves the backup GPT to the end of the disk.
func (in *Installer) writeImage(ctx context.Context, image stagedImage, target disk, digest string) error {
	source, err := os.Open(image.Path)
	if err != nil {
		return refuse(CodeWrite, err)
	}
	defer source.Close()
	device, err := in.Host.OpenTarget(target.Path())
	if err != nil {
		return refuse(CodeDiskInUse, fmt.Errorf("open %s exclusively: %w", target.Path(), err))
	}
	closed := false
	defer func() {
		if !closed {
			device.Close()
		}
	}()
	size, err := device.Size()
	if err != nil {
		return refuse(CodeDiskProbe, err)
	}
	if size != target.SizeBytes || size < image.Size {
		return refuse(CodeDiskChanged, fmt.Errorf("%s is %d bytes; sysfs said %d and the image is %d", target.Path(), size, target.SizeBytes, image.Size))
	}
	in.logf("writing %d bytes to %s", image.Size, target.Path())
	buffer := make([]byte, copyChunk)
	for offset := int64(0); offset < image.Size; {
		n, err := source.ReadAt(buffer, offset)
		if n == 0 && err != nil {
			return refuse(CodeWrite, err)
		}
		if _, err := device.WriteAt(buffer[:n], offset); err != nil {
			return refuse(CodeWrite, err)
		}
		offset += int64(n)
	}
	if err := device.Sync(); err != nil {
		return refuse(CodeWrite, err)
	}
	if err := device.FlushBuffers(); err != nil {
		return refuse(CodeWrite, err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(device, 0, image.Size)); err != nil {
		return refuse(CodeReadback, err)
	}
	if got := "sha256:" + hex.EncodeToString(hash.Sum(nil)); got != digest {
		return refuse(CodeReadback, fmt.Errorf("%s reads back %s, not %s", target.Path(), got, digest))
	}
	if err := device.RereadPartitions(); err != nil {
		return refuse(CodePartitionTable, fmt.Errorf("re-read the partition table: %w", err))
	}
	closed = true
	if err := device.Close(); err != nil {
		return refuse(CodeWrite, err)
	}
	if _, err := in.Run.Run(ctx, "sgdisk", "-e", target.Path()); err != nil {
		return refuse(CodePartitionTable, err)
	}
	for _, p := range []gptPartition{image.Layout.Root, image.Layout.ESP} {
		if err := in.waitPartition(ctx, target, p.Number); err != nil {
			return refuse(CodePartitionTable, err)
		}
	}
	return nil
}

// waitPartition waits for the kernel to list partition n and devtmpfs to
// create its node.
func (in *Installer) waitPartition(ctx context.Context, target disk, n int) error {
	name := target.PartitionName(n)
	for attempt := 0; ; attempt++ {
		_, sysErr := fs.Stat(in.Sys, path.Join("sys/block", target.Name, name))
		_, devErr := fs.Stat(in.Sys, path.Join("dev", name))
		if sysErr == nil && devErr == nil {
			return nil
		}
		if attempt == 40 {
			return fmt.Errorf("partition %s did not appear", name)
		}
		if err := in.sleep(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}
