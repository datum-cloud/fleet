//go:build linux

package osinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestBlockNodeRefusesMalformedDeviceNumbers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "block")
	for _, dev := range []string{"259", "a:1", "1:", ":1", "4294967296:0", "1:4294967296", "-1:0", "259:4:1"} {
		if node, err := blockNode(root, dev); err == nil {
			t.Errorf("%q gave node %s", dev, node)
		}
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a malformed device number created %s: %v", root, err)
	}
}

func blockDeviceForTest(t *testing.T, dir string) (string, uint64) {
	t.Helper()
	if os.Geteuid() == 0 {
		node := filepath.Join(dir, "device")
		if err := unix.Mknod(node, unix.S_IFBLK|0o600, int(unix.Mkdev(259, 6))); err != nil {
			t.Fatal(err)
		}
		return node, unix.Mkdev(259, 6)
	}
	entries, err := os.ReadDir("/dev")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		var stat unix.Stat_t
		node := filepath.Join("/dev", entry.Name())
		if unix.Stat(node, &stat) == nil && stat.Mode&unix.S_IFMT == unix.S_IFBLK {
			return node, uint64(stat.Rdev)
		}
	}
	t.Fatal("no block device to test against: run as root or on a host with one in /dev")
	return "", 0
}

func TestBlockNodeRefusesANodeThatIsNotTheBlockDevice(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "259:4"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if node, err := blockNode(root, "259:4"); err == nil {
		t.Errorf("a regular file was taken as node %s", node)
	}
	if err := os.Symlink("/dev/null", filepath.Join(root, "1:3")); err != nil {
		t.Fatal(err)
	}
	if node, err := blockNode(root, "1:3"); err == nil {
		t.Errorf("a symlink to a character device was taken as node %s", node)
	}
	device, number := blockDeviceForTest(t, t.TempDir())
	real := fmt.Sprintf("%d:%d", unix.Major(number), unix.Minor(number))
	other := fmt.Sprintf("%d:%d", unix.Major(number), unix.Minor(number)+1)
	for _, name := range []string{real, other} {
		if err := os.Symlink(device, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if node, err := blockNode(root, real); err != nil || node != filepath.Join(root, real) {
		t.Errorf("a link to block device %s was refused: %s, %v", real, node, err)
	}
	if node, err := blockNode(root, other); err == nil {
		t.Errorf("a link to block device %s was taken as node %s", real, node)
	}
}

func TestBlockNodeCreatesAMissingNodeOrRefuses(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dev", "block")
	node, err := blockNode(root, "259:4")
	if os.Geteuid() != 0 {
		if !errors.Is(err, unix.EPERM) {
			t.Fatalf("without the right to create a node: %s, %v; want EPERM", node, err)
		}
		if _, statErr := os.Lstat(filepath.Join(root, "259:4")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("a refused node was left at the path: %v", statErr)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	var stat unix.Stat_t
	if err := unix.Stat(node, &stat); err != nil {
		t.Fatal(err)
	}
	if node != filepath.Join(root, "259:4") || stat.Mode&unix.S_IFMT != unix.S_IFBLK || uint64(stat.Rdev) != unix.Mkdev(259, 4) {
		t.Fatalf("node %s, mode %o, device %d", node, stat.Mode, stat.Rdev)
	}
	if again, err := blockNode(root, "259:4"); err != nil || again != node {
		t.Fatalf("an existing node: %s, %v", again, err)
	}
}

// TestNVMeAdminCommandMatchesTheKernel keeps the command the size of struct
// nvme_admin_cmd, which the ioctl number encodes.
func TestNVMeAdminCommandMatchesTheKernel(t *testing.T) {
	const ioc = uint32(3<<30 | 72<<16 | 'N'<<8 | 0x41)
	if size := unsafe.Sizeof(nvmeAdminCommand{}); size != 72 {
		t.Fatalf("nvmeAdminCommand is %d bytes; struct nvme_admin_cmd is 72", size)
	}
	if nvmeIoctlAdminCommand != ioc {
		t.Fatalf("NVME_IOCTL_ADMIN_CMD is %#x; want %#x", nvmeIoctlAdminCommand, ioc)
	}
	if offset := unsafe.Offsetof(nvmeAdminCommand{}.CDW10); offset != 40 {
		t.Fatalf("cdw10 is at %d; the kernel has it at 40", offset)
	}
	if offset := unsafe.Offsetof(nvmeAdminCommand{}.Result); offset != 68 {
		t.Fatalf("result is at %d; the kernel has it at 68", offset)
	}
}
