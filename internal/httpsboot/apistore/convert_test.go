package apistore

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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
	pair("window kind", []string{httpsboot.WindowKindInstall, httpsboot.WindowKindBurnIn, httpsboot.WindowKindWipe, httpsboot.WindowKindErase}, purposes, "spec", "purpose")
	pair("erase state", []string{httpsboot.EraseReady, httpsboot.EraseRunning, httpsboot.EraseDone, httpsboot.InstallerFailed}, eraseStates, "status", "erase", "state")
	pair("disk transport", []string{httpsboot.TransportNVMe, httpsboot.TransportSATA, httpsboot.TransportUSB}, diskTransports, "status", "unplannedDisk", "transport")
	pair("boot entry outcome", []string{httpsboot.BootEntriesClean, httpsboot.BootEntriesIncomplete, httpsboot.BootEntriesUnknown}, bootEntryOutcomes, "status", "bootEntries", "outcome")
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
	if object.Status.Installer != nil || object.Status.BurnIn != nil || object.Status.ClosedAt != nil || object.Status.Report != nil || !reflect.DeepEqual(object.Status, bootv1.BootWindowStatus{}) {
		t.Fatalf("a window nothing reached has status %+v", object.Status)
	}
	// Read back, the burn-in window still has its burn-in status.
	back, err := fromObject(object)
	if err != nil || back.BurnIn == nil || *back.BurnIn != (httpsboot.BurnInStatus{}) || !back.Installer.IsZero() {
		t.Fatalf("read back: %+v %v", back, err)
	}

	// A window that requires a disk boot is awaiting it whatever the status
	// says, until the status says the boot was observed.
	window = storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02")
	window.ReportPhase = httpsboot.ReportPhasePending
	if object, err = toObject("windows", window); err != nil || !object.Spec.RequireDiskBoot || !reflect.DeepEqual(object.Status, bootv1.BootWindowStatus{ReportPhase: bootv1.ReportPhaseAwaitingDiskBoot}) {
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

// The kind holds whole seconds. An expiry is rounded up, so a stored window
// never ends before the one that was asked for and never at or before the
// second it opened in; every other time is cut down.
func TestInstallerConflictRoundTrips(t *testing.T) {
	conflict := httpsboot.DiskConflict{Target: "nvme0n1p2", Device: "nvme1n1p2", Serial: "S5XXNA0R999999", UUID: "5e2f9a10-1111-4222-8333-944455556666", Type: "btrfs"}
	for _, installer := range []httpsboot.InstallerStatus{
		{State: httpsboot.InstallerFailed, Code: "target-disk-member", Conflict: conflict},
		{State: httpsboot.InstallerFailed, Code: "target-disk-member", Conflict: httpsboot.DiskConflict{Target: "nvme0n1p2", Device: "vda", Reason: httpsboot.ConflictNoCapacity}},
		{State: httpsboot.InstallerWritten, Overwritten: []httpsboot.OverwrittenMember{{Device: "nvme0n1p2", Type: "linux_raid_member", UUID: "ab", PartnerAbsent: true}}},
		{State: httpsboot.InstallerFailed, Code: "target-disk-member"},
	} {
		window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		window.Installer = installer
		object, err := toObject("windows", window)
		if err != nil || (object.Status.Installer.Conflict == nil) != (installer.Conflict == httpsboot.DiskConflict{}) {
			t.Fatalf("%+v %v", object.Status.Installer, err)
		}
		if back, err := fromObject(object); err != nil || !back.Installer.Equal(installer) {
			t.Fatalf("read back %+v: %v", back.Installer, err)
		}
	}
}

func TestTimesKeepTheirBounds(t *testing.T) {
	second := storetest.Now
	for name, test := range map[string]struct {
		opened, fetch, report             time.Duration
		wantOpened, wantFetch, wantReport time.Duration
	}{
		"whole seconds":                        {0, time.Minute, time.Hour, 0, time.Minute, time.Hour},
		"a fetch ending in the opening second": {200 * time.Millisecond, 700 * time.Millisecond, 900 * time.Millisecond, 0, time.Second, time.Second},
		"a nanosecond past the second":         {999 * time.Millisecond, time.Second + 1, time.Minute + 1, 0, 2 * time.Second, time.Minute + time.Second},
		"a nanosecond before the second":       {1, time.Second - 1, time.Minute - 1, 0, time.Second, time.Minute},
	} {
		window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		window.Opened, window.FetchExpires, window.ReportExpires = second.Add(test.opened), second.Add(test.fetch), second.Add(test.report)
		object, err := toObject("windows", window)
		if err != nil {
			t.Fatal(err)
		}
		object.Status.SecretWritten = true
		back, err := fromObject(object)
		if err != nil {
			t.Fatal(err)
		}
		if !back.Opened.Equal(second.Add(test.wantOpened)) || !back.FetchExpires.Equal(second.Add(test.wantFetch)) || !back.ReportExpires.Equal(second.Add(test.wantReport)) {
			t.Errorf("%s: stored as opened %s, fetch to %s, report to %s", name, back.Opened.Sub(second), back.FetchExpires.Sub(second), back.ReportExpires.Sub(second))
		}
		if back.FetchExpires.Before(window.FetchExpires) || back.ReportExpires.Before(window.ReportExpires) || !back.FetchExpires.After(back.Opened) || back.Opened.After(window.Opened) {
			t.Errorf("%s: the stored window ends before the one asked for, or at its open", name)
		}
		// The window is live at every instant the one asked for is.
		if at := window.FetchExpires.Add(-1); !back.FetchOpen(at) || !back.ReportOpen(window.ReportExpires.Add(-1)) {
			t.Errorf("%s: the stored window is over while the one asked for is open", name)
		}
	}
}

// The revision of a window whose open has not finished says so, so that a
// snapshot of it is never written back.
func TestRevisionTellsAnUnfinishedOpen(t *testing.T) {
	object, err := toObject("windows", storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"))
	if err != nil {
		t.Fatal(err)
	}
	object.ResourceVersion = "7"
	if back, err := fromObject(object); err != nil || back.Revision != unfinishedRevision+"7" {
		t.Fatalf("an unfinished open has revision %q: %v", back.Revision, err)
	}
	object.Status.SecretWritten = true
	if back, err := fromObject(object); err != nil || back.Revision != "7" {
		t.Fatalf("a finished open has revision %q: %v", back.Revision, err)
	}
}

func TestOSImageRoundTripsAndFitsTheCRD(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "components", "boot-windows", "crd.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									OSImage struct {
										Pattern   string `json:"pattern"`
										MaxLength int    `json:"maxLength"`
									} `json:"osImage"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	field := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.OSImage
	pattern := regexp.MustCompile(field.Pattern)
	for _, location := range []string{"gs://fleet-images/talos/metal-amd64.raw", "gs://abc/" + strings.Repeat("a", 1024)} {
		if _, _, ok := httpsboot.ParseStoreImage(location); !ok || !pattern.MatchString(location) || len(location) > field.MaxLength {
			t.Errorf("%s: the contract and the CRD disagree", location)
		}
		window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		window.OSImage = location
		object, err := toObject("windows", window)
		if err != nil || object.Spec.OSImage != location {
			t.Fatalf("%+v %v", object, err)
		}
		if back, err := fromObject(object); err != nil || back.OSImage != location {
			t.Fatalf("read back %q: %v", back.OSImage, err)
		}
	}
	for _, location := range []string{"https://images.example/a.raw", "gs://Fleet/a", "gs://fleet-images/"} {
		if pattern.MatchString(location) {
			t.Errorf("the CRD admits %s", location)
		}
	}
	object, err := toObject("windows", storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02"))
	if err != nil || object.Spec.OSImage != "" {
		t.Fatalf("a window with a public image: %+v %v", object.Spec, err)
	}
}

func TestASiteNameFitsTheCRD(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "components", "boot-windows", "crd.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	field := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["site"]
	if field.Pattern != httpsboot.SiteNamePattern || field.MaxLength == nil || *field.MaxLength != 63 {
		t.Fatalf("the CRD takes a site of %q, the site token file %q", field.Pattern, httpsboot.SiteNamePattern)
	}
}
