package osinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strconv"
	"strings"

	"go.datum.net/fleet/internal/httpsboot"
)

// nvmeNamespace matches an NVMe namespace's block device. Hidden multipath
// paths (nvme0c0n1) do not match; the namespace device does.
var nvmeNamespace = regexp.MustCompile(`^nvme[0-9]+n[0-9]+$`)

// disk is one NVMe namespace as sysfs describes it.
type disk struct {
	Name              string
	Dev               string
	Serial            string
	SizeBytes         int64
	LogicalBlockBytes int64
	ReadOnly          bool
}

// deviceError is a failure to read one block device.
type deviceError struct {
	name   string
	serial string
	err    error
}

func (e *deviceError) Error() string { return e.err.Error() }

func (e *deviceError) Unwrap() error { return e.err }

// refuseProbe refuses disk-probe-failed, naming the device err is about, if
// it is about one. target is empty before the target is found, and the
// unreadable device then stands in for it.
func refuseProbe(target string, err error) error {
	var device *deviceError
	if !errors.As(err, &device) {
		return refuse(CodeDiskProbe, err)
	}
	if target == "" {
		target = device.name
	}
	return &Refusal{Code: CodeDiskProbe, Err: err, Conflict: validConflict(httpsboot.DiskConflict{Target: target, Device: device.name, Serial: device.serial, Reason: httpsboot.ConflictUnreadable})}
}

func refuseTargetProbe(target disk, err error) error {
	return refuseProbe(target.Name, &deviceError{name: target.Name, serial: target.Serial, err: err})
}

func (d disk) Path() string { return "/dev/" + d.Name }

// PartitionName is the block device name of partition n.
func (d disk) PartitionName(n int) string { return d.Name + "p" + strconv.Itoa(n) }

func readTrimmed(sys fs.FS, name string) (string, error) {
	data, err := fs.ReadFile(sys, name)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func readInt(sys fs.FS, name string) (int64, error) {
	value, err := readTrimmed(sys, name)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(value, 10, 64)
}

// nvmeDisks lists every NVMe namespace in sys/block.
func nvmeDisks(sys fs.FS) ([]disk, error) {
	entries, err := fs.ReadDir(sys, "sys/block")
	if err != nil {
		return nil, err
	}
	var disks []disk
	for _, entry := range entries {
		name := entry.Name()
		if !nvmeNamespace.MatchString(name) {
			continue
		}
		dir := path.Join("sys/block", name)
		serial, err := readTrimmed(sys, path.Join(dir, "device/serial"))
		if err != nil {
			return nil, &deviceError{name: name, err: fmt.Errorf("%s has no readable serial: %w", name, err)}
		}
		sectors, err := readInt(sys, path.Join(dir, "size"))
		if err != nil {
			return nil, &deviceError{name: name, serial: serial, err: fmt.Errorf("%s has no readable size: %w", name, err)}
		}
		logical, err := readInt(sys, path.Join(dir, "queue/logical_block_size"))
		if err != nil {
			return nil, &deviceError{name: name, serial: serial, err: fmt.Errorf("%s has no readable logical block size: %w", name, err)}
		}
		readOnly, err := readTrimmed(sys, path.Join(dir, "ro"))
		if err != nil {
			return nil, &deviceError{name: name, serial: serial, err: fmt.Errorf("%s has no readable ro flag: %w", name, err)}
		}
		dev, err := readTrimmed(sys, path.Join(dir, "dev"))
		if err != nil {
			return nil, &deviceError{name: name, serial: serial, err: fmt.Errorf("%s has no readable device number: %w", name, err)}
		}
		disks = append(disks, disk{Name: name, Dev: dev, Serial: serial, SizeBytes: sectors * 512, LogicalBlockBytes: logical, ReadOnly: readOnly != "0"})
	}
	return disks, nil
}

// selectTarget returns the one NVMe namespace whose trimmed serial equals
// serial exactly. Two namespaces with the serial, on one controller or two,
// are ambiguous.
func selectTarget(sys fs.FS, serial string) (disk, error) {
	target, err := findDisk(sys, serial)
	if err != nil {
		return disk{}, err
	}
	switch {
	case target.ReadOnly:
		return disk{}, refuse(CodeDiskReadOnly, fmt.Errorf("%s is read-only", target.Name))
	case target.LogicalBlockBytes != 512:
		return disk{}, refuse(CodeDiskSectorSize, fmt.Errorf("%s has %d-byte logical blocks; the installer writes only to disks with 512-byte logical blocks, because the image's partition table is laid out for them, so reformat the namespace to 512-byte blocks or choose another disk", target.Name, target.LogicalBlockBytes))
	}
	return target, nil
}

func findDisk(sys fs.FS, serial string) (disk, error) {
	disks, err := nvmeDisks(sys)
	if err != nil {
		return disk{}, refuseProbe("", err)
	}
	var matches []disk
	for _, d := range disks {
		if d.Serial == serial {
			matches = append(matches, d)
		}
	}
	switch {
	case len(matches) == 0:
		return disk{}, refuse(CodeDiskAbsent, fmt.Errorf("no NVMe namespace has serial %q", serial))
	case len(matches) > 1:
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			names = append(names, m.Name)
		}
		return disk{}, refuse(CodeDiskAmbiguous, fmt.Errorf("serial %q is on %s", serial, strings.Join(names, ", ")))
	}
	return matches[0], nil
}

// block is one lsblk device: the disk and, as children, its partitions and
// anything stacked on it.
type block struct {
	Path        string    `json:"path"`
	Type        string    `json:"type"`
	Mountpoints []*string `json:"mountpoints"`
	Children    []block   `json:"children"`
}

// inactive holds when nothing is mounted from the device and its only
// children are partitions with nothing mounted or stacked on them.
func inactive(b block) bool {
	for _, m := range b.Mountpoints {
		if m != nil && *m != "" {
			return false
		}
	}
	for _, c := range b.Children {
		if c.Type != "part" || len(c.Children) != 0 || !inactive(c) {
			return false
		}
	}
	return true
}

// validateInactiveDisk refuses a disk that lsblk shows mounted, used as
// swap, or holding a device-mapper, RAID or other stacked device.
func validateInactiveDisk(ctx context.Context, run Runner, target disk) error {
	out, err := run.Run(ctx, "lsblk", "--tree", "-J", "-o", "PATH,TYPE,MOUNTPOINTS", target.Path())
	if err != nil {
		return refuseTargetProbe(target, err)
	}
	var devices struct {
		Blockdevices []block `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &devices); err != nil {
		return refuseTargetProbe(target, fmt.Errorf("lsblk output: %w", err))
	}
	if len(devices.Blockdevices) != 1 || devices.Blockdevices[0].Type != "disk" || devices.Blockdevices[0].Path != target.Path() {
		return refuseTargetProbe(target, fmt.Errorf("lsblk did not describe exactly %s", target.Path()))
	}
	if !inactive(devices.Blockdevices[0]) {
		return refuse(CodeDiskInUse, fmt.Errorf("%s is mounted or has holders", target.Path()))
	}
	return nil
}

// checkTarget selects the target and refuses one that is in use, carries a
// member signature, shares a filesystem with another device, or is smaller
// than minBytes.
func checkTarget(ctx context.Context, sys fs.FS, run Runner, want httpsboot.TargetDiskConfig) (disk, []staleMember, error) {
	target, err := selectTarget(sys, want.Serial)
	if err != nil {
		return disk{}, nil, err
	}
	if err := validateInactiveDisk(ctx, run, target); err != nil {
		return disk{}, nil, err
	}
	own, err := probeSignatures(ctx, sys, run, target)
	if err != nil {
		return disk{}, nil, err
	}
	plan, err := traceStaleMembers(sys, target, own, want.OverwriteMembersWithAbsentPartners)
	if err != nil {
		return disk{}, nil, err
	}
	others, err := probeOthers(ctx, run)
	if err != nil {
		return disk{}, nil, refuse(CodeDiskProbe, err)
	}
	if err := plan.checkHiddenPartners(ctx, run, others); err != nil {
		return disk{}, nil, err
	}
	disks, err := nvmeDisks(sys)
	if err != nil {
		return disk{}, nil, refuseProbe(target.Name, err)
	}
	if err := checkSharedFilesystems(target, disks, own, others); err != nil {
		return disk{}, nil, err
	}
	if target.SizeBytes < want.MinBytes {
		return disk{}, nil, refuse(CodeDiskTooSmall, fmt.Errorf("%s holds %d bytes, fewer than the %d required", target.Name, target.SizeBytes, want.MinBytes))
	}
	return target, plan.members, nil
}

// systemUUID reads DMI's product UUID in lowercase.
func systemUUID(sys fs.FS) (string, error) {
	value, err := readTrimmed(sys, "sys/class/dmi/id/product_uuid")
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", errors.New("product_uuid is empty")
	}
	return strings.ToLower(value), nil
}

// memAvailable reads MemAvailable from /proc/meminfo in bytes.
func memAvailable(sys fs.FS) (int64, error) {
	data, err := fs.ReadFile(sys, "proc/meminfo")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "MemAvailable:" && fields[2] == "kB" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return kb * 1024, nil
		}
	}
	return 0, errors.New("no MemAvailable in /proc/meminfo")
}
