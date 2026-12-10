//go:build !linux

package talosreport

import "errors"

type LinuxMounter struct{}

var errNotLinux = errors.New("mounting the ESP needs Linux")

func (LinuxMounter) Mount(string, string) error { return errNotLinux }

func (LinuxMounter) Unmount(string) error { return errNotLinux }

func (LinuxMounter) Sync() {}
