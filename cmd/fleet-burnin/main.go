// Command fleet-burnin is the network-booted burn-in's workload. The burn-in
// image's /init runs "fleet-burnin boot-mac" to learn which NIC to bring up,
// then "fleet-burnin run". run loads every CPU, verifies memory, posts one
// verdict and powers the server off; it returns only if the power-off
// failed, and /init then powers off itself.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"go.datum.net/fleet/internal/burnin"
	"go.datum.net/fleet/internal/httpsboot"
)

const bootRootFile = "/etc/fleet-burnin/boot-root.pem"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-burnin:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: fleet-burnin boot-mac|run")
	}
	sys := os.DirFS("/")
	cmdline, err := fs.ReadFile(sys, "proc/cmdline")
	if err != nil {
		return err
	}
	switch args[0] {
	case "boot-mac":
		_, mac, err := httpsboot.ParseCmdline(strings.TrimSpace(string(cmdline)))
		if err != nil {
			return err
		}
		fmt.Println(mac)
		return nil
	case "run":
		root, err := os.ReadFile(bootRootFile)
		if err != nil {
			return err
		}
		runner := &burnin.Runner{Sys: sys, Machine: burnin.LinuxMachine{}, BootRoot: root, Log: os.Stderr}
		return runner.Run(context.Background(), strings.TrimSpace(string(cmdline)))
	}
	return errors.New("usage: fleet-burnin boot-mac|run")
}
