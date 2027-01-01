package redfishwork

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
)

func labRequests(l *installLab) (patches []map[string]json.RawMessage, resets []string) {
	l.diagBMC.mu.Lock()
	defer l.diagBMC.mu.Unlock()
	return slices.Clone(l.patches), slices.Clone(l.resets)
}

// armPatches are the Boot PATCHes that armed the one-time HTTP boot.
func armPatches(patches []map[string]json.RawMessage) int {
	n := 0
	for _, patch := range patches {
		if string(patch["BootSourceOverrideEnabled"]) == `"Once"` {
			n++
		}
	}
	return n
}

func TestArmsOnPicksTheModeFromWhatTheBMCReports(t *testing.T) {
	restart := []string{"On", "ForceOff", "ForceRestart"}
	for name, test := range map[string]struct {
		settings redfish.BootSettings
		offers   []string
		want     bool
	}{
		"off-reported":         {redfish.BootSettings{PowerState: "Off", URIState: redfish.URINull}, restart, false},
		"off-hidden":           {redfish.BootSettings{PowerState: "Off", URIState: redfish.URIAbsent}, restart, true},
		"off-hidden-no-on":     {redfish.BootSettings{PowerState: "Off", URIState: redfish.URIAbsent}, []string{"ForceOff", "ForceRestart"}, false},
		"off-hidden-no-reboot": {redfish.BootSettings{PowerState: "Off", URIState: redfish.URIAbsent}, []string{"On", "ForceOff"}, false},
		"on-reported":          {redfish.BootSettings{PowerState: "On", URIState: redfish.URINull}, restart, false},
		"on-graceful-only":     {redfish.BootSettings{PowerState: "On", URIState: redfish.URIEmpty}, []string{"On", "GracefulRestart"}, false},
		"on-no-restart":        {redfish.BootSettings{PowerState: "On", URIState: redfish.URINull}, []string{"On", "GracefulShutdown"}, false},
		"on-hidden":            {redfish.BootSettings{PowerState: "On", URIState: redfish.URIAbsent}, restart, false},
		"no-power-state":       {redfish.BootSettings{URIState: redfish.URINull}, restart, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := armsOn(test.settings, test.offers); got != test.want {
				t.Fatalf("armsOn = %v, want %v", got, test.want)
			}
		})
	}
	if kind := restartType([]string{"GracefulRestart", "ForceRestart"}); kind != "ForceRestart" {
		t.Fatalf("restart type %q", kind)
	}
	if kind := restartType([]string{"On", "GracefulRestart"}); kind != "GracefulRestart" {
		t.Fatalf("restart type %q", kind)
	}
}

// newArmOnInstall is an install run on a BMC that hides HttpBootUri while
// the server is off, with the install's steps in a flow that arms on as the
// wipes and the burn-in do. The install itself never arms on; these runs
// test the steps the flows share, with the install's harness.
func newArmOnInstall(t *testing.T) *installRun {
	t.Helper()
	r := newInstallRun(t)
	flow := installFlow
	flow.armOn = true
	r.worker.flow = &flow
	r.bmc.likeAST2600()
	r.worker.ArmReady = 5 * time.Second
	r.worker.ShutdownWait = 300 * time.Millisecond
	// The power on with no override boots the OS already on the disk, which
	// holds no report token for this window: only the installed OS reports.
	var wrote atomic.Bool
	if installer := r.bmc.installer; installer != nil {
		r.bmc.installer = func(l *installLab) { wrote.Store(true); installer(l) }
	}
	if disk := r.bmc.disk; disk != nil {
		r.bmc.disk = func(l *installLab) {
			if wrote.Load() {
				disk(l)
			}
		}
	}
	return r
}

// TestHTTPSInstallArmsInThePowerStateTheBMCReportsIn runs an install on a
// BMC that hides HttpBootUri while the server is off and on one that does
// not, from each power state. A server found on is powered off as before
// and read again. A BMC that hides the URI with the server off is armed
// with the server on and restarted; one that reports it is armed off as
// before, also when it offers a restart.
func TestHTTPSInstallArmsInThePowerStateTheBMCReportsIn(t *testing.T) {
	for name, test := range map[string]struct {
		setup   func(*installRun)
		resets  []string
		journal []string
		absent  []string
	}{
		"hidden-found-off": {setup: func(r *installRun) {}, resets: []string{"On", "ForceRestart", "On"},
			journal: []string{stepInstallArm + armPowerOnSuffix, stepInstallRestore + uriHidden, stepInstallRestore + uriClearedOn},
			absent:  []string{stepInstallPowerOff}},
		"hidden-found-on": {setup: func(r *installRun) { r.bmc.lab.power = "On" }, resets: []string{"GracefulShutdown", "On", "ForceRestart", "On"},
			journal: []string{stepInstallPowerOff, stepInstallArm + armPowerOnSuffix, stepInstallRestore + uriHidden, stepInstallRestore + uriClearedOn}},
		"hidden-graceful-restart": {setup: func(r *installRun) {
			r.bmc.resetTypes = []string{"On", "ForceOff", "GracefulShutdown", "GracefulRestart"}
		}, resets: []string{"On", "GracefulRestart", "On"}, journal: []string{stepInstallArm + armPowerOnSuffix}},
		// A BMC that reports HttpBootUri with the server off is armed off,
		// also when it offers a restart.
		"reported-found-off": {setup: func(r *installRun) {
			r.bmc.hideURIOff = false
			r.bmc.uri = json.RawMessage(`""`)
		}, resets: []string{"On", "On"}, absent: []string{stepInstallArm + armPowerOnSuffix, stepInstallRestore + uriHidden}},
		// A server found on whose BMC reports HttpBootUri with it off is
		// shut down and armed off, as before, though the BMC offers a
		// restart.
		"reported-found-on": {setup: func(r *installRun) {
			r.bmc.hideURIOff = false
			r.bmc.lab.power = "On"
		}, resets: []string{"GracefulShutdown", "On", "On"}, journal: []string{stepInstallPowerOff}, absent: []string{stepInstallArm + armPowerOnSuffix, stepInstallRestore + uriHidden}},
		// With no restart offered, a server found on is powered off and
		// armed off, as before.
		"reported-found-on-no-restart": {setup: func(r *installRun) {
			r.bmc.hideURIOff = false
			r.bmc.lab.power = "On"
			r.bmc.resetTypes = []string{"On", "ForceOff", "GracefulShutdown"}
		}, resets: []string{"GracefulShutdown", "On", "On"}, journal: []string{stepInstallPowerOff}, absent: []string{stepInstallArm + armPowerOnSuffix}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newArmOnInstall(t)
			test.setup(r)
			var armedWith []string
			r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
				if enabled == "Once" {
					armedWith = append(armedWith, r.bmc.labPower())
				}
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			patches, resets := r.bootRequests()
			if !slices.Equal(resets, test.resets) || armPatches(patches) != 1 {
				t.Fatalf("resets %v, %d arms", resets, armPatches(patches))
			}
			wantPower := "Off"
			if slices.Contains(resets, "ForceRestart") || slices.Contains(resets, "GracefulRestart") {
				wantPower = "On"
			}
			if !slices.Equal(armedWith, []string{wantPower}) {
				t.Fatalf("armed with the server %v, want %s", armedWith, wantPower)
			}
			journal := r.journal(t)
			for _, step := range test.journal {
				if !slices.Contains(journal, step) {
					t.Fatalf("journal %v has no %s", journal, step)
				}
			}
			for _, step := range test.absent {
				if slices.Contains(journal, step) {
					t.Fatalf("journal %v has %s", journal, step)
				}
			}
			restored := func(name string) bool { return strings.HasPrefix(name, stepInstallRestore) }
			if names := stepNames(evidence); !slices.Contains(names, stepInstallPowerOn) || !slices.ContainsFunc(names, restored) {
				t.Fatalf("evidence steps %q", names)
			}
			if !r.restored() {
				t.Fatalf("the boot settings were left %s %s %s", r.bmc.enabled, r.bmc.target, r.bmc.uri)
			}
			if strings.Contains(result.Message, "leaves HttpBootUri out") {
				t.Fatalf("the install says the URI stayed: %s", result.Message)
			}
		})
	}
}

// TestHTTPSInstallRefusesAnHTTPBootURIItCannotArm refuses, before any
// effect, a BMC that reports no HttpBootUri with the server on, and one that
// hides it with the server off and offers no restart to arm it on with.
func TestHTTPSInstallRefusesAnHTTPBootURIItCannotArm(t *testing.T) {
	for name, test := range map[string]struct {
		setup   func(*installRun)
		message string
	}{
		"absent-while-on": {func(r *installRun) { r.bmc.lab.power, r.bmc.noURI = "On", true }, "the system does not report HttpBootUri, even with the server on"},
		"absent-while-on-never-armed-on": {func(r *installRun) {
			r.bmc.lab.power, r.bmc.noURI, r.bmc.resetTypes = "On", true, []string{"On", "ForceOff"}
		}, "the system does not report HttpBootUri, even with the server on"},
		"hidden-no-restart":       {func(r *installRun) { r.bmc.resetTypes = []string{"On", "ForceOff", "GracefulShutdown"} }, "does not report HttpBootUri while the server is off"},
		"hidden-pending-override": {func(r *installRun) { r.bmc.enabled, r.bmc.target = "Once", "Pxe" }, "another boot override or HTTP boot URI is pending"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newArmOnInstall(t)
			test.setup(r)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || !strings.Contains(result.Message, test.message) {
				t.Fatalf("%+v", result)
			}
			if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 || len(r.enrollments()) != 0 {
				t.Fatalf("%d PATCHes, resets %v, %d certificate POSTs", len(patches), resets, len(r.enrollments()))
			}
			if opens, _ := r.endpoint.counts(); opens != 0 {
				t.Fatalf("%d window opens", opens)
			}
		})
	}
}

// TestHTTPSInstallRefusesABMCThatHidesTheURIWhileOff is the install on a
// BMC that hides HttpBootUri while the server is off. It never arms on: the
// power on would boot the OS on the disk and the restart reset it, while the
// customer's other disks hold data. Found off, it is refused with nothing
// sent; found on, it is powered off as before, read again and refused with
// nothing armed.
func TestHTTPSInstallRefusesABMCThatHidesTheURIWhileOff(t *testing.T) {
	for name, test := range map[string]struct {
		power  string
		resets []string
	}{
		"found-off": {"Off", nil},
		"found-on":  {"On", []string{"GracefulShutdown"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.likeAST2600()
			r.worker.ShutdownWait = 300 * time.Millisecond
			r.bmc.lab.power = test.power
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || !strings.HasPrefix(result.Message, hidesURIOff) {
				t.Fatalf("%+v", result)
			}
			patches, resets := r.bootRequests()
			if armPatches(patches) != 0 || !slices.Equal(resets, test.resets) {
				t.Fatalf("%d arms, resets %v", armPatches(patches), resets)
			}
			if slices.Contains(r.journal(t), stepInstallArm+armPowerOnSuffix) {
				t.Fatalf("journal %v", r.journal(t))
			}
		})
	}
}

// TestHTTPSInstallArmedOnFailsWithoutARestart covers the arm sent with the
// server on: a precondition that no longer holds sends nothing, an arm
// whose answer is lost is unknown, and neither restarts the server. The
// undo clears what the arm may have left, with the server on, so the BMC
// shows the URI.
func TestHTTPSInstallArmedOnFailsWithoutARestart(t *testing.T) {
	for name, test := range map[string]struct {
		setup   func(*installRun)
		reason  string
		prefix  string
		patches int
	}{
		"settings-changed": {func(r *installRun) {
			r.bmc.beforePatch = func(d *diagBMC, enabled string) {
				if enabled == "Once" {
					d.set("Once", "Pxe", nil)
				}
			}
		}, ReasonUnsupportedTarget, "the boot settings changed between the guarded read and the arm", 1},
		"powered-off-before-arm": {func(r *installRun) {
			r.endpoint.onRead = func(read int) {
				if read == 2 {
					r.bmc.powerOff()
				}
			}
		}, ReasonUnsupportedTarget, "the server powered off after the boot settings were recorded with it on; the arm was not sent", 0},
		"answer-lost": {func(r *installRun) { r.bmc.armFault = "drop" }, custody.ReasonStepFailed, "the HTTP boot arm was sent and its outcome is unknown", 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newArmOnInstall(t)
			test.setup(r)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != test.reason || !strings.HasPrefix(result.Message, test.prefix) {
				t.Fatalf("%+v", result)
			}
			// The one power on is the one that let the BMC show the URI.
			patches, resets := r.bootRequests()
			if armPatches(patches) != test.patches || slices.ContainsFunc(resets, isRestart) || !slices.Equal(slices.DeleteFunc(slices.Clone(resets), func(s string) bool { return s != "On" }), []string{"On"}) {
				t.Fatalf("%d arms, resets %v", armPatches(patches), resets)
			}
			if name != "settings-changed" && !r.restored() {
				t.Fatalf("the boot settings were left %s %s %s", r.bmc.enabled, r.bmc.target, r.bmc.uri)
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("the failed install left its window open")
			}
		})
	}
}

// TestHTTPSInstallResumesBetweenTheArmAndTheRestart is a worker stopped
// right after the BMC took the arm, and one stopped after the BMC took the
// restart and before its answer arrived. The resumed worker observes the
// arm and the restart and never sends either again.
func TestHTTPSInstallResumesBetweenTheArmAndTheRestart(t *testing.T) {
	t.Run("after-the-arm", func(t *testing.T) {
		r := newArmOnInstall(t)
		r.stopAfterPatch(t, "Once")
		if _, resets := r.bootRequests(); slices.ContainsFunc(resets, isRestart) {
			t.Fatalf("the stopped worker restarted the server: %v", resets)
		}
		result, _ := r.run(t)
		patches, resets := r.bootRequests()
		if result.Phase != ops.PhaseSucceeded || armPatches(patches) != 1 || !slices.Equal(resets, []string{"On", "ForceRestart", "On"}) {
			t.Fatalf("%+v after %d arms and resets %v", result, armPatches(patches), resets)
		}
	})
	t.Run("restart-answer-lost", func(t *testing.T) {
		r := newArmOnInstall(t)
		ctx, cancel := context.WithCancel(context.Background())
		var once sync.Once
		r.bmc.resetStatus = map[string]int{"ForceRestart": http.StatusGatewayTimeout}
		r.bmc.resetApplied = map[string]bool{"ForceRestart": true}
		r.bmc.onReset = func(kind string) {
			if kind == "ForceRestart" {
				// The firmware takes the one-time boot as the answer is lost.
				r.bmc.diagBMC.mu.Lock()
				r.bmc.set("Disabled", "UefiHttp", nil)
				r.bmc.diagBMC.mu.Unlock()
				once.Do(cancel)
			}
		}
		if _, err := r.runWith(ctx); err == nil {
			t.Fatal("a stopped worker stored a result")
		}
		r.bmc.onReset = nil
		result, _ := r.run(t)
		patches, resets := r.bootRequests()
		if result.Phase != ops.PhaseSucceeded || armPatches(patches) != 1 || !slices.Equal(resets, []string{"On", "ForceRestart", "On"}) {
			t.Fatalf("%+v after %d arms and resets %v", result, armPatches(patches), resets)
		}
	})
	t.Run("restart-override-changed", func(t *testing.T) {
		// The restart's answer is lost and the override then reads set to
		// another target, as a person's change leaves it. That is not a
		// consumed HTTP boot, so the restart is not shown taken.
		r := newArmOnInstall(t)
		ctx, cancel := context.WithCancel(context.Background())
		var once sync.Once
		r.bmc.resetStatus = map[string]int{"ForceRestart": http.StatusGatewayTimeout}
		r.bmc.onReset = func(kind string) {
			if kind == "ForceRestart" {
				r.bmc.diagBMC.mu.Lock()
				r.bmc.set("Disabled", "Pxe", nil)
				r.bmc.diagBMC.mu.Unlock()
				once.Do(cancel)
			}
		}
		if _, err := r.runWith(ctx); err == nil {
			t.Fatal("a stopped worker stored a result")
		}
		r.bmc.onReset = nil
		result, _ := r.run(t)
		_, resets := r.bootRequests()
		if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "was sent and was not shown taken") ||
			!slices.Equal(resets, []string{"On", "ForceRestart"}) {
			t.Fatalf("%+v after resets %v", result, resets)
		}
	})
	t.Run("restart-unobserved", func(t *testing.T) {
		// The BMC lost the restart: the override stays armed and nothing
		// is fetched. The resumed worker cannot show the restart taken and
		// does not send it again.
		r := newArmOnInstall(t)
		ctx, cancel := context.WithCancel(context.Background())
		var once sync.Once
		r.bmc.resetStatus = map[string]int{"ForceRestart": http.StatusGatewayTimeout}
		r.bmc.onReset = func(kind string) {
			if kind == "ForceRestart" {
				once.Do(cancel)
			}
		}
		if _, err := r.runWith(ctx); err == nil {
			t.Fatal("a stopped worker stored a result")
		}
		r.bmc.onReset = nil
		result, _ := r.run(t)
		_, resets := r.bootRequests()
		if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "was sent and was not shown taken") ||
			!slices.Equal(resets, []string{"On", "ForceRestart"}) {
			t.Fatalf("%+v after resets %v", result, resets)
		}
		if !r.restored() {
			t.Fatalf("the boot settings were left %s %s %s", r.bmc.enabled, r.bmc.target, r.bmc.uri)
		}
	})
}

// TestHTTPSInstallClearsAnArmTheBMCTookInPart is a BMC that, like the one
// that hides HttpBootUri just after a power off, still reports it with the
// server off and takes only BootSourceOverrideEnabled of an arm sent then.
// The arm's outcome is unknown, the message says what the read back shows,
// and the undo clears that override as the run's own.
func TestHTTPSInstallClearsAnArmTheBMCTookInPart(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.partialOff = true
	r.bmc.resetTypes = []string{"On", "ForceOff", "GracefulShutdown", "ForceRestart"}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed ||
		!strings.HasPrefix(result.Message, `the HTTP boot arm was sent and its outcome is unknown: the BMC accepted it, and a read right after it shows BootSourceOverrideEnabled "Once", BootSourceOverrideTarget "None"`) ||
		!strings.Contains(result.Message, "reports HttpBootUri only while the server is on") {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); len(resets) != 0 {
		t.Fatalf("resets %v", resets)
	}
	if strings.Contains(result.Message, "could not be shown cleared") || !r.restored() {
		t.Fatalf("the boot settings were left %s %s %s: %s", r.bmc.enabled, r.bmc.target, r.bmc.uri, result.Message)
	}
	if !slices.Contains(r.journal(t), stepInstallArm+armReadBack) {
		t.Fatalf("journal %v", r.journal(t))
	}
}

// TestHTTPSInstallPowersOffAServerItCouldNotArmOn is a server powered on to
// be armed on whose BMC never shows HttpBootUri: the run is refused and the
// server is forced off again.
func TestHTTPSInstallPowersOffAServerItCouldNotArmOn(t *testing.T) {
	r := newArmOnInstall(t)
	withResetClock(r.bmc)
	r.worker.ArmReady = 100 * time.Millisecond
	r.bmc.noURI = true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || !strings.Contains(result.Message, "the BMC still does not report HttpBootUri") ||
		!strings.Contains(result.Message, "powered it off again") || strings.Contains(result.Message, "before failing") {
		t.Fatalf("%+v", result)
	}
	if patches, resets := r.bootRequests(); len(patches) != 0 || !slices.Equal(resets, []string{"On", "ForceOff"}) || r.bmc.power() != "Off" {
		t.Fatalf("%d PATCHes, resets %v, power %s", len(patches), resets, r.bmc.power())
	}
	if opens, _ := r.endpoint.counts(); opens != 0 {
		t.Fatalf("%d window opens", opens)
	}
}

// TestADiskWipeArmsOnAndSaysWhenItCannotShowTheURICleared runs two disk
// wipes on a BMC that hides HttpBootUri while the server is off. The first
// ends with the server off, so it can show the override disabled but not
// the URI cleared, and says so. The second clears that URI as an earlier
// Fleet run's once it has powered the server on.
func TestADiskWipeArmsOnAndSaysWhenItCannotShowTheURICleared(t *testing.T) {
	r := newWipeTest(t)
	r.bmc.likeAST2600()
	r.worker.Boot.ArmReady = 5 * time.Second
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, "leaves HttpBootUri out of the System while the server is off") {
		t.Fatalf("%+v", result)
	}
	if _, resets := labRequests(r.bmc); !slices.Equal(resets, []string{"On", "ForceRestart"}) || r.bmc.power() != "Off" {
		t.Fatalf("resets %v, power %s", resets, r.bmc.power())
	}
	r.reassignKeeping("wipe-again", 2)
	result, _ = r.run(t)
	if result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, "Fleet cleared an HTTP boot override and URI an earlier Fleet run had left") {
		t.Fatalf("%+v", result)
	}
}

func (r *wipeTest) reassignKeeping(name string, fence int64) {
	extra := r.work.Snapshot.Extra
	r.work = assignment(r.bmc.lab, "DeviceDiskWipe", name, fence, r.spec)
	r.work.Snapshot.Extra = extra
	r.work.Deadline = time.Now().Add(custody.DiskWipeDeadline)
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
}

// TestAReleaseWipeArmsOnAndRestoresWithTheServerOn runs the release wipe
// on a BMC that hides HttpBootUri while the server is off. Its restore runs
// while the eraser waits, with the server on, so the URI is shown cleared.
func TestAReleaseWipeArmsOnAndRestoresWithTheServerOn(t *testing.T) {
	r := newReleaseTest(t)
	r.bmc.likeAST2600()
	r.worker.Boot.ArmReady = 5 * time.Second
	result := r.finish(t)
	r.requireProven(t, result)
	if strings.Contains(result.Message, "leaves HttpBootUri out") {
		t.Fatalf("the release wipe says the URI stayed: %s", result.Message)
	}
	patches, resets := labRequests(r.bmc)
	if armPatches(patches) != 1 || len(resets) < 2 || !slices.Equal(resets[:2], []string{"On", "ForceRestart"}) {
		t.Fatalf("%d arms, resets %v", armPatches(patches), resets)
	}
}
