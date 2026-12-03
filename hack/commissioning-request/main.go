// Command commissioning-request prints the DeviceCommissioningPlanApproval
// or DeviceCommissioning a person creates, from the plan and Device as the
// API server returns them. An approval's name, generation and digest, and a
// commissioning's copy of the plan, must match the plan exactly, so they are
// computed rather than written by hand. It reads files and prints JSON for
// `kubectl create -f -`; it contacts no API server.
//
//	commissioning-request approval   --plan plan.json --username NAME [--uid UID]
//	commissioning-request commission --plan plan.json --device device.json --username NAME [--uid UID] --reason TEXT
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "commissioning-request:", err)
		os.Exit(2)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("want a subcommand: approval or commission")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	planFile := flags.String("plan", "", "the plan as `kubectl get -o json` prints it")
	deviceFile := flags.String("device", "", "the Device as `kubectl get -o json` prints it (commission)")
	username := flags.String("username", "", "your username: the creator admission records must be the caller")
	uid := flags.String("uid", "", "your UID, if your credential carries one")
	reason := flags.String("reason", "", "why the Device is commissioned (commission)")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *planFile == "" || *username == "" {
		return errors.New("--plan and --username are required")
	}
	plan := &ops.DeviceCommissioningPlan{}
	if err := read(*planFile, plan); err != nil {
		return err
	}
	if plan.UID == "" || plan.Generation == 0 {
		return errors.New("the plan has no UID or generation: read it from the API server")
	}
	creator := ops.Creator{Username: *username, UID: *uid}
	var object any
	switch args[0] {
	case "approval":
		if plan.Spec.Content.BurnIn.Method == ops.RunningHostSSH {
			return errors.New("RunningHostSSH uses commission, not approval")
		}
		approval, err := custody.NewApproval(plan, creator)
		if err != nil {
			return err
		}
		approval.APIVersion, approval.Kind = ops.GroupVersion.String(), "DeviceCommissioningPlanApproval"
		object = approval
	case "commission":
		if *deviceFile == "" || *reason == "" {
			return errors.New("commission needs --device and --reason")
		}
		device := &inventory.Device{}
		if err := read(*deviceFile, device); err != nil {
			return err
		}
		if device.UID == "" {
			return errors.New("the Device has no UID: read it from the API server")
		}
		operation, err := custody.NewCommissioning(device, plan, creator, *reason)
		if err != nil {
			return err
		}
		operation.APIVersion, operation.Kind = ops.GroupVersion.String(), "DeviceCommissioning"
		object = operation
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(object)
}

func read(path string, into any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}
