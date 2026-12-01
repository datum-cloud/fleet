package guestinstall

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type actionCommand struct {
	Input string
	Name  string
	Args  []string
}

func TestDebianActionCommands(t *testing.T) {
	for _, disk := range []string{"/dev/sda", "/dev/nvme0n1"} {
		t.Run(disk, func(t *testing.T) {
			layout, err := diskLayout(disk)
			if err != nil {
				t.Fatal(err)
			}
			for _, firmware := range []string{"bios", "uefi"} {
				t.Run(firmware, func(t *testing.T) {
					var commands []actionCommand
					actions := debianActions{exec: func(_ context.Context, input []byte, name string, args ...string) ([]byte, error) {
						commands = append(commands, actionCommand{string(input), name, args})
						return nil, nil
					}}
					if err := actions.PrepareDisk(context.Background(), layout); err != nil {
						t.Fatal(err)
					}
					if err := actions.ExtractRootFS(context.Background(), "/run/verified.tar.gz", "/run/target"); err != nil {
						t.Fatal(err)
					}
					if err := actions.InstallBootloader(context.Background(), "/run/target", disk, firmware); err != nil {
						t.Fatal(err)
					}
					bootArgs := []string{"/run/target", "grub-install", "--target=i386-pc", disk}
					if firmware == "uefi" {
						bootArgs = []string{"/run/target", "grub-install", "--target=x86_64-efi", "--efi-directory=/boot/efi", "--removable", "--no-nvram"}
					}
					expected := []actionCommand{
						{"label: gpt\nsize=1M,type=21686148-6449-6E6F-744E-656564454649\nsize=512M,type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B\ntype=0FC63DAF-8483-4772-8E79-3D69D8477DE4\n", "sfdisk", []string{"--wipe", "always", disk}},
						{"", "udevadm", []string{"settle"}},
						{"", "mkfs.vfat", []string{"-F", "32", layout.ESP}},
						{"", "mkfs.ext4", []string{"-F", layout.Root}},
						{"", "tar", []string{"--numeric-owner", "-xzpf", "/run/verified.tar.gz", "-C", "/run/target"}},
						{"", "chroot", []string{"/run/target", "update-initramfs", "-u", "-k", "all"}},
						{"", "chroot", bootArgs},
						{"", "chroot", []string{"/run/target", "update-grub"}},
					}
					if !reflect.DeepEqual(commands, expected) {
						t.Fatalf("unexpected action commands: %#v", commands)
					}
				})
			}
		})
	}
}

func TestDiskLayoutExactPartitions(t *testing.T) {
	for _, expected := range []DiskLayout{
		{Disk: "/dev/sda", ESP: "/dev/sda2", Root: "/dev/sda3"},
		{Disk: "/dev/nvme0n1", ESP: "/dev/nvme0n1p2", Root: "/dev/nvme0n1p3"},
	} {
		actual, err := diskLayout(expected.Disk)
		if err != nil || actual != expected {
			t.Fatalf("layout=%+v err=%v, want %+v", actual, err, expected)
		}
	}
}

func TestDebianActionsStopOnFailureOrCancellation(t *testing.T) {
	layout, err := diskLayout("/dev/sda")
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"prepare", "extract", "bootloader"} {
		for _, cancel := range []bool{false, true} {
			t.Run(stage+map[bool]string{false: "/error", true: "/cancel"}[cancel], func(t *testing.T) {
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				injected := errors.New("upstream command failed")
				calls := 0
				actions := debianActions{exec: func(context.Context, []byte, string, ...string) ([]byte, error) {
					calls++
					return nil, injected
				}}
				if cancel {
					stop()
				}
				var result error
				switch stage {
				case "prepare":
					result = actions.PrepareDisk(ctx, layout)
				case "extract":
					result = actions.ExtractRootFS(ctx, "/run/rootfs", "/run/target")
				case "bootloader":
					result = actions.InstallBootloader(ctx, "/run/target", layout.Disk, "uefi")
				}
				expectedCalls, expectedError := 1, injected
				if cancel {
					expectedCalls, expectedError = 0, context.Canceled
				}
				if calls != expectedCalls || !errors.Is(result, expectedError) {
					t.Fatalf("calls=%d error=%v", calls, result)
				}
			})
		}
	}
}

func TestDebianActionsRejectChangedDiskLayout(t *testing.T) {
	actions := debianActions{exec: func(context.Context, []byte, string, ...string) ([]byte, error) {
		t.Fatal("invalid action input reached executable")
		return nil, nil
	}}
	for _, layout := range []DiskLayout{
		{Disk: "/dev/sda", ESP: "/dev/sdb2", Root: "/dev/sda3"},
		{Disk: "/dev/sda", ESP: "/dev/sda2", Root: "/dev/sdb3"},
		{Disk: "sda"}, {Disk: "/"}, {Disk: "/dev/disk/by-id/approved"},
	} {
		if err := actions.PrepareDisk(context.Background(), layout); err == nil {
			t.Fatalf("accepted layout %+v", layout)
		}
	}
	if err := actions.InstallBootloader(context.Background(), "/run/target", "/dev/sda", "unknown"); err == nil {
		t.Fatal("accepted unsupported firmware")
	}
}

func TestDebianActionsCancelBetweenCommands(t *testing.T) {
	for _, stage := range []string{"prepare", "bootloader"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			actions := debianActions{exec: func(context.Context, []byte, string, ...string) ([]byte, error) {
				calls++
				cancel()
				return nil, nil
			}}
			layout, err := diskLayout("/dev/sda")
			if err != nil {
				t.Fatal(err)
			}
			if stage == "prepare" {
				err = actions.PrepareDisk(ctx, layout)
			} else {
				err = actions.InstallBootloader(ctx, "/run/target", layout.Disk, "uefi")
			}
			if calls != 1 || !errors.Is(err, context.Canceled) {
				t.Fatalf("continued after cancellation: calls=%d err=%v", calls, err)
			}
		})
	}
}

type observedActions struct {
	InstallationActions
	failure string
	calls   []string
	err     error
}

func (actions *observedActions) PrepareDisk(ctx context.Context, layout DiskLayout) error {
	actions.calls = append(actions.calls, "prepare-action")
	if actions.failure == "prepare-action" || actions.failure == "cancel-action" {
		return actions.err
	}
	return actions.InstallationActions.PrepareDisk(ctx, layout)
}

func (actions *observedActions) ExtractRootFS(ctx context.Context, artifact, root string) error {
	actions.calls = append(actions.calls, "extract-action")
	if actions.failure == "extract-action" {
		return actions.err
	}
	return actions.InstallationActions.ExtractRootFS(ctx, artifact, root)
}

func (actions *observedActions) InstallBootloader(ctx context.Context, root, disk, firmware string) error {
	actions.calls = append(actions.calls, "bootloader-action")
	if actions.failure == "bootloader-action" {
		return actions.err
	}
	return actions.InstallationActions.InstallBootloader(ctx, root, disk, firmware)
}
