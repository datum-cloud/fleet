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
