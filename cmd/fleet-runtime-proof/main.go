// fleet-runtime-proof is the static v2 SSH forced command, not a daemon.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.datum.net/fleet/internal/guestproof"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if len(os.Args) != 1 {
		fmt.Println(`{"error":"proof-unavailable"}`)
		os.Exit(1)
	}
	proof, err := guestproof.Observe(ctx, guestproof.System{}, os.Getenv("SSH_ORIGINAL_COMMAND"), os.Getenv("SSH_CONNECTION"))
	if err != nil {
		fmt.Println(`{"error":"proof-unavailable"}`)
		os.Exit(1)
	}
	if _, err = os.Stdout.Write(proof); err != nil {
		os.Exit(1)
	}
}
