package main

import (
	"context"
	"fmt"
	"os"

	"go.datum.net/fleet/internal/runtimeproof"
)

func run(arguments []string) error {
	if len(arguments) != 1 {
		return fmt.Errorf("expected private receipt path")
	}
	configuration, err := runtimeproof.ReadClientConfig("/etc/fleet-runtime-enroll/config.json")
	if err != nil {
		return err
	}
	receipt, err := runtimeproof.PrivateFile(arguments[0], runtimeproof.MaxBytes)
	if err != nil {
		return err
	}
	return runtimeproof.Enroll(context.Background(), configuration, receipt)
}

func main() {
	if run(os.Args[1:]) != nil {
		fmt.Fprintln(os.Stderr, "fleet runtime enrollment failed")
		os.Exit(1)
	}
}
