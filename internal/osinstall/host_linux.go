//go:build linux

package osinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

func (LinuxHost) BlockNode(dev string) (string, error) { return blockNode("/dev/block", dev) }

func blockNode(root, dev string) (string, error) { return deviceNode(root, dev, unix.S_IFBLK) }

// deviceNode returns root/dev, a node of kind (S_IFBLK or S_IFCHR) for the
// device number dev, and creates it when it is missing. It refuses a node
// there that is anything else.
func deviceNode(root, dev string, kind uint32) (string, error) {
	majorText, minorText, ok := strings.Cut(dev, ":")
	major, majorErr := strconv.ParseUint(majorText, 10, 32)
	minor, minorErr := strconv.ParseUint(minorText, 10, 32)
	if !ok || majorErr != nil || minorErr != nil {
		return "", fmt.Errorf("device number %q is not major:minor", dev)
	}
	number := unix.Mkdev(uint32(major), uint32(minor))
	node := filepath.Join(root, dev)
	check := func() error {
		var stat unix.Stat_t
		if err := unix.Stat(node, &stat); err != nil {
			return err
		}
		if stat.Mode&unix.S_IFMT != kind || uint64(stat.Rdev) != number {
			return fmt.Errorf("%s is not device %s", node, dev)
		}
		return nil
	}
	if err := check(); err == nil {
		return node, nil
	} else if !errors.Is(err, unix.ENOENT) {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	if err := unix.Mknod(node, kind|0o600, int(number)); err != nil && !errors.Is(err, unix.EEXIST) {
		return "", fmt.Errorf("create %s: %w", node, err)
	}
	if err := check(); err != nil {
		return "", err
	}
	return node, nil
}

func (LinuxHost) Sync() { unix.Sync() }

// nvmeAdminCommand is struct nvme_admin_cmd of linux/nvme_ioctl.h.
type nvmeAdminCommand struct {
	Opcode      uint8
	Flags       uint8
	Reserved    uint16
	NSID        uint32
	CDW2, CDW3  uint32
	Metadata    uint64
	Address     uint64
	MetadataLen uint32
	DataLen     uint32
	CDW10       uint32
	CDW11       uint32
	CDW12       uint32
	CDW13       uint32
	CDW14       uint32
	CDW15       uint32
	TimeoutMS   uint32
	Result      uint32
}

const (
	// nvmeIoctlAdminCommand is NVME_IOCTL_ADMIN_CMD, _IOWR('N', 0x41,
	// struct nvme_admin_cmd).
	nvmeIoctlAdminCommand = 0xC0484E41
)

// NVMeAdmin opens the controller's character device read-only through a
// node under /dev/char and sends the command. A positive return from the
// ioctl is the command's NVMe status, which fails it.
func (LinuxHost) NVMeAdmin(dev string, request AdminCommand) ([]byte, error) {
	node, err := deviceNode("/dev/char", dev, unix.S_IFCHR)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(node, os.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	command := nvmeAdminCommand{Opcode: request.Opcode, NSID: request.NSID, CDW10: request.CDW10, CDW11: request.CDW11, TimeoutMS: 30_000}
	var data []byte
	if request.DataLen > 0 {
		data = make([]byte, request.DataLen)
		command.Address, command.DataLen = uint64(uintptr(unsafe.Pointer(&data[0]))), request.DataLen
	}
	status, _, errno := unix.Syscall(unix.SYS_IOCTL, file.Fd(), nvmeIoctlAdminCommand, uintptr(unsafe.Pointer(&command)))
	runtime.KeepAlive(data)
	if errno != 0 {
		return nil, errno
	}
	if status != 0 {
		return nil, &NVMeStatusError{Status: uint32(status)}
	}
	return data, nil
}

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
