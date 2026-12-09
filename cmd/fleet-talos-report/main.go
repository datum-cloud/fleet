//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/talosreport"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	reporter := &talosreport.Reporter{
		Sys:      os.DirFS("/"),
		Mount:    talosreport.LinuxMounter{},
		Dir:      "/run/fleet-esp",
		Interval: 15 * time.Second,
		Limit:    30 * time.Minute,
		Log:      os.Stdout,
	}
	err := reporter.Run(ctx)
	if errors.Is(err, talosreport.ErrNoESP) {
		fmt.Println("fleet first-boot report:", err)
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fleet first-boot report:", err)
		os.Exit(1)
	}
}
