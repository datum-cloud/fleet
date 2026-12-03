package redfishwork

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// foreign is another actor's pending boot: a one-time PXE override.
func (d *diagBMC) foreignPending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.enabled == "Once" && d.target == "Pxe" && string(d.uri) == `""`
}

// The reviewer's B2 reproduction: another actor sets a one-time PXE boot
// after the settings were read for the record and before the arm.
func TestHTTPSBootArmRefusesSettingsChangedAfterRecord(t *testing.T) {
	r := newDiagRun(t)
	r.worker.Now = fastClock()
	r.bmc.firmware = r.deliver(mac, true)
	inner := r.bmc.lab.server.Config.Handler
	flipped := false
	r.bmc.lab.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(strings.TrimSuffix(req.URL.Path, "/"), "/Boot/Certificates") && !flipped {
			flipped = true
			r.bmc.mu.Lock()
			r.bmc.set("Once", "Pxe", nil)
			r.bmc.mu.Unlock()
		}
		inner.ServeHTTP(w, req)
	})
	result, _ := r.run(t)
	patches, resets := r.bmc.counts()
	if result.Phase != ops.PhaseFailed || patches != 0 || len(resets) != 0 || !r.bmc.foreignPending() {
		t.Fatalf("%s %s after %d patches, resets %v", result.Phase, result.Message, patches, resets)
	}
	if again, _ := r.run(t); again.Phase != result.Phase {
		t.Fatal("rerun changed the result")
	}
	if patches, resets := r.bmc.counts(); patches != 0 || len(resets) != 0 {
		t.Fatal("rerun sent an effect")
	}
}

// Another actor writes between the arm's guarded read and its PATCH: the
// ETag refuses the PATCH and the foreign boot stays pending.
func TestHTTPSBootArmLosesETagRace(t *testing.T) {
	r := newDiagRun(t)
	r.worker.Now = fastClock()
	r.bmc.beforePatch = func(d *diagBMC, enabled string) {
		if enabled == "Once" {
			d.set("Once", "Pxe", nil)
		}
	}
	result, _ := r.run(t)
	patches, resets := r.bmc.counts()
	if result.Phase != ops.PhaseFailed || patches != 1 || len(resets) != 0 || !r.bmc.foreignPending() {
		t.Fatalf("%s %s after %d patches, resets %v", result.Phase, result.Message, patches, resets)
	}
}

// Another actor writes after the boot and before the restore, either before
// the restore's guarded read or between that read and its PATCH. Nothing is
// written over it, the outcome is unknown, and Restored is never claimed.
func TestHTTPSBootRestoreLeavesForeignSettings(t *testing.T) {
	for _, scenario := range []string{"before-read", "etag-race"} {
		t.Run(scenario, func(t *testing.T) {
			r := newDiagRun(t)
			r.worker.Now = fastClock()
			switch scenario {
			case "before-read":
				r.bmc.firmware = func(d *diagBMC) {
					d.mu.Lock()
					d.set("Once", "Pxe", json.RawMessage(`""`))
					d.mu.Unlock()
					r.deliver(mac, true)(d)
				}
			case "etag-race":
				r.bmc.firmware = r.deliver(mac, true)
				r.bmc.beforePatch = func(d *diagBMC, enabled string) {
					if enabled == "Disabled" {
						d.set("Once", "Pxe", json.RawMessage(`""`))
					}
				}
			}
			result, evidence := r.run(t)
			patches, resets := r.bmc.counts()
			wantPatches := map[string]int{"before-read": 1, "etag-race": 2}[scenario]
			if result.Phase != ops.PhaseOutcomeUnknown || evidence.BurnIn != nil || patches != wantPatches || !slices.Equal(resets, []string{"GracefulShutdown", "On"}) || !r.bmc.foreignPending() {
				t.Fatalf("%s %s after %d patches, resets %v", result.Phase, result.Message, patches, resets)
			}
			if want := "the boot settings restore is unverified: someone else changed the boot settings after the arm; they were left in place and not restored"; result.Message != want {
				t.Fatalf("status message %q, want %q", result.Message, want)
			}
			if again, _ := r.run(t); again.Phase != result.Phase {
				t.Fatal("rerun changed the result")
			}
			if p, rs := r.bmc.counts(); p != patches || len(rs) != len(resets) || !r.bmc.foreignPending() {
				t.Fatal("rerun sent another effect")
			}
		})
	}
}

// Firmware writes the consumed override back late. The restore waits for it
// instead of racing it, and is sent only once the override reads consumed.
func TestHTTPSBootRestoreWaitsForConsumedOverride(t *testing.T) {
	r := newDiagRun(t)
	r.bmc.lateConsume = true
	r.bmc.firmware = func(d *diagBMC) {
		r.deliver(mac, true)(d)
		go func() {
			time.Sleep(150 * time.Millisecond)
			d.mu.Lock()
			d.set("Disabled", d.target, nil)
			d.mu.Unlock()
		}()
	}
	var enabledAtRestore string
	r.bmc.beforePatch = func(d *diagBMC, enabled string) {
		if enabled == "Disabled" {
			enabledAtRestore = d.enabled
		}
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BurnIn.Result != ops.BurnInPassed || !evidence.BurnIn.HTTPSBoot.OverrideConsumed || enabledAtRestore != "Disabled" {
		t.Fatalf("%+v %+v, override %q when the restore was sent", result, evidence, enabledAtRestore)
	}
}

// A write after the restore, inside the settle window, is caught by the
// settle re-reads and reported unknown rather than restored.
func TestHTTPSBootSettleCatchesLateWriteBack(t *testing.T) {
	r := newDiagRun(t)
	r.worker.HTTPSBoot.Settle = 400 * time.Millisecond
	r.bmc.firmware = r.deliver(mac, true)
	r.bmc.afterPatch = func(d *diagBMC, enabled string) {
		if enabled == "Disabled" {
			go func() {
				time.Sleep(100 * time.Millisecond)
				d.mu.Lock()
				d.bootNext = "Boot0002"
				d.mu.Unlock()
			}()
		}
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseOutcomeUnknown || evidence.BurnIn != nil || !strings.HasPrefix(result.Message, "the boot settings restore is unverified: the boot settings after the restore differ") {
		t.Fatalf("%+v %+v", result, evidence)
	}
	if patches, resets := r.bmc.counts(); patches != 2 || len(resets) != 2 {
		t.Fatalf("%d patches, resets %v", patches, resets)
	}
}

// A run that settles records the settle reads, power and Secure Boot, and
// never claims the operating system came back.
func TestHTTPSBootEvidenceRecordsSettle(t *testing.T) {
	r := newDiagRun(t)
	r.bmc.firmware = r.deliver(mac, true)
	result, evidence := r.run(t)
	boot := evidence.BurnIn.HTTPSBoot
	if result.Phase != ops.PhaseSucceeded || boot.SettledReads < 2 || boot.PowerAfter != "On" || boot.SecureBoot != "Disabled" || boot.SecureBootAfter != "Disabled" {
		t.Fatalf("%+v", boot)
	}
	if !strings.Contains(strings.Join(evidence.Mismatches, " "), "diagnostic only") {
		t.Fatalf("%v", evidence.Mismatches)
	}
}

// failFirstPatch answers the first Boot PATCH for the given override state
// 500, after applying it or not, as a BMC whose response was lost would.
func failFirstPatch(r *diagRun, enabled string, apply bool) {
	inner := r.bmc.lab.server.Config.Handler
	failed := false
	r.bmc.lab.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPatch && !failed {
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			if strings.Contains(string(body), `"BootSourceOverrideEnabled":"`+enabled+`"`) {
				failed = true
				if apply {
					inner.ServeHTTP(httptest.NewRecorder(), req)
				} else {
					r.bmc.mu.Lock()
					r.bmc.patches = append(r.bmc.patches, nil)
					r.bmc.mu.Unlock()
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		inner.ServeHTTP(w, req)
	})
}

// An unknown outcome names the step it stopped in and why, and never quotes
// the BMC's response or address.
func TestHTTPSBootUnknownOutcomeNamesItsCause(t *testing.T) {
	for _, scenario := range []struct {
		name, enabled string
		apply         bool
		phase         ops.Phase
		message       string
		resets        int
	}{
		{"arm-lost-not-applied", "Once", false, ops.PhaseOutcomeUnknown, "the HTTP boot arm was sent and its outcome is unknown", 0},
		{"arm-lost-applied", "Once", true, ops.PhaseOutcomeUnknown, "the HTTP boot arm was sent and its outcome is unknown", 0},
		{"restore-lost", "Disabled", false, ops.PhaseOutcomeUnknown, "the boot settings restore is unverified: the restore was sent and its outcome is unknown", 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			r := newDiagRun(t)
			r.worker.Now = fastClock()
			r.bmc.firmware = r.deliver(mac, true)
			failFirstPatch(r, scenario.enabled, scenario.apply)
			result, _ := r.run(t)
			_, resets := r.bmc.counts()
			if result.Phase != scenario.phase || result.Reason != custody.ReasonStepUnknown || result.Message != scenario.message || len(resets) != scenario.resets {
				t.Fatalf("%s %s %q, resets %v", result.Phase, result.Reason, result.Message, resets)
			}
			host := strings.TrimPrefix(r.bmc.lab.server.URL, "https://")
			if strings.Contains(result.Message, host) || strings.Contains(result.Message, "500") {
				t.Fatalf("the status quotes the BMC: %q", result.Message)
			}
		})
	}
}
