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

// openTarget opens the target exclusively and refuses unless the opened
// device is the one whose number and size were checked in sysfs.
func (in *Installer) openTarget(target disk) (Target, error) {
	return in.openTargetAt(target.Path(), target)
}

func (in *Installer) openTargetAt(path string, target disk) (Target, error) {
	device, err := in.Host.OpenTarget(path)
	if err != nil {
		return nil, refuse(CodeDiskInUse, fmt.Errorf("open %s exclusively: %w", path, err))
	}
	number, err := device.Device()
	if err != nil {
		device.Close()
		return nil, refuse(CodeDiskProbe, err)
	}
	if number != target.Dev {
		device.Close()
		return nil, refuse(CodeDiskChanged, fmt.Errorf("%s opened as device %s; the checked disk is %s", path, number, target.Dev))
	}
	size, err := device.Size()
	if err != nil {
		device.Close()
		return nil, refuse(CodeDiskProbe, err)
	}
	if size != target.SizeBytes {
		device.Close()
		return nil, refuse(CodeDiskChanged, fmt.Errorf("%s is %d bytes; sysfs said %d", path, size, target.SizeBytes))
	}
	return device, nil
}

// reverify refuses unless sysfs still shows the target under its name,
// with its serial and device number. Steps after the write that address
// the disk or its partitions by name call it first.
func (in *Installer) reverify(target disk) error {
	again, err := selectTarget(in.Sys, target.Serial)
	if err != nil || again != target {
		return refuse(CodeDiskChangedWritten, fmt.Errorf("the target is no longer %s (%s): %v", target.Path(), target.Dev, err))
	}
	return nil
}

// writeImage copies the verified image onto the target, flushes it, reads
// it back past the buffer cache and compares the digest, re-reads the
// partition table, and moves the backup GPT to the end of the disk.
func (in *Installer) writeImage(ctx context.Context, image stagedImage, target disk, digest string, stale []staleMember) error {
	source, err := os.Open(image.Path)
	if err != nil {
		return refuse(CodeImageStage, err)
	}
	defer source.Close()
	device, err := in.openTarget(target)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			device.Close()
		}
	}()
	if target.SizeBytes < image.Size {
		return refuse(CodeImageTooLarge, fmt.Errorf("%s is %d bytes; the image is %d", target.Path(), target.SizeBytes, image.Size))
	}
	if err := eraseStale(device, target, stale); err != nil {
		return err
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
	if err := in.reverify(target); err != nil {
		return err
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

// wipeStarts zeroes the first MiB of the root and ESP partitions, without
// mounting anything: the root filesystem's primary superblock and group
// descriptors and the ESP's boot sector. Nothing can then mount the root,
// GRUB cannot find it, and the ESP's loaders, the removable path among
// them, are unreachable, so no program on the disk can send its report.
func (in *Installer) wipeStarts(target disk, image stagedImage) error {
	device, err := in.openTarget(target)
	if err != nil {
		return err
	}
	defer device.Close()
	zeros := make([]byte, 1<<20)
	for _, p := range []gptPartition{image.Layout.Root, image.Layout.ESP} {
		length := min(int64(len(zeros)), int64(p.LastLBA-p.FirstLBA+1)*sectorBytes)
		if _, err := device.WriteAt(zeros[:length], int64(p.FirstLBA)*sectorBytes); err != nil {
			return err
		}
	}
	if err := device.Sync(); err != nil {
		return err
	}
	return device.FlushBuffers()
}

func eraseStale(device Target, target disk, stale []staleMember) error {
	for _, member := range stale {
		for _, erase := range member.erase {
			if erase.offset < 0 || erase.length <= 0 || erase.offset+erase.length > target.SizeBytes {
				return refuse(CodeWrite, fmt.Errorf("the stale %s on %s lies outside %s", member.Type, member.Device, target.Path()))
			}
			if _, err := device.WriteAt(make([]byte, erase.length), erase.offset); err != nil {
				return refuse(CodeWrite, fmt.Errorf("erase the stale %s on %s: %w", member.Type, member.Device, err))
			}
		}
	}
	return nil
}
