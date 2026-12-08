// Command fleet-install is the HTTPS OS installer. The installer image's
// /init runs "fleet-install boot-mac" to learn which NIC to bring up, then
// "fleet-install run". run either powers the machine off after the install
// is written, or exits non-zero and /init halts.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/osinstall"
)

const (
	bootRootFile = "/etc/fleet-install/boot-root.pem"
	systemCAFile = "/etc/ssl/certs/ca-certificates.crt"
	// leaseLostFile is created by build/installer/udhcpc once the boot
	// NIC's lease is lost.
	leaseLostFile = "/run/fleet-dhcp/lost"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-install:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: fleet-install boot-mac|run")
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
		image, err := osinstall.ImageClient(systemCAFile, nil)
		if err != nil {
			return err
		}
		installer := &osinstall.Installer{
			Sys:        sys,
			Run:        osinstall.CommandRunner{},
			Host:       osinstall.LinuxHost{},
			BootRoot:   root,
			Image:      image,
			ResolvConf: "/etc/resolv.conf",
			LeaseLost:  leaseLostFile,
			StageDir:   "/run/fleet-install/stage",
			TargetDir:  "/run/fleet-install/root",
			ESPDir:     "/run/fleet-install/esp",
			Log:        os.Stderr,
		}
		return installer.Install(context.Background(), strings.TrimSpace(string(cmdline)))
	}
	return errors.New("usage: fleet-install boot-mac|run")
}
