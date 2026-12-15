package redfishwork

import (
	"context"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// imageWait is how long the fake image keeps the worker waiting: 60 polls.
const imageWait = 300 * time.Millisecond

// systemReadShare is the most System reads one install, wipe or burn-in may
// spend besides its wait for the image. One AMI MegaRAC build stops serving
// the System after about 780.
const systemReadShare = 60

// lingers has the server's image run for imageWait before finish, and returns
// where it records how many System reads the second half of that wait took. The
// first half is for what the worker does while the image starts.
func lingers(lab *installLab, image func(*installLab)) *int64 {
	reads := new(int64)
	lab.installer = func(l *installLab) {
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			now := time.Now().UTC()
			s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
			if s.BurnIn != nil {
				began := now.Add(-61 * time.Second)
				s.BurnIn.State, s.BurnIn.RunStartedAt, s.BurnIn.LastStatusAt = httpsboot.BurnInRunning, &began, &now
				return
			}
			s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
		})
		time.Sleep(imageWait / 2)
		before := l.systemReads.Load()
		time.Sleep(imageWait / 2)
		*reads = l.systemReads.Load() - before
		image(l)
	}
	return reads
}

func TestWaitingForAnImageSpendsFewSystemReads(t *testing.T) {
	for name, start := range map[string]func(*testing.T, time.Duration) (*installLab, *int64, func() (ops.Phase, string)){
		"install": func(t *testing.T, every time.Duration) (*installLab, *int64, func() (ops.Phase, string)) {
			r := newInstallRun(t)
			r.worker.PowerPoll = every
			return r.bmc, lingers(r.bmc, installs), func() (ops.Phase, string) {
				result, _ := r.run(t)
				return result.Phase, result.Message
			}
		},
		"wipe": func(t *testing.T, every time.Duration) (*installLab, *int64, func() (ops.Phase, string)) {
			r := newWipeTest(t)
			r.worker.Boot.PowerPoll = every
			return r.bmc, lingers(r.bmc, r.bmc.installer), func() (ops.Phase, string) {
				result, _ := r.run(t)
				return result.Phase, result.Message
			}
		},
		"burn-in": func(t *testing.T, every time.Duration) (*installLab, *int64, func() (ops.Phase, string)) {
			r := newBurnInTest(t)
			r.worker.Boot.PowerPoll = every
			return r.bmc, lingers(r.bmc, r.bmc.installer), func() (ops.Phase, string) {
				result, _ := r.run(t)
				return result.Phase, result.Message
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			lab, waiting, run := start(t, time.Hour)
			if phase, message := run(); phase != ops.PhaseSucceeded {
				t.Fatalf("%s: %s", phase, message)
			}
			if *waiting != 0 {
				t.Errorf("%d System reads while the image ran between power polls, want none", *waiting)
			}
			if total := lab.systemReads.Load(); total > systemReadShare {
				t.Errorf("%d System reads besides the wait for the image, want at most %d", total, systemReadShare)
			} else {
				t.Logf("%d System reads besides the wait for the image", total)
			}
		})
	}
}

// A server that powers off while its image runs is noticed at the next power
// poll, not at the end of the window.
func TestAnImageWaitNoticesAPowerOffAtTheNextPowerPoll(t *testing.T) {
	started := func(s *httpsboot.WindowStatus) {
		now := time.Now().UTC()
		s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
		if s.BurnIn != nil {
			s.BurnIn.State, s.BurnIn.LastStatusAt = httpsboot.InstallerStarted, &now
			return
		}
		s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
	}
	running := func(s *httpsboot.WindowStatus) {
		started(s)
		began := time.Now().UTC()
		s.BurnIn.State, s.BurnIn.RunStartedAt = httpsboot.BurnInRunning, &began
	}
	const every, grace = 100 * time.Millisecond, 20 * time.Millisecond
	for name, test := range map[string]struct {
		image func(*httpsboot.WindowStatus)
		start func(*testing.T) (*installLab, *HTTPSInstall, func() (ops.Phase, string))
		want  string
	}{
		"install": {started, func(t *testing.T) (*installLab, *HTTPSInstall, func() (ops.Phase, string)) {
			r := newInstallRun(t)
			return r.bmc, &r.worker, func() (ops.Phase, string) { result, _ := r.run(t); return result.Phase, result.Message }
		}, "the server powered off before the installer reported the disk written"},
		"wipe": {started, func(t *testing.T) (*installLab, *HTTPSInstall, func() (ops.Phase, string)) {
			r := newWipeTest(t)
			return r.bmc, r.worker.Boot, func() (ops.Phase, string) { result, _ := r.run(t); return result.Phase, result.Message }
		}, "the server powered off before the installer reported the wipe"},
		"burn-in before it runs": {started, func(t *testing.T) (*installLab, *HTTPSInstall, func() (ops.Phase, string)) {
			r := newBurnInTest(t)
			return r.bmc, r.worker.Boot, func() (ops.Phase, string) { result, _ := r.run(t); return result.Phase, result.Message }
		}, "the server powered off before the burn-in image reported running"},
		"burn-in while it runs": {running, func(t *testing.T) (*installLab, *HTTPSInstall, func() (ops.Phase, string)) {
			r := newBurnInTest(t)
			return r.bmc, r.worker.Boot, func() (ops.Phase, string) { result, _ := r.run(t); return result.Phase, result.Message }
		}, "the server powered off without a burn-in verdict"},
	} {
		t.Run(name, func(t *testing.T) {
			lab, worker, run := test.start(t)
			worker.PowerPoll, worker.OffGrace = every, grace
			var off time.Time
			lab.installer = func(l *installLab) {
				l.endpoint.change(l.key, test.image)
				time.Sleep(imageWait)
				off = time.Now()
				l.powerOff()
			}
			phase, message := run()
			if phase != ops.PhaseFailed || !strings.Contains(message, test.want) {
				t.Fatalf("%s: %s", phase, message)
			}
			if took := time.Since(off); took > 10*(every+grace) {
				t.Fatalf("the power off took %s to notice with power read every %s", took, every)
			}
		})
	}
}

func TestPowerWatchReadsAgainWheneverThePowerMatters(t *testing.T) {
	r := newInstallRun(t)
	now := time.Unix(1000, 0)
	fail := false
	r.bmc.unrendered = func() bool { return fail }
	r.bmc.lab.power = "On"
	prepared, refusal := r.runner.Access.Prepare(context.Background(), r.work)
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	watch := &powerWatch{connection: prepared.(*site.RedfishConnection), now: func() time.Time { return now }, every: 30 * time.Second}
	r.bmc.systemReads.Store(0)
	expect := func(step string, due bool, state string, reads int64) {
		t.Helper()
		power, err := watch.read(context.Background(), due)
		if (err != nil) != (state == "") || power.State != state {
			t.Fatalf("%s: power %q, error %v, want %q", step, power.State, err, state)
		}
		if got := r.bmc.systemReads.Swap(0); got != reads {
			t.Fatalf("%s: %d System reads, want %d", step, got, reads)
		}
	}
	expect("first", false, "On", 1)
	now = now.Add(30*time.Second - time.Nanosecond)
	expect("within the interval", false, "On", 0)
	expect("the image is done", true, "On", 1)
	now = now.Add(30 * time.Second)
	expect("after the interval", false, "On", 1)
	r.bmc.powerOff()
	now = now.Add(30 * time.Second)
	expect("powered off", false, "Off", 1)
	expect("still off", false, "Off", 1)
	fail = true
	expect("unreadable", false, "", 1)
	expect("still unreadable", false, "", 1)
	fail = false
	expect("readable again", false, "Off", 1)
}
