// Command commissioning-request prints the DeviceCommissioningPlanApproval
// or DeviceCommissioning a person creates, from the plan and Device as the
// API server returns them. An approval's name, generation and digest, and a
// commissioning's copy of the plan, must match the plan exactly, so they are
// computed rather than written by hand. It reads files and prints JSON for
// `kubectl create -f -`; it contacts no API server.
//
//	commissioning-request approval   --plan plan.json --username NAME [--uid UID]
//	commissioning-request commission --plan plan.json --device device.json --username NAME [--uid UID] --reason TEXT [--preflight preflight.json]
//
// An HTTPSBootDiagnostic plan needs --preflight: the person's record of every
// manual preflight check. A record that is stale, for another Device, misses
// a check or records a failing one prints nothing. The reason then ends with
// the record's SHA-256, which admission requires.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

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
	return runAt(args, out, time.Now())
}

func runAt(args []string, out io.Writer, now time.Time) error {
	if len(args) == 0 {
		return errors.New("want a subcommand: approval or commission")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	planFile := flags.String("plan", "", "the plan as `kubectl get -o json` prints it")
	deviceFile := flags.String("device", "", "the Device as `kubectl get -o json` prints it (commission)")
	username := flags.String("username", "", "your username: the creator admission records must be the caller")
	uid := flags.String("uid", "", "your UID, if your credential carries one")
	reason := flags.String("reason", "", "why the Device is commissioned (commission)")
	preflightFile := flags.String("preflight", "", "the manual preflight record of an HTTPSBootDiagnostic (commission)")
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
	if plan.Spec.Content.BurnIn.Method == ops.RunningHostSSH {
		return errors.New(ops.RunningHostSSHRemoved)
	}
	creator := ops.Creator{Username: *username, UID: *uid}
	var object any
	switch args[0] {
	case "approval":
		if ops.RunningHostBound(plan.Spec.Content.BurnIn.Method) {
			return errors.New("HTTPSBootDiagnostic uses commission, not approval")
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
		diagnostic := plan.Spec.Content.BurnIn.Method == ops.HTTPSBootDiagnostic
		switch {
		case diagnostic && *preflightFile == "":
			return errors.New("an HTTPSBootDiagnostic needs --preflight: record every manual preflight check first")
		case !diagnostic && *preflightFile != "":
			return errors.New("--preflight applies only to an HTTPSBootDiagnostic plan")
		case diagnostic:
			record, err := os.ReadFile(*preflightFile)
			if err != nil {
				return err
			}
			if err := checkPreflight(record, string(device.UID), now); err != nil {
				return err
			}
			*reason = custody.WithPreflight(*reason, record)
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
