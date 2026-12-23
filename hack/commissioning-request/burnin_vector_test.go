package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestThePortalWritesTheSamePlan builds the plan in the staff portal's vector
// with this tool's flags. The portal's own test reads the same file, so the
// two write one plan for one server.
func TestThePortalWritesTheSamePlan(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "ui", "provider", "src", "lib", "burnin-plan-vector.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Creator ops.Creator
		Form    struct{ Architecture, Cores, Memory, Disks, MinDisk, Interfaces, Minutes string }
		// Inspected is decoded strictly: the portal reads it as Fleet writes it.
		Inspected ops.InspectedHardware
		Plan      ops.DeviceCommissioningPlan
		Name      string
		Note      string `json:"_"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&vector); err != nil {
		t.Fatal(err)
	}
	if want := vector.Plan.Spec.Content.Inspection; vector.Inspected.CPU.Cores != want.CPU.Cores || vector.Inspected.Memory != want.Memory.Capacity {
		t.Fatalf("the plan wants %+v, not what the inspection found, %+v", want, vector.Inspected)
	}
	flags := flag.NewFlagSet("burnin-plan", flag.ContinueOnError)
	draft := burnInPlanFlags(flags)
	form := vector.Form
	args := []string{"--name", vector.Plan.Name, "--namespace", vector.Plan.Namespace, "--image-digest", vector.Plan.Spec.Content.BurnIn.Image.Digest,
		"--architecture", form.Architecture, "--cores", form.Cores, "--memory", form.Memory, "--disks", form.Disks, "--min-disk", form.MinDisk, "--interfaces", form.Interfaces, "--duration", form.Minutes + "m"}
	for key, value := range vector.Plan.Spec.DeviceSelector.MatchLabels {
		args = append(args, "--select", key+"="+value)
	}
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	plan, err := draft.plan(vector.Creator)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*plan, vector.Plan) {
		t.Fatalf("the tool writes %+v, the portal %+v", *plan, vector.Plan)
	}
}
