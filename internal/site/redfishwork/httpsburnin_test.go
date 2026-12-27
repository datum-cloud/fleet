package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

const burnInImage = "sha256:7777777777777777777777777777777777777777777777777777777777777777"

// burnInRun is one burn-in against the fake BMC and the fake endpoint. The
// lab's installer plays the burn-in image.
type burnInTest struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	runner   *site.Runner
	worker   HTTPSBurnIn
	spec     ops.DeviceCommissioningSpec
	work     site.Assignment
	// restoredWhileRunning is set by the image when the boot settings read
	// restored before it reports.
	restoredWhileRunning bool
	// writesAtOpen counts the BMC writes made before the window opened.
	writesAtOpen int
}

func burnInSpec(t *testing.T, mutate func(*ops.CommissioningPlanContent)) ops.DeviceCommissioningSpec {
	spec := planSpec(t, func(plan *ops.CommissioningPlanContent) {
		plan.BurnIn = ops.CommissioningBurnIn{Method: ops.HTTPSBootBurnIn, Image: ops.ImageInput{Name: "fleet-burnin", Digest: burnInImage}, Duration: metav1.Duration{Duration: time.Minute}}
		if mutate != nil {
			mutate(plan)
		}
	})
	spec.Plan.Approval, spec.Plan.PlanUID = "", "plan-uid"
	spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "commission the server"}
	return spec
}

// image plays the burn-in image: every file fetched, started, running for
// the plan's minute by the endpoint's clock, then report and power off.
// report nil sends no verdict and leaves the server on.
func (r *burnInTest) image(report *httpsboot.BurnInVerdict, change func(*httpsboot.WindowStatus)) func(*installLab) {
	return func(l *installLab) {
		time.Sleep(10 * time.Millisecond)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			now := time.Now().UTC()
			s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
			s.BurnIn.State, s.BurnIn.LastStatusAt = httpsboot.InstallerStarted, &now
		})
		time.Sleep(10 * time.Millisecond)
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			began, now := time.Now().UTC().Add(-61*time.Second), time.Now().UTC()
			s.BurnIn.State, s.BurnIn.RunStartedAt, s.BurnIn.LastStatusAt = httpsboot.BurnInRunning, &began, &now
		})
		// The worker restores the boot settings while the image runs.
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if _, done := journaledAt(r, burnInFlow.restore); done {
				r.restoredWhileRunning = r.restored()
				break
			}
		}
		if report == nil && change == nil {
			return
		}
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
			if report != nil {
				now, verdict := time.Now().UTC(), *report
				s.BurnIn.Report, s.BurnIn.ReportReceivedAt, s.BurnIn.From = &verdict, &now, s.Source
			}
			if change != nil {
				change(s)
			}
		})
		if report != nil {
			l.powerOff()
		}
	}
}

func journaledAt(r *burnInTest, step string) (time.Time, bool) {
	entries, _ := r.runner.Store.Journal(device)
	for _, entry := range entries {
		if entry.Step == step && entry.State == site.StepDone {
			return entry.At, true
		}
	}
	return time.Time{}, false
}

func passedReport() *httpsboot.BurnInVerdict {
	return &httpsboot.BurnInVerdict{Result: httpsboot.BurnInPassed, SystemUUID: uuid, CPUs: 2, TestedBytes: 1 << 30, Passes: 3}
}

func newBurnInTest(t *testing.T) *burnInTest {
	t.Helper()
	diag := newDiagBMC(t)
	diag.lab.power = "Off"
	diag.resetTypes = []string{"On", "GracefulShutdown", "ForceOff"}
	endpoint := newFakeEndpoint()
	endpoint.burnIn = burnInImage
	bmc := &installLab{diagBMC: diag, endpoint: endpoint}
	diag.lab.server.Config.Handler = bmc
	r := &burnInTest{bmc: bmc, endpoint: endpoint, runner: runner(t, diag.lab)}
	bmc.installer = r.image(passedReport(), nil)
	boot := &HTTPSInstall{BootURL: installBootURL, LoaderDigest: diagLoader, RootPEM: diag.rootPEM, RootSHA256: rootFingerprint(t, diag.rootPEM), Endpoint: endpoint,
		Poll: 5 * time.Millisecond, Settle: 20 * time.Millisecond, OffGrace: 200 * time.Millisecond, ShutdownWait: 300 * time.Millisecond}
	r.worker = HTTPSBurnIn{Boot: boot}
	r.reassign(t, burnInSpec(t, nil))
	bmc.restoring = func() bool { return false }
	endpoint.afterOpen = func() { r.writesAtOpen = r.writes() }
	return r
}

func (r *burnInTest) reassign(t *testing.T, spec ops.DeviceCommissioningSpec) {
	t.Helper()
	r.spec = spec
	r.work = assignment(r.bmc.lab, "DeviceCommissioning", "burnin", 1, spec)
	r.work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: r.bmc.serial}
	r.work.Deadline = time.Now().Add(custody.HTTPSBurnInDeadline(spec.Plan.Content.BurnIn.Duration.Duration))
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
}

// writes counts every request that changed the BMC.
func (r *burnInTest) writes() int {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return len(r.bmc.patches) + len(r.bmc.resets) + len(r.bmc.enrollments)
}

func (r *burnInTest) resets() []string {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return slices.Clone(r.bmc.resets)
}

func (r *burnInTest) restored() bool {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return r.bmc.enabled == "Disabled" && (r.bmc.target == "None" || r.bmc.target == "") && (string(r.bmc.uri) == `""` || string(r.bmc.uri) == "null")
}

func (r *burnInTest) runWith(ctx context.Context) (custody.SiteResult, error) {
	r.runner.Kinds["DeviceCommissioning"] = r.worker
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	ctx, cancel := context.WithTimeoutCause(ctx, runBound, errRunUnbounded)
	defer cancel()
	r.bmc.untrusted = func() { stop(errUntrustedBoot) }
	result, err := r.runner.Run(ctx, r.work)
	if cause := context.Cause(ctx); errors.Is(cause, errUntrustedBoot) || errors.Is(cause, errRunUnbounded) {
		return result, cause
	}
	return result, err
}

// run runs the burn-in and has custody check any evidence it returns.
// restartSite gives the test a new site process: an empty store, and the
// begun records the cluster kept.
func (r *burnInTest) restartSite(t *testing.T) {
	t.Helper()
	begun := r.runner.Begun
	r.runner = runner(t, r.bmc.lab)
	r.runner.Begun = begun
}

func (r *burnInTest) run(t *testing.T) (custody.SiteResult, ops.CommissioningEvidence) {
	t.Helper()
	result, err := r.runWith(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var evidence ops.CommissioningEvidence
	if result.Phase == ops.PhaseSucceeded {
		if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
			t.Fatal(err)
		}
		if _, err := custody.DeviceCommissioningKind().Evidence(r.operation(), result.Evidence); err != nil {
			t.Fatalf("custody rejects the burn-in's evidence: %v\n%s", err, result.Evidence)
		}
	}
	return result, evidence
}

func (r *burnInTest) operation() *ops.DeviceCommissioning {
	admitted := metav1.NewTime(r.work.AdmittedAt.Truncate(time.Second))
	return &ops.DeviceCommissioning{Spec: r.spec, Status: ops.OperationStatus{Snapshot: &r.work.Snapshot, AdmittedAt: &admitted}}
}

// endedOff requires a failed run to have left the server off, its boot
// settings restored and no open window, and to say so.
func (r *burnInTest) endedOff(t *testing.T, result custody.SiteResult) {
	t.Helper()
	if r.bmc.power() != "Off" || !r.restored() {
		t.Fatalf("the server was left %s, restored %v: %+v", r.bmc.power(), r.restored(), result)
	}
	if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
		t.Fatalf("the window is still open: %+v", result)
	}
	if !strings.Contains(result.Message, "the server was shown powered off") {
		t.Fatalf("the message does not say the server was shown off: %q", result.Message)
	}
	if records, _ := r.runner.Store.Records(burnInWindowRecord); len(records) != 0 {
		t.Fatal("the report token outlived the window")
	}
}

func TestHTTPSBurnInPassesOnTheImagesVerdict(t *testing.T) {
	r := newBurnInTest(t)
	// The server starts powered on with no boot root enrolled.
	r.bmc.lab.power, r.bmc.certificate = "On", false
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
		t.Fatalf("%+v", result)
	}
	burn := evidence.BurnIn
	if burn == nil || burn.Method != ops.HTTPSBootBurnIn || burn.WorkloadDigest != burnInImage || !burn.RedfishOff || burn.Result != ops.BurnInPassed ||
		burn.CompletedAt.Sub(burn.StartedAt.Time) < time.Minute || burn.HTTPSBoot == nil || !burn.HTTPSBoot.Restored || burn.HTTPSBoot.SourceAddress != installSource.String() {
		t.Fatalf("burn-in evidence %s", result.Evidence)
	}
	if report := burn.Report; report == nil || report.SystemUUID != uuid || report.SourceAddress != installSource.String() || report.CPUs != 2 || report.TestedBytes != 1<<30 || report.Passes != 3 || report.Code != "" {
		t.Fatalf("report evidence %s", result.Evidence)
	}
	var names []string
	for _, step := range evidence.Steps {
		names = append(names, step.Name)
	}
	want := []string{custody.HTTPSBurnInWindow, custody.HTTPSBurnInEnrollRoot, custody.HTTPSBurnInPowerOff, custody.HTTPSBurnInArm, custody.HTTPSBurnInPowerOn,
		custody.HTTPSBurnInRestore, custody.HTTPSBurnInVerdict, custody.HTTPSBurnInFinalOff, custody.HTTPSBurnInClose}
	if !slices.Equal(names, want) {
		t.Fatalf("evidence steps %v", names)
	}
	entries, _ := r.runner.Store.Journal(device)
	if len(entries) != 10 || entries[0].Step != stepBurnInRecord {
		t.Fatalf("journal of %d steps", len(entries))
	}
	// Nothing was written to the BMC before the window opened.
	if r.writesAtOpen != 0 {
		t.Fatalf("%d BMC writes preceded the window", r.writesAtOpen)
	}
	// The image powered itself off, so no ForceOff was needed.
	if resets := r.resets(); !slices.Equal(resets, []string{"GracefulShutdown", "On"}) {
		t.Fatalf("resets %v", resets)
	}
	if r.bmc.power() != "Off" || !r.restored() || !r.restoredWhileRunning {
		t.Fatalf("power %s, restored %v, restored while running %v", r.bmc.power(), r.restored(), r.restoredWhileRunning)
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed || status.Source != installSource.String() {
		t.Fatalf("window %+v", status)
	}
	r.endpoint.mu.Lock()
	request := r.endpoint.requests[r.bmc.key]
	secret := r.endpoint.secrets[r.bmc.key]
	r.endpoint.mu.Unlock()
	config := request.BurnIn
	if request.Kind != httpsboot.WindowKindBurnIn || request.ImageDigest != burnInImage || request.InstallerDigest != "" || config == nil || config.SystemUUID != uuid ||
		config.DurationSeconds != 60 || config.Status != nil || config.Report.URL != "https://192.0.2.200/boot/v1/report/"+r.bmc.key || len(request.MACs) == 0 || request.MACs[0] != mac {
		t.Fatalf("open request %+v", request)
	}
	journaled, _ := json.Marshal(entries)
	for _, private := range []string{secret, config.Report.Token} {
		if strings.Contains(string(journaled), private) || strings.Contains(string(result.Evidence), private) {
			t.Fatal("the journal or the evidence carries the boot secret or the report token")
		}
	}
	if records, _ := r.runner.Store.Records(burnInWindowRecord); len(records) != 0 {
		t.Fatal("the report token outlived the window")
	}
	writes := r.writes()
	if again, _ := r.run(t); again.Phase != result.Phase || r.writes() != writes {
		t.Fatal("a rerun changed the result or sent another effect")
	}
}

// A BMC that reports no override mode at rest, and allows UEFI, runs the
// burn-in and is restored.
func TestHTTPSBurnInWithModeUnreported(t *testing.T) {
	r := newBurnInTest(t)
	r.bmc.likeCX171()
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || !r.restored() {
		t.Fatalf("%+v", result)
	}
	if patches := r.bmc.patches; len(patches) != 2 || string(patches[0]["BootSourceOverrideMode"]) != `"UEFI"` || string(patches[1]["HttpBootUri"]) != `""` {
		t.Fatalf("patches %v", patches)
	}
}

// An arm that reads back no mode is unproven. The undo clears the override,
// which its URI shows is the burn-in's own, and leaves the server off.
func TestHTTPSBurnInArmWithoutModeIsCleared(t *testing.T) {
	r := newBurnInTest(t)
	r.bmc.likeCX171NoModeWhenArmed()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !r.restored() || r.bmc.power() != "Off" || slices.Contains(r.resets(), "On") {
		t.Fatalf("%+v, resets %v", result, r.resets())
	}
	if !strings.Contains(result.Message, "the boot override was cleared") {
		t.Fatalf("message %s", result.Message)
	}
}

// The Device may record no primary interface: the window then serves the
// MACs the BMC reports.
func TestHTTPSBurnInNeedsNoRecordedBootMAC(t *testing.T) {
	r := newBurnInTest(t)
	r.work.Snapshot.BootMACAddress = ""
	if result, evidence := r.run(t); result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
		t.Fatalf("%+v", result)
	}
	r.endpoint.mu.Lock()
	defer r.endpoint.mu.Unlock()
	if macs := r.endpoint.requests[r.bmc.key].MACs; len(macs) == 0 {
		t.Fatal("the window serves no MAC")
	}
}

func TestHTTPSBurnInRefusesBeforeAnyEffect(t *testing.T) {
	for scenario, want := range map[string]string{
		"no-https-settings": site.ReasonUnsupportedKind, "other-method": site.ReasonUnsupportedKind, "removed-method": custody.ReasonBurnInMethodRemoved,
		"too-long": custody.ReasonBurnInDuration, "too-short": custody.ReasonBurnInDuration, "secure-boot-on": custody.ReasonTargetUnsupported,
		"pending-override": custody.ReasonTargetUnsupported, "wrong-loader": custody.ReasonTargetUnsupported, "endpoint-unreachable": custody.ReasonTargetUnsupported,
		"no-force-off": custody.ReasonTargetUnsupported, "another-server": custody.ReasonDeviceIdentityMismatch, "no-burnin-image": custody.ReasonMediaWindowRefused,
		"other-burnin-image": custody.ReasonMediaWindowRefused, "window-conflict": custody.ReasonMediaWindowRefused, "window-invalid": custody.ReasonMediaWindowRefused,
		"no-fetch-window": custody.ReasonDeadlineExceeded, "no-endpoint-client": site.ReasonUnsupportedKind, "not-staff": site.ReasonUnsupportedKind, "bad-boot-root": site.ReasonUnsupportedKind,
		"too-many-cores": ReasonInputs, "too-little-memory": ReasonInputs,
	} {
		t.Run(scenario, func(t *testing.T) {
			r := newBurnInTest(t)
			r.bmc.lab.power, r.bmc.certificate = "On", false
			opens, message := 0, ""
			switch scenario {
			case "no-https-settings":
				r.worker.Boot, message = nil, "no HTTPS boot settings"
			case "no-endpoint-client":
				r.worker.Boot.Endpoint, message = nil, "no HTTPS boot settings"
			case "not-staff":
				spec := burnInSpec(t, nil)
				spec.Authority.ServiceRequest = nil
				r.reassign(t, spec)
				message = "only staff commissionings"
			case "bad-boot-root":
				r.worker.Boot.RootSHA256, message = strings.Repeat("0", 64), "boot root is not one PEM certificate"
			case "too-many-cores":
				r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.Inspection.CPU.Cores = httpsboot.MaxBurnInCPUs + 1 }))
				message = "no burn-in verdict can be checked against"
			case "too-little-memory":
				r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.Inspection.Memory.Capacity = "2Mi" }))
				message = "no burn-in verdict can be checked against"
			case "other-method":
				r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.BurnIn.Method = ops.HTTPSBootDiagnostic }))
			case "removed-method":
				r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.BurnIn.Method = ops.RunningHostSSH }))
			case "too-long":
				r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.BurnIn.Duration.Duration = 31 * time.Minute }))
			case "too-short":
				r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.BurnIn.Duration.Duration = 30 * time.Second }))
			case "secure-boot-on":
				on := true
				r.bmc.secureBoot, message = &on, "Secure Boot is on"
			case "pending-override":
				r.bmc.enabled, r.bmc.target = "Once", "Pxe"
			case "wrong-loader":
				r.endpoint.loader = "sha256:" + strings.Repeat("9", 64)
			case "endpoint-unreachable":
				r.endpoint.unreachable = true
			case "no-force-off":
				r.bmc.resetTypes, message = []string{"On", "GracefulShutdown"}, "ForceOff"
			case "another-server":
				r.work.Snapshot.Extra[custody.SnapshotSerialNumber] = "another-serial"
			case "no-burnin-image":
				r.endpoint.burnIn, opens, message = "", 1, "serves no burn-in image"
			case "other-burnin-image":
				r.endpoint.burnIn, opens, message = "sha256:"+strings.Repeat("8", 64), 1, "another burn-in image than the plan pins"
			case "window-conflict":
				r.endpoint.openErr, opens = httpsboot.ErrWindowConflict, 1
			case "window-invalid":
				r.endpoint.openErr, opens = httpsboot.ErrWindowInvalid, 1
			case "no-fetch-window":
				// The deadline leaves less than the fetch margin after the
				// prepare steps.
				r.work.Deadline = time.Now().Add(5 * time.Minute)
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != want || !strings.Contains(result.Message, message) {
				t.Fatalf("%+v", result)
			}
			if writes := r.writes(); writes != 0 {
				t.Fatalf("a refused burn-in wrote to the BMC %d times", writes)
			}
			if got, _ := r.endpoint.counts(); got != opens {
				t.Fatalf("%d window opens, want %d", got, opens)
			}
			if r.bmc.power() != "On" {
				t.Fatal("a refused burn-in changed power")
			}
			if records, _ := r.runner.Store.Records(burnInWindowRecord); len(records) != 0 {
				t.Fatal("a refused window left its report token")
			}
		})
	}
}

// A site with no HTTPS boot settings refuses from the inputs alone, before
// a credential is read or the BMC is reached.
func TestHTTPSBurnInWithoutSettingsReadsNoCredential(t *testing.T) {
	r := newBurnInTest(t)
	r.worker.Boot = nil
	r.bmc.lab.server.Close()
	result, _ := r.run(t)
	if result.Reason != site.ReasonUnsupportedKind || !strings.Contains(result.Message, "no HTTPS boot settings") {
		t.Fatalf("%+v", result)
	}
}

// A server that does not match the plan gets a failed verdict from
// inspection, with nothing sent and no window opened.
func TestHTTPSBurnInInspectionMismatchSendsNothing(t *testing.T) {
	r := newBurnInTest(t)
	r.reassign(t, burnInSpec(t, func(plan *ops.CommissioningPlanContent) { plan.Inspection.CPU.Cores = 64 }))
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseInspect || evidence.BurnIn != nil || len(evidence.Steps) != 0 {
		t.Fatalf("%s", result.Evidence)
	}
	if opens, _ := r.endpoint.counts(); opens != 0 || r.writes() != 0 {
		t.Fatalf("%d opens, %d writes", opens, r.writes())
	}
}

func TestHTTPSBurnInUnknownOutcomes(t *testing.T) {
	for _, scenario := range []string{"window-lost", "window-replaced", "heartbeat-lost", "report-window-ended", "window-closed", "early-pass", "wrong-source",
		"wrong-uuid", "duplicate", "not-served", "late-report", "off-without-verdict", "report-before-running", "never-runs", "config-taken", "off-before-running", "disk-visible", "wrong-server", "unknown-code", "finding-not-served", "finding-unpinned", "refusal-in-a-report", "few-cpus", "little-memory", "not-a-burnin-window"} {
		t.Run(scenario, func(t *testing.T) {
			r := newBurnInTest(t)
			r.bmc.lab.power = "On"
			message := "outcome is unknown"
			image := func(report *httpsboot.BurnInVerdict, change func(*httpsboot.WindowStatus)) {
				r.bmc.installer = r.image(report, change)
			}
			silent := func(then func(l *installLab)) {
				running := r.image(nil, nil)
				r.bmc.installer = func(l *installLab) { running(l); then(l) }
			}
			before := func(change func(*httpsboot.WindowStatus)) {
				r.bmc.installer = func(l *installLab) {
					time.Sleep(10 * time.Millisecond)
					l.endpoint.change(l.key, change)
				}
			}
			switch scenario {
			case "window-lost":
				silent(func(l *installLab) { l.endpoint.forget() })
			case "window-replaced":
				silent(func(l *installLab) { l.endpoint.replace() })
			case "heartbeat-lost":
				// The image runs and then says nothing more.
				r.worker.StatusStale = 150 * time.Millisecond
				silent(func(*installLab) {})
				message = "stopped reporting"
			case "report-window-ended":
				image(nil, func(s *httpsboot.WindowStatus) { s.ReportOpen = false })
				message = "report window ended"
			case "window-closed":
				image(nil, func(s *httpsboot.WindowStatus) { s.Closed, s.FetchOpen, s.ReportOpen = true, false, false })
				message = "report window ended"
			case "early-pass":
				image(passedReport(), func(s *httpsboot.WindowStatus) {
					began := s.BurnIn.ReportReceivedAt.Add(-59 * time.Second)
					s.BurnIn.RunStartedAt = &began
				})
				message = "sooner than the workload lasts"
			case "late-report":
				// The endpoint's window was still open, but the report came
				// after the deadline the worker asked the window to end at.
				image(passedReport(), func(s *httpsboot.WindowStatus) {
					began, late := s.BurnIn.RunStartedAt.Add(2*time.Hour), s.BurnIn.ReportReceivedAt.Add(2*time.Hour)
					s.BurnIn.RunStartedAt, s.BurnIn.ReportReceivedAt = &began, &late
				})
				message = "after the report window's deadline"
			case "wrong-source":
				image(passedReport(), func(s *httpsboot.WindowStatus) { s.BurnIn.From = "192.0.2.99" })
				message = "pinned source"
			case "wrong-uuid":
				report := passedReport()
				report.SystemUUID = "11111111-2222-4333-8444-555555555555"
				image(report, nil)
				message = "not the admitted one"
			case "duplicate":
				image(passedReport(), func(s *httpsboot.WindowStatus) { s.Duplicates = 1 })
				message = "different second verdict"
			case "not-served":
				image(passedReport(), func(s *httpsboot.WindowStatus) { s.Served.Initrd = false })
				message = "did not boot from it"
			case "off-without-verdict":
				silent(func(l *installLab) { l.powerOff() })
				message = "powered off without a burn-in verdict"
			case "report-before-running":
				before(func(s *httpsboot.WindowStatus) {
					now, verdict := time.Now().UTC(), *passedReport()
					s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
					s.BurnIn.Report, s.BurnIn.ReportReceivedAt, s.BurnIn.From = &verdict, &now, s.Source
				})
				message = "before the workload was seen running"
			case "never-runs", "config-taken":
				// Firmware fetched the loader and nothing reported: the
				// worker waits out the fetch window. The clock runs fast
				// only once the server is on.
				var on atomic.Pointer[time.Time]
				r.worker.Boot.Now = func() time.Time {
					started := on.Load()
					if started == nil {
						return time.Now()
					}
					return started.Add(time.Since(*started) * 12000)
				}
				message = "fetch window ended before the burn-in image reported running: firmware fetched the loader, and the boot endpoint had recorded no fetch of its config"
				if scenario == "config-taken" {
					message = "its config was handed out, and the boot endpoint has no record that all of it arrived, so the image may have started the run"
				}
				r.bmc.installer = func(l *installLab) {
					if scenario == "config-taken" {
						l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.ConfigTaken = ptr.To(true) })
					}
					now := time.Now()
					on.Store(&now)
				}
			case "off-before-running":
				r.bmc.installer = func(l *installLab) { l.powerOff() }
				message = "powered off before the burn-in image reported running"
			case "disk-visible":
				before(func(s *httpsboot.WindowStatus) {
					now := time.Now().UTC()
					s.BurnIn.State, s.BurnIn.Code, s.BurnIn.LastStatusAt = httpsboot.InstallerFailed, "disk-visible", &now
				})
				message = "did not run the burn-in (disk-visible): it saw a disk"
			case "wrong-server":
				before(func(s *httpsboot.WindowStatus) {
					now := time.Now().UTC()
					s.BurnIn.State, s.BurnIn.Code, s.BurnIn.LastStatusAt = httpsboot.InstallerFailed, "wrong-server", &now
				})
				message = "did not run the burn-in (wrong-server): firmware reports another system UUID"
			case "finding-not-served", "finding-unpinned":
				// A failed status whose boot the endpoint did not serve to
				// one pinned source does not prove the image ran.
				before(func(s *httpsboot.WindowStatus) {
					now := time.Now().UTC()
					s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: scenario != "finding-not-served", Config: true}
					if scenario == "finding-unpinned" {
						s.Source = ""
					}
					s.BurnIn.State, s.BurnIn.Code, s.BurnIn.LastStatusAt = httpsboot.InstallerFailed, "memory-mismatch", &now
				})
				message = "does not prove the image ran"
			case "unknown-code":
				before(func(s *httpsboot.WindowStatus) {
					now := time.Now().UTC()
					s.BurnIn.State, s.BurnIn.Code, s.BurnIn.LastStatusAt = httpsboot.InstallerFailed, "a-later-code", &now
				})
				message = "a code this site does not know"
			case "refusal-in-a-report":
				report := passedReport()
				report.Result, report.Code = httpsboot.BurnInFailed, "trust-root-mismatch"
				image(report, nil)
				message = "did not run the burn-in (trust-root-mismatch)"
			case "few-cpus":
				report := passedReport()
				report.CPUs = 1
				image(report, nil)
				message = "the burn-in reported 1 CPUs loaded, under the 2 this plan requires"
			case "little-memory":
				report := passedReport()
				report.TestedBytes = 256 << 20
				image(report, nil)
				message = "the burn-in reported 256Mi tested, under the 512Mi this plan requires"
			case "not-a-burnin-window":
				before(func(s *httpsboot.WindowStatus) { s.Kind, s.BurnIn = "", nil })
				message = "not a burn-in window"
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, message) {
				t.Fatalf("%+v", result)
			}
			r.endedOff(t, result)
			if _, journaled := journaledAt(r, stepBurnInVerdict); journaled {
				t.Fatal("an unknown outcome journaled a verdict")
			}
		})
	}
}

func TestHTTPSBurnInFailedVerdicts(t *testing.T) {
	const code = "memory-mismatch"
	for _, scenario := range []string{"report", "status", "status-with-a-report"} {
		t.Run(scenario, func(t *testing.T) {
			r := newBurnInTest(t)
			switch scenario {
			case "report":
				report := passedReport()
				report.Result, report.Code = httpsboot.BurnInFailed, code
				r.bmc.installer = r.image(report, nil)
			default:
				// The image fails and stays on until its own deadline.
				r.bmc.installer = func(l *installLab) {
					time.Sleep(10 * time.Millisecond)
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
						now := time.Now().UTC()
						s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
						s.BurnIn.State, s.BurnIn.Code, s.BurnIn.LastStatusAt = httpsboot.InstallerFailed, code, &now
						if scenario == "status-with-a-report" {
							// A failed window is a failed outcome whatever
							// verdict it also holds.
							report := passedReport()
							s.BurnIn.Report, s.BurnIn.ReportReceivedAt, s.BurnIn.From = report, &now, s.Source
						}
					})
				}
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseBurnIn {
				t.Fatalf("%+v %s", result, result.Evidence)
			}
			burn := evidence.BurnIn
			if burn == nil || burn.Result != ops.BurnInFailed || burn.Report == nil || burn.Report.Code != code || !burn.RedfishOff || len(evidence.Mismatches) != 1 ||
				!strings.Contains(evidence.Mismatches[0], "reported a failure: "+code) {
				t.Fatalf("%s", result.Evidence)
			}
			if r.bmc.power() != "Off" || !r.restored() {
				t.Fatal("a failed verdict left the server on or armed")
			}
			if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
				t.Fatal("the window is still open")
			}
			if forced := slices.Contains(r.resets(), "ForceOff"); forced != (scenario != "report") {
				t.Fatalf("resets %v", r.resets())
			}
		})
	}
}

// An image that reports and does not power off is forced off after the
// bounded wait, and one the BMC cannot show off records no verdict.
func TestHTTPSBurnInFinalPowerOff(t *testing.T) {
	stays := func(r *burnInTest) {
		running := r.image(nil, nil)
		r.bmc.installer = func(l *installLab) {
			running(l)
			l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
				now, verdict := time.Now().UTC(), *passedReport()
				s.BurnIn.Report, s.BurnIn.ReportReceivedAt, s.BurnIn.From = &verdict, &now, s.Source
			})
		}
	}
	t.Run("forced", func(t *testing.T) {
		r := newBurnInTest(t)
		stays(r)
		result, evidence := r.run(t)
		if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || r.bmc.power() != "Off" {
			t.Fatalf("%+v", result)
		}
		if resets := r.resets(); !slices.Equal(resets, []string{"On", "ForceOff"}) {
			t.Fatalf("resets %v", resets)
		}
		offAt, _ := journaledAt(r, stepBurnInFinalOff)
		verdictAt, _ := journaledAt(r, stepBurnInVerdict)
		if offAt.Sub(verdictAt) < 300*time.Millisecond {
			t.Fatal("the worker forced the server off without waiting for the image's own power off")
		}
	})
	t.Run("not shown off", func(t *testing.T) {
		r := newBurnInTest(t)
		stays(r)
		r.worker.OffObserve = 100 * time.Millisecond
		r.bmc.resetStatus = map[string]int{"ForceOff": http.StatusInternalServerError}
		on := "On"
		r.bmc.onReset = func(kind string) {
			if kind == "ForceOff" {
				r.bmc.diagBMC.mu.Lock()
				r.bmc.powerState = &on
				r.bmc.diagBMC.mu.Unlock()
			}
		}
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, "could not be shown powered off") {
			t.Fatalf("%+v", result)
		}
	})
}

// bmcOutage is a BMC that stops answering at the first request after starts
// says so, until over says the outage has ended.
type bmcOutage struct {
	mu           sync.Mutex
	began        time.Time
	starts       func() bool
	over         func(began time.Time) bool
	reads, sends int
	// status, when set, answers requests in the outage. Without it their
	// connections are dropped.
	status int
	// after, when set, answers requests once the outage has ended.
	after func(w http.ResponseWriter, r *http.Request) bool
}

func (o *bmcOutage) serve(w http.ResponseWriter, request *http.Request) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.began.IsZero() {
		if !o.starts() {
			return false
		}
		o.began = time.Now()
	}
	if o.over(o.began) {
		return o.after != nil && o.after(w, request)
	}
	if request.Method == http.MethodGet {
		o.reads++
	} else {
		o.sends++
	}
	if o.status != 0 {
		w.WriteHeader(o.status)
	} else if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
	return true
}

func (o *bmcOutage) counts() (reads, sends int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.reads, o.sends
}

// A BMC that stops answering once the verdict is in costs the run its
// verdict only when it stays away until the deadline, less the cleanup
// allowance. While it is away it is read a few times and the retries send it
// nothing.
func TestHTTPSBurnInVerdictOutlivesABMCOutage(t *testing.T) {
	const outage = 400 * time.Millisecond
	ends := func(began time.Time) bool { return time.Since(began) > outage }
	never := func(time.Time) bool { return false }
	journaled := func(r *burnInTest, step string) func() bool {
		return func() bool { _, done := journaledAt(r, step); return done }
	}
	// Every wait is one read, and the retries are 40, 80, 160 and 320
	// milliseconds apart.
	setup := func(t *testing.T) (*burnInTest, *bmcOutage) {
		r := newBurnInTest(t)
		r.worker.Boot.ShutdownWait, r.worker.OffObserve, r.worker.OffRetry = time.Nanosecond, time.Nanosecond, 40*time.Millisecond
		o := &bmcOutage{starts: journaled(r, stepBurnInVerdict), over: ends}
		r.bmc.extra = o.serve
		return r, o
	}
	// The image reports and leaves the server on.
	stays := func(r *burnInTest) {
		image := r.image(nil, nil)
		r.bmc.installer = func(l *installLab) {
			image(l)
			l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
				now := time.Now().UTC()
				s.BurnIn.Report, s.BurnIn.ReportReceivedAt, s.BurnIn.From = passedReport(), &now, s.Source
			})
		}
	}
	// Once the step is journaled, the worker's clock stands one second
	// before the retries end.
	nearlyOver := func(r *burnInTest, step string) {
		deadline := r.work.Deadline
		r.worker.Boot.Now = func() time.Time {
			if at, done := journaledAt(r, step); done {
				return deadline.Add(-burnInCleanupAllowance - time.Second + time.Since(at))
			}
			return time.Now()
		}
	}
	otherSystem := func(answered *atomic.Int64) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, request *http.Request) bool {
			if request.Method != http.MethodGet || strings.TrimSuffix(request.URL.Path, "/") != systemPath {
				return false
			}
			answered.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"@odata.id": systemPath, "Id": "A", "UUID": "00000000-0000-4000-8000-000000000002", "PowerState": "On"})
			return true
		}
	}

	for name, tc := range map[string]struct {
		prepare func(*burnInTest, *bmcOutage)
		resets  []string
	}{
		"server already off": {func(*burnInTest, *bmcOutage) {}, []string{"On"}},
		"server still on":    {func(r *burnInTest, _ *bmcOutage) { stays(r) }, []string{"On", "ForceOff"}},
		"server errors":      {func(r *burnInTest, o *bmcOutage) { stays(r); o.status = http.StatusServiceUnavailable }, []string{"On", "ForceOff"}},
		"silent after ForceOff": {func(r *burnInTest, o *bmcOutage) {
			stays(r)
			o.starts = func() bool { return slices.Contains(r.resets(), "ForceOff") }
		}, []string{"On", "ForceOff"}},
		"after the off read": {func(r *burnInTest, o *bmcOutage) { o.starts = journaled(r, stepBurnInFinalOff) }, []string{"On"}},
		"after the off read, powered on": {func(r *burnInTest, o *bmcOutage) {
			o.starts = func() bool {
				if !journaled(r, stepBurnInFinalOff)() {
					return false
				}
				r.bmc.lab.mu.Lock()
				defer r.bmc.lab.mu.Unlock()
				r.bmc.lab.power = "On"
				return true
			}
		}, []string{"On", "ForceOff"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, o := setup(t)
			tc.prepare(r, o)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || r.bmc.power() != "Off" {
				t.Fatalf("%+v", result)
			}
			if resets := r.resets(); !slices.Equal(resets, tc.resets) {
				t.Fatalf("resets %v, want %v", resets, tc.resets)
			}
			// The client may repeat a read whose kept-alive connection was
			// dropped, so one more than the five sent can arrive.
			if reads, sends := o.counts(); reads == 0 || reads > 6 || sends != 0 {
				t.Fatalf("the unreachable BMC was read %d times and sent %d commands", reads, sends)
			}
		})
	}
	for name, step := range map[string]string{"outlasts the deadline": stepBurnInVerdict, "after the off read, outlasts the deadline": stepBurnInFinalOff} {
		t.Run(name, func(t *testing.T) {
			r, o := setup(t)
			o.starts, o.over = journaled(r, step), never
			nearlyOver(r, step)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, "could not be shown powered off, so the verdict is not recorded") {
				t.Fatalf("%+v", result)
			}
			at, _ := journaledAt(r, step)
			if took := time.Since(at); took < time.Second {
				t.Fatalf("the worker gave up after %s, before the cleanup allowance began", took)
			}
			// Six reads and one the client may repeat, then the undo's own
			// two reads and its one ForceOff.
			if reads, sends := o.counts(); reads > 9 || sends != 1 {
				t.Fatalf("the unreachable BMC was read %d times and sent %d commands", reads, sends)
			}
		})
	}
	for name, step := range map[string]string{"another system answers": stepBurnInVerdict, "after the off read, another system answers": stepBurnInFinalOff} {
		t.Run(name, func(t *testing.T) {
			r, o := setup(t)
			var answered atomic.Int64
			o.starts, o.after = journaled(r, step), otherSystem(&answered)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "could not be shown powered off") || slices.Contains(r.resets(), "ForceOff") {
				t.Fatalf("%+v, resets %v", result, r.resets())
			}
			// The retry, the undo and the runner's diagnosis of the failure
			// read the mismatch once each: nothing retries it.
			if n := answered.Load(); n != 3 {
				t.Fatalf("the other system was read %d times", n)
			}
		})
	}
	t.Run("superseded during the outage", func(t *testing.T) {
		r, o := setup(t)
		stays(r)
		var once sync.Once
		o.after = func(http.ResponseWriter, *http.Request) bool {
			once.Do(func() {
				if err := r.runner.Store.Raise(r.work.Device, r.work.Fence+1); err != nil {
					t.Error(err)
				}
			})
			return false
		}
		result, err := r.runWith(context.Background())
		if err != nil || result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "a newer operation superseded this burn-in") {
			t.Fatalf("%+v %v", result, err)
		}
		if resets := r.resets(); !slices.Equal(resets, []string{"On"}) || r.bmc.power() != "On" {
			t.Fatalf("a superseded burn-in sent resets %v, power %s", resets, r.bmc.power())
		}
	})
}

// A window the endpoint already holds for the operation was opened by a
// site process whose journal is gone: the outcome is unknown and the server
// ends off.
func TestHTTPSBurnInFreshStartOnAnExistingWindowIsUnknown(t *testing.T) {
	r := newBurnInTest(t)
	first, _ := r.run(t)
	if first.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", first)
	}
	// The site restarts with an empty store while a window is open.
	r.endpoint.mu.Lock()
	r.endpoint.windows[r.bmc.key].Closed, r.endpoint.windows[r.bmc.key].ReportOpen = false, true
	r.endpoint.mu.Unlock()
	r.bmc.lab.mu.Lock()
	r.bmc.lab.power = "On"
	r.bmc.lab.mu.Unlock()
	r.restartSite(t)
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "already holds this operation's burn-in window") {
		t.Fatalf("%+v", result)
	}
	r.endedOff(t, result)
}

// A site process that restarts in the middle of a run has an empty store and
// finds the begun record. It finds the window on the endpoint and undoes the
// run; it does not run the burn-in again or leave the server running.
func TestHTTPSBurnInRestartedSiteUndoesALateRun(t *testing.T) {
	r := newBurnInTest(t)
	first, _ := r.run(t)
	if first.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", first)
	}
	r.endpoint.mu.Lock()
	r.endpoint.windows[r.bmc.key].Closed, r.endpoint.windows[r.bmc.key].ReportOpen = false, true
	r.endpoint.mu.Unlock()
	r.bmc.lab.mu.Lock()
	r.bmc.lab.power = "On"
	r.bmc.lab.mu.Unlock()
	r.restartSite(t)
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, "already holds this operation's burn-in window") {
		t.Fatalf("%+v", result)
	}
	r.endedOff(t, result)
}

// A site process that restarts in the middle of a run and comes back after
// the operation's deadline still finds the window and undoes the run. The
// deadline alone would leave the server running the image with its window
// open.
func TestHTTPSBurnInRestartedSiteUndoesARunPastItsDeadline(t *testing.T) {
	r := newBurnInTest(t)
	first, _ := r.run(t)
	if first.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", first)
	}
	r.endpoint.mu.Lock()
	r.endpoint.windows[r.bmc.key].Closed, r.endpoint.windows[r.bmc.key].ReportOpen = false, true
	r.endpoint.mu.Unlock()
	r.bmc.lab.mu.Lock()
	r.bmc.lab.power = "On"
	r.bmc.lab.mu.Unlock()
	r.restartSite(t)
	deadline := r.work.Deadline
	r.runner.Now = func() time.Time { return deadline.Add(time.Second) }
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonDeadlineExceeded || len(result.Evidence) != 0 || !strings.Contains(result.Message, "already holds this operation's burn-in window") {
		t.Fatalf("%+v", result)
	}
	r.endedOff(t, result)
}

// A burn-in stopped from outside undoes itself, because the site store does
// not outlive the process: the server is off, its boot settings restored
// and the window closed. It is not resumed: the next run of the same
// assignment ends it as unknown.
func TestHTTPSBurnInStoppedFromOutsideUndoesAndIsNotResumed(t *testing.T) {
	r := newBurnInTest(t)
	ctx, stop := context.WithCancel(context.Background())
	running := r.image(nil, nil)
	r.bmc.installer = func(l *installLab) { running(l); stop() }
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if r.bmc.power() != "Off" || !r.restored() {
		t.Fatalf("a worker stopped from outside left the server %s, restored %v", r.bmc.power(), r.restored())
	}
	if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
		t.Fatal("a worker stopped from outside left its window open")
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "a burn-in is never resumed") {
		t.Fatalf("%+v", result)
	}
	r.endedOff(t, result)
}

// A worker that loses its fence in the middle of a run closes its own
// window and sends the BMC nothing more: a newer operation may be driving
// the server.
func TestHTTPSBurnInSupersededClosesItsWindowAndLeavesTheServer(t *testing.T) {
	r := newBurnInTest(t)
	running := r.image(nil, nil)
	var writes, resets int
	r.bmc.installer = func(l *installLab) {
		running(l)
		writes, resets = r.writes(), len(r.resets())
		if err := r.runner.Store.Raise(r.work.Device, r.work.Fence+1); err != nil {
			t.Error(err)
		}
	}
	result, err := r.runWith(context.Background())
	if err != nil || result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, "a newer operation superseded this burn-in") ||
		!strings.Contains(result.Message, "the burn-in window was closed") {
		t.Fatalf("%+v %v", result, err)
	}
	if got := r.resets(); len(got) != resets || slices.Contains(got, "ForceOff") || r.writes() != writes || r.bmc.power() != "On" {
		t.Fatalf("a superseded burn-in wrote to the BMC: resets %v, %d writes after %d, power %s", got, r.writes(), writes, r.bmc.power())
	}
	if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
		t.Fatalf("a superseded burn-in left its window open: %+v", result)
	}
}

// A newer operation can take the Device while the undo runs. The power-off
// is the undo's last write, so the worker reads the fence again before it
// and leaves the server's power to the newer operation.
func TestHTTPSBurnInSupersededDuringTheUndoIsNotPoweredOff(t *testing.T) {
	r := newBurnInTest(t)
	ctx, stop := context.WithCancel(context.Background())
	running := r.image(nil, nil)
	r.bmc.installer = func(l *installLab) { running(l); stop() }
	r.endpoint.onClose = func() {
		if err := r.runner.Store.Raise(r.work.Device, r.work.Fence+1); err != nil {
			t.Error(err)
		}
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if got := r.resets(); slices.Contains(got, "ForceOff") || r.bmc.power() != "On" {
		t.Fatalf("a worker superseded during its undo powered the server off: resets %v, power %s", got, r.bmc.power())
	}
}

// A site process that starts late and cannot reach the endpoint cannot know
// whether an earlier process began the run. It keeps asking for a bounded
// time. If the endpoint answers with the window it undoes the run; if it
// never answers it sends nothing and says what it did not verify.
func TestHTTPSBurnInLateStartWithAnUnreachableEndpoint(t *testing.T) {
	late := func(t *testing.T) *burnInTest {
		r := newBurnInTest(t)
		if first, _ := r.run(t); first.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", first)
		}
		r.endpoint.mu.Lock()
		r.endpoint.windows[r.bmc.key].Closed, r.endpoint.windows[r.bmc.key].ReportOpen = false, true
		r.endpoint.unreachable = true
		r.endpoint.mu.Unlock()
		r.bmc.lab.mu.Lock()
		r.bmc.lab.power = "On"
		r.bmc.lab.mu.Unlock()
		r.restartSite(t)
		return r
	}
	t.Run("never answers", func(t *testing.T) {
		r := late(t)
		r.worker.WindowLookup = 100 * time.Millisecond
		writes := r.writes()
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || len(result.Evidence) != 0 ||
			!strings.Contains(result.Message, "power and boot override were not verified") || !strings.Contains(result.Message, "may stay open until it expires") {
			t.Fatalf("%+v", result)
		}
		if r.writes() != writes || r.bmc.power() != "On" {
			t.Fatalf("a worker that could not reach the endpoint wrote to the BMC: power %s", r.bmc.power())
		}
	})
	t.Run("answers in time", func(t *testing.T) {
		r := late(t)
		r.worker.WindowLookup = 5 * time.Second
		go func() {
			time.Sleep(100 * time.Millisecond)
			r.endpoint.mu.Lock()
			r.endpoint.unreachable = false
			r.endpoint.mu.Unlock()
		}()
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "already holds this operation's burn-in window") {
			t.Fatalf("%+v", result)
		}
		r.endedOff(t, result)
	})
}

// A burn-in no site process began has no begun record. Inside its deadline
// it runs, however long ago it was admitted, as one created while the site
// was draining must. Past its deadline it ends as nothing ran, with nothing
// sent.
func TestHTTPSBurnInNoProcessBegan(t *testing.T) {
	t.Run("within the deadline it runs", func(t *testing.T) {
		r := newBurnInTest(t)
		r.work.AdmittedAt = time.Now().Add(-3 * time.Hour)
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
	})
	t.Run("past the deadline nothing ran", func(t *testing.T) {
		r := newBurnInTest(t)
		r.bmc.lab.mu.Lock()
		r.bmc.lab.power = "On"
		r.bmc.lab.mu.Unlock()
		deadline := r.work.Deadline
		r.runner.Now = func() time.Time { return deadline.Add(time.Second) }
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStale || !strings.Contains(result.Message, "before any site process began it") || r.writes() != 0 {
			t.Fatalf("%+v, %d writes", result, r.writes())
		}
		if custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, AdmittedAt: &metav1.Time{Time: r.work.AdmittedAt}}) {
			t.Fatalf("custody takes %q as unproven", result.Reason)
		}
		if opens, closes := r.endpoint.counts(); opens != 0 || closes != 0 || r.bmc.power() != "On" {
			t.Fatalf("a burn-in no process began changed something: %d opens, %d closes, power %s", opens, closes, r.bmc.power())
		}
	})
}

// A burn-in found with the begun record, no journal and no window at the
// endpoint is never reported as nothing ran, whatever the server shows: a
// server that is off with nothing armed may have run the image before the
// endpoint lost its window. The worker sends nothing.
func TestHTTPSBurnInBegunWithNoWindowIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name            string
		power           string
		unreadable      bool
		armed           bool
		pastDeadline    bool
		reason, message string
	}{
		{name: "off within the deadline", power: "Off", reason: custody.ReasonStepFailed, message: "That does not show that nothing ran"},
		{name: "off past the deadline", power: "Off", pastDeadline: true, reason: custody.ReasonDeadlineExceeded, message: "the operation's deadline passed"},
		{name: "on within the deadline", power: "On", reason: custody.ReasonStepFailed, message: "the server is not powered off"},
		{name: "on past the deadline", power: "On", pastDeadline: true, reason: custody.ReasonDeadlineExceeded, message: "the server is not powered off"},
		{name: "power state unreadable", power: "Off", unreadable: true, reason: custody.ReasonStepFailed, message: "power state could not be read"},
		{name: "off with an override pending", power: "Off", armed: true, reason: custody.ReasonStepFailed, message: "has a boot override or HTTP boot URI pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newBurnInTest(t)
			r.bmc.lab.mu.Lock()
			r.bmc.lab.power = tc.power
			r.bmc.lab.mu.Unlock()
			r.bmc.diagBMC.mu.Lock()
			if tc.unreadable {
				r.bmc.powerState = new(string)
			}
			if tc.armed {
				r.bmc.enabled, r.bmc.target = "Once", "UefiHttp"
			}
			r.bmc.diagBMC.mu.Unlock()
			if tc.pastDeadline {
				deadline := r.work.Deadline
				r.runner.Now = func() time.Time { return deadline.Add(time.Second) }
			}
			// An earlier site process recorded that it began the burn-in.
			if err := r.runner.Begun.Begin(context.Background(), r.work); err != nil {
				t.Fatal(err)
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != tc.reason || !strings.Contains(result.Message, tc.message) || !strings.Contains(result.Message, "sent nothing") || r.writes() != 0 {
				t.Fatalf("%+v, %d writes", result, r.writes())
			}
			if !custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, AdmittedAt: &metav1.Time{Time: r.work.AdmittedAt}}) {
				t.Fatalf("custody takes %q as proof that nothing ran", result.Reason)
			}
			if opens, closes := r.endpoint.counts(); opens != 0 || closes != 0 || r.bmc.power() != tc.power {
				t.Fatalf("a recovery that found nothing changed something: %d opens, %d closes, power %s", opens, closes, r.bmc.power())
			}
		})
	}
}

// The endpoint refuses a burn-in window whose report closes sooner than the
// run and its margin, so the worker refuses first and sends nothing.
func TestHTTPSBurnInRefusesAReportWindowShorterThanTheRun(t *testing.T) {
	r := newBurnInTest(t)
	duration := r.spec.Plan.Content.BurnIn.Duration.Duration
	r.work.Deadline = time.Now().Add(duration + httpsboot.BurnInWindowMargin + httpsboot.WindowClockSkew - time.Minute)
	result, _ := r.run(t)
	if result.Reason != site.ReasonDeadline || !strings.Contains(result.Message, "too short a report window") || r.writes() != 0 {
		t.Fatalf("%+v", result)
	}
	if opens, _ := r.endpoint.counts(); opens != 0 {
		t.Fatal("a burn-in with too short a report window opened one")
	}
}

// The verdict is recorded only for the admitted server: a BMC that reports
// another one after the run gets none.
func TestHTTPSBurnInReadsTheIdentityAgain(t *testing.T) {
	r := newBurnInTest(t)
	passing := r.image(passedReport(), nil)
	r.bmc.installer = func(l *installLab) {
		passing(l)
		l.lab.mu.Lock()
		l.lab.serial = "SWAPPED-SERIAL"
		l.lab.mu.Unlock()
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 || !strings.Contains(result.Message, "after the burn-in") {
		t.Fatalf("%+v", result)
	}
}

// A window that will not close does not unmake a proven verdict.
func TestHTTPSBurnInVerdictSurvivesAFailedClose(t *testing.T) {
	r := newBurnInTest(t)
	r.endpoint.closeFailures = closeAttempts
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
		t.Fatalf("%+v", result)
	}
	if last := evidence.Steps[len(evidence.Steps)-1].Name; last != custody.HTTPSBurnInCloseFailed {
		t.Fatalf("last step %q", last)
	}
	if !strings.Contains(result.Message, "could not be shown to have closed the burn-in window") {
		t.Fatalf("the result does not say the window may still be open: %q", result.Message)
	}
}
