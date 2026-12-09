//go:build linux

package burnin

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// LinuxMachine is the server the workload runs on. Its affinity sets hold
// CPUs 0 to 1023: a server with a higher-numbered online CPU is refused with
// CodeCPUAffinity, since that CPU is outside the set Affinity returns.
type LinuxMachine struct{}

func (LinuxMachine) Affinity() ([]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, err
	}
	var cpus []int
	for cpu := 0; cpu < len(set)*64; cpu++ {
		if set.IsSet(cpu) {
			cpus = append(cpus, cpu)
		}
	}
	return cpus, nil
}

// Allocate maps private anonymous memory. The kernel backs a page when a
// worker first writes it, from the worker's own CPU.
func (LinuxMachine) Allocate(size int64) ([]byte, func(), error) {
	memory, err := unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return nil, nil, err
	}
	return memory, func() { _ = unix.Munmap(memory) }, nil
}

// Pin binds the calling thread, which the caller has locked its goroutine
// to, and reads the binding back.
func (LinuxMachine) Pin(cpu int) error {
	var want, got unix.CPUSet
	want.Set(cpu)
	if err := unix.SchedSetaffinity(0, &want); err != nil {
		return fmt.Errorf("pin to CPU %d: %w", cpu, err)
	}
	if err := unix.SchedGetaffinity(0, &got); err != nil || got != want {
		return fmt.Errorf("the thread did not stay pinned to CPU %d", cpu)
	}
	return nil
}

func (LinuxMachine) PowerOff() error {
	unix.Sync()
	return unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
}
