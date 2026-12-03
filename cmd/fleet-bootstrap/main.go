// fleet-bootstrap stages a private optical bootstrap, or packs a private frame.
package main

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"go.datum.net/fleet/internal/guestbootstrap"
	"golang.org/x/sys/unix"
)

func run(args []string) error {
	if len(args) == 1 && args[0] == "load" {
		_, e := guestbootstrap.DiscoverAndStage()
		return e
	}
	if len(args) != 3 || args[0] != "pack" {
		return fmt.Errorf("invalid invocation")
	}
	f, e := os.OpenFile(args[1], os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if e != nil {
		return e
	}
	defer f.Close()
	i, e := f.Stat()
	if e != nil {
		return e
	}
	s, ok := i.Sys().(*syscall.Stat_t)
	if !ok || s.Uid != uint32(os.Geteuid()) || !i.Mode().IsRegular() || i.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("private input required")
	}
	raw, e := io.ReadAll(io.LimitReader(f, guestbootstrap.Size+1))
	if e != nil {
		return e
	}
	d, e := guestbootstrap.ParseDocument(raw)
	if e != nil {
		return e
	}
	raw, e = guestbootstrap.Encode(d)
	if e != nil {
		return e
	}
	out, e := os.OpenFile(args[2], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	_, e = out.Write(raw)
	ce := out.Close()
	if e != nil {
		return e
	}
	return ce
}
func main() {
	if run(os.Args[1:]) != nil {
		fmt.Fprintln(os.Stderr, "private installer bootstrap failed; no success acknowledged")
		os.Exit(1)
	}
}
