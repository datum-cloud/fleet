package v1alpha1

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const manualInventoryExample = "../../../../hack/testdata/physical/manual.yaml"

var inventoryRecords = flag.String("inventory-records", manualInventoryExample, "private YAML records to validate offline; never applies records")

func TestManualInventoryRecordsPassAdmission(t *testing.T) {
	data, err := os.ReadFile(*inventoryRecords)
	if err != nil {
		t.Fatal("cannot read inventory records")
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	crds := loadCRDs(t)
	seen := map[string]bool{}
	count := 0
	for {
		var record map[string]any
		if err := decoder.Decode(&record); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal("cannot decode inventory records")
		}
		if len(record) == 0 {
			continue
		}
		kind, ok := record["kind"].(string)
		if !ok || crds[kind] == nil {
			t.Fatal("expected one of the physical inventory kinds")
		}
		seen[kind] = true
		if *inventoryRecords == manualInventoryExample {
			spec := record["spec"].(map[string]any)
			if spec["provenance"] != nil || record["status"] != nil {
				t.Fatal("manual example must carry no provenance or status assertion")
			}
			if kind == "DeviceClaim" && spec["lifecycle"] != ClaimInstallation || kind == "Device" && spec["topologyAuthority"] != "Cable" {
				t.Fatal("new manual records must use typed installation and Cable topology")
			}
		}
		for _, previous := range []map[string]any{nil, object(t, record)} {
			if errs := admit(t, kind, object(t, record), previous); len(errs) != 0 {
				t.Fatalf("record %d (%s) failed admission with %d errors; inspect privately", count+1, kind, len(errs))
			}
		}
		count++
	}
	if count == 0 {
		t.Fatal("no inventory records validated")
	}
	if *inventoryRecords == manualInventoryExample && len(seen) != 8 {
		t.Fatal("manual example must exercise the eight physical kinds it documents")
	}
	t.Logf("validated %d records for create and unchanged update; no API writes", count)
}

func TestTypedPlacementScopes(t *testing.T) {
	claim := syntheticClaim()
	claim.Spec.Placement = Placement{Scope: "RackMembership", RackRef: &LocalReference{Name: "rack-a"}}
	if errs := admit(t, "DeviceClaim", object(t, claim), nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, placement := range []Placement{
		{Scope: "Facility", FacilityRef: &LocalReference{Name: "facility-a"}},
		{Scope: "RackUnits", RackRef: &LocalReference{Name: "rack-a"}, Position: 12, Height: 1, Face: "front"},
		{Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-a"}},
		{Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-a"}, Face: "rear"},
		{Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-a"}, Face: "rear", Side: RackSideLeft},
	} {
		candidate := claim
		candidate.Spec.Placement = placement
		if errs := admit(t, "DeviceClaim", object(t, candidate), nil); len(errs) != 0 {
			t.Fatal(errs)
		}
		if errs := admit(t, "DeviceClaim", object(t, candidate), object(t, claim)); len(errs) == 0 {
			t.Fatal("moved an installation by editing placement")
		}
	}
	candidate := claim
	candidate.Spec.Placement.Position = 1
	if errs := admit(t, "DeviceClaim", object(t, candidate), nil); len(errs) == 0 {
		t.Fatal("accepted synthetic units on rack membership")
	}
	for name, placement := range map[string]Placement{
		"zero-U position":         {Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-a"}, Position: 1},
		"zero-U height":           {Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-a"}, Height: 1},
		"zero-U without a rack":   {Scope: "ZeroU", FacilityRef: &LocalReference{Name: "facility-a"}},
		"zero-U side, no face":    {Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-a"}, Side: RackSideRight},
		"zero-U unknown side":     {Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-a"}, Face: "front", Side: "top"},
		"side on rack units":      {Scope: "RackUnits", RackRef: &LocalReference{Name: "rack-a"}, Position: 12, Height: 1, Face: "front", Side: RackSideLeft},
		"side on rack membership": {Scope: "RackMembership", RackRef: &LocalReference{Name: "rack-a"}, Side: RackSideLeft},
		"face on rack membership": {Scope: "RackMembership", RackRef: &LocalReference{Name: "rack-a"}, Face: "rear"},
	} {
		candidate := claim
		candidate.Spec.Placement = placement
		if errs := admit(t, "DeviceClaim", object(t, candidate), nil); len(errs) == 0 {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestPhysicalKindsSchemeAndAdmission(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	common := PhysicalMetadata{DisplayName: "Example"}
	metadata := metav1.ObjectMeta{Name: "example", Namespace: "inventory"}
	records := []runtime.Object{
		&Facility{ObjectMeta: metadata, Spec: FacilitySpec{PhysicalMetadata: common}},
		&Rack{ObjectMeta: metadata, Spec: RackSpec{PhysicalMetadata: common, FacilityRef: LocalReference{Name: "example"}, HeightUnits: 42}},
		&PowerFeed{ObjectMeta: metadata, Spec: PowerFeedSpec{PhysicalMetadata: common, FacilityRef: LocalReference{Name: "example"}, Terminations: []PowerFeedTermination{{ID: "output", Name: "output", Type: "PowerOutlet"}}}},
		&Cable{ObjectMeta: metadata, Spec: CableSpec{PhysicalMetadata: common, Medium: "Power", Lanes: []CableLane{{ID: "one", A: CableEndpoint{PowerFeedRef: &LocalReference{Name: "example"}, ComponentID: "output", Position: 1}, B: CableEndpoint{DeviceRef: &LocalReference{Name: "server"}, ComponentID: "inlet", Position: 1}}}}},
	}
	for _, record := range records {
		kinds, _, err := scheme.ObjectKinds(record)
		if err != nil {
			t.Fatal(err)
		}
		kind := kinds[0].Kind
		if errs := admit(t, kind, object(t, record.DeepCopyObject()), nil); len(errs) != 0 {
			t.Fatalf("%s: %v", kind, errs)
		}
	}
	cable := records[3].(*Cable)
	cable.Spec.Lanes[0].A.DeviceRef = &LocalReference{Name: "other"}
	if errs := admit(t, "Cable", object(t, cable), nil); len(errs) == 0 {
		t.Fatal("accepted ambiguous endpoint owner")
	}
	cable.Spec.Lanes[0].A.DeviceRef = nil
	cable.Spec.Lanes = append(cable.Spec.Lanes, cable.Spec.Lanes[0])
	cable.Spec.Lanes[1].ID = "two"
	if errs := admit(t, "Cable", object(t, cable), nil); len(errs) == 0 {
		t.Fatal("accepted duplicate lane endpoint")
	}
}

func TestComponentSafety(t *testing.T) {
	device := syntheticDevice()
	device.Spec.Interfaces = nil
	device.Spec.TopologyAuthority = "Cable"
	device.Spec.Components = []InstalledComponent{{Component: Component{ID: "front", Name: "front", Type: "FrontPort"}}, {Component: Component{ID: "rear", Name: "rear", Type: "RearPort", Positions: 2}}}
	device.Spec.InternalMappings = []InternalMapping{{From: ComponentPosition{ComponentID: "front", Position: 1}, To: ComponentPosition{ComponentID: "rear", Position: 2}}}
	if errs := admit(t, "Device", object(t, device), nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	candidate := device.DeepCopyObject().(*Device)
	candidate.Spec.InternalMappings[0].To.Position = 3
	if errs := admit(t, "Device", object(t, candidate), nil); len(errs) == 0 {
		t.Fatal("accepted nonexistent panel position")
	}
	candidate = device.DeepCopyObject().(*Device)
	candidate.Spec.Components = append(candidate.Spec.Components, candidate.Spec.Components[0])
	if errs := admit(t, "Device", object(t, candidate), nil); len(errs) == 0 {
		t.Fatal("accepted duplicate component ID")
	}
	candidate = device.DeepCopyObject().(*Device)
	candidate.Spec.Components[1].Type = "NetworkPort"
	if errs := admit(t, "Device", object(t, candidate), nil); len(errs) == 0 {
		t.Fatal("accepted incompatible pass-through component types")
	}
	candidate = device.DeepCopyObject().(*Device)
	candidate.Spec.TopologyAuthority = ""
	if errs := admit(t, "Device", object(t, candidate), nil); len(errs) == 0 {
		t.Fatal("accepted typed components without Cable topology")
	}
}

func TestCableBreakoutLanes(t *testing.T) {
	lane := func(n int32) *int32 { return &n }
	port := func(device, component string, position int32, breakout *int32) CableEndpoint {
		return CableEndpoint{DeviceRef: &LocalReference{Name: device}, ComponentID: component, Position: position, BreakoutLane: breakout}
	}
	switchPort := func(breakout *int32) CableEndpoint { return port("switch-example", "ethernet1", 1, breakout) }
	cable := func(lanes ...CableLane) *Cable {
		return &Cable{ObjectMeta: metav1.ObjectMeta{Name: "breakout-example", Namespace: "inventory"}, Spec: CableSpec{PhysicalMetadata: PhysicalMetadata{DisplayName: "Breakout example"}, Medium: "Copper", Lanes: lanes}}
	}
	// breakout gives each switch-side end its own server at the far end.
	breakout := func(ends ...CableEndpoint) *Cable {
		var lanes []CableLane
		for i, end := range ends {
			id := fmt.Sprintf("lane-%d", i+1)
			lanes = append(lanes, CableLane{ID: id, A: end, B: port("server-example-"+id, "eth0", 1, nil)})
		}
		return cable(lanes...)
	}

	full := breakout(switchPort(lane(1)), switchPort(lane(2)), switchPort(lane(3)), switchPort(lane(8)))
	for _, previous := range []map[string]any{nil, object(t, full)} {
		if errs := admit(t, "Cable", object(t, full), previous); len(errs) != 0 {
			t.Fatalf("rejected a breakout cable naming distinct lanes of one port: %v", errs)
		}
	}
	if errs := admit(t, "Cable", object(t, breakout(switchPort(nil))), nil); len(errs) != 0 {
		t.Fatalf("rejected a whole-port cable: %v", errs)
	}
	// One lane number on different ports, or on different positions of one
	// component, names different terminations.
	if errs := admit(t, "Cable", object(t, breakout(switchPort(lane(1)), port("switch-example", "ethernet2", 1, lane(1)), port("switch-example", "ethernet1", 2, lane(1)))), nil); len(errs) != 0 {
		t.Fatalf("rejected one lane number on different terminations: %v", errs)
	}

	// The pairwise rule stays inside the runtime cost budget at the lane limit.
	var widest []CableEndpoint
	for i := range 64 {
		widest = append(widest, port("switch-example", fmt.Sprintf("ethernet%d", i/8+1), 1, lane(int32(i%8)+1)))
	}
	if errs := admit(t, "Cable", object(t, breakout(widest...)), nil); len(errs) != 0 {
		t.Fatalf("rejected 64 distinct breakout lanes: %v", errs)
	}

	for name, candidate := range map[string]*Cable{
		"lane zero":                        breakout(switchPort(lane(0))),
		"lane above eight":                 breakout(switchPort(lane(9))),
		"one lane named twice":             breakout(switchPort(lane(2)), switchPort(lane(2))),
		"whole port beside a lane":         breakout(switchPort(nil), switchPort(lane(2))),
		"lane beside the whole port":       breakout(switchPort(lane(1)), switchPort(nil)),
		"whole port named twice":           breakout(switchPort(nil), switchPort(nil)),
		"one lane at both ends":            cable(CableLane{ID: "a", A: switchPort(lane(1)), B: switchPort(lane(1))}),
		"whole port and its lane as ends":  cable(CableLane{ID: "a", A: switchPort(lane(1)), B: switchPort(nil)}),
		"far end reuses a near-end lane":   cable(CableLane{ID: "a", A: switchPort(lane(1)), B: port("server-example-a", "eth0", 1, nil)}, CableLane{ID: "b", A: port("server-example-b", "eth0", 1, nil), B: switchPort(lane(1))}),
		"far end beside a whole near port": cable(CableLane{ID: "a", A: switchPort(nil), B: port("server-example-a", "eth0", 1, nil)}, CableLane{ID: "b", A: port("server-example-b", "eth0", 1, nil), B: switchPort(lane(3))}),
	} {
		if errs := admit(t, "Cable", object(t, candidate), nil); len(errs) == 0 {
			t.Errorf("%s: admitted", name)
		}
	}
}
