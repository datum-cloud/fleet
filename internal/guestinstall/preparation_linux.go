package guestinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

type LinuxPreparationDevices struct{}

type preparationBlock struct {
	Path        string             `json:"path"`
	Type        string             `json:"type"`
	Serial      string             `json:"serial"`
	WWN         string             `json:"wwn"`
	Model       string             `json:"model"`
	Size        int64              `json:"size"`
	DeviceID    string             `json:"maj:min"`
	Mountpoints []*string          `json:"mountpoints"`
	Children    []preparationBlock `json:"children"`
}

func preparationReadFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > 1<<20 {
		return nil, errors.New("storage observation exceeds bound")
	}
	return raw, nil
}

func preparationDeviceID(info os.FileInfo) (string, error) {
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 || metadata.Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return "", errors.New("trusted whole block device required")
	}
	return fmt.Sprintf("%d:%d", unix.Major(uint64(metadata.Rdev)), unix.Minor(uint64(metadata.Rdev))), nil
}

func (backend LinuxPreparationDevices) Inspect(ctx context.Context, path string) (DiskObservation, error) {
	var observation DiskObservation
	if err := ctx.Err(); err != nil {
		return observation, err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return observation, err
	}
	if filepath.Dir(resolved) != "/dev" {
		return observation, errors.New("direct device path required")
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return observation, err
	}
	identity, err := preparationDeviceID(info)
	if err != nil {
		return observation, err
	}
	raw, err := Command(ctx, nil, "lsblk", "--tree", "--bytes", "--json", "--paths", "--output", "PATH,TYPE,SERIAL,WWN,MODEL,SIZE,MAJ:MIN,MOUNTPOINTS", resolved)
	if err != nil {
		return observation, err
	}
	var listing struct {
		Blockdevices []preparationBlock `json:"blockdevices"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		return observation, err
	}
	if len(listing.Blockdevices) != 1 {
		return observation, errors.New("ambiguous block device")
	}
	root := listing.Blockdevices[0]
	if root.Path != resolved || root.DeviceID != identity || root.Type != "disk" || root.Size <= 0 {
		return observation, errors.New("whole disk identity mismatch")
	}
	identities, err := preparationInactiveTree(root, func(identity string) error {
		holders, err := os.ReadDir(filepath.Join("/sys/dev/block", identity, "holders"))
		if err != nil {
			return err
		}
		if len(holders) != 0 {
			return errors.New("target has active holders")
		}
		return nil
	})
	if err != nil {
		return observation, err
	}
	swaps, err := preparationReadFile("/proc/swaps")
	if err != nil {
		return observation, err
	}
	lines := strings.Split(strings.TrimSpace(string(swaps)), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "Filename") {
		return observation, errors.New("swap must be disabled in installer environment")
	}
	mounts, err := preparationReadFile("/proc/self/mountinfo")
	if err != nil {
		return observation, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(mounts)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			return observation, errors.New("invalid mount observation")
		}
		if identities[fields[2]] {
			return observation, errors.New("target mounted in installer namespace")
		}
	}
	if err := ctx.Err(); err != nil {
		return observation, err
	}
	return DiskObservation{Path: resolved, DeviceID: identity, Serial: strings.TrimSpace(root.Serial), WWN: strings.TrimSpace(root.WWN), Model: strings.TrimSpace(root.Model), CapacityBytes: root.Size, WholeDevice: true, Inactive: true}, nil
}

func preparationInactiveTree(root preparationBlock, checkHolders func(string) error) (map[string]bool, error) {
	identities := map[string]bool{}
	var visit func(preparationBlock, bool) error
	visit = func(device preparationBlock, whole bool) error {
		if device.DeviceID == "" || identities[device.DeviceID] || (whole && device.Type != "disk") || (!whole && (device.Type != "part" || len(device.Children) != 0)) {
			return errors.New("unsupported storage topology")
		}
		if strings.ContainsAny(device.DeviceID, "/.\\") {
			return errors.New("invalid kernel device identity")
		}
		identities[device.DeviceID] = true
		for _, mount := range device.Mountpoints {
			if mount != nil && *mount != "" {
				return errors.New("mounted target")
			}
		}
		if err := checkHolders(device.DeviceID); err != nil {
			return err
		}
		for _, child := range device.Children {
			if err := visit(child, false); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(root, true); err != nil {
		return nil, err
	}
	return identities, nil
}

type linuxPreparationDisk struct {
	*os.File
	backend  LinuxPreparationDevices
	expected DiskObservation
}

func (backend LinuxPreparationDevices) Open(ctx context.Context, expected DiskObservation) (PreparationDisk, error) {
	current, err := backend.Inspect(ctx, expected.Path)
	if err != nil {
		return nil, err
	}
	if current != expected {
		return nil, errors.New("disk changed before open")
	}
	file, err := os.OpenFile(expected.Path, os.O_RDWR|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	disk := &linuxPreparationDisk{File: file, backend: backend, expected: expected}
	if _, err := disk.Observe(ctx); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return disk, nil
}

func (disk *linuxPreparationDisk) Observe(ctx context.Context) (DiskObservation, error) {
	var empty DiskObservation
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	info, err := disk.File.Stat()
	if err != nil {
		return empty, err
	}
	identity, err := preparationDeviceID(info)
	if err != nil {
		return empty, err
	}
	if identity != disk.expected.DeviceID {
		return empty, errors.New("opened kernel device changed")
	}
	var size uint64
	_, _, failure := unix.Syscall(unix.SYS_IOCTL, disk.Fd(), unix.BLKGETSIZE64, uintptr(unsafe.Pointer(&size)))
	if failure != 0 {
		return empty, failure
	}
	if size != uint64(disk.expected.CapacityBytes) {
		return empty, errors.New("opened capacity changed")
	}
	readonly, err := unix.IoctlGetInt(int(disk.Fd()), unix.BLKROGET)
	if err != nil {
		return empty, err
	}
	if readonly != 0 {
		return empty, errors.New("target is read-only")
	}
	current, err := disk.backend.Inspect(ctx, disk.expected.Path)
	if err != nil {
		return empty, err
	}
	if current != disk.expected {
		return empty, errors.New("opened target identity or activity changed")
	}
	return current, nil
}

func (disk *linuxPreparationDisk) Flush(ctx context.Context) error {
	if _, err := disk.Observe(ctx); err != nil {
		return err
	}
	if err := disk.File.Sync(); err != nil {
		return err
	}
	_, _, failure := unix.Syscall(unix.SYS_IOCTL, disk.Fd(), unix.BLKFLSBUF, 0)
	if failure != 0 {
		return failure
	}
	return ctx.Err()
}
