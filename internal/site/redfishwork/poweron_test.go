package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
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

type systemEdit struct {
	next http.Handler
	edit atomic.Pointer[func(doc map[string]any)]
	read atomic.Pointer[func()]
}

func (e *systemEdit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	edit, read := e.edit.Load(), e.read.Load()
	if r.Method != http.MethodGet || strings.TrimSuffix(r.URL.Path, "/") != systemPath || (edit == nil && read == nil) {
		e.next.ServeHTTP(w, r)
		return
	}
	if read != nil {
		(*read)()
	}
	if edit == nil {
		e.next.ServeHTTP(w, r)
		return
	}
	recorder := httptest.NewRecorder()
	e.next.ServeHTTP(recorder, r)
	var doc map[string]any
	json.Unmarshal(recorder.Body.Bytes(), &doc)
	(*edit)(doc)
	json.NewEncoder(w).Encode(doc)
}

func editSystem(d *diagBMC) *systemEdit {
	e := &systemEdit{next: d.lab.server.Config.Handler}
	d.lab.server.Config.Handler = e
	return e
}

func (d *diagBMC) afterFirst(kind string, change func()) {
	before := d.onReset
	var once atomic.Bool
	d.onReset = func(sent string) {
		if before != nil {
			before(sent)
		}
		if sent == kind && once.CompareAndSwap(false, true) {
			change()
		}
	}
}

func TestHTTPSInstallDoesNotPowerOnSomeoneElsesOverride(t *testing.T) {
	for name, test := range map[string]struct {
		statuses             []int
		enabled, target, uri string
		message              string
		resets               []string
	}{
		"another target":           {[]int{503}, "Once", "Pxe", `""`, "the BMC no longer shows this install's boot override", []string{"On"}},
		"another URL":              {[]int{503}, "Once", "UefiHttp", `"https://192.0.2.99/other.efi"`, "the BMC no longer shows this install's boot override", []string{"On"}},
		"consumed, URL kept":       {[]int{503}, "Disabled", "UefiHttp", "", "the server was not shown to start or to be ready for another", []string{"On"}},
		"dropped override":         {[]int{503}, "Disabled", "None", `""`, "the BMC no longer shows this install's boot override", []string{"On"}},
		"before the disk power on": {[]int{0, 503}, "Once", "Pxe", `""`, "a boot override was armed", []string{"On", "On"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = stepClock(time.Second)
			r.bmc.answerPowerOns(test.statuses...)
			busy, sent := r.bmc.onReset, 0
			r.bmc.onReset = func(kind string) {
				busy(kind)
				if sent++; sent == len(test.statuses) {
					r.bmc.diagBMC.mu.Lock()
					var uri json.RawMessage
					if test.uri != "" {
						uri = json.RawMessage(test.uri)
					}
					r.bmc.set(test.enabled, test.target, uri)
					r.bmc.diagBMC.mu.Unlock()
				}
			}
			result, _ := r.run(t)
			if _, resets := r.bootRequests(); result.Phase != ops.PhaseFailed || !slices.Equal(resets, test.resets) {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if !strings.Contains(result.Message, "it was not sent again: "+test.message) {
				t.Fatalf("message %q", result.Message)
			}
			if sent := len(test.statuses); sent == 1 && r.done(stepInstallPowerOn) {
				t.Fatal("a power on the BMC refused is journaled done")
			}
		})
	}
}

func TestHTTPSInstallTakesNoDroppedOverrideForABootAfterABusyAnswer(t *testing.T) {
	r := newInstallRun(t)
	heal := r.unrenderedAfterArm()
	r.worker.Now = stepClock(time.Second)
	r.bmc.installer = nil
	r.bmc.answerPowerOns(503)
	busy, sent, off := r.bmc.onReset, 0, "Off"
	r.bmc.onReset = func(kind string) {
		busy(kind)
		if sent++; sent == 2 {
			r.bmc.diagBMC.mu.Lock()
			r.bmc.set("Disabled", "None", nil)
			r.bmc.powerState = &off
			r.bmc.diagBMC.mu.Unlock()
			r.bmc.powerOff()
			heal()
		}
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || r.done(stepInstallPowerOn) || !strings.Contains(result.Message, "the power on was sent and was not observed") {
		t.Fatalf("journaled done %v: %+v", r.done(stepInstallPowerOn), result)
	}
}

func TestHTTPSInstallTakesADeliveryForABootAfterABusyAnswer(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Now = stepClock(time.Second)
	r.bmc.answerPowerOns(503)
	edit := editSystem(r.bmc.diagBMC)
	off := func(doc map[string]any) {
		if !r.done(stepInstallPowerOn) {
			doc["PowerState"] = "Off"
		}
	}
	r.bmc.afterFirst("On", func() { edit.edit.Store(&off) })
	r.bmc.installer = func(l *installLab) {
		for !r.done(stepInstallPowerOn) {
			time.Sleep(time.Millisecond)
		}
		installs(l)
	}
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
}

func TestHTTPSInstallResumedAfterABusyAnswerTakesNoDroppedOverrideForABoot(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.installer = nil
	r.bmc.answerPowerOns(busyFor(1000)...)
	ctx, cancel := context.WithCancel(t.Context())
	r.bmc.read503(r, cancel)
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.bmc.diagBMC.mu.Lock()
	r.bmc.set("Disabled", "None", nil)
	r.bmc.diagBMC.mu.Unlock()
	r.worker.Now = stepClock(time.Second)
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || r.done(stepInstallPowerOn) || !strings.Contains(result.Message, "the power on was sent and was not observed") {
		t.Fatalf("journaled done %v: %+v", r.done(stepInstallPowerOn), result)
	}
}

func (l *installLab) read503(r *installRun, stop func()) {
	edit := editSystem(l.diagBMC)
	read := func() {
		if r.done(stepInstallPowerOn + answeredBusy) {
			stop()
		}
	}
	edit.read.Store(&read)
}

func TestPowerOnChecksTheFenceRightBeforeItIsSentAgain(t *testing.T) {
	r := newInstallRun(t)
	r.runner.Poll = time.Hour
	r.bmc.answerPowerOns(busyFor(3)...)
	edit := editSystem(r.bmc.diagBMC)
	read := func() {
		if err := r.runner.Store.Raise(device, r.work.Fence+1); err != nil {
			t.Error(err)
		}
	}
	r.bmc.afterFirst("On", func() { edit.read.Store(&read) })
	result, _ := r.runWith(t.Context())
	if _, resets := r.bootRequests(); result.Phase == ops.PhaseSucceeded || !slices.Equal(resets, []string{"On"}) {
		t.Fatalf("%+v after resets %v", result, resets)
	}
}

func TestPowerOnIsNotSentAgainToAnotherSystem(t *testing.T) {
	other := func(doc map[string]any) { doc["UUID"] = "00000000-0000-4000-8000-00000000ffff" }
	t.Run("install", func(t *testing.T) {
		r := newInstallRun(t)
		r.bmc.answerPowerOns(busyFor(1000)...)
		r.worker.Now = stepClock(time.Second)
		edit := editSystem(r.bmc.diagBMC)
		r.bmc.afterFirst("On", func() { edit.edit.Store(&other) })
		result, _ := r.run(t)
		if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) || !strings.Contains(result.Message, "it was not sent again: the server could not be checked") {
			t.Fatalf("%+v after resets %v", result, resets)
		}
	})
	t.Run("firmware", func(t *testing.T) {
		r, _ := newFirmwareRun(t)
		r.bmc.answerPowerOns(busyFor(1000)...)
		r.worker.Now = stepClock(time.Second)
		edit := editSystem(r.bmc.diagBMC)
		r.bmc.afterFirst("On", func() { edit.edit.Store(&other) })
		result, _ := r.run(t)
		if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) || !strings.Contains(result.Message, "it was not sent again: the server could not be checked") {
			t.Fatalf("%+v after resets %v", result, resets)
		}
	})
	t.Run("diagnostic", func(t *testing.T) {
		r := newDiagRun(t)
		r.bmc.answerPowerOns(busyFor(1000)...)
		edit := editSystem(r.bmc)
		var once atomic.Bool
		first := func(doc map[string]any) {
			if once.CompareAndSwap(false, true) {
				other(doc)
			}
		}
		r.bmc.afterFirst("On", func() { edit.edit.Store(&first) })
		result, _ := r.run(t)
		if _, resets := r.bmc.counts(); !slices.Equal(resets, []string{"GracefulShutdown", "On"}) || result.Phase != ops.PhaseFailed {
			t.Fatalf("%+v after resets %v", result, resets)
		}
	})
}

func TestHTTPSInstallWaitsForAServerThatConsumedItsOverride(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Now = stepClock(time.Second)
	r.bmc.resetApplied = map[string]bool{"On": true}
	r.bmc.answerPowerOns(503)
	r.bmc.installer = nil
	var reads atomic.Int32
	edit := editSystem(r.bmc.diagBMC)
	lag := func(doc map[string]any) {
		if reads.Add(1) <= 4 {
			doc["PowerState"] = "Off"
		}
	}
	installer := make(chan struct{})
	r.bmc.afterFirst("On", func() {
		r.bmc.diagBMC.mu.Lock()
		r.bmc.set("Disabled", "UefiHttp", nil)
		r.bmc.diagBMC.mu.Unlock()
		edit.edit.Store(&lag)
		go func() {
			defer close(installer)
			for !r.done(stepInstallPowerOn) {
				if t.Context().Err() != nil {
					return
				}
				time.Sleep(time.Millisecond)
			}
			r.endpoint.fetchLoader(r.storedURI(), installSource)
			installs(r.bmc)
		}()
	})
	result, _ := r.run(t)
	if _, resets := r.bootRequests(); result.Phase != ops.PhaseSucceeded || !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	<-installer
}

func TestHTTPSInstallJournalsABusyAnswerBeforeItWaits(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Poll = time.Hour
	r.bmc.answerPowerOns(busyFor(1000)...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.bmc.afterFirst("On", func() { time.AfterFunc(300*time.Millisecond, cancel) })
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if !r.done(stepInstallPowerOn + answeredBusy) {
		t.Fatalf("the busy answer is not journaled: %v", r.journal(t))
	}
}

func (r *installRun) stopInBusyWait(t *testing.T, then func(doc map[string]any)) {
	t.Helper()
	r.bmc.installer = nil
	r.bmc.resetApplied = map[string]bool{"On": true}
	r.bmc.answerPowerOns(503)
	ctx, cancel := context.WithCancel(t.Context())
	edit := editSystem(r.bmc.diagBMC)
	read := func() {
		if r.done(stepInstallPowerOn + answeredBusy) {
			cancel()
		}
	}
	r.bmc.afterFirst("On", func() {
		r.bmc.diagBMC.mu.Lock()
		r.bmc.set("Disabled", "UefiHttp", nil)
		r.bmc.diagBMC.mu.Unlock()
		edit.edit.Store(&then)
		edit.read.Store(&read)
	})
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if !r.done(stepInstallPowerOn+answeredBusy) || r.done(stepInstallPowerOn) {
		t.Fatalf("the worker did not stop in its wait: %v", r.journal(t))
	}
	none := func() {}
	edit.read.Store(&none)
}

func TestHTTPSInstallResumedInItsBusyWaitGoesOnWaiting(t *testing.T) {
	for _, proof := range []string{"on", "delivery"} {
		t.Run(proof, func(t *testing.T) {
			r := newInstallRun(t)
			var resumed atomic.Bool
			var reads atomic.Int32
			proven := make(chan struct{})
			r.stopInBusyWait(t, func(doc map[string]any) {
				if r.done(stepInstallPowerOn) {
					return
				}
				if !resumed.Load() {
					doc["PowerState"] = "Off"
					return
				}
				n := reads.Add(1)
				if n == 4 {
					close(proven)
				}
				if proof == "delivery" || n < 4 {
					doc["PowerState"] = "Off"
				}
			})
			r.worker.Now = stepClock(time.Second)
			resumed.Store(true)
			installer := make(chan struct{})
			go func() {
				defer close(installer)
				select {
				case <-proven:
				case <-t.Context().Done():
					return
				}
				for proof == "on" && !r.done(stepInstallPowerOn) {
					if t.Context().Err() != nil {
						return
					}
					time.Sleep(time.Millisecond)
				}
				r.endpoint.fetchLoader(r.storedURI(), installSource)
				for !r.done(stepInstallPowerOn) {
					if t.Context().Err() != nil {
						return
					}
					time.Sleep(time.Millisecond)
				}
				installs(r.bmc)
			}()
			result, _ := r.run(t)
			if _, resets := r.bootRequests(); result.Phase != ops.PhaseSucceeded || !slices.Equal(resets, []string{"On", "On"}) {
				t.Fatalf("%+v after resets %v and %d reads", result, resets, reads.Load())
			}
			<-installer
		})
	}
}

func TestHTTPSInstallResumedInItsBusyWaitKeepsItsDeadline(t *testing.T) {
	for name, scenario := range map[string]struct {
		late        time.Duration
		least, most int32
	}{
		"inside the 2 minutes": {0, 30, 300},
		"after the 2 minutes":  {powerOnBusy + time.Second, 1, 10},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			var resumed atomic.Bool
			var reads atomic.Int32
			r.stopInBusyWait(t, func(doc map[string]any) {
				doc["PowerState"] = "Off"
				if resumed.Load() {
					reads.Add(1)
				}
			})
			clock := stepClock(time.Second)
			r.worker.Now = func() time.Time { return clock().Add(scenario.late) }
			resumed.Store(true)
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || r.done(stepInstallPowerOn) || !slices.Equal(resets, []string{"On"}) || !strings.Contains(result.Message, "the power on was sent and was not observed") {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if n := reads.Load(); n < scenario.least || n > scenario.most {
				t.Fatalf("the resumed worker read the System %d times, want %d to %d", n, scenario.least, scenario.most)
			}
		})
	}
}

func TestPowerOnIsNotSentAgainWhenTheBusyAnswerIsNotJournaled(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.answerPowerOns(busyFor(1000)...)
	lost := errors.New("synthetic journal failure")
	checks := 0
	r.runner.Kinds["DeviceInstallation"] = workProbe{r.worker, func(ctx context.Context, work *site.Work) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		began, err := sendPowerOn(ctx, work, time.Now, time.Millisecond, func() error { return lost }, func(context.Context) (powerOnCheck, error) {
			checks++
			return powerOnResend, nil
		})
		if began || !errors.Is(err, lost) || !strings.Contains(err.Error(), "it was not sent again") {
			t.Errorf("the power on began %t and ended with %v", began, err)
		}
	}}
	if _, err := r.runner.Run(t.Context(), r.work); err != nil {
		t.Fatal(err)
	}
	if _, resets := r.bootRequests(); checks != 0 || !slices.Equal(resets, []string{"On"}) {
		t.Fatalf("%d checks after resets %v", checks, resets)
	}
}
