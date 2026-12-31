package serverstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var update = flag.Bool("update", false, "rewrite the golden files from the projector")

// uiFixtures is where the staff UI keeps the preview's records and the
// summaries derived from them.
var uiFixtures = filepath.Join("..", "..", "ui", "provider", "src", "lib", "server-status-fixtures")

// TestUIFixtures derives the staff UI preview's server summaries with the
// projector's own Inputs and Derive, so the preview shows what Fleet would
// write for its records and no UI code computes a verdict. inputs.json is
// written by the UI's server-status-fixtures.test.ts; summaries.json is the
// result the preview serves. Run with -update after changing either side.
func TestUIFixtures(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(uiFixtures, "inputs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var in struct {
		Now        time.Time
		Namespaces []struct {
			Namespace   string
			Devices     []inventory.Device
			DeviceTypes []inventory.DeviceType
			Capacities  []metal.MachineCapacity
			Allocations []metal.MachineAllocation
			Custodies   []ops.DeviceCustody
		}
	}
	if err := json.Unmarshal(data, &in); err != nil {
		t.Fatal(err)
	}
	if len(in.Namespaces) == 0 {
		t.Fatal("inputs.json lists no namespaces")
	}
	out := ops.ServerStatusList{TypeMeta: metav1.TypeMeta{APIVersion: ops.GroupVersion.String(), Kind: "ServerStatusList"}}
	for _, ns := range in.Namespaces {
		reader := &listReader{devices: ns.Devices, deviceTypes: ns.DeviceTypes, capacities: ns.Capacities, allocations: ns.Allocations, custodies: ns.Custodies}
		p := &Projector{Reader: reader, Namespace: ns.Namespace, Now: func() time.Time { return in.Now }}
		inputs, err := p.Inputs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, server := range inputs {
			status := Derive(server)
			status.StageSince = &status.ComputedAt
			out.Items = append(out.Items, ops.ServerStatus{
				TypeMeta:   metav1.TypeMeta{APIVersion: ops.GroupVersion.String(), Kind: "ServerStatus"},
				ObjectMeta: metav1.ObjectMeta{Namespace: ns.Namespace, Name: server.Name, Labels: map[string]string{ManagedByLabel: ManagedByValue}},
				Status:     status,
			})
		}
	}
	got, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join(uiFixtures, "summaries.json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is out of date: run go test ./internal/serverstatus -run TestUIFixtures -update", path)
	}
}

// listReader serves the projector's lists from memory, in one namespace.
type listReader struct {
	devices     []inventory.Device
	deviceTypes []inventory.DeviceType
	capacities  []metal.MachineCapacity
	allocations []metal.MachineAllocation
	custodies   []ops.DeviceCustody
}

func (r *listReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return fmt.Errorf("the projector only lists")
}

func (r *listReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	switch list := list.(type) {
	case *inventory.DeviceList:
		list.Items = r.devices
	case *inventory.DeviceTypeList:
		list.Items = r.deviceTypes
	case *metal.MachineCapacityList:
		list.Items = r.capacities
	case *metal.MachineAllocationList:
		list.Items = r.allocations
	case *ops.DeviceCustodyList:
		list.Items = r.custodies
	case *ops.ServerStatusList, *ops.DeviceReleaseRecoveryList:
	default:
		return fmt.Errorf("unexpected list %T", list)
	}
	return nil
}

// TestThePortalKnowsEveryBMCFault keeps the portal's BMC faults and their next
// steps equal to this package's: it disables Qualify where the step is a reset.
func TestThePortalKnowsEveryBMCFault(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "ui", "provider", "src", "lib", "server-status.ts"))
	if err != nil {
		t.Fatal(err)
	}
	_, list, found := strings.Cut(string(source), "BMC_FAULT_STEPS: Record<string, string> = {")
	list, _, ended := strings.Cut(list, "}")
	if !found || !ended {
		t.Fatal("server-status.ts has no BMC_FAULT_STEPS")
	}
	portal := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(list), "\n") {
		reason, step, _ := strings.Cut(strings.TrimSpace(line), ": ")
		portal[reason] = strings.Trim(step, "',")
	}
	want := map[string]string{}
	for reason, fault := range bmcFaults {
		want[reason] = fault.next
	}
	if !maps.Equal(portal, want) {
		t.Errorf("the portal's faults are %v, want %v", portal, want)
	}
	_, pattern, found := strings.Cut(string(source), "BMC_WAIT_STEP = /")
	pattern, _, ended = strings.Cut(pattern, "/;")
	if !found || !ended {
		t.Fatal("server-status.ts has no BMC_WAIT_STEP")
	}
	for reason, fault := range bmcFaults {
		waits := regexp.MustCompile(pattern)
		for _, step := range []string{waitStep("DeviceWipe example-wipe", fault), checkStep(fault)} {
			if !waits.MatchString(step) || waits.MatchString(fault.next) {
				t.Errorf("%s: the portal's %s does not tell %q from %q", reason, pattern, step, fault.next)
			}
		}
	}
}

// TestThePortalKnowsEveryStoppedRelease keeps the portal's list of the reasons
// a release has stopped equal to this package's.
func TestThePortalKnowsEveryStoppedRelease(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "ui", "provider", "src", "lib", "server-status.ts"))
	if err != nil {
		t.Fatal(err)
	}
	_, list, found := strings.Cut(string(source), "STOPPED_RELEASE_REASONS = new Set([")
	list, _, ended := strings.Cut(list, "]")
	if !found || !ended {
		t.Fatal("server-status.ts has no STOPPED_RELEASE_REASONS")
	}
	var portal []string
	for _, reason := range strings.Split(list, ",") {
		portal = append(portal, strings.Trim(reason, " '\n"))
	}
	want := append(slices.Collect(maps.Keys(stops)), "CleaningStopped", reasonNotACustomer, reasonRecoveryFailed)
	slices.Sort(portal)
	slices.Sort(want)
	if !slices.Equal(portal, want) {
		t.Errorf("the portal's reasons are %v, want %v", portal, want)
	}
}

// TestThePortalKnowsEveryRecoveryStep holds the portal's pattern for a next step
// that asks for a recovery to this package's steps: it offers Recover on those,
// and not where something else comes first or a Machine still has the server.
func TestThePortalKnowsEveryRecoveryStep(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "ui", "provider", "src", "lib", "server-status.ts"))
	if err != nil {
		t.Fatal(err)
	}
	_, pattern, found := strings.Cut(string(source), "RECOVERY_STEP = /")
	pattern, _, ended := strings.Cut(pattern, "/;")
	if !found || !ended {
		t.Fatal("server-status.ts has no RECOVERY_STEP")
	}
	asks := regexp.MustCompile(pattern)
	withoutProject := func(phase string) string {
		project := metal.TypedReference{APIGroup: ProjectGroup, Kind: "Project", Name: "project-a"}
		allocation := &metal.MachineAllocation{Spec: metal.MachineAllocationSpec{ConsumerRef: project}, Status: metal.MachineAllocationStatus{Phase: phase}}
		v := withoutCustomer(verdict{findings: []finding{{reason: "Releasing"}}}, binding{allocation: allocation, phase: phase}, &metal.MachineCapacity{}, Inputs{Gone: map[string]bool{"project-a": true}})
		for _, f := range v.findings {
			if f.reason == reasonNotACustomer {
				return f.next
			}
		}
		t.Fatalf("a %s allocation of a project that is gone has no finding", phase)
		return ""
	}
	failed := &ops.DeviceReleaseRecovery{ObjectMeta: metav1.ObjectMeta{Name: "node7-recovery-1"}}
	busy := &ops.DeviceCustodySpec{ActiveOperation: &ops.ActiveOperation{Kind: "DeviceWipe", Name: "example-wipe"}}
	for _, step := range []string{recoverNext, recoverMaybeNext, recoverPolicyNext, failedRecovery(failed, "").next, withoutProject(metal.AllocationReleasing)} {
		if !asks.MatchString(step) {
			t.Errorf("the portal does not offer a recovery for %q", step)
		}
		if waits := afterOperation(step, busy); asks.MatchString(waits) {
			t.Errorf("the portal offers a recovery for %q", waits)
		}
	}
	for _, step := range []string{"", unwipeableNext, noPolicyNext, moveDriveNext, moveDriveRecoverNext, "Watch recovery node7-recovery-1"} {
		if asks.MatchString(step) {
			t.Errorf("the portal offers a recovery for %q", step)
		}
	}
	for reason, stop := range stops {
		if asks.MatchString(stop.next) != (stop.next == recoverNext) {
			t.Errorf("%s: the portal reads %q wrongly", reason, stop.next)
		}
	}
}

// TestThePortalReadsATakeBackTheSame holds bindingOf to the table that the
// portal's allocationReclaim is tested with.
func TestThePortalReadsATakeBackTheSame(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(uiFixtures, "reclaim-parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Phase, Want string
		Conditions        []metav1.Condition
	}
	if err := json.Unmarshal(data, &cases); err != nil || len(cases) == 0 {
		t.Fatalf("%d cases, %v", len(cases), err)
	}
	capacity := newCapacity()
	for _, c := range cases {
		if got := bindingOf(&capacity, nil, []metal.MachineAllocation{newAllocation(c.Phase, c.Conditions...)}).reclaim; got != c.Want {
			t.Errorf("%s: %q, want %q", c.Name, got, c.Want)
		}
	}
}
