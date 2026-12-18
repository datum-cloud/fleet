package redfishwork

import (
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

func (r *installRun) unrenderedAfterArm() (heal func()) {
	var down atomic.Bool
	r.bmc.manufacturer, r.bmc.acceptNull, r.bmc.uri = "Example", true, json.RawMessage(`null`)
	r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
		if enabled == "Once" {
			down.Store(true)
		}
	}
	r.bmc.unrendered = func() bool { return down.Load() && !r.bmc.restoring() }
	return func() { down.Store(false) }
}

func (r *installRun) entry(t *testing.T, step string) (site.Entry, bool) {
	t.Helper()
	entries, err := r.runner.Store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Step == step {
			return entry, true
		}
	}
	return site.Entry{}, false
}

func (r *installRun) done(step string) bool {
	entries, _ := r.runner.Store.Journal(device)
	return slices.ContainsFunc(entries, func(e site.Entry) bool { return e.Step == step && e.State == site.StepDone })
}

func TestHTTPSInstallUnverifiedArmProvenByDelivery(t *testing.T) {
	r := newInstallRun(t)
	heal := r.unrenderedAfterArm()
	r.worker.Now = stepClock(time.Second)
	r.bmc.installer = func(l *installLab) {
		for !r.done(stepInstallPowerOn) {
			time.Sleep(time.Millisecond)
		}
		installs(l)
		heal()
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil {
		t.Fatalf("%+v", result)
	}
	if entry, ok := r.entry(t, stepInstallArm+armAcknowledged); !ok || entry.State != site.StepDone {
		t.Fatalf("the acknowledged arm is not journaled: %v", r.journal(t))
	}
	if entry, ok := r.entry(t, stepInstallArm); !ok || entry.State != site.StepDone {
		t.Fatalf("the delivery did not prove the arm: %+v", entry)
	}
	patches, resets := r.bootRequests()
	if len(patches) != 2 || !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("%d patches, resets %v", len(patches), resets)
	}
	if string(patches[1]["HttpBootUri"]) != "null" || !r.restored() {
		t.Fatalf("the restore %v left the override", patches[1])
	}
	if again, _ := r.run(t); again.Phase != result.Phase {
		t.Fatal("a rerun changed the result")
	}
	if patches, resets := r.bootRequests(); len(patches) != 2 || len(resets) != 2 {
		t.Fatal("a rerun sent another effect")
	}
}

func TestHTTPSInstallUnverifiedArmWithoutDeliveryFails(t *testing.T) {
	r := newInstallRun(t)
	r.unrenderedAfterArm()
	r.worker.Now = fastClock()
	r.bmc.installer = nil
	result, _ := r.run(t)
	const want = "the fetch window ended before an installer reported: no request for the loader reached the boot endpoint, and the BMC accepted the HTTP boot arm but could not show its boot settings after it, so the arm may never have taken effect"
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.HasPrefix(result.Message, want) {
		t.Fatalf("%+v", result)
	}
	if strings.Contains(result.Message, "may still be armed") {
		t.Fatalf("the undo did not clear the override: %s", result.Message)
	}
	if entry, ok := r.entry(t, stepInstallArm); !ok || entry.State != site.StepIntended {
		t.Fatalf("an arm nothing proved is journaled %+v", entry)
	}
	patches, resets := r.bootRequests()
	if len(patches) != 2 || resets[0] != "On" {
		t.Fatalf("%d patches, resets %v", len(patches), resets)
	}
	if clear := patches[1]; string(clear["BootSourceOverrideEnabled"]) != `"Disabled"` || string(clear["HttpBootUri"]) != "null" || !r.restored() {
		t.Fatalf("the clear %v did not clear the HTTP boot URI", clear)
	}
	if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
		t.Fatal("a failed install left its window open")
	}
}

func TestHTTPSInstallArmFailuresStayUnchanged(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*installRun)
		refused bool
		message string
	}{
		"rejected": {change: func(r *installRun) { r.bmc.rejectArm = true }, refused: true, message: "the BMC rejected the HTTP boot override; nothing was applied"},
		"patch-dropped": {change: func(r *installRun) { r.unrenderedAfterArm(); r.bmc.armFault = "drop" },
			message: "the HTTP boot arm was sent and its outcome is unknown"},
		"patch-500": {change: func(r *installRun) { r.unrenderedAfterArm(); r.bmc.armFault = "500" },
			message: "the HTTP boot arm was sent and its outcome is unknown"},
		"patch-500-readable": {change: func(r *installRun) { r.bmc.armFault = "500" },
			message: "the HTTP boot arm was sent and its outcome is unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			test.change(r)
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || len(resets) != 0 || !strings.HasPrefix(result.Message, test.message) {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if refused := result.Reason != custody.ReasonStepFailed; refused != test.refused {
				t.Fatalf("reason %s", result.Reason)
			}
			if _, ok := r.entry(t, stepInstallArm+armAcknowledged); ok {
				t.Fatalf("an arm the BMC did not acknowledge is journaled acknowledged: %v", r.journal(t))
			}
		})
	}
}

func TestHTTPSBurnInUnverifiedArmProvenByDelivery(t *testing.T) {
	r := newBurnInTest(t)
	var down atomic.Bool
	r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
		if enabled == "Once" {
			down.Store(true)
		}
	}
	r.bmc.unrendered = down.Load
	r.worker.Boot.Now = stepClock(time.Second)
	image := r.image(passedReport(), nil)
	r.bmc.installer = func(l *installLab) {
		for _, done := journaledAt(r, burnInFlow.powerOn); !done; _, done = journaledAt(r, burnInFlow.powerOn) {
			time.Sleep(time.Millisecond)
		}
		down.Store(false)
		image(l)
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
		t.Fatalf("%+v", result)
	}
	if _, done := journaledAt(r, burnInFlow.arm+armAcknowledged); !done {
		t.Fatal("the acknowledged arm is not journaled")
	}
	if !r.restored() || !slices.Equal(r.resets(), []string{"On"}) {
		t.Fatalf("restored %v, resets %v", r.restored(), r.resets())
	}
}
