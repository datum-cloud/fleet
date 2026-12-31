package redfishwork

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

func TestReadOutageIsBounded(t *testing.T) {
	now := time.Now()
	fresh := func() *readOutage {
		return &readOutage{now: func() time.Time { return now }, within: time.Minute}
	}
	for name, err := range map[string]error{
		"another key":    redfish.ErrPinMismatch,
		"another system": fmt.Errorf("read: %w", redfish.ErrIdentity),
		"refused login":  redfish.Status{Code: http.StatusUnauthorized},
		"forbidden":      redfish.Status{Code: http.StatusForbidden},
		"not found":      redfish.Status{Code: http.StatusNotFound},
		"not offered":    redfish.Status{Code: http.StatusNotImplemented},
	} {
		if fresh().passing(err) {
			t.Errorf("%s: read again", name)
		}
	}
	busy := redfish.Status{Code: http.StatusServiceUnavailable}
	outage := fresh()
	if !outage.passing(busy) {
		t.Fatal("the first failed read ended the watch")
	}
	now = now.Add(time.Minute)
	if !outage.passing(busy) || !outage.passing(nil) {
		t.Fatal("an outage within the bound ended the watch")
	}
	now = now.Add(time.Second)
	if !outage.passing(busy) {
		t.Fatal("a read that succeeded did not end the outage")
	}
	now = now.Add(time.Minute + time.Second)
	if outage.passing(busy) {
		t.Fatal("an outage past the bound went on")
	}
}

// The last two good reads have no gap between them, and a gap restarts the
// window once.
func TestSettlingNeedsTwoReadsInARow(t *testing.T) {
	now := time.Now()
	watch := (&readOutage{now: func() time.Time { return now }, within: time.Minute}).settling(10 * time.Second)
	busy := redfish.Status{Code: http.StatusServiceUnavailable}
	read := func(after time.Duration, err error, goesOn, settled bool) {
		t.Helper()
		now = now.Add(after)
		if got := watch.read(err); got != goesOn || (err == nil && watch.settled() != settled) {
			t.Fatalf("goes on %v, settled %v", got, watch.settled())
		}
	}
	read(0, nil, true, false)
	read(9*time.Second, busy, true, false)
	read(time.Second, nil, true, false)
	read(time.Second, nil, true, false)
	read(9*time.Second, busy, true, false)
	read(time.Second, nil, true, false)
	read(time.Second, nil, true, true)
	read(57*time.Second, busy, true, false)
	read(2*time.Second, busy, false, false)
}

// failSystemReads answers each System read that due picks with status.
func failSystemReads(l *lab, status int, due func() bool) (failed func() int) {
	next, count := l.server.Config.Handler, 0
	l.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == "/redfish/v1/Systems/A" && due() {
			l.mu.Lock()
			count++
			l.mu.Unlock()
			w.WriteHeader(status)
			return
		}
		next.ServeHTTP(w, r)
	})
	return func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return count
	}
}

// One System read that fails while the diagnostic watches a step it sent is
// made again. A refused login ends the diagnostic. Neither sends a command
// twice.
func TestHTTPSBootDiagnosticReadsAgainAfterAPassingError(t *testing.T) {
	for name, at := range map[string]func(r *diagRun) bool{
		"shutting down": func(r *diagRun) bool {
			_, resets := r.bmc.counts()
			return len(resets) == 1
		},
		"powering on": func(r *diagRun) bool {
			_, resets := r.bmc.counts()
			return len(resets) == 2
		},
		"waiting for the override": func(r *diagRun) bool {
			r.evidence.mu.Lock()
			defer r.evidence.mu.Unlock()
			return len(r.evidence.records) == 3
		},
	} {
		for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized} {
			t.Run(fmt.Sprintf("%s, %d", name, status), func(t *testing.T) {
				r := newDiagRun(t)
				r.bmc.firmware = r.deliver(mac, true)
				done := false
				failed := failSystemReads(r.bmc.lab, status, func() bool {
					due := !done && at(r)
					done = done || due
					return due
				})
				result, evidence := r.run(t)
				if failed() != 1 {
					t.Fatalf("%d reads failed", failed())
				}
				passed := result.Phase == ops.PhaseSucceeded && evidence.BurnIn != nil && evidence.BurnIn.Result == ops.BurnInPassed
				if passed != (status >= 500) {
					t.Fatalf("result %+v", result)
				}
				if _, resets := r.bmc.counts(); len(resets) > 2 || slices.Compare(resets, []string{"GracefulShutdown", "On"}) > 0 {
					t.Fatalf("resets %v", resets)
				}
			})
		}
	}
}

// The settings of a restore that a failed read interrupts are read again,
// and the restore is sent once.
func TestHTTPSBootDiagnosticSettlesPastAPassingError(t *testing.T) {
	r := newDiagRun(t)
	r.bmc.firmware = r.deliver(mac, true)
	reads := 0
	failed := failSystemReads(r.bmc.lab, http.StatusServiceUnavailable, func() bool {
		if patches, _ := r.bmc.counts(); patches == 2 {
			reads++
		}
		// The first read is the restore's own read back.
		return reads == 2
	})
	result, _ := r.run(t)
	if patches, _ := r.bmc.counts(); result.Phase != ops.PhaseSucceeded || failed() != 1 || patches != 2 {
		t.Fatalf("%d reads failed, %d patches, result %+v", failed(), patches, result)
	}
}

// A gap in the reads starts the settle window again, once, so the restored
// settings are read back for a whole window after it.
func TestHTTPSBootDiagnosticSettlesAgainAfterAGap(t *testing.T) {
	r := newDiagRun(t)
	r.worker.HTTPSBoot.Settle = 100 * time.Millisecond
	r.bmc.firmware = r.deliver(mac, true)
	reads := 0
	var began, ended time.Time
	failed := failSystemReads(r.bmc.lab, http.StatusServiceUnavailable, func() bool {
		if patches, _ := r.bmc.counts(); patches < 2 {
			return false
		}
		// The first read is the restore's own read back and the second the
		// settle window's first. Then a gap outlasts the window.
		if reads++; reads <= 2 {
			return false
		}
		if began.IsZero() {
			began = time.Now()
		}
		if time.Since(began) < 150*time.Millisecond {
			return true
		}
		if ended.IsZero() {
			ended = time.Now()
		}
		return false
	})
	result, evidence := r.run(t)
	settled := time.Since(ended)
	if result.Phase != ops.PhaseSucceeded || failed() == 0 || ended.IsZero() {
		t.Fatalf("%d reads failed, result %+v", failed(), result)
	}
	if got := evidence.BurnIn.HTTPSBoot.SettledReads; got < 2 || settled < 100*time.Millisecond {
		t.Fatalf("%d reads settled in %s after the gap", got, settled)
	}
}

// A failed read of the boot settings once the delivery's bound has passed is
// made again, so the diagnostic still says that nothing was delivered.
func TestHTTPSBootDiagnosticReadsAgainPastItsBound(t *testing.T) {
	r := newDiagRun(t)
	r.worker.Now = fastClock()
	reads := 0
	failed := failSystemReads(r.bmc.lab, http.StatusServiceUnavailable, func() bool {
		if _, resets := r.bmc.counts(); len(resets) == 2 {
			reads++
		}
		// The first read shows the power on. The next one follows the wait
		// for the delivery.
		return reads == 2
	})
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || failed() != 1 || evidence.BurnIn == nil || evidence.BurnIn.Result != ops.BurnInFailed ||
		!strings.Contains(strings.Join(evidence.Mismatches, " "), "no complete loader delivery") {
		t.Fatalf("%d reads failed, result %+v, evidence %+v", failed(), result, evidence)
	}
}

// An install whose restored boot settings cannot be read once while they
// settle reads them again, and sends the restore once. A refused login ends it.
func TestHTTPSInstallSettlesPastAPassingError(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			r := newInstallRun(t)
			reads := 0
			failed := failSystemReads(r.bmc.lab, status, func() bool {
				// The settle window's reads follow the restore's step.
				journal, _ := r.runner.Store.Journal(device)
				if slices.ContainsFunc(journal, func(entry site.Entry) bool { return entry.Step == stepInstallRestore && entry.State == site.StepDone }) {
					reads++
				}
				return reads == 1
			})
			result, _ := r.run(t)
			if failed() != 1 || (result.Phase == ops.PhaseSucceeded) != (status >= 500) {
				t.Fatalf("%d reads failed, result %+v", failed(), result)
			}
			if patches, _ := r.bmc.counts(); status >= 500 && patches != 2 {
				t.Fatalf("%d patches", patches)
			}
		})
	}
}

// An install that forces a server off reads its power again after one failed
// read, and sends one ForceOff.
func TestAnInstallReadsPowerAgainAfterAPassingError(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			l := newLab(t)
			l.power = "On"
			done, forced := false, 0
			failed := failSystemReads(l, status, func() bool {
				l.mu.Lock()
				defer l.mu.Unlock()
				due := !done && forced == 1
				done = done || due
				return due
			})
			next := l.server.Config.Handler
			l.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					l.mu.Lock()
					forced++
					l.mu.Unlock()
				}
				next.ServeHTTP(w, r)
			})
			result, err := runner(t, l).Run(context.Background(), assignment(l, "DeviceInstallation", "op-blip", 1, installSpec()))
			if err != nil {
				t.Fatal(err)
			}
			if failed() != 1 || (result.Phase == ops.PhaseSucceeded) != (status >= 500) {
				t.Fatalf("%d reads failed, result %+v", failed(), result)
			}
			// The first power off and both boots.
			if want := map[bool]int{true: 3, false: 1}[status >= 500]; forced != want {
				t.Fatalf("%d resets sent, want %d", forced, want)
			}
		})
	}
}
