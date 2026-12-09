//go:build linux

package talosreport

import (
	"os"

	"golang.org/x/sys/unix"
)

type LinuxMounter struct{}

func (LinuxMounter) Mount(device, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return unix.Mount(device, dir, "vfat", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "umask=0077")
}

func (LinuxMounter) Unmount(dir string) error { return unix.Unmount(dir, 0) }

func (LinuxMounter) Sync() { unix.Sync() }
