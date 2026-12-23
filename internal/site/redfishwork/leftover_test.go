package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

func leftoverURI(t *testing.T, host string) (string, string) {
	t.Helper()
	secret, err := httpsboot.NewBootSecret()
	if err != nil {
		t.Fatal(err)
	}
	return "https://" + host + httpsboot.BootSecretPath(secret), secret
}

func (d *diagBMC) leaveOverride(t *testing.T, uri string) {
	t.Helper()
	raw, err := json.Marshal(uri)
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.set("Disabled", "UefiHttp", raw)
}

func leftoverJournaled(t *testing.T, store *site.Store, name string) (leftoverPayload, site.StepState) {
	t.Helper()
	journal, err := store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range journal {
		if entry.Step == name {
			var payload leftoverPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			return payload, entry.State
		}
	}
	return leftoverPayload{}, ""
}

func TestHTTPSInstallClearsALeftoverOverrideOfFleets(t *testing.T) {
	for _, form := range []string{"short", "long"} {
		t.Run(form, func(t *testing.T) {
			r := newInstallRun(t)
			uri, secret := leftoverURI(t, "192.0.2.200")
			if form == "long" {
				secret = strings.Repeat("ab", 32)
				uri = "https://192.0.2.200:443" + httpsboot.BootSecretPath(secret)
			}
			r.bmc.leaveOverride(t, uri)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, "Fleet cleared an HTTP boot override and URI an earlier Fleet run had left") {
				t.Fatalf("%+v", result)
			}
			payload, state := leftoverJournaled(t, r.runner.Store, stepInstallRecord+clearLeftoverSuffix)
			if state != site.StepDone || payload.URI == "" || strings.Contains(payload.URI, secret) || !strings.HasPrefix(payload.URI, "https://192.0.2.200") || payload.Style == "" {
				t.Fatalf("the clearing journaled %+v, %s", payload, state)
			}
			patches, _ := r.bootRequests()
			var first map[string]any
			if len(patches) == 0 || json.Unmarshal(mustJSON(t, patches[0]), &first) != nil || first["BootSourceOverrideEnabled"] != "Disabled" || first["BootSourceOverrideTarget"] != "None" || first["BootSourceOverrideMode"] != "UEFI" {
				t.Fatalf("the first PATCH was %v", patches)
			}
			if _, ok := first["BootOrder"]; ok {
				t.Fatalf("the clearing sent a boot order: %v", first)
			}
		})
	}
}

func TestHTTPSInstallClearsAConsumedOverrideTheBMCReset(t *testing.T) {
	for _, target := range []string{"None", "", "Cd", "Pxe", "Hdd"} {
		t.Run("target "+target, func(t *testing.T) {
			r := newInstallRun(t)
			uri, _ := leftoverURI(t, "192.0.2.200")
			r.bmc.leaveOverride(t, uri)
			r.bmc.target = target
			result, _ := r.run(t)
			if _, state := leftoverJournaled(t, r.runner.Store, stepInstallRecord+clearLeftoverSuffix); result.Phase != ops.PhaseSucceeded || state != site.StepDone || !r.restored() {
				t.Fatalf("%+v, clearing %s", result, state)
			}
		})
	}
}

func TestHTTPSInstallRestoresAnOverrideTheBMCResetAfterTheBoot(t *testing.T) {
	for _, target := range []string{"None", "Cd", "Pxe", "Hdd"} {
		t.Run(target, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.consumedTarget = target
			result, _ := r.run(t)
			if patches, _ := r.bootRequests(); result.Phase != ops.PhaseSucceeded || len(patches) != 2 || !r.restored() {
				t.Fatalf("%+v after patches %v", result, patches)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestHTTPSInstallStillRefusesAnotherBootOverride(t *testing.T) {
	foreign, _ := leftoverURI(t, "198.51.100.7")
	own, secret := leftoverURI(t, "192.0.2.200")
	ownPath := httpsboot.BootSecretPath(secret)
	for name, leave := range map[string]func(*installRun){
		"another endpoint":         func(r *installRun) { r.bmc.leaveOverride(t, foreign) },
		"another path":             func(r *installRun) { r.bmc.leaveOverride(t, "https://192.0.2.200/boot/v1/other.efi") },
		"a consumed setup boot":    func(r *installRun) { r.bmc.leaveOverride(t, own); r.bmc.target = "BiosSetup" },
		"a consumed USB boot":      func(r *installRun) { r.bmc.leaveOverride(t, own); r.bmc.target = "Usb" },
		"a person's network boot":  func(r *installRun) { r.bmc.leaveOverride(t, own); r.bmc.enabled, r.bmc.target = "Once", "Pxe" },
		"a person's disk boot":     func(r *installRun) { r.bmc.leaveOverride(t, own); r.bmc.enabled, r.bmc.target = "Once", "Hdd" },
		"armed with no target":     func(r *installRun) { r.bmc.leaveOverride(t, own); r.bmc.enabled, r.bmc.target = "Once", "None" },
		"another endpoint, reset":  func(r *installRun) { r.bmc.leaveOverride(t, foreign); r.bmc.target = "Pxe" },
		"the public loader, reset": func(r *installRun) { r.bmc.leaveOverride(t, installBootURL.URL); r.bmc.target = "None" },
		"a target with no URI":     func(r *installRun) { r.bmc.set("Disabled", "UefiHttp", nil) },
		"armed for another boot":   func(r *installRun) { r.bmc.leaveOverride(t, foreign); r.bmc.enabled = "Once" },
		"continuous":               func(r *installRun) { r.bmc.leaveOverride(t, own); r.bmc.enabled = "Continuous" },
		"legacy mode":              func(r *installRun) { r.bmc.leaveOverride(t, own); r.bmc.mode = "Legacy" },
		"another port":             func(r *installRun) { r.bmc.leaveOverride(t, "https://192.0.2.200:8443"+ownPath) },
		"a trailing dot":           func(r *installRun) { r.bmc.leaveOverride(t, "https://192.0.2.200."+ownPath) },
		"userinfo":                 func(r *installRun) { r.bmc.leaveOverride(t, "https://user@192.0.2.200"+ownPath) },
		"a percent-encoded path": func(r *installRun) {
			r.bmc.leaveOverride(t, "https://192.0.2.200"+strings.Replace(ownPath, "/b/", "/%62/", 1))
		},
		"a window file": func(r *installRun) {
			r.bmc.leaveOverride(t, "https://192.0.2.200/boot/v1/w/"+strings.Repeat("ab", 32)+"/loader.efi")
		},
		"trailing text": func(r *installRun) { r.bmc.leaveOverride(t, own+"x") },
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			leave(r)
			result, _ := r.run(t)
			patches, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || (result.Reason != ReasonUnsupportedTarget && name != "legacy mode") || len(patches) != 0 || len(resets) != 0 || strings.Contains(result.Message, "Fleet cleared") ||
				(name != "legacy mode" && result.Message != pendingOverride) {
				t.Fatalf("%+v after patches %v and resets %v", result, patches, resets)
			}
		})
	}
}

func TestHTTPSInstallStopsWhenItsLeftoverCannotBeCleared(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.lab.power = "On"
	uri, _ := leftoverURI(t, "192.0.2.200")
	r.bmc.leaveOverride(t, uri)
	r.bmc.rejectRestore = true
	result, _ := r.run(t)
	patches, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "could not be cleared; nothing else was sent to the server") || len(patches) != 2 || len(resets) != 0 || r.bmc.power() != "On" {
		t.Fatalf("%+v after patches %v and resets %v", result, patches, resets)
	}
	for _, patch := range patches {
		if string(patch["BootSourceOverrideEnabled"]) != `"Disabled"` || string(patch["BootSourceOverrideTarget"]) != `"None"` {
			t.Fatalf("a PATCH that is not a clear: %v", patch)
		}
	}
	if len(r.endpoint.requests) != 0 || len(r.enrollments()) != 0 {
		t.Fatalf("the install went on: %d opens, %d enrollments", len(r.endpoint.requests), len(r.enrollments()))
	}
}

func TestAWipeAndABurnInClearALeftoverOverrideOfFleets(t *testing.T) {
	t.Run("wipe", func(t *testing.T) {
		r := newWipeTest(t)
		uri, _ := leftoverURI(t, "192.0.2.200")
		r.bmc.leaveOverride(t, uri)
		result, _ := r.run(t)
		if _, state := leftoverJournaled(t, r.runner.Store, stepWipeRecord+clearLeftoverSuffix); result.Phase != ops.PhaseSucceeded || state != site.StepDone || !strings.Contains(result.Message, "before the disk wipe began") {
			t.Fatalf("%+v, clearing %s", result, state)
		}
	})
	t.Run("burn-in", func(t *testing.T) {
		r := newBurnInTest(t)
		uri, _ := leftoverURI(t, "192.0.2.200")
		r.bmc.leaveOverride(t, uri)
		result, evidence := r.run(t)
		if _, state := leftoverJournaled(t, r.runner.Store, stepBurnInRecord+clearLeftoverSuffix); result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || state != site.StepDone || !strings.Contains(result.Message, "before the burn-in began") {
			t.Fatalf("%+v, clearing %s", result, state)
		}
		if !slices.ContainsFunc(evidence.Steps, func(step ops.StepEvidence) bool { return step.Name == custody.HTTPSBurnInRestore }) {
			t.Fatalf("steps %+v", evidence.Steps)
		}
	})
}

func TestHTTPSInstallClearsAOneTimeBootFleetLeftArmed(t *testing.T) {
	r := newInstallRun(t)
	uri, _ := leftoverURI(t, "192.0.2.200")
	r.bmc.leaveOverride(t, uri)
	r.bmc.enabled = "Once"
	result, _ := r.run(t)
	if _, state := leftoverJournaled(t, r.runner.Store, stepInstallRecord+clearLeftoverSuffix); result.Phase != ops.PhaseSucceeded || state != site.StepDone {
		t.Fatalf("%+v, clearing %s", result, state)
	}
}

func TestALeftoverThatChangesBeforeItsClearIsNotCleared(t *testing.T) {
	r := newInstallRun(t)
	uri, _ := leftoverURI(t, "192.0.2.200")
	r.bmc.leaveOverride(t, uri)
	foreign, _ := leftoverURI(t, "198.51.100.7")
	edit := editSystem(r.bmc.diagBMC)
	var changed atomic.Bool
	var cleared error
	r.runner.Kinds["DeviceInstallation"] = workProbe{r.worker, func(ctx context.Context, work *site.Work) {
		read := func() {
			if _, intended, _ := journalEntry(work, stepInstallRecord+clearLeftoverSuffix); intended && changed.CompareAndSwap(false, true) {
				r.bmc.leaveOverride(t, foreign)
			}
		}
		edit.read.Store(&read)
		cleared = r.worker.clearLeftover(ctx, work, stepInstallRecord+clearLeftoverSuffix)
	}}
	if _, err := r.runner.Run(t.Context(), r.work); err != nil {
		t.Fatal(err)
	}
	patches, resets := r.bootRequests()
	if !changed.Load() || !errors.Is(cleared, redfish.ErrBootChanged) || len(patches) != 0 || len(resets) != 0 {
		t.Fatalf("the clear ended with %v after patches %v and resets %v", cleared, patches, resets)
	}
}

func TestAFailureAfterTheClearSaysItCleared(t *testing.T) {
	on := true
	const said = "Fleet cleared an HTTP boot override and URI an earlier Fleet run had left on the server"
	t.Run("install", func(t *testing.T) {
		r := newInstallRun(t)
		uri, _ := leftoverURI(t, "192.0.2.200")
		r.bmc.leaveOverride(t, uri)
		r.bmc.secureBoot = &on
		if result, _ := r.run(t); result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "Secure Boot is on") || !strings.Contains(result.Message, "before the install began, "+said) {
			t.Fatalf("%+v", result)
		}
	})
	t.Run("wipe", func(t *testing.T) {
		r := newWipeTest(t)
		uri, _ := leftoverURI(t, "192.0.2.200")
		r.bmc.leaveOverride(t, uri)
		r.bmc.secureBoot = &on
		if result, _ := r.run(t); result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "before the disk wipe began, "+said) {
			t.Fatalf("%+v", result)
		}
	})
	t.Run("burn-in", func(t *testing.T) {
		r := newBurnInTest(t)
		uri, _ := leftoverURI(t, "192.0.2.200")
		r.bmc.leaveOverride(t, uri)
		r.bmc.secureBoot = &on
		if result, _ := r.run(t); result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "before the burn-in began, "+said) {
			t.Fatalf("%+v", result)
		}
	})
}
