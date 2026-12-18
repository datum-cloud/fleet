package osinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.datum.net/fleet/internal/httpsboot"
)

// probedDevice is one blkid export record.
type probedDevice struct {
	Name    string
	Values  map[string]string
	Members []string
}

// probeOthers lists every block device blkid sees, bypassing its cache.
// blkid exits 2 when it finds nothing.
func probeOthers(ctx context.Context, run Runner) ([]probedDevice, error) {
	out, err := run.Run(ctx, "blkid", "-c", "/dev/null", "-o", "export")
	if err != nil {
		var exit *ExitError
		if errors.As(err, &exit) && exit.Code == 2 && len(strings.TrimSpace(string(out))) == 0 {
			return nil, nil
		}
		return nil, err
	}
	return parseExport(out)
}

// parseExport parses blkid -o export records.
func parseExport(out []byte) ([]probedDevice, error) {
	var devices []probedDevice
	for _, record := range strings.Split(strings.TrimSpace(string(out)), "\n\n") {
		if strings.TrimSpace(record) == "" {
			continue
		}
		device := probedDevice{Values: map[string]string{}}
		for _, line := range strings.Split(record, "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				return nil, fmt.Errorf("blkid line %q is not KEY=value", line)
			}
			if key == "DEVNAME" {
				device.Name = strings.TrimPrefix(value, "/dev/")
				continue
			}
			device.Values[key] = value
		}
		if device.Name == "" {
			return nil, errors.New("a blkid record has no DEVNAME")
		}
		devices = append(devices, device)
	}
	return devices, nil
}

// ownedBy reports whether a block device is the target or one of its
// partitions.
func ownedBy(target disk, name string) bool {
	if name == target.Name {
		return true
	}
	rest, ok := strings.CutPrefix(name, target.Name+"p")
	return ok && partitionSuffix.MatchString(rest)
}

var partitionSuffix = regexp.MustCompile(`^[0-9]+$`)

// memberTypes, with every TYPE ending in _member, are blkid TYPE values
// that mark a device as a member of
// something larger: a volume group, an array, a pool, an OSD, an encrypted
// or cached volume. Erasing a member damages the whole it belongs to. A
// plain filesystem or swap, such as a previous OS install the target is
// meant to replace, is not a member.
var memberTypes = map[string]bool{
	"ceph_bluestore": true,
	"crypto_luks":    true,
	"bcache":         true,
	"drbd":           true,
	"vdo":            true,
	"stratis":        true,
	"bitlocker":      true,
}

// isMemberType holds for memberTypes and for every blkid TYPE ending in
// _member: LVM2_member, linux_raid_member, zfs_member, VMFS_volume_member
// and the firmware RAID types such as ddf_raid_member and
// isw_raid_member.
func isMemberType(kind string) bool {
	kind = strings.ToLower(kind)
	return memberTypes[kind] || strings.HasSuffix(kind, "_member")
}

// checkMembers refuses a target disk that blkid shows, on the whole disk
// or any partition, as a member of a volume, array, pool or encrypted or
// cached device, other than a stale member traced wholly onto the target. Nothing in the installer activates LVM, RAID or ZFS, so
// such a disk looks idle to lsblk and opens exclusively; its signature is
// the only thing that shows what erasing it would destroy.
func checkMembers(devices []probedDevice, target disk, stale []staleMember) error {
	for _, device := range devices {
		if !ownedBy(target, device.Name) {
			continue
		}
		for _, key := range []string{"TYPE", "SEC_TYPE"} {
			kind := device.Values[key]
			if traceable(kind) && slices.ContainsFunc(stale, func(m staleMember) bool { return m.Device == device.Name }) {
				continue
			}
			if isMemberType(kind) {
				return memberRefusal(target, device.Name, kind, device.Values["UUID"])
			}
		}
	}
	return nil
}

func memberRefusal(target disk, name, kind, uuid string) error {
	return &Refusal{Code: CodeDiskMember, Conflict: validConflict(httpsboot.DiskConflict{Target: name, Device: name, Serial: target.Serial, UUID: uuid, Type: kind}),
		Err: fmt.Errorf("%s (disk serial %s) is a %s%s; erasing it would damage the volume, array or pool it belongs to", name, target.Serial, kind, withUUID(uuid))}
}

func withUUID(uuid string) string {
	if uuid == "" {
		return ""
	}
	return " with UUID " + uuid
}

func validConflict(full httpsboot.DiskConflict) httpsboot.DiskConflict {
	full.Target, full.Device = strings.ReplaceAll(full.Target, "!", "/"), strings.ReplaceAll(full.Device, "!", "/")
	noType, noSerial := full, full
	noType.Type, noSerial.Serial = "", ""
	neither := noType
	neither.Serial = ""
	noUUID := neither
	if noUUID.Device == noUUID.Target || noUUID.Reason != "" {
		noUUID.UUID = ""
	}
	for _, conflict := range []httpsboot.DiskConflict{full, noType, noSerial, neither, noUUID} {
		if conflict.Validate() == nil {
			return conflict
		}
	}
	return httpsboot.DiskConflict{}
}

// targetDevices is the target and each partition sysfs lists for it.
func targetDevices(sys fs.FS, target disk) ([]string, error) {
	entries, err := fs.ReadDir(sys, path.Join("sys/block", target.Name))
	if err != nil {
		return nil, err
	}
	devices := []string{target.Name}
	for _, entry := range entries {
		if entry.IsDir() && ownedBy(target, entry.Name()) {
			devices = append(devices, entry.Name())
		}
	}
	return devices, nil
}

// probeSignatures refuses a target whose whole disk or any partition
// carries a member signature, probing each device by name. blkid's scan of
// every device skips a whole disk that has partitions, so it never sees
// metadata kept at the end of such a disk, as md 0.90 and 1.0, Intel and
// DDF firmware RAID keep it.
//
// wipefs lists every signature on a device and fails when it cannot open
// one. blkid -p exits 2 both for a device with no signature and for one it
// cannot stat, so its 2 counts as clean only once the device node exists
// and wipefs has read it. Its 8 means signatures that contradict each
// other.
//
// It returns the filesystem UUIDs blkid -p found, by device.
func probeSignatures(ctx context.Context, sys fs.FS, run Runner, target disk) ([]probedDevice, error) {
	devices, err := targetDevices(sys, target)
	if err != nil {
		return nil, refuse(CodeSignatureUnreadable, err)
	}
	var probed []probedDevice
	for _, name := range devices {
		device, err := probeDevice(ctx, sys, run, target, name)
		if err != nil {
			return nil, err
		}
		probed = append(probed, device)
	}
	return probed, nil
}

func probeDevice(ctx context.Context, sys fs.FS, run Runner, target disk, name string) (probedDevice, error) {
	values, members, err := probeValues(ctx, sys, run, target, name)
	return probedDevice{Name: name, Values: values, Members: members}, err
}

func addMember(members []string, target disk, name, kind, uuid string) ([]string, error) {
	switch {
	case !isMemberType(kind):
		return members, nil
	case !traceable(kind):
		return nil, memberRefusal(target, name, kind, uuid)
	case slices.ContainsFunc(members, func(m string) bool { return strings.EqualFold(m, kind) }):
		return members, nil
	}
	return append(members, kind), nil
}

func probedUUID(ctx context.Context, run Runner, dev string) string {
	out, err := run.Run(ctx, "blkid", "-p", "-o", "export", dev)
	if err != nil {
		return ""
	}
	records, err := parseExport(out)
	if err != nil || len(records) != 1 {
		return ""
	}
	return records[0].Values["UUID"]
}

func probeValues(ctx context.Context, sys fs.FS, run Runner, target disk, name string) (map[string]string, []string, error) {
	dev := "/dev/" + name
	if _, err := fs.Stat(sys, "dev/"+name); err != nil {
		return nil, nil, refuse(CodeSignatureUnreadable, fmt.Errorf("%s: %w", dev, err))
	}
	out, err := run.Run(ctx, "wipefs", "--no-act", "--noheadings", "--output", "TYPE", dev)
	if err != nil {
		return nil, nil, refuse(CodeSignatureUnreadable, err)
	}
	var members []string
	for _, kind := range strings.Fields(string(out)) {
		if isMemberType(kind) && !traceable(kind) {
			return nil, nil, memberRefusal(target, name, kind, probedUUID(ctx, run, dev))
		}
		if members, err = addMember(members, target, name, kind, ""); err != nil {
			return nil, nil, err
		}
	}
	out, err = run.Run(ctx, "blkid", "-p", "-o", "export", dev)
	var exit *ExitError
	switch {
	case err == nil:
		records, err := parseExport(out)
		if err != nil {
			return nil, nil, refuse(CodeSignatureUnreadable, err)
		}
		if len(records) != 1 || len(records[0].Values) == 0 {
			return nil, nil, refuse(CodeSignatureUnreadable, fmt.Errorf("blkid -p %s exited 0 with %d records", dev, len(records)))
		}
		for _, key := range []string{"TYPE", "SEC_TYPE"} {
			if members, err = addMember(members, target, name, records[0].Values[key], records[0].Values["UUID"]); err != nil {
				return nil, nil, err
			}
		}
		return records[0].Values, members, nil
	case errors.As(err, &exit) && exit.Code == 2 && len(bytes.TrimSpace(out)) == 0 && strings.TrimSpace(exit.Stderr) == "":
		return nil, members, nil
	case errors.As(err, &exit) && exit.Code == 8:
		return nil, nil, refuse(CodeSignatureAmbiguous, fmt.Errorf("%s carries signatures that contradict each other: %w", dev, err))
	default:
		return nil, nil, refuse(CodeSignatureUnreadable, fmt.Errorf("blkid -p %s: %w", dev, err))
	}
}

// checkSharedFilesystems refuses a target whose whole disk or any
// partition carries a filesystem UUID that a device elsewhere also
// carries. A btrfs or bcachefs filesystem spanning several devices shows
// the same UUID on each, as a plain filesystem type; erasing one device
// breaks the filesystem on the rest.
func checkSharedFilesystems(target disk, disks []disk, own, others []probedDevice) error {
	mine := map[string]string{}
	for _, device := range own {
		if uuid := strings.ToLower(device.Values["UUID"]); uuid != "" {
			mine[uuid] = device.Name
		}
	}
	for _, device := range others {
		if ownedBy(target, device.Name) {
			if uuid := strings.ToLower(device.Values["UUID"]); uuid != "" {
				mine[uuid] = device.Name
			}
		}
	}
	for _, device := range others {
		if ownedBy(target, device.Name) {
			continue
		}
		uuid := strings.ToLower(device.Values["UUID"])
		if name, shared := mine[uuid]; shared && uuid != "" {
			conflict := sharedFilesystem(name, device, disks)
			other := device.Name
			if conflict.Serial != "" {
				other += " (disk serial " + conflict.Serial + ")"
			}
			return &Refusal{Code: CodeDiskMember, Conflict: conflict,
				Err: fmt.Errorf("%s and %s both carry %s filesystem UUID %s; erasing %s would break the filesystem that spans them", name, other, device.Values["TYPE"], device.Values["UUID"], name)}
		}
	}
	return nil
}

func sharedFilesystem(name string, device probedDevice, disks []disk) httpsboot.DiskConflict {
	full := httpsboot.DiskConflict{Target: name, Device: device.Name, UUID: device.Values["UUID"], Type: device.Values["TYPE"]}
	for _, d := range disks {
		if ownedBy(d, device.Name) {
			full.Serial = d.Serial
		}
	}
	return validConflict(full)
}

// checkCollisions refuses when any other block device carries an
// identifier the image will put on the target: its root or ESP filesystem
// UUID, a partition GUID or the disk GUID. The installed OS finds its root
// and ESP by these, so a duplicate could boot or mount another disk.
func checkCollisions(ctx context.Context, run Runner, target disk, layout imageLayout, stale []staleMember) error {
	devices, err := probeOthers(ctx, run)
	if err != nil {
		return refuse(CodeDiskProbe, err)
	}
	if err := checkMembers(devices, target, stale); err != nil {
		return err
	}
	filesystems := map[string]string{strings.ToLower(layout.RootUUID): "root filesystem", strings.ToLower(layout.ESPSerial): "ESP filesystem"}
	partitions := map[string]string{layout.Table.DiskGUID: "disk GUID"}
	for _, p := range layout.Table.Partitions {
		partitions[p.Unique] = fmt.Sprintf("partition %d GUID", p.Number)
	}
	for _, device := range devices {
		if ownedBy(target, device.Name) {
			continue
		}
		for _, key := range []string{"UUID", "UUID_SUB"} {
			if what, hit := filesystems[strings.ToLower(device.Values[key])]; hit {
				return &Refusal{Code: CodeFSUUIDCollision, Conflict: validConflict(httpsboot.DiskConflict{Target: target.Name, Device: device.Name, UUID: device.Values[key], Type: device.Values["TYPE"]}),
					Err: fmt.Errorf("%s already carries the image's %s UUID %s", device.Name, what, device.Values[key])}
			}
		}
		for _, key := range []string{"PARTUUID", "PTUUID"} {
			if what, hit := partitions[strings.ToLower(device.Values[key])]; hit {
				return &Refusal{Code: CodePartUUIDCollision, Conflict: validConflict(httpsboot.DiskConflict{Target: target.Name, Device: device.Name, UUID: device.Values[key], Type: device.Values["TYPE"]}),
					Err: fmt.Errorf("%s already carries the image's %s %s", device.Name, what, device.Values[key])}
			}
		}
	}
	return nil
}
