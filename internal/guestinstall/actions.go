package guestinstall

import (
	"context"
	"errors"
	"path/filepath"
)

type DiskLayout struct {
	Disk string
	ESP  string
	Root string
}

type InstallationActions interface {
	PrepareDisk(context.Context, DiskLayout) error
	ExtractRootFS(context.Context, string, string) error
	InstallBootloader(context.Context, string, string, string) error
}

type GuardedPreparationActions interface {
	PrepareDiskGuarded(context.Context, DiskLayout, func() error) error
}

type debianActions struct{ exec Executor }

func diskLayout(disk string) (DiskLayout, error) {
	if !filepath.IsAbs(disk) || filepath.Clean(disk) != disk || filepath.Dir(disk) != "/dev" {
		return DiskLayout{}, errors.New("resolved whole-disk path required")
	}
	suffix := ""
	if disk[len(disk)-1] >= '0' && disk[len(disk)-1] <= '9' {
		suffix = "p"
	}
	return DiskLayout{Disk: disk, ESP: disk + suffix + "2", Root: disk + suffix + "3"}, nil
}

func (actions debianActions) run(ctx context.Context, input []byte, name string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if actions.exec == nil {
		return errors.New("installation action executor required")
	}
	_, err := actions.exec(ctx, input, name, args...)
	return err
}

func (actions debianActions) PrepareDisk(ctx context.Context, layout DiskLayout) error {
	return actions.PrepareDiskGuarded(ctx, layout, func() error { return ctx.Err() })
}

func (actions debianActions) PrepareDiskGuarded(ctx context.Context, layout DiskLayout, guard func() error) error {
	expected, err := diskLayout(layout.Disk)
	if err != nil || expected != layout {
		return errors.New("installation action disk layout mismatch")
	}
	table := []byte("label: gpt\nsize=1M,type=21686148-6449-6E6F-744E-656564454649\nsize=512M,type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B\ntype=0FC63DAF-8483-4772-8E79-3D69D8477DE4\n")
	if err := guard(); err != nil {
		return err
	}
	if err := actions.run(ctx, table, "sfdisk", "--wipe", "always", layout.Disk); err != nil {
		return err
	}
	for _, command := range [][]string{{"udevadm", "settle"}, {"mkfs.vfat", "-F", "32", layout.ESP}, {"mkfs.ext4", "-F", layout.Root}} {
		if err := guard(); err != nil {
			return err
		}
		if err := actions.run(ctx, nil, command[0], command[1:]...); err != nil {
			return err
		}
	}
	return nil
}

func (actions debianActions) ExtractRootFS(ctx context.Context, artifact, root string) error {
	return actions.run(ctx, nil, "tar", "--numeric-owner", "-xzpf", artifact, "-C", root)
}

func (actions debianActions) InstallBootloader(ctx context.Context, root, disk, firmware string) error {
	if firmware != "uefi" {
		return errors.New("unsupported installation firmware")
	}
	if _, err := diskLayout(disk); err != nil {
		return err
	}
	if err := actions.run(ctx, nil, "chroot", root, "update-initramfs", "-u", "-k", "all"); err != nil {
		return err
	}
	if err := actions.run(ctx, nil, "chroot", root, "grub-install", "--target=x86_64-efi", "--efi-directory=/boot/efi", "--removable", "--no-nvram"); err != nil {
		return err
	}
	return actions.run(ctx, nil, "chroot", root, "update-grub")
}
