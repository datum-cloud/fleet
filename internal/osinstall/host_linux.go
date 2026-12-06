//go:build linux

package osinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// LinuxHost is the host the installer runs on.
type LinuxHost struct{}

type blockTarget struct{ file *os.File }

// blockDevice resolves path and refuses anything but a block device.
func blockDevice(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 {
		return "", errors.New(path + " is not a block device")
	}
	return resolved, nil
}

// OpenTarget opens path with O_EXCL, which the kernel refuses for a block
// device that is mounted or held.
func (LinuxHost) OpenTarget(path string) (Target, error) {
	resolved, err := blockDevice(path)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(resolved, os.O_RDWR|unix.O_EXCL|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return &blockTarget{file: file}, nil
}

func (LinuxHost) Sync() { unix.Sync() }

func (LinuxHost) PowerOff() error {
	unix.Sync()
	return unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
}

func (t *blockTarget) ReadAt(p []byte, off int64) (int, error)  { return t.file.ReadAt(p, off) }
func (t *blockTarget) WriteAt(p []byte, off int64) (int, error) { return t.file.WriteAt(p, off) }
func (t *blockTarget) Sync() error                              { return t.file.Sync() }
func (t *blockTarget) Close() error                             { return t.file.Close() }

func (t *blockTarget) Size() (int64, error) {
	var size uint64
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, t.file.Fd(), unix.BLKGETSIZE64, uintptr(unsafe.Pointer(&size))); errno != 0 {
		return 0, errno
	}
	return int64(size), nil
}

func (t *blockTarget) Device() (string, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(t.file.Fd()), &stat); err != nil {
		return "", err
	}
	rdev := uint64(stat.Rdev)
	return fmt.Sprintf("%d:%d", unix.Major(rdev), unix.Minor(rdev)), nil
}

func (t *blockTarget) FlushBuffers() error {
	return unix.IoctlSetInt(int(t.file.Fd()), unix.BLKFLSBUF, 0)
}

func (t *blockTarget) RereadPartitions() error {
	return unix.IoctlSetInt(int(t.file.Fd()), unix.BLKRRPART, 0)
}
