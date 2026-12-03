package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	acceptancevm "go.datum.net/fleet/hack/runtime-install-delivery/acceptance-vm"
	"go.datum.net/fleet/internal/guestinstall"
)

func run(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("acceptance-vm", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "explicit JSON artifact manifest")
	if err := flags.Parse(args); err != nil || *configPath == "" || flags.NArg() != 0 {
		return errors.New("usage: acceptance-vm -config /absolute/manifest.json (read-only planning only)")
	}
	file, err := os.Open(*configPath)
	if err != nil {
		return errors.New("manifest open failed")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return errors.New("manifest unreadable or larger than 1 MiB")
	}
	var config acceptancevm.Config
	if err := guestinstall.Decode(raw, &config); err != nil {
		return errors.New("invalid manifest: duplicate/unknown fields and trailing JSON are rejected")
	}
	plan, err := acceptancevm.BuildPlan(config)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	return encoder.Encode(plan)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
