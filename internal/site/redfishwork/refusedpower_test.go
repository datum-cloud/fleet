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
	run      func(*testing.T) custody.SiteResult
}

func refusedPowerKinds() map[string]func(*testing.T) refusedPower {
	return map[string]func(*testing.T) refusedPower{
		"release wipe": func(t *testing.T) refusedPower {
			r := newReleaseTest(t)
			return refusedPower{r.bmc, r.endpoint, r.worker.Boot, r.finish}
		},
		"disk wipe": func(t *testing.T) refusedPower {
			r := newWipeTest(t)
			return refusedPower{r.bmc, r.endpoint, r.worker.Boot, func(t *testing.T) custody.SiteResult { result, _ := r.run(t); return result }}
		},
		"burn-in": func(t *testing.T) refusedPower {
			r := newBurnInTest(t)
			return refusedPower{r.bmc, r.endpoint, r.worker.Boot, func(t *testing.T) custody.SiteResult { result, _ := r.run(t); return result }}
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
			"the server reads off again, which this worker did not do"},
		"reset by someone": {refused, func(_ *installLab, c *resetClock) { c.move() }, []string{"On"}, "On", custody.ReasonMediaWindowRefused,
			"something else reset the server since, so it was left as it is"},
		"a person's boot override": {refused, func(l *installLab, _ *resetClock) {
			l.diagBMC.mu.Lock()
			l.set("Once", "BiosSetup", nil)
			l.diagBMC.mu.Unlock()
		}, []string{"On"}, "On", custody.ReasonMediaWindowRefused, "a boot override Fleet did not arm"},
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
