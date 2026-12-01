// fleet-install is an unqualified v2 guest installer, never a host provisioning tool.
package main

import (
	"context"
	"flag"
	"fmt"
	"go.datum.net/fleet/internal/guestinstall"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	bootstrap := flag.String("bootstrap", "", "private root-owned bootstrap JSON")
	erase := flag.Bool("erase-disk", false, "explicitly authorize erasing the admitted whole disk")
	flag.Parse()
	if *bootstrap == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := guestinstall.Run(ctx, *bootstrap, *erase); err != nil {
		fmt.Fprintln(os.Stderr, "runtime installer failed; no success acknowledged")
		os.Exit(1)
	}
}
