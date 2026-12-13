//go:build linux

package osinstall

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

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
	if err := unix.Mknod(filepath.Join(root, "259:5"), unix.S_IFBLK|0o600, int(unix.Mkdev(259, 6))); err != nil {
		t.Skipf("this test cannot create block device nodes: %v", err)
	}
	if node, err := blockNode(root, "259:5"); err == nil {
		t.Errorf("a node of device 259:6 was taken as node %s", node)
	}
	if err := os.Symlink(filepath.Join(root, "259:5"), filepath.Join(root, "259:7")); err != nil {
		t.Fatal(err)
	}
	if node, err := blockNode(root, "259:7"); err == nil {
		t.Errorf("a symlink to device 259:6 was taken as node %s", node)
	}
}

func TestBlockNodeCreatesAMissingNode(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dev", "block")
	node, err := blockNode(root, "259:4")
	if errors.Is(err, unix.EPERM) {
		t.Skipf("this test cannot create block device nodes: %v", err)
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
