package guestinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	v2 "go.datum.net/fleet/internal/runtimeproofv2"
)

// Executor receives an executable and distinct arguments, never a shell command.
type Executor func(context.Context, []byte, string, ...string) ([]byte, error)
type limitedOutput struct{ bytes.Buffer }

func (b *limitedOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > v2.MaxBytes {
		return 0, errors.New("command output exceeds bound")
	}
	return b.Buffer.Write(p)
}
func Command(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(input)
	var out, diagnostics limitedOutput
	cmd.Stdout = &out
	cmd.Stderr = &diagnostics
	if e := cmd.Run(); e != nil {
		return nil, fmt.Errorf("%s failed", name)
	}
	return bytes.TrimSpace(out.Bytes()), nil
}
func BlockDevice(path string) (string, error) {
	resolved, e := filepath.EvalSymlinks(path)
	if e != nil {
		return "", e
	}
	i, e := os.Stat(resolved)
	if e != nil {
		return "", e
	}
	if i.Mode()&os.ModeDevice == 0 || i.Mode()&os.ModeCharDevice != 0 {
		return "", errors.New("not a block device")
	}
	return resolved, nil
}

type Installer struct {
	Exec        Executor
	SysNet      string
	ResolveDisk func(string) (string, error)
	Revalidate  func(context.Context) error
	Enroll      func(context.Context, []byte) error
	DropCaches  func() error
}
type block struct {
	Path        string    `json:"path"`
	Type        string    `json:"type"`
	Mountpoints []*string `json:"mountpoints"`
	Children    []block   `json:"children"`
}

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
func (i Installer) preflight(ctx context.Context, d Document, artifact string) (string, error) {
	if i.Exec == nil || i.ResolveDisk == nil || i.Revalidate == nil || i.Enroll == nil || i.DropCaches == nil {
		return "", errors.New("installer dependencies required")
	}
	if e := d.Config.Validate(d.Expected); e != nil {
		return "", e
	}
	digest, e := digestFile(artifact)
	if e != nil {
		return "", e
	}
	if digest != d.Expected.ImageDigest {
		return "", errors.New("artifact digest mismatch")
	}
	if e = PreflightArchive(artifact); e != nil {
		return "", e
	}
	entries, e := os.ReadDir(i.SysNet)
	if e != nil {
		return "", e
	}
	found := map[string]bool{}
	for _, entry := range entries {
		if _, e = os.Stat(filepath.Join(i.SysNet, entry.Name(), "device")); os.IsNotExist(e) {
			continue
		} else if e != nil {
			return "", e
		}
		out, e := i.Exec(ctx, nil, "ethtool", "-P", entry.Name())
		if e != nil {
			return "", e
		}
		mac := strings.TrimPrefix(strings.TrimSpace(string(out)), "Permanent address: ")
		if found[mac] {
			return "", errors.New("ambiguous permanent NIC identity")
		}
		found[mac] = true
	}
	for _, p := range d.Config.Network.PhysicalLinks {
		if !found[p.PermanentMAC] {
			return "", errors.New("missing permanent NIC identity")
		}
	}
	disk, e := i.ResolveDisk(d.Config.Disk)
	if e != nil {
		return "", e
	}
	if e = i.validateInactiveDisk(ctx, disk); e != nil {
		return "", e
	}
	return disk, nil
}

func (i Installer) validateInactiveDisk(ctx context.Context, disk string) error {
	out, e := i.Exec(ctx, nil, "lsblk", "-J", "-o", "PATH,TYPE,MOUNTPOINTS", disk)
	if e != nil {
		return e
	}
	var devices struct {
		Blockdevices []block `json:"blockdevices"`
	}
	if e = json.Unmarshal(out, &devices); e != nil {
		return e
	}
	if len(devices.Blockdevices) != 1 || devices.Blockdevices[0].Type != "disk" || devices.Blockdevices[0].Path != disk || !inactive(devices.Blockdevices[0]) {
		return errors.New("disk is mounted or has active mappings")
	}
	out, e = i.Exec(ctx, nil, "blockdev", "--getsize64", disk)
	if e != nil {
		return e
	}
	size, e := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if e != nil || size < 4<<30 {
		return errors.New("at least 4 GiB required")
	}
	return nil
}

// Install is destructive. Callers must enforce the root/erase-disk gate. Tests
// use injected commands and temporary roots; this function is never host-tested.
func (i Installer) Install(ctx context.Context, d Document, artifact, root string) (err error) {
	disk, e := i.preflight(ctx, d, artifact)
	if e != nil {
		return e
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return errors.New("controlled target root required")
	}
	if e = os.Mkdir(root, 0700); e != nil {
		return e
	}
	resolved, e := filepath.EvalSymlinks(root)
	if e != nil || resolved != root {
		return errors.New("unsafe target root")
	}
	if e = i.Revalidate(ctx); e != nil {
		return e
	}
	run := func(name string, args ...string) (string, error) {
		b, e := i.Exec(ctx, nil, name, args...)
		return strings.TrimSpace(string(b)), e
	}
	// Recheck the by-id mapping immediately before partitioning.
	current, e := i.ResolveDisk(d.Config.Disk)
	if e != nil || current != disk {
		return errors.New("disk identity changed")
	}
	if e = i.validateInactiveDisk(ctx, disk); e != nil {
		return e
	}
	_, e = i.Exec(ctx, []byte("label: gpt\nsize=1M,type=21686148-6449-6E6F-744E-656564454649\nsize=512M,type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B\ntype=0FC63DAF-8483-4772-8E79-3D69D8477DE4\n"), "sfdisk", "--wipe", "always", disk)
	if e != nil {
		return e
	}
	suffix := ""
	if disk[len(disk)-1] >= '0' && disk[len(disk)-1] <= '9' {
		suffix = "p"
	}
	esp, partition := disk+suffix+"2", disk+suffix+"3"
	for _, c := range [][]string{{"udevadm", "settle"}, {"mkfs.vfat", "-F", "32", esp}, {"mkfs.ext4", "-F", partition}} {
		if _, e = run(c[0], c[1:]...); e != nil {
			return e
		}
	}
	uuid, e := run("blkid", "-s", "UUID", "-o", "value", partition)
	if e != nil {
		return e
	}
	if !regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`).MatchString(uuid) {
		return errors.New("invalid root UUID")
	}
	var mounts []string
	defer func() {
		for n := len(mounts) - 1; n >= 0; n-- {
			_, cleanup := i.Exec(context.WithoutCancel(ctx), nil, "umount", mounts[n])
			if cleanup != nil {
				err = errors.Join(err, errors.New("target unmount failed"))
			}
		}
	}()
	mount := func(args ...string) error {
		mounts = append(mounts, args[len(args)-1])
		_, e := run("mount", args...)
		return e
	}
	unmount := func() error {
		n := len(mounts) - 1
		if _, e := run("umount", mounts[n]); e != nil {
			return e
		}
		mounts = mounts[:n]
		return nil
	}
	if e = mount(partition, root); e != nil {
		return e
	}
	if _, e = run("tar", "--numeric-owner", "-xzpf", artifact, "-C", root); e != nil {
		return e
	}
	if e = SafeRoot(root); e != nil {
		return e
	}
	for _, p := range []string{"dev", "proc", "sys", "run", "tmp", "boot/efi"} {
		if e = os.MkdirAll(filepath.Join(root, p), 0755); e != nil {
			return e
		}
	}
	if e = os.Chmod(filepath.Join(root, "tmp"), os.ModeSticky|0777); e != nil {
		return e
	}
	if e = mount(esp, filepath.Join(root, "boot/efi")); e != nil {
		return e
	}
	for _, p := range []string{"dev", "proc", "sys"} {
		if e = mount("--bind", "/"+p, filepath.Join(root, p)); e != nil {
			return e
		}
	}
	if e = Configure(root, d.Config, uuid); e != nil {
		return e
	}
	for _, p := range []string{"etc/ssh/ssh_host_ed25519_key", "etc/ssh/ssh_host_ed25519_key.pub"} {
		if _, e = os.Lstat(filepath.Join(root, p)); !os.IsNotExist(e) {
			return errors.New("preexisting SSH host key")
		}
	}
	if _, e = run("chroot", root, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", "/etc/ssh/ssh_host_ed25519_key"); e != nil {
		return e
	}
	if _, e = run("chroot", root, "update-initramfs", "-u", "-k", "all"); e != nil {
		return e
	}
	args := []string{root, "grub-install"}
	if d.Config.Firmware == "uefi" {
		args = append(args, "--target=x86_64-efi", "--efi-directory=/boot/efi", "--removable", "--no-nvram")
	} else {
		args = append(args, "--target=i386-pc", disk)
	}
	if _, e = run("chroot", args...); e != nil {
		return e
	}
	if _, e = run("chroot", root, "update-grub"); e != nil {
		return e
	}
	for len(mounts) > 2 {
		if e = unmount(); e != nil {
			return e
		}
	}
	hostRaw, e := os.ReadFile(filepath.Join(root, "etc/ssh/ssh_host_ed25519_key.pub"))
	if e != nil {
		return e
	}
	hostFields := strings.Fields(string(hostRaw))
	if len(hostFields) < 2 {
		return errors.New("missing generated host key")
	}
	written, e := manifest(root)
	if e != nil {
		return e
	}
	if _, e = run("sync"); e != nil {
		return e
	}
	for len(mounts) > 0 {
		if e = unmount(); e != nil {
			return e
		}
	}
	if _, e = run("blockdev", "--flushbufs", disk); e != nil {
		return e
	}
	if e = i.DropCaches(); e != nil {
		return e
	}
	if e = mount("-o", "ro", partition, root); e != nil {
		return e
	}
	if e = mount("-o", "ro", esp, filepath.Join(root, "boot/efi")); e != nil {
		return e
	}
	readback, e := manifest(root)
	if e != nil {
		return e
	}
	if !reflect.DeepEqual(written, readback) {
		return errors.New("disk readback mismatch")
	}
	receipt := v2.Receipt{Schema: "fleet-installer-receipt/v2", InstallationIncarnation: d.Expected.InstallationIncarnation, ImageDigest: d.Expected.ImageDigest, ConfigDigest: d.Expected.ConfigDigest, HostPublicKey: strings.Join(hostFields[:2], " "), RootUUID: uuid, Disk: d.Expected.Disk, BootPermanentMAC: d.Expected.BootPermanentMAC, Firmware: d.Expected.Firmware, Readback: "verified", NextPowerAction: "Off"}
	raw, e := v2.Canonical(receipt)
	if e != nil {
		return e
	}
	if _, e = v2.ParseReceipt(d.Expected, raw); e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(filepath.Dir(root), "receipt.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	_, e = io.Copy(f, bytes.NewReader(raw))
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	if e = i.Enroll(ctx, raw); e != nil {
		return e
	}
	for len(mounts) > 0 {
		if e = unmount(); e != nil {
			return e
		}
	}
	if _, e = run("sync"); e != nil {
		return e
	}
	_, e = run("systemctl", "poweroff")
	return e
}
