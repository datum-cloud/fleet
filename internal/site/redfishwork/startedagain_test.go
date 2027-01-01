package redfishwork

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// startedRun is an operation whose run stopped while the server ran what its
// boot window serves.
type startedRun struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	runner   *site.Runner
	work     site.Assignment
}

var windowKinds = []string{"DeviceInstallation", "DeviceCommissioning", "DeviceDiskWipe", "DeviceWipe"}

func newStartedRun(t *testing.T, kind string) *startedRun {
	t.Helper()
	var s *startedRun
	var boot *HTTPSInstall
	var worker site.Kind
	switch kind {
	case "DeviceInstallation":
		r := newInstallRun(t)
		s, boot = &startedRun{bmc: r.bmc, endpoint: r.endpoint, runner: r.runner, work: r.work}, &r.worker
	case "DeviceCommissioning":
		r := newBurnInTest(t)
		s, boot, worker = &startedRun{bmc: r.bmc, endpoint: r.endpoint, runner: r.runner, work: r.work}, r.worker.Boot, r.worker
	case "DeviceDiskWipe":
		r := newWipeTest(t)
		s, boot, worker = &startedRun{bmc: r.bmc, endpoint: r.endpoint, runner: r.runner, work: r.work}, r.worker.Boot, r.worker
	case "DeviceWipe":
		r := newReleaseTest(t)
		r.worker.WindowLookup = time.Minute
		s, boot, worker = &startedRun{bmc: r.bmc, endpoint: r.endpoint, runner: r.runner, work: r.work}, r.worker.Boot, r.worker
	}
	boot.EndpointRetry = 5 * time.Millisecond
	if worker == nil {
		worker = *boot
	}
	s.runner.Poll = 5 * time.Millisecond
	s.runner.Kinds[kind] = worker
	ctx, stop := context.WithTimeout(context.Background(), runBound)
	defer stop()
	s.bmc.installer = func(*installLab) { stop() }
	// Every kind but an install closes its window as it stops, so that one is
	// left open only when the endpoint refuses the close.
	s.closesFail(true)
	if result, err := s.runner.Run(ctx, s.work); err == nil {
		t.Fatalf("the stopped run stored %+v", result)
	}
	s.closesFail(false)
	if s.closed(t) {
		t.Fatal("the stopped run closed its window")
	}
	return s
}

func (s *startedRun) closed(t *testing.T) bool {
	t.Helper()
	status, found := s.endpoint.window(httpsboot.WindowKey(s.work.Key()))
	if !found {
		t.Fatal("the endpoint holds no window of the operation")
	}
	return status.Closed
}

func (s *startedRun) closesFail(failing bool) {
	s.endpoint.mu.Lock()
	defer s.endpoint.mu.Unlock()
	s.endpoint.closeFailures = 0
	if failing {
		s.endpoint.closeFailures = math.MaxInt
	}
}

// A run that is started again and cannot read its server ends the operation,
// so it also closes the window that the run before it opened. It sends the
// server nothing. A run whose site process was started again does the same.
func TestARunStartedAgainThatCannotReadItsServerClosesItsWindow(t *testing.T) {
	for _, kind := range windowKinds {
		for name, restarted := range map[string]bool{"in the same process": false, "in a new process": true} {
			if restarted && kind == "DeviceWipe" {
				// A release wipe is taken up again there, and waits for its BMC.
				continue
			}
			t.Run(kind+", "+name, func(t *testing.T) {
				s := newStartedRun(t, kind)
				if restarted {
					s.runner.Store = site.NewStore(nil)
					s.runner.Results = site.NewResults(s.runner.Store)
				}
				patches, resets := s.bmc.counts()
				failSystemReads(s.bmc.lab, http.StatusInternalServerError, oneRead())
				result, err := s.runner.Run(context.Background(), s.work)
				if err != nil {
					t.Fatal(err)
				}
				if result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, "window at the boot endpoint was closed") {
					t.Fatalf("result = %+v", result)
				}
				if !s.closed(t) {
					t.Fatal("the window is still open")
				}
				if again, sent := s.bmc.counts(); again != patches || !slices.Equal(sent, resets) {
					t.Fatalf("the server was sent %d patches and resets %v", again-patches, sent[len(resets):])
				}
			})
		}
	}
}

// oneRead fails the first read and no other.
func oneRead() func() bool {
	var failed atomic.Bool
	return func() bool { return failed.CompareAndSwap(false, true) }
}

// A newer operation does not cut that close short, since nothing repeats it.
func TestARunStartedAgainClosesItsWindowUnderANewerOperation(t *testing.T) {
	const until = 300 * time.Millisecond
	for _, kind := range windowKinds {
		t.Run(kind, func(t *testing.T) {
			s := newStartedRun(t, kind)
			failSystemReads(s.bmc.lab, http.StatusInternalServerError, oneRead())
			s.closesFail(true)
			defer time.AfterFunc(until, func() {
				if err := s.runner.Store.Raise(s.work.Device, s.work.Fence+1); err != nil {
					t.Error(err)
				}
			}).Stop()
			defer time.AfterFunc(2*until, func() { s.closesFail(false) }).Stop()
			ctx, stop := context.WithTimeout(context.Background(), runBound)
			defer stop()
			if _, err := s.runner.Run(ctx, s.work); err != nil {
				t.Fatal(err)
			}
			if !s.closed(t) {
				t.Fatal("the newer operation cut the close short")
			}
		})
	}
}

// A site that stops does not wait for that close. It stores no result, so the
// operation is started again and the window closed then.
func TestARunStartedAgainLeavesTheCloseToTheNextWhenTheSiteStops(t *testing.T) {
	for _, kind := range windowKinds {
		t.Run(kind, func(t *testing.T) {
			s := newStartedRun(t, kind)
			failSystemReads(s.bmc.lab, http.StatusInternalServerError, func() bool { return true })
			s.closesFail(true)
			ctx, stop := context.WithCancel(context.Background())
			defer time.AfterFunc(300*time.Millisecond, stop).Stop()
			started := time.Now()
			if result, err := s.runner.Run(ctx, s.work); err == nil {
				t.Fatalf("a stopped run stored %+v", result)
			}
			if took := time.Since(started); took > 10*time.Second {
				t.Fatalf("the stop took %s", took)
			}
			if _, found, err := s.runner.Results.Get(s.work.Device, s.work.Operation, s.work.Fence); err != nil || found {
				t.Fatalf("a result is stored: %v, %v", found, err)
			}
			s.closesFail(false)
			if _, err := s.runner.Run(context.Background(), s.work); err != nil {
				t.Fatal(err)
			}
			if !s.closed(t) {
				t.Fatal("the window is still open")
			}
		})
	}
}
