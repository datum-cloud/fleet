package guestbootstrap

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// DiscoverAndStage scans optical devices only. Final selection requires exact
// size, read-only status and the original frame. No filesystem is mounted.
func DiscoverAndStage() (string, error) {
	if os.Geteuid() != 0 {
		return "", errInvalid
	}
	d, e := discover("/sys/class/block", func(name string) (medium, error) {
		f, e := os.OpenFile(filepath.Join("/dev", name), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if e != nil {
			return nil, errInvalid
		}
		return blockMedium{f}, nil
	})
	if e != nil {
		return "", errInvalid
	}
	return Stage(d, Destination)
}

type blockMedium struct{ *os.File }

func (f blockMedium) metadata() (uint64, int, error) {
	i, e := f.Stat()
	if e != nil {
		return 0, 0, errInvalid
	}
	s, ok := i.Sys().(*syscall.Stat_t)
	if !ok || s.Uid != 0 || i.Mode()&os.ModeDevice == 0 || i.Mode()&os.ModeCharDevice != 0 || i.Mode().Perm()&0022 != 0 {
		return 0, 0, errInvalid
	}
	var size uint64
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKGETSIZE64, uintptr(unsafe.Pointer(&size)))
	if errno != 0 {
		return 0, 0, errInvalid
	}
	readonly, e := unix.IoctlGetInt(int(f.Fd()), unix.BLKROGET)
	if e != nil {
		return 0, 0, errInvalid
	}
	return size, readonly, nil
}
