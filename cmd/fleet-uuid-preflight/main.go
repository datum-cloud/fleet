package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/registration"
)

func main() {
	var device inventory.Device
	if err := json.NewDecoder(os.Stdin).Decode(&device); err != nil || device.Kind != "Device" || device.APIVersion != inventory.GroupVersion.String() {
		fmt.Fprintln(os.Stderr, "expected an inventory Device as JSON on standard input")
		os.Exit(1)
	}
	candidate, err := registration.ObservedCompletionUUID(&device, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(candidate)
}
