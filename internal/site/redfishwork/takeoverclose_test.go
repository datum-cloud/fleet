package redfishwork

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// begunBefore is the operation as the next site process finds it: begun by an
// earlier one, with no journal here and its window open at the endpoint under
// fence.
func begunBefore(t *testing.T, endpoint *fakeEndpoint, runner *site.Runner, work site.Assignment, fence int64) {
	t.Helper()
	if err := runner.Begun.Begin(context.Background(), work); err != nil {
		t.Fatal(err)
	}
	endpoint.mu.Lock()
	defer endpoint.mu.Unlock()
	endpoint.windows[httpsboot.WindowKey(work.Key())] = &httpsboot.WindowStatus{Operation: work.Key(), Fence: fence, BootSecretSHA256: "a", FetchOpen: true, ReportOpen: true}
}

func requireUnknown(t *testing.T, result custody.SiteResult, says string) {
	t.Helper()
	if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep || result.Unsent || len(result.Evidence) != 0 ||
		!strings.Contains(result.Message, "unknown") || !strings.Contains(result.Message, says) ||
		!custody.MayHaveRun(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, Admission: &ops.OperationAdmission{Fence: 1}}) {
		t.Fatalf("result = %+v, want an unknown outcome that says %q", result, says)
	}
}

// A process that takes an operation over and may not check its server closes
// the operation's own window, sends the server nothing, and reports the
// outcome unknown whether or not the close worked.
func TestARefusedTakeoverClosesItsWindow(t *testing.T) {
	for _, kind := range []string{"DeviceInstallation", "DeviceCommissioning", "DeviceDiskWipe"} {
		for name, tc := range map[string]struct {
			fence    int64
			failures int
			says     string
			closed   bool
		}{
			"its own window":            {1, 0, "window at the boot endpoint was closed", true},
			"another fence's window":    {2, 0, "could not be shown closed", false},
			"a window that won't close": {1, math.MaxInt, "could not be shown closed", false},
		} {
			t.Run(kind+", "+name, func(t *testing.T) {
				r := newInstallRun(t)
				boot := &r.worker
				boot.RecoverLookup = 20 * time.Millisecond
				r.runner.Kinds[kind] = map[string]site.Kind{
					"DeviceInstallation":  *boot,
					"DeviceCommissioning": HTTPSBurnIn{Boot: boot, WindowLookup: 20 * time.Millisecond},
					"DeviceDiskWipe":      HTTPSWipe{Boot: boot, WindowLookup: 20 * time.Millisecond},
				}[kind]
				// Inputs the kind cannot read refuse the check of the server.
				work := assignment(r.bmc.lab, kind, "begun", 1, struct{}{})
				begunBefore(t, r.endpoint, r.runner, work, tc.fence)
				r.endpoint.closeFailures = tc.failures
				result, err := r.runner.Run(context.Background(), work)
				if err != nil {
					t.Fatal(err)
				}
				requireUnknown(t, result, tc.says)
				if status, _ := r.endpoint.window(httpsboot.WindowKey(work.Key())); status.Closed != tc.closed {
					t.Fatalf("closed = %v", status.Closed)
				}
				if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
					t.Fatalf("the server was sent %d patches and resets %v", len(patches), resets)
				}
			})
		}
	}
}

// unrefused hands the recovery no refusal, so the recovery itself finds the
// plan unreadable.
type unrefused struct{ recoverable }

type recoverable interface {
	site.Kind
	site.Recoverer
}

func (unrefused) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (k unrefused) Recover(ctx context.Context, work *site.Work, _ *custody.Refusal) error {
	return k.recoverable.Recover(ctx, work, nil)
}

func TestATakeoverWithAnUnreadablePlanClosesItsWindow(t *testing.T) {
	r := newInstallRun(t)
	boot := &r.worker
	for kind, worker := range map[string]recoverable{
		"DeviceInstallation":  *boot,
		"DeviceWipe":          HTTPSDeviceWipe{Boot: boot},
		"DeviceCommissioning": HTTPSBurnIn{Boot: boot},
		"DeviceDiskWipe":      HTTPSWipe{Boot: boot},
	} {
		t.Run(kind, func(t *testing.T) {
			r.restartSite()
			r.runner.Kinds[kind] = unrefused{worker}
			work := assignment(r.bmc.lab, kind, "begun", 1, struct{}{})
			begunBefore(t, r.endpoint, r.runner, work, 1)
			result, err := r.runner.Run(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			requireUnknown(t, result, "window at the boot endpoint was closed")
			if status, _ := r.endpoint.window(httpsboot.WindowKey(work.Key())); !status.Closed {
				t.Fatal("the window is still open")
			}
		})
	}
}

// A process that cannot read the window its predecessor left still sends the
// close, and says that the window could not be shown closed.
func TestATakeoverThatCannotReadItsWindowSendsTheClose(t *testing.T) {
	const lookup = 20 * time.Millisecond
	unread := errors.New("unreachable")
	check := func(t *testing.T, bmc *installLab, endpoint *fakeEndpoint, runner *site.Runner, work site.Assignment) {
		t.Helper()
		begunBefore(t, endpoint, runner, work, 1)
		endpoint.windowErr = unread
		patches, resets := bmc.counts()
		result, err := runner.Run(context.Background(), work)
		if err != nil {
			t.Fatal(err)
		}
		requireUnknown(t, result, "could not be shown closed")
		if !strings.Contains(result.Message, "could not reach the boot endpoint") {
			t.Fatalf("result = %+v", result)
		}
		endpoint.windowErr = nil
		if status, _ := endpoint.window(httpsboot.WindowKey(work.Key())); !status.Closed {
			t.Fatal("no close was sent")
		}
		if p, again := bmc.counts(); p != patches || !slices.Equal(again, resets) {
			t.Fatalf("the server was sent %d patches and resets %v", p-patches, again)
		}
	}
	t.Run("install", func(t *testing.T) {
		r := newInstallRun(t)
		r.worker.RecoverLookup = lookup
		r.runner.Kinds["DeviceInstallation"] = r.worker
		check(t, r.bmc, r.endpoint, r.runner, r.work)
	})
	t.Run("burn-in", func(t *testing.T) {
		r := newBurnInTest(t)
		r.worker.WindowLookup, r.worker.Boot.RecoverLookup = lookup, lookup
		r.runner.Kinds["DeviceCommissioning"] = r.worker
		check(t, r.bmc, r.endpoint, r.runner, r.work)
	})
	t.Run("disk wipe", func(t *testing.T) {
		r := newWipeTest(t)
		r.worker.WindowLookup, r.worker.Boot.RecoverLookup = lookup, lookup
		r.runner.Kinds["DeviceDiskWipe"] = r.worker
		check(t, r.bmc, r.endpoint, r.runner, r.work)
	})
}

// The close ends within the recovery's own bound also when the endpoint
// answers nothing at all.
func TestATakeoversCloseIsBounded(t *testing.T) {
	r := newInstallRun(t)
	r.worker.RecoverLookup, r.worker.EndpointWait, r.worker.EndpointRetry = 20*time.Millisecond, 50*time.Millisecond, 5*time.Millisecond
	r.runner.Kinds["DeviceInstallation"] = r.worker
	begunBefore(t, r.endpoint, r.runner, r.work, 1)
	r.endpoint.windowErr = httpsboot.ErrEndpointUnavailable
	r.endpoint.away[awayClose] = math.MaxInt
	started := time.Now()
	result, err := r.runner.Run(context.Background(), r.work)
	if err != nil {
		t.Fatal(err)
	}
	requireUnknown(t, result, "could not be shown closed")
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("it took %s", took)
	}
}

// A site that stops does not wait for the close. It stores no result, so the
// next process recovers the operation again and closes the window.
func TestAStoppedTakeoverLeavesTheCloseToTheNext(t *testing.T) {
	r := newInstallRun(t)
	r.worker.RecoverLookup, r.worker.EndpointWait, r.worker.EndpointRetry = time.Minute, time.Minute, 5*time.Millisecond
	r.runner.Kinds["DeviceInstallation"] = r.worker
	work := assignment(r.bmc.lab, "DeviceInstallation", "begun", 1, struct{}{})
	begunBefore(t, r.endpoint, r.runner, work, 1)
	r.endpoint.closeFailures = math.MaxInt
	ctx, stop := context.WithCancel(context.Background())
	defer time.AfterFunc(300*time.Millisecond, stop).Stop()
	started := time.Now()
	if result, err := r.runner.Run(ctx, work); err == nil {
		t.Fatalf("a stopped worker stored %+v", result)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("the stop took %s", took)
	}
	r.endpoint.mu.Lock()
	r.endpoint.closeFailures = 0
	r.endpoint.mu.Unlock()
	r.restartSite()
	result, err := r.runner.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	requireUnknown(t, result, "window at the boot endpoint was closed")
	if status, _ := r.endpoint.window(httpsboot.WindowKey(work.Key())); !status.Closed {
		t.Fatal("the window is still open")
	}
}

// A newer operation that takes the server while the window is closed, or
// looked for, does not cut the close short, since nothing would repeat it. A
// site shutdown still does, and a window that stays open is kept for the
// next wipe to close.
func TestASupersededTakeoverStillClosesItsWindow(t *testing.T) {
	const until = 300 * time.Millisecond
	for _, kind := range []string{"DeviceInstallation", "DeviceCommissioning", "DeviceDiskWipe"} {
		for _, name := range []string{"while it closes", "while it looks", "then a shutdown"} {
			t.Run(kind+", "+name, func(t *testing.T) {
				var endpoint *fakeEndpoint
				var bmc *installLab
				var runner *site.Runner
				var work site.Assignment
				var boot *HTTPSInstall
				switch kind {
				case "DeviceInstallation":
					r := newInstallRun(t)
					endpoint, bmc, runner, work, boot = r.endpoint, r.bmc, r.runner, r.work, &r.worker
				case "DeviceCommissioning":
					r := newBurnInTest(t)
					endpoint, bmc, runner, work, boot = r.endpoint, r.bmc, r.runner, r.work, r.worker.Boot
				default:
					r := newWipeTest(t)
					endpoint, bmc, runner, work, boot = r.endpoint, r.bmc, r.runner, r.work, r.worker.Boot
				}
				boot.RecoverLookup, boot.EndpointWait, boot.EndpointRetry = time.Minute, time.Minute, 5*time.Millisecond
				runner.Poll = 5 * time.Millisecond
				runner.Kinds[kind] = map[string]site.Kind{
					"DeviceInstallation":  *boot,
					"DeviceCommissioning": HTTPSBurnIn{Boot: boot, WindowLookup: time.Minute},
					"DeviceDiskWipe":      HTTPSWipe{Boot: boot, WindowLookup: time.Minute},
				}[kind]
				if name != "while it looks" {
					// Inputs the kind cannot read refuse the check of the server.
					work = assignment(bmc.lab, kind, "begun", 1, struct{}{})
				}
				begunBefore(t, endpoint, runner, work, 1)
				fail := func(failing bool) {
					endpoint.mu.Lock()
					defer endpoint.mu.Unlock()
					endpoint.unreachable, endpoint.closeFailures = failing && name == "while it looks", 0
					if failing && name != "while it looks" {
						endpoint.closeFailures = math.MaxInt
					}
				}
				fail(true)
				ctx, stop := context.WithTimeout(context.Background(), runBound)
				defer stop()
				defer time.AfterFunc(until, func() {
					if err := runner.Store.Raise(work.Device, work.Fence+1); err != nil {
						t.Error(err)
					}
				}).Stop()
				defer time.AfterFunc(2*until, func() {
					if name == "then a shutdown" {
						runner.Leave()
						return
					}
					fail(false)
				}).Stop()
				started := time.Now()
				if _, err := runner.Run(ctx, work); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(started); took > 20*time.Second {
					t.Fatalf("it took %s", took)
				}
				closed := name != "then a shutdown"
				if status, _ := endpoint.window(httpsboot.WindowKey(work.Key())); status.Closed != closed {
					t.Fatalf("closed = %v", status.Closed)
				}
				if records, err := runner.Store.Records(unclosedCollection); err != nil || (len(records) == 0) != closed {
					t.Fatalf("records %v, %v", records, err)
				}
			})
		}
	}
}
