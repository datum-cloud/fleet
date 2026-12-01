package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	acceptancevm "go.datum.net/fleet/hack/runtime-install-delivery/acceptance-vm"
	"go.datum.net/fleet/internal/guestinstall"
)

func run() error {
	path := flag.String("config", "", "explicit disposable execution configuration")
	flag.Parse()
	if *path == "" || flag.NArg() != 0 {
		return errors.New("explicit --config required")
	}
	input, err := os.Open(*path)
	if err != nil {
		return errors.New("execution configuration unavailable")
	}
	defer input.Close()
	raw, err := io.ReadAll(io.LimitReader(input, 1<<20+1))
	if err != nil || len(raw) > 1<<20 {
		return errors.New("execution configuration too large")
	}
	var config struct {
		Directory        string                           `json:"directory"`
		Artifacts        map[string]acceptancevm.Artifact `json:"artifacts"`
		ServerExecutable string                           `json:"serverExecutable"`
		QEMUExecutable   string                           `json:"qemuExecutable"`
		NetcatExecutable string                           `json:"netcatExecutable"`
		TimeoutSeconds   int                              `json:"timeoutSeconds"`
	}
	if guestinstall.Decode(raw, &config) != nil || config.TimeoutSeconds < 1 || config.TimeoutSeconds > 3600 {
		return errors.New("invalid execution configuration")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	evidence, err := acceptancevm.Execute(ctx, acceptancevm.ExecuteOptions{Directory: config.Directory, Artifacts: config.Artifacts, ServerExecutable: config.ServerExecutable, QEMUExecutable: config.QEMUExecutable, NetcatExecutable: config.NetcatExecutable, Timeout: time.Duration(config.TimeoutSeconds) * time.Second})
	if outputErr := json.NewEncoder(os.Stdout).Encode(evidence); outputErr != nil {
		return outputErr
	}
	return err
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "disposable preflight failed; no qualification asserted")
		os.Exit(1)
	}
}
