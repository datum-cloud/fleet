package guestinstall

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type preparationFileInfo struct {
	mode     os.FileMode
	metadata *syscall.Stat_t
}

func (info preparationFileInfo) Name() string       { return "synthetic" }
func (info preparationFileInfo) Size() int64        { return 0 }
func (info preparationFileInfo) Mode() os.FileMode  { return info.mode }
func (info preparationFileInfo) ModTime() time.Time { return time.Time{} }
func (info preparationFileInfo) IsDir() bool        { return false }
func (info preparationFileInfo) Sys() any           { return info.metadata }

func TestPreparationKernelIdentity(t *testing.T) {
	for _, test := range []struct {
		name  string
		mode  os.FileMode
		uid   uint32
		valid bool
	}{
		{"block", os.ModeDevice | 0600, 0, true},
		{"regular", 0600, 0, false},
		{"character", os.ModeDevice | os.ModeCharDevice | 0600, 0, false},
		{"nonroot", os.ModeDevice | 0600, 1, false},
		{"writable", os.ModeDevice | 0660, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := preparationFileInfo{test.mode, &syscall.Stat_t{Uid: test.uid, Rdev: unix.Mkdev(8, 16)}}
			identity, err := preparationDeviceID(info)
			if (err == nil) != test.valid || (test.valid && identity != "8:16") {
				t.Fatalf("identity=%q err=%v", identity, err)
			}
		})
	}
}

func TestLinuxPreparationRejectsBeforeDeviceAccess(t *testing.T) {
	backend := LinuxPreparationDevices{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := backend.Inspect(ctx, "/dev/not-opened"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	file, err := os.CreateTemp(t.TempDir(), "not-a-device")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := backend.Inspect(context.Background(), file.Name()); err == nil {
		t.Fatal("temporary file accepted as physical disk")
	}
	disk := &linuxPreparationDisk{File: file}
	if _, err := disk.Observe(context.Background()); err == nil {
		t.Fatal("regular opened handle accepted")
	}
	if err := disk.Flush(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled flush continued: %v", err)
	}
}

func TestPreparationPartitionTree(t *testing.T) {
	for _, mode := range []string{"inactive", "mounted child", "held child", "mapped child"} {
		t.Run(mode, func(t *testing.T) {
			var root preparationBlock
			if err := json.Unmarshal([]byte(`{"path":"/dev/sda","type":"disk","maj:min":"8:0","children":[{"path":"/dev/sda1","type":"part","maj:min":"8:1","mountpoints":[null]},{"path":"/dev/sda2","type":"part","maj:min":"8:2","mountpoints":[null]},{"path":"/dev/sda3","type":"part","maj:min":"8:3","mountpoints":[null]}]}`), &root); err != nil {
				t.Fatal(err)
			}
			if mode == "mounted child" {
				mount := "/target"
				root.Children[2].Mountpoints = []*string{&mount}
			}
			if mode == "mapped child" {
				root.Children[2].Children = []preparationBlock{{Type: "crypt", DeviceID: "253:0"}}
			}
			checked := map[string]bool{}
			identities, err := preparationInactiveTree(root, func(identity string) error {
				checked[identity] = true
				if mode == "held child" && identity == "8:3" {
					return errors.New("active holder")
				}
				return nil
			})
			if (err == nil) != (mode == "inactive") {
				t.Fatalf("partition guard: %v", err)
			}
			if mode == "inactive" && (len(identities) != 4 || len(checked) != 4) {
				t.Fatal("post-partition guard skipped descendants")
			}
		})
	}
}
