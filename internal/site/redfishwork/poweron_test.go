package redfishwork

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
)

func (d *diagBMC) answerPowerOns(statuses ...int) {
	next := 0
	set := func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.resetStatus == nil {
			d.resetStatus = map[string]int{}
		}
		if next < len(statuses) && statuses[next] != 0 {
			d.resetStatus["On"] = statuses[next]
		}
		next++
	}
	set()
	d.onReset = func(kind string) {
		if kind == "On" {
			set()
		}
	}
}

func busyFor(n int) []int { return slices.Repeat([]int{http.StatusServiceUnavailable}, n) }

func TestHTTPSInstallSendsABusyPowerOnAgain(t *testing.T) {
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
	r.bmc.answerPowerOns(http.StatusServiceUnavailable, http.StatusServiceUnavailable)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On", "On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
}

func TestHTTPSInstallSendsABusyDiskPowerOnAgain(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.answerPowerOns(0, http.StatusServiceUnavailable)
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
}

func TestHTTPSInstallStopsSendingAPowerOnTheBMCKeepsRefusing(t *testing.T) {
	r := newInstallRun(t)
	r.unrenderedAfterArm()
	r.worker.Now = fastClock()
	r.bmc.answerPowerOns(busyFor(1000)...)
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.HasPrefix(result.Message, "the power on was sent and was not observed: the BMC kept answering it with HTTP 503") {
		t.Fatalf("%+v", result)
	}
	_, resets := r.bootRequests()
	if len(resets) < 2 || len(resets) > int(powerOnBusy/(5*time.Second))+1 || slices.ContainsFunc(resets, func(kind string) bool { return kind != "On" }) {
		t.Fatalf("resets %v", resets)
	}
	if r.done(stepInstallPowerOn) {
		t.Fatal("a power on the BMC never accepted is journaled done")
	}
	if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
		t.Fatal("a failed install left its window open")
	}
}

func TestHTTPSInstallDoesNotRepeatAPowerOnThatTookEffect(t *testing.T) {
	for name, unrendered := range map[string]bool{"disk power on shown by the power state": false, "shown by the loader served": true} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = stepClock(time.Second)
			heal, statuses := func() {}, []int{0, http.StatusServiceUnavailable}
			if unrendered {
				heal, statuses = r.unrenderedAfterArm(), []int{http.StatusServiceUnavailable}
			}
			r.bmc.installer = func(l *installLab) {
				for !r.done(stepInstallPowerOn) {
					time.Sleep(time.Millisecond)
				}
				installs(l)
				heal()
			}
			r.bmc.resetApplied = map[string]bool{"On": true}
			r.bmc.answerPowerOns(statuses...)
			if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On"}) {
				t.Fatalf("resets %v", resets)
			}
		})
	}
}

func TestHTTPSInstallChecksAgainBeforeSendingAPowerOnAgain(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*testing.T, *installRun)
		message string
	}{
		"window closed": {func(_ *testing.T, r *installRun) {
			r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.Closed = true })
		}, "the install window closed before install-power-on"},
		"window taken": {func(_ *testing.T, r *installRun) {
			r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.Operation = "another" })
		}, "window belongs to another operation"},
		"newer operation": {func(t *testing.T, r *installRun) {
			if err := r.runner.Store.Raise(device, r.work.Fence+1); err != nil {
				t.Error(err)
			}
		}, "a newer operation"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.runner.Poll = time.Hour
			r.bmc.answerPowerOns(busyFor(1000)...)
			busy := r.bmc.onReset
			var once atomic.Bool
			r.bmc.onReset = func(kind string) {
				busy(kind)
				if once.CompareAndSwap(false, true) {
					test.change(t, r)
				}
			}
			result, _ := r.runWith(t.Context())
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) {
				t.Fatalf("resets %v", resets)
			}
			if result.Phase == ops.PhaseSucceeded || !strings.Contains(result.Message, test.message) {
				t.Fatalf("%+v", result)
			}
		})
	}
}

func TestHTTPSInstallSendsAnotherRefusedPowerOnOnce(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusConflict, http.StatusGatewayTimeout} {
		r := newInstallRun(t)
		r.bmc.answerPowerOns(status)
		result, _ := r.run(t)
		if _, resets := r.bootRequests(); result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"On"}) {
			t.Fatalf("HTTP %d: %s after resets %v", status, result.Phase, resets)
		}
	}
}

func TestFirmwarePowerOnAnsweredBusy(t *testing.T) {
	t.Run("sent again", func(t *testing.T) {
		r, _ := newFirmwareRun(t)
		r.bmc.answerPowerOns(http.StatusServiceUnavailable)
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
		if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On", "ForceOff", "On", "On"}) {
			t.Fatalf("resets %v", resets)
		}
	})
	t.Run("not sent again over an armed override", func(t *testing.T) {
		r, _ := newFirmwareRun(t)
		r.bmc.answerPowerOns(busyFor(1000)...)
		busy := r.bmc.onReset
		r.bmc.onReset = func(kind string) {
			busy(kind)
			r.bmc.diagBMC.mu.Lock()
			r.bmc.set("Once", "BiosSetup", nil)
			r.bmc.diagBMC.mu.Unlock()
		}
		result, _ := r.run(t)
		if _, resets := r.bootRequests(); result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"On"}) {
			t.Fatalf("%+v after resets %v", result, resets)
		}
		if !strings.Contains(result.Message, "it was not sent again: the boot settings changed or a boot override was armed") {
			t.Fatalf("message %q", result.Message)
		}
	})
}

func TestHTTPSBootDiagnosticPowerOnAnsweredBusy(t *testing.T) {
	t.Run("sent again", func(t *testing.T) {
		r := newDiagRun(t)
		r.bmc.firmware = r.deliver(mac, true)
		r.bmc.answerPowerOns(http.StatusServiceUnavailable)
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
		if _, resets := r.bmc.counts(); !slices.Equal(resets, []string{"GracefulShutdown", "On", "On"}) {
			t.Fatalf("resets %v", resets)
		}
	})
	t.Run("not sent again without its override", func(t *testing.T) {
		r := newDiagRun(t)
		r.bmc.answerPowerOns(busyFor(1000)...)
		busy := r.bmc.onReset
		r.bmc.onReset = func(kind string) {
			busy(kind)
			if kind == "On" {
				r.bmc.mu.Lock()
				r.bmc.set("Disabled", "None", nil)
				r.bmc.mu.Unlock()
			}
		}
		result, _ := r.run(t)
		if _, resets := r.bmc.counts(); result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"GracefulShutdown", "On"}) {
			t.Fatalf("%+v after resets %v", result, resets)
		}
	})
}
