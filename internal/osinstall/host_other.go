//go:build !linux

package osinstall

import "errors"

// LinuxHost is the host the installer runs on. Off Linux it refuses every
// effect.
type LinuxHost struct{}

var errNotLinux = errors.New("the installer runs only on Linux")

func (LinuxHost) OpenTarget(string) (Target, error)              { return nil, errNotLinux }
func (LinuxHost) BlockNode(string) (string, error)               { return "", errNotLinux }
func (LinuxHost) NVMeAdmin(string, AdminCommand) ([]byte, error) { return nil, errNotLinux }
func (LinuxHost) Sync()                                          {}
func (LinuxHost) PowerOff() error                                { return errNotLinux }
