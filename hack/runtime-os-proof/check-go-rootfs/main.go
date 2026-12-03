// check-go-rootfs applies the installer's current archive preflight at build time.
package main

import (
	"fmt"
	"go.datum.net/fleet/internal/guestinstall"
	"os"
)

func main() {
	if len(os.Args) != 2 {
		os.Exit(2)
	}
	if err := guestinstall.PreflightArchive(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "rootfs archive preflight failed:", err)
		os.Exit(1)
	}
}
