package redfishwork

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// openHook runs before each window open the endpoint answers.
type openHook struct {
	*fakeEndpoint
	before func()
}

func (e openHook) OpenWindow(ctx context.Context, key string, request httpsboot.OpenRequest) (httpsboot.OpenedWindow, error) {
	if e.before != nil {
		e.before()
	}
	return e.fakeEndpoint.OpenWindow(ctx, key, request)
}

// refusedPower is one kind's operation on a BMC that hides HttpBootUri while
// the server is off, so the worker powers the server on before it opens the
// window.
type refusedPower struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	boot     *HTTPSInstall
	runner   *site.Runner
	work     *site.Assignment
	arm      string
	restore  string
	run      func(*testing.T) custody.SiteResult
}

func refusedPowerKinds() map[string]func(*testing.T) refusedPower {
	return map[string]func(*testing.T) refusedPower{
		"release wipe": func(t *testing.T) refusedPower {
			r := newReleaseTest(t)
			r.runner.Kinds["DeviceWipe"] = r.worker
			return refusedPower{r.bmc, r.endpoint, r.worker.Boot, r.runner, &r.work, releaseFlow.arm, releaseFlow.restore, r.finish}
		},
		"disk wipe": func(t *testing.T) refusedPower {
			r := newWipeTest(t)
			r.runner.Kinds["DeviceDiskWipe"] = r.worker
			return refusedPower{r.bmc, r.endpoint, r.worker.Boot, r.runner, &r.work, wipeFlow.arm, wipeFlow.restore, func(t *testing.T) custody.SiteResult { result, _ := r.run(t); return result }}
		},
		"burn-in": func(t *testing.T) refusedPower {
			r := newBurnInTest(t)
			r.runner.Kinds["DeviceCommissioning"] = r.worker
			return refusedPower{r.bmc, r.endpoint, r.worker.Boot, r.runner, &r.work, burnInFlow.arm, burnInFlow.restore, func(t *testing.T) custody.SiteResult { result, _ := r.run(t); return result }}
		},
	}
}

// A run that powered the server on and got no window leaves the server as
// Fleet found it, unless something else changed it since, and says what it
// did.
func TestARunWithNoWindowReturnsThePowerItChanged(t *testing.T) {
	refused := httpsboot.ErrWindowConflict
	for name, tc := range map[string]struct {
		openErr error
		// before runs once the server is on and the window is asked for.
		before func(*installLab, *resetClock)
		resets []string
		power  string
		reason string
		says   string
	}{
		"refused another way": {httpsboot.ErrLoaderImage, nil, []string{"On", "ForceOff"}, "Off", custody.ReasonMediaWindowRefused, "powered it off again"},
		"refused":             {refused, nil, []string{"On", "ForceOff"}, "Off", custody.ReasonMediaWindowRefused, "powered it off again"},
		"answer was lost":     {errors.New("connection reset"), nil, []string{"On", "ForceOff"}, "Off", site.ReasonStep, "powered it off again"},
		"powered off by someone": {refused, func(l *installLab, _ *resetClock) { l.powerOff() }, []string{"On"}, "Off", custody.ReasonMediaWindowRefused,
			"the server now reads off, with no power off by this worker shown"},
		"reset by someone": {refused, func(_ *installLab, c *resetClock) { c.move() }, []string{"On"}, "On", custody.ReasonMediaWindowRefused,
			"something else reset the server since, so it was left as it is"},
		"no reset time": {refused, func(_ *installLab, c *resetClock) { c.hide() }, []string{"On"}, "On", custody.ReasonMediaWindowRefused,
			"nothing shows whether someone else reset it since, so it was left on"},
		"a person's boot override": {refused, func(l *installLab, _ *resetClock) {
			l.diagBMC.mu.Lock()
			l.set("Once", "BiosSetup", nil)
			l.diagBMC.mu.Unlock()
		}, []string{"On"}, "On", custody.ReasonMediaWindowRefused, "another boot override than before"},
		"power off not shown": {refused, func(l *installLab, _ *resetClock) {
			l.diagBMC.mu.Lock()
			l.resetStatus = map[string]int{"ForceOff": http.StatusInternalServerError}
			l.diagBMC.mu.Unlock()
		}, []string{"On", "ForceOff"}, "On", site.ReasonStep, "it may still be on, so the"},
	} {
		for kind, start := range refusedPowerKinds() {
			t.Run(kind+", "+name, func(t *testing.T) {
				t.Parallel()
				r := start(t)
				r.bmc.likeAST2600()
				clock := withResetClock(r.bmc)
				r.boot.ArmReady = 5 * time.Second
				hook := openHook{fakeEndpoint: r.endpoint}
				if tc.before != nil {
					hook.before = func() { tc.before(r.bmc, clock) }
				}
				r.boot.Endpoint, r.endpoint.openErr = hook, tc.openErr
				result := r.run(t)
				if result.Phase != ops.PhaseFailed || result.Reason != tc.reason || result.Unsent || !strings.Contains(result.Message, tc.says) || strings.Contains(result.Message, "nothing was sent") {
					t.Fatalf("result %+v, want %s that says %q", result, tc.reason, tc.says)
				}
				if tc.reason == site.ReasonStep && !strings.Contains(result.Message, "unknown") {
					t.Fatalf("result %+v", result)
				}
				if _, resets := labRequests(r.bmc); !slices.Equal(resets, tc.resets) || r.bmc.power() != tc.power {
					t.Fatalf("resets %v, power %s, want %v and %s", resets, r.bmc.power(), tc.resets, tc.power)
				}
			})
		}
	}
}

// A run that got no window leaves the power of a server it did not change,
// and still says that nothing was sent.
func TestARunWithNoWindowLeavesPowerItDidNotChange(t *testing.T) {
	for kind, start := range refusedPowerKinds() {
		for _, power := range []string{"On", "Off"} {
			t.Run(kind+", "+power, func(t *testing.T) {
				r := start(t)
				r.bmc.lab.mu.Lock()
				r.bmc.lab.power = power
				r.bmc.lab.mu.Unlock()
				r.endpoint.openErr = httpsboot.ErrLoaderImage
				result := r.run(t)
				if result.Reason != custody.ReasonMediaWindowRefused || !strings.Contains(result.Message, "nothing was sent to the server") {
					t.Fatalf("result %+v", result)
				}
				if _, resets := labRequests(r.bmc); len(resets) != 0 || r.bmc.power() != power {
					t.Fatalf("resets %v, power %s", resets, r.bmc.power())
				}
			})
		}
	}
}

func (c *resetClock) hide() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hidden = true
}

func (l *installLab) hideURI(hidden bool) {
	l.diagBMC.mu.Lock()
	defer l.diagBMC.mu.Unlock()
	l.noURI = hidden
}

// stopAfterPowerOn stops the run from outside while it waits for the server
// it powered on to become ready.
func (r refusedPower) stopAfterPowerOn(t *testing.T) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), runBound)
	defer stop()
	r.boot.ArmReady = time.Minute
	r.bmc.hideURI(true)
	go func() {
		for ctx.Err() == nil {
			journal, _ := r.runner.Store.Journal(r.work.Device)
			if slices.ContainsFunc(journal, func(entry site.Entry) bool {
				return entry.Step == r.arm+armPowerOnSuffix+armPowerSeenSuffix && entry.State == site.StepDone
			}) {
				stop()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if _, err := r.runner.Run(ctx, *r.work); !errors.Is(err, context.Canceled) {
		t.Fatalf("the stopped run ended with %v", err)
	}
	r.bmc.hideURI(false)
	r.boot.ArmReady = 5 * time.Second
}

// A site stopped after it powered the server on, and started again after the
// deadline, sends the server nothing: someone may be using it by then.
func TestALateRestartLeavesTheServerItPoweredOn(t *testing.T) {
	for kind, start := range refusedPowerKinds() {
		t.Run(kind, func(t *testing.T) {
			r := start(t)
			r.bmc.likeAST2600()
			withResetClock(r.bmc)
			r.stopAfterPowerOn(t)
			deadline := r.work.Deadline
			r.runner.Now = func() time.Time { return deadline.Add(time.Hour) }
			result := r.run(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "unknown") || !strings.Contains(result.Message, "This worker sent nothing") {
				t.Fatalf("result %+v", result)
			}
			if kind != "release wipe" && !strings.Contains(result.Message, "this one left its power as it is") {
				t.Fatalf("result %+v", result)
			}
			if patches, resets := labRequests(r.bmc); len(patches) != 0 || !slices.Equal(resets, []string{"On"}) || r.bmc.power() != "On" {
				t.Fatalf("%d patches, resets %v, power %s", len(patches), resets, r.bmc.power())
			}
		})
	}
}

// A site that stopped while the server got ready, and started again before
// the deadline, still notices a reset someone made in between.
func TestARestartNoticesAResetWhileItWasDown(t *testing.T) {
	for kind, start := range refusedPowerKinds() {
		for name, tc := range map[string]struct {
			reset  bool
			resets []string
			says   string
		}{
			"reset":     {true, []string{"On"}, "something else reset the server since"},
			"not reset": {false, []string{"On", "ForceOff"}, "powered it off again"},
		} {
			t.Run(kind+", "+name, func(t *testing.T) {
				r := start(t)
				r.bmc.likeAST2600()
				clock := withResetClock(r.bmc)
				r.stopAfterPowerOn(t)
				if tc.reset {
					clock.move()
				}
				r.endpoint.openErr = httpsboot.ErrWindowConflict
				result := r.run(t)
				if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, tc.says) {
					t.Fatalf("result %+v, want one that says %q", result, tc.says)
				}
				if _, resets := labRequests(r.bmc); !slices.Equal(resets, tc.resets) {
					t.Fatalf("resets %v, want %v", resets, tc.resets)
				}
			})
		}
	}
}

// A server that never gets ready to be armed ends the run as one with no
// window does: the power off is shown, or the outcome is unknown, or the
// server is left on. The result says which, once.
func TestAServerThatDoesNotGetReadyReturnsItsPower(t *testing.T) {
	const poweredOn = "to read its HTTP boot settings, and"
	for name, tc := range map[string]struct {
		status int
		reset  bool
		resets []string
		reason string
		says   string
	}{
		"powered off":         {0, false, []string{"On", "ForceOff"}, ReasonUnsupportedTarget, "powered it off again"},
		"power off not shown": {http.StatusInternalServerError, false, []string{"On", "ForceOff"}, site.ReasonStep, "outcome is unknown"},
		"reset while waiting": {0, true, []string{"On"}, ReasonUnsupportedTarget, "something else reset the server since"},
	} {
		for kind, start := range refusedPowerKinds() {
			t.Run(kind+", "+name, func(t *testing.T) {
				t.Parallel()
				r := start(t)
				r.bmc.likeAST2600()
				clock := withResetClock(r.bmc)
				r.boot.ArmReady = 200 * time.Millisecond
				r.bmc.hideURI(true)
				if tc.status != 0 {
					r.bmc.resetStatus = map[string]int{"ForceOff": tc.status}
				}
				if tc.reset {
					go func() {
						for range 1000 {
							journal, _ := r.runner.Store.Journal(r.work.Device)
							if slices.ContainsFunc(journal, func(entry site.Entry) bool {
								return entry.Step == r.arm+armPowerOnSuffix+armPowerSeenSuffix && entry.State == site.StepDone
							}) {
								clock.move()
								return
							}
							time.Sleep(time.Millisecond)
						}
					}()
				}
				result := r.run(t)
				if result.Phase != ops.PhaseFailed || result.Reason != tc.reason || !strings.Contains(result.Message, tc.says) || strings.Count(result.Message, poweredOn) != 1 {
					t.Fatalf("result %+v, want %s that says %q once", result, tc.reason, tc.says)
				}
				if _, resets := labRequests(r.bmc); !slices.Equal(resets, tc.resets) {
					t.Fatalf("resets %v, want %v", resets, tc.resets)
				}
			})
		}
	}
}

// A server found on is powered off and on again inside its open window. When
// it does not get ready, or takes no arm, the undo that closes the window
// follows the same rule: it sends no power off unless nothing changed since.
func TestAnOpenWindowsUndoReturnsOnlyThePowerItCanShow(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*resetClock)
		// arms is true for a server that gets ready and refuses the arm.
		arms bool
		// stays is true when the restore of the boot settings then fails.
		stays  bool
		forced bool
		says   string
	}{
		"unchanged":                   {nil, false, false, true, "powered it off again"},
		"reset by someone":            {(*resetClock).move, false, false, false, "something else reset the server since"},
		"no reset time":               {(*resetClock).hide, false, false, false, "nothing shows whether someone else reset it since"},
		"arm refused, unchanged":      {nil, true, false, true, "powered it off again"},
		"arm refused, reset by other": {(*resetClock).move, true, false, false, "something else reset the server since"},
		"arm not shown cleared":       {nil, true, true, false, "a boot override that may be this run's own"},
	} {
		for kind, start := range refusedPowerKinds() {
			t.Run(kind+", "+name, func(t *testing.T) {
				t.Parallel()
				r := start(t)
				r.bmc.likeAST2600()
				clock := withResetClock(r.bmc)
				r.bmc.lab.mu.Lock()
				r.bmc.lab.power = "On"
				r.bmc.lab.mu.Unlock()
				r.boot.ShutdownWait, r.boot.ArmReady = 300*time.Millisecond, 300*time.Millisecond
				seen := make(chan struct{})
				r.bmc.onReset = func(kind string) {
					if kind == "On" {
						r.bmc.hideURI(true)
						close(seen)
					}
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					<-seen
					for range 5000 {
						journal, _ := r.runner.Store.Journal(r.work.Device)
						if slices.ContainsFunc(journal, func(entry site.Entry) bool {
							return entry.Step == r.arm+armPowerOnSuffix+armPowerSeenSuffix && entry.State == site.StepDone
						}) {
							if tc.change != nil {
								tc.change(clock)
							}
							if tc.arms {
								r.bmc.hideURI(false)
							}
							return
						}
						time.Sleep(time.Millisecond)
					}
				}()
				if tc.arms {
					r.bmc.armFault = "fail"
				}
				if tc.stays {
					r.bmc.restoreFault = "patch"
					r.bmc.restoring = func() bool {
						journal, _ := r.runner.Store.Journal(r.work.Device)
						return slices.ContainsFunc(journal, func(entry site.Entry) bool { return entry.Step == r.restore })
					}
				}
				result := r.run(t)
				<-done
				if result.Phase != ops.PhaseFailed || strings.Count(result.Message, tc.says) != 1 || !strings.Contains(result.Message, "window was closed") || strings.Contains(result.Message, "shown powered off") || strings.Contains(result.Message, "a person") {
					t.Fatalf("result %+v, want one that says %q once", result, tc.says)
				}
				want, power := []string{"GracefulShutdown", "On"}, "On"
				if tc.forced {
					want, power = append(want, "ForceOff"), "Off"
				}
				if _, resets := labRequests(r.bmc); !slices.Equal(resets, want) || r.bmc.power() != power {
					t.Fatalf("resets %v, power %s, want %v and %s; %s", resets, r.bmc.power(), want, power, result.Message)
				}
			})
		}
	}
}
