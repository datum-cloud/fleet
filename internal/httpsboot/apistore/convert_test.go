package apistore

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/storetest"
)

// crdEnum is the enum the packaged CRD allows at a path under the schema.
func crdEnum(t *testing.T, path ...string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "components", "boot-windows", "crd.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema map[string]any `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	node := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	for _, name := range path {
		properties, _ := node["properties"].(map[string]any)
		next, ok := properties[name].(map[string]any)
		if !ok {
			t.Fatalf("the CRD has no %v", path)
		}
		node = next
	}
	var values []string
	for _, value := range node["enum"].([]any) {
		values = append(values, value.(string))
	}
	slices.Sort(values)
	return values
}

// Every value the endpoint's HTTP API uses maps to a value the kind accepts
// and back, and every value the kind accepts is mapped.
func TestEveryEnumValueRoundTrips(t *testing.T) {
	check := func(what string, wire []string, toKind func(string) (string, error), toWire func(string) (string, error), allowed []string) {
		t.Helper()
		var mapped []string
		for _, value := range wire {
			kind, err := toKind(value)
			if err != nil {
				t.Fatalf("%s %q has no value in the kind: %v", what, value, err)
			}
			back, err := toWire(kind)
			if err != nil || back != value {
				t.Fatalf("%s %q became %q and came back as %q: %v", what, value, kind, back, err)
			}
			mapped = append(mapped, kind)
		}
		slices.Sort(mapped)
		if !slices.Equal(mapped, allowed) {
			t.Fatalf("%s: the store writes %v and the CRD allows %v", what, mapped, allowed)
		}
		for _, unknown := range []string{"", "unknown"} {
			if _, err := toKind(unknown); err == nil {
				t.Fatalf("%s %q was mapped", what, unknown)
			}
			if _, err := toWire(unknown); err == nil {
				t.Fatalf("%s %q was mapped back", what, unknown)
			}
		}
	}
	pair := func(what string, wire []string, e interface {
		kindString(string) (string, error)
		wireString(string) (string, error)
	}, path ...string) {
		t.Helper()
		check(what, wire, e.kindString, e.wireString, crdEnum(t, path...))
	}
	pair("window kind", []string{httpsboot.WindowKindInstall, httpsboot.WindowKindBurnIn}, purposes, "spec", "purpose")
	pair("installer state", []string{httpsboot.InstallerStarted, httpsboot.InstallerWritten, httpsboot.InstallerFailed}, installerStates, "status", "installer", "state")
	pair("burn-in state", []string{httpsboot.InstallerStarted, httpsboot.BurnInRunning, httpsboot.InstallerFailed}, burnInStates, "status", "burnIn", "state")
	pair("burn-in result", []string{httpsboot.BurnInPassed, httpsboot.BurnInFailed}, burnInResults, "status", "burnIn", "report", "result")
	pair("report phase", []string{httpsboot.ReportPhasePending, httpsboot.ReportPhaseDiskBoot}, reportPhases, "status", "reportPhase")
	if modes := crdEnum(t, "status", "report", "bootMode"); !slices.Contains(modes, httpsboot.BootModeUEFI) {
		t.Fatalf("the CRD's boot modes %v do not hold the one a report carries", modes)
	}
}

func TestStatusLeavesOutWhatNothingRecorded(t *testing.T) {
	window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
	window.Kind, window.BurnIn = httpsboot.WindowKindBurnIn, &httpsboot.BurnInStatus{}
	object, err := toObject("windows", window)
	if err != nil {
		t.Fatal(err)
	}
	if object.Status.Installer != nil || object.Status.BurnIn != nil || object.Status.ClosedAt != nil || object.Status.Report != nil || settled(object.Status) {
		t.Fatalf("a window nothing reached has status %+v", object.Status)
	}
	// Read back, the burn-in window still has its burn-in status.
	back, err := fromObject(object)
	if err != nil || back.BurnIn == nil || *back.BurnIn != (httpsboot.BurnInStatus{}) || back.Installer != (httpsboot.InstallerStatus{}) {
		t.Fatalf("read back: %+v %v", back, err)
	}

	// A window that requires a disk boot is awaiting it whatever the status
	// says, until the status says the boot was observed.
	window = storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02")
	window.ReportPhase = httpsboot.ReportPhasePending
	if object, err = toObject("windows", window); err != nil || !object.Spec.RequireDiskBoot || settled(object.Status) {
		t.Fatalf("a window awaiting its disk boot: %+v %v", object, err)
	}
	for _, phase := range []bootv1.ReportPhase{"", bootv1.ReportPhaseAwaitingDiskBoot} {
		object.Status.ReportPhase = phase
		if back, err := fromObject(object); err != nil || back.ReportPhase != httpsboot.ReportPhasePending {
			t.Fatalf("phase %q reads as %q: %v", phase, back.ReportPhase, err)
		}
	}
	object.Status.ReportPhase = bootv1.ReportPhaseDiskBootObserved
	if back, err := fromObject(object); err != nil || back.ReportPhase != httpsboot.ReportPhaseDiskBoot {
		t.Fatalf("an observed disk boot reads as %q: %v", back.ReportPhase, err)
	}
	object.Spec.RequireDiskBoot, object.Status.ReportPhase = false, ""
	if back, err := fromObject(object); err != nil || back.ReportPhase != "" {
		t.Fatalf("a window that requires no disk boot reads as %q: %v", back.ReportPhase, err)
	}

	for name, change := range map[string]func(*httpsboot.Window){
		"a device without a namespace": func(w *httpsboot.Window) { w.Device = "one" },
		"an unknown kind":              func(w *httpsboot.Window) { w.Kind = "other" },
		"an unknown installer state":   func(w *httpsboot.Window) { w.Installer.State = "other" },
		"an unknown report phase":      func(w *httpsboot.Window) { w.ReportPhase = "other" },
	} {
		bad := storetest.Window("c", "default/three", "aa:aa:aa:aa:aa:03")
		change(&bad)
		if _, err := toObject("windows", bad); err == nil {
			t.Errorf("%s was written", name)
		}
	}
}
