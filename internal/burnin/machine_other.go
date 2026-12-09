//go:build !linux

package burnin

import "errors"

// LinuxMachine is the server the workload runs on. Off Linux it refuses
// every effect.
type LinuxMachine struct{}

var errNotLinux = errors.New("the burn-in runs only on Linux")

func (LinuxMachine) Affinity() ([]int, error)               { return nil, errNotLinux }
func (LinuxMachine) Allocate(int64) ([]byte, func(), error) { return nil, nil, errNotLinux }
func (LinuxMachine) Pin(int) error                          { return errNotLinux }
func (LinuxMachine) PowerOff() error                        { return errNotLinux }
