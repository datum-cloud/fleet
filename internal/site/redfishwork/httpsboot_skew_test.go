package redfishwork

import (
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// The boot endpoint and the site roll at different moments, so for a while
// one runs the build before the other. These tests hold the server in the
// state that needs the most writes, powered on with no boot root, and
// require that a run during the skew is refused with nothing sent to the
// BMC, and that the next run passes once both sides run one build, with
// nothing reset by hand in between.

var (
	earlierBuildLoader    = "sha256:" + strings.Repeat("3", 64)
	earlierBuildInstaller = "sha256:" + strings.Repeat("8", 64)
	earlierBuildBurnIn    = "sha256:" + strings.Repeat("9", 64)
)

// admitAgain admits a new installation of the same server, as staff create
// one after a refusal.
func (r *installRun) admitAgain(uid string) {
	snapshot := r.work.Snapshot
	r.work = assignment(r.bmc.lab, "DeviceInstallation", uid, r.work.Fence+1, r.spec)
	r.work.Snapshot = snapshot
	r.work.Deadline = time.Now().Add(custody.ServiceInstallationDeadline)
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
}

func TestHTTPSInstallBuildSkewIsRefusedBeforeAnyWriteAndClears(t *testing.T) {
	for name, skew := range map[string]struct {
		// during puts one side on the earlier build, and after rolls it.
		during, after func(*installRun)
		reason, says  string
		opens         int
	}{
		"the endpoint still serves the earlier loader": {
			func(r *installRun) { r.endpoint.loader = earlierBuildLoader }, func(r *installRun) { r.endpoint.loader = diagLoader },
			custody.ReasonTargetUnsupported, "the boot endpoint serves another loader than this site's build expects: the endpoint and the site run different builds", 0},
		"the endpoint still serves the earlier installer": {
			func(r *installRun) { r.endpoint.installer = earlierBuildInstaller }, func(r *installRun) { r.endpoint.installer = installInstaller },
			custody.ReasonMediaWindowRefused, "the boot endpoint serves another installer than this site's build expects: the endpoint and the site run different builds", 1},
		"the site still expects the earlier loader": {
			func(r *installRun) { r.worker.LoaderDigest = earlierBuildLoader }, func(r *installRun) { r.worker.LoaderDigest = diagLoader },
			custody.ReasonTargetUnsupported, "the boot endpoint serves another loader than this site's build expects", 0},
		"the site still expects the earlier installer": {
			func(r *installRun) { r.worker.InstallerDigest = earlierBuildInstaller }, func(r *installRun) { r.worker.InstallerDigest = installInstaller },
			custody.ReasonMediaWindowRefused, "the boot endpoint serves another installer than this site's build expects", 1},
		"the site's settings contradict its build": {
			func(r *installRun) { r.worker.Refuse = "a setting asserts another build" }, func(r *installRun) { r.worker.Refuse = "" },
			ReasonUnsupportedTarget, "a setting asserts another build", 0},
		"the site's build and settings name no digest": {
			func(r *installRun) {
				r.worker.LoaderDigest, r.worker.InstallerDigest, r.worker.Refuse = "", "", "this site's image carries no boot digests"
				r.endpoint.loader, r.endpoint.installer = "", ""
			},
			func(r *installRun) {
				r.worker.LoaderDigest, r.worker.InstallerDigest, r.worker.Refuse = diagLoader, installInstaller, ""
				r.endpoint.loader, r.endpoint.installer = diagLoader, installInstaller
			},
			ReasonUnsupportedTarget, "this site's image carries no boot digests", 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.ShutdownWait = 50 * time.Millisecond
			r.bmc.certificate, r.bmc.requireOwner, r.bmc.lab.power = false, true, "On"
			skew.during(r)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != skew.reason || !strings.Contains(result.Message, skew.says) {
				t.Fatalf("during the skew: %+v", result)
			}
			patches, resets := r.bootRequests()
			if len(patches) != 0 || len(resets) != 0 || len(r.enrollments()) != 0 {
				t.Fatalf("the refused install wrote to the BMC: %d boot PATCHes, resets %v, %d certificate POSTs", len(patches), resets, len(r.enrollments()))
			}
			if opens, _ := r.endpoint.counts(); opens != skew.opens {
				t.Fatalf("%d window opens", opens)
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("the refused install left a window open")
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("the refused install kept its report token")
			}
			if r.bmc.power() != "On" {
				t.Fatalf("the refused install left the server %s", r.bmc.power())
			}
			skew.after(r)
			r.admitAgain("after-the-roll")
			if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
				t.Fatalf("once both run one build: %+v", result)
			}
		})
	}
}

// An image names no installer, so one installation's inputs install on a
// site whatever installer that site's build runs.
func TestHTTPSInstallDoesNotDependOnTheSitesInstaller(t *testing.T) {
	for name, installer := range map[string]string{"the build the image was published under": installInstaller, "a later build": "sha256:" + strings.Repeat("7", 64)} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			if r.spec.Image.Digest == installer {
				t.Fatal("the installation's image names the site's installer")
			}
			r.worker.InstallerDigest, r.endpoint.installer = installer, installer
			if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
				t.Fatalf("on a site whose installer is %s: %+v", installer, result)
			}
			if request := r.endpoint.requests[r.bmc.key]; request.InstallerDigest != installer {
				t.Fatalf("the window names installer %q, not the site's own", request.InstallerDigest)
			}
		})
	}
}

func TestHTTPSBurnInBuildSkewIsRefusedBeforeAnyWriteAndClears(t *testing.T) {
	for name, skew := range map[string]struct {
		during, after func(*burnInTest)
		reason, says  string
	}{
		// The plan pins the image of the build staff wrote it for.
		"the endpoint still serves the earlier burn-in image": {
			func(r *burnInTest) { r.endpoint.burnIn = earlierBuildBurnIn }, func(r *burnInTest) { r.endpoint.burnIn = burnInImage },
			custody.ReasonMediaWindowRefused, "the site's boot endpoint serves another burn-in image than the plan pins"},
		"the endpoint still serves the earlier loader": {
			func(r *burnInTest) { r.endpoint.loader = earlierBuildLoader }, func(r *burnInTest) { r.endpoint.loader = diagLoader },
			custody.ReasonTargetUnsupported, "the endpoint and the site run different builds"},
		"the site still expects the earlier loader": {
			func(r *burnInTest) { r.worker.Boot.LoaderDigest = earlierBuildLoader }, func(r *burnInTest) { r.worker.Boot.LoaderDigest = diagLoader },
			custody.ReasonTargetUnsupported, "the endpoint and the site run different builds"},
		"the site's build and settings name no digest": {
			func(r *burnInTest) {
				r.worker.Boot.LoaderDigest, r.worker.Boot.Refuse, r.endpoint.loader = "", "this site's image carries no boot digests", ""
			},
			func(r *burnInTest) {
				r.worker.Boot.LoaderDigest, r.worker.Boot.Refuse, r.endpoint.loader = diagLoader, "", diagLoader
			},
			site.ReasonUnsupportedKind, "this site's image carries no boot digests"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBurnInTest(t)
			r.bmc.lab.power, r.bmc.certificate = "On", false
			skew.during(r)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != skew.reason || !strings.Contains(result.Message, skew.says) {
				t.Fatalf("during the skew: %+v", result)
			}
			if r.writes() != 0 || r.bmc.power() != "On" {
				t.Fatalf("the refused burn-in made %d BMC writes and left the server %s", r.writes(), r.bmc.power())
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("the refused burn-in left a window open")
			}
			skew.after(r)
			fence := r.work.Fence + 1
			r.reassign(t, r.spec)
			r.work.Operation.Name, r.work.Fence = "alloc-example-after-the-roll", fence
			r.bmc.lab.operation, r.bmc.key = r.work.Key(), httpsboot.WindowKey(r.work.Key())
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || r.bmc.power() != "Off" {
				t.Fatalf("once both run one build: %+v, the server %s", result, r.bmc.power())
			}
		})
	}
}
