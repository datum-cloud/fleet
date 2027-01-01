package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// HTTPSBurnIn is the DeviceCommissioning worker of a hardware site. It
// inspects the server and checks its firmware with GETs only, boots the
// server once from the central HTTPS boot endpoint into the plan's burn-in
// image, restores the boot settings as soon as the image is running, and
// records the one verdict the image reports. The server always ends powered
// off. A run whose verdict cannot be proven, such as one that hangs or whose
// window is lost, fails with no verdict.
type HTTPSBurnIn struct {
	// Boot is the site's HTTPS boot endpoint as the staff install uses it.
	// The burn-in uses its boot URL, loader digest, boot root, evidence
	// client and timing, and none of its installer settings. A site with
	// none refuses every commissioning before it reads a credential.
	Boot *HTTPSInstall
	// StatusStale is how old the image's last status may be while the
	// worker waits for the verdict. It defaults to burnInStatusStale.
	StatusStale time.Duration
	// OffObserve bounds how long a ForceOff is read back before the server
	// counts as not shown off. It defaults to powerOffObserve.
	OffObserve time.Duration
	// OffRetry is the first delay between reads of a BMC that does not
	// answer once the verdict is in. It defaults to burnInOffRetry.
	OffRetry time.Duration
	// WindowLookup bounds how long a late start keeps asking an unreachable
	// endpoint for the operation's window. It defaults to burnInUndoTimeout.
	WindowLookup time.Duration
}

// ImageDigest is the digest a plan pins to run the burn-in image the site's
// boot endpoint serves now. It is "" at a site that runs no burn-in.
func (b HTTPSBurnIn) ImageDigest(ctx context.Context) (string, error) {
	if b.Boot == nil || b.Boot.Refuse != "" {
		return "", nil
	}
	return b.Boot.Endpoint.BurnInDigest(ctx)
}

var (
	_ site.Kind         = HTTPSBurnIn{}
	_ site.StepReporter = HTTPSBurnIn{}
	_ site.InputChecker = HTTPSBurnIn{}
	_ site.Recoverer    = HTTPSBurnIn{}
)

// The burn-in's journaled steps, in order. There are never more than ten:
// the enrollment and the first power off are journaled only when the worker
// has to do them. custody names the ones the evidence records.
const (
	stepBurnInRecord   = "netburnin-record"
	stepBurnInVerdict  = custody.HTTPSBurnInVerdict
	stepBurnInFinalOff = custody.HTTPSBurnInFinalOff
	burnInWindowRecord = "httpsburnin"
	burnInEnrollRecord = "httpsburnin-enroll"
)

// ReportedStep names the progress step each journaled step of a burn-in
// begins. The restore happens while the image runs, so it names none, and
// the power off after the verdict is PoweringOff.
func (HTTPSBurnIn) ReportedStep(journaled string) (string, bool) {
	switch {
	case strings.Contains(journaled, "undo"), strings.HasPrefix(journaled, burnInFlow.restore), journaled == stepBurnInVerdict:
		return "", false
	case journaled == stepBurnInFinalOff:
		return ops.StepPoweringOff, true
	}
	return burnInFlow.reportedStep(journaled)
}

var burnInFlow = bootFlow{record: stepBurnInRecord, window: custody.HTTPSBurnInWindow, enrollRoot: custody.HTTPSBurnInEnrollRoot, powerOff: custody.HTTPSBurnInPowerOff,
	arm: custody.HTTPSBurnInArm, powerOn: custody.HTTPSBurnInPowerOn, restore: custody.HTTPSBurnInRestore, close: custody.HTTPSBurnInClose,
	windowRecord: burnInWindowRecord, enrollRecord: burnInEnrollRecord, firmware: firmwareStepsOf("netburnin"), noun: "burn-in", purpose: "a burn-in commissioning", armOn: true, notStarted: ops.CauseBurnInNotStarted}

// burnInStatusStale is how old the image's last status may be while the
// worker waits for the verdict. The image reports every
// httpsboot.BurnInHeartbeatInterval, so an older one is a run that hung or
// lost its network.
const burnInStatusStale = 5 * time.Minute

// burnInUndoTimeout bounds the undo of a run that failed or was stopped.
const burnInUndoTimeout = 2 * time.Minute

// burnInOffRetry is the first delay between reads of a BMC that does not
// answer once the verdict is in, at the final power off or the identity read
// after it. Each delay is twice the last, up to burnInOffRetryGrowth times
// the first: 15 and 30 seconds, then 1, 2 and 4 minutes. Some BMCs hang after
// many reads: these delays keep the retries of a run to at most 13 after the
// 2 minute wait for the image's own power off, and 21 when the image refused
// to run and nothing is waited for.
const (
	burnInOffRetry       = 15 * time.Second
	burnInOffRetryGrowth = 16
)

// burnInCleanupAllowance is what those retries leave of the deadline. A last
// read that times out, the undo after it and the runner's diagnosis of the
// failure take up to site.BMCRequestTimeout, burnInUndoTimeout and 1 minute,
// 3 minutes 30 seconds, so the run still ends before its deadline. A BMC that
// answers the last read leaves the same time to force the server off, read
// its identity and close the window.
const burnInCleanupAllowance = 4 * time.Minute

func (k HTTPSBurnIn) statusStale() time.Duration {
	if k.StatusStale > 0 {
		return k.StatusStale
	}
	return burnInStatusStale
}

func (k HTTPSBurnIn) offObserve() time.Duration {
	if k.OffObserve > 0 {
		return k.OffObserve
	}
	return powerOffObserve
}

func (k HTTPSBurnIn) offRetry() time.Duration {
	if k.OffRetry > 0 {
		return k.OffRetry
	}
	return burnInOffRetry
}

// core is the install worker's boot steps under the burn-in's names.
func (k HTTPSBurnIn) core() HTTPSInstall {
	core := *k.Boot
	core.flow = &burnInFlow
	return core
}

// burnInPlan is what the admitted inputs say the burn-in is.
type burnInPlan struct {
	spec     ops.DeviceCommissioningSpec
	boot     installPlan
	digest   string
	duration time.Duration
	// minCPUs and minTestedBytes are custody.HTTPSBurnInFloors of the plan.
	minCPUs, minTestedBytes int64
}

// shortfall says what a pass that is proven in every other way covered less
// of than the plan's floors, and nothing for any other status.
func (p burnInPlan) shortfall(status httpsboot.WindowStatus) string {
	if status.BurnIn == nil || status.BurnIn.Report == nil || status.BurnIn.Report.Result != httpsboot.BurnInPassed {
		return ""
	}
	report, covered := status.BurnIn.Report, p.expectation()
	covered.MinCPUs = max(1, min(covered.MinCPUs, report.CPUs))
	covered.MinTestedBytes = max(httpsboot.BurnInBlockBytes, min(covered.MinTestedBytes, report.TestedBytes))
	if _, err := status.VerifyBurnIn(covered); err != nil {
		return ""
	}
	switch {
	case int64(report.CPUs) < p.minCPUs:
		return fmt.Sprintf("the burn-in reported %d CPUs loaded, under the %d this plan requires", report.CPUs, p.minCPUs)
	case report.TestedBytes < p.minTestedBytes:
		return fmt.Sprintf("the burn-in reported %s tested, under the %s this plan requires", quantity(report.TestedBytes), quantity(p.minTestedBytes))
	}
	return ""
}

func (p burnInPlan) expectation() httpsboot.BurnInExpectation {
	return httpsboot.BurnInExpectation{SystemUUID: p.boot.systemUUID, Duration: p.duration, MinCPUs: int(p.minCPUs), MinTestedBytes: p.minTestedBytes}
}

// notRun refuses a commissioning this site cannot run at all, before a
// credential is read. Capacity ignores such a refusal: a site that sent
// nothing has learned nothing about a server an earlier run prepared.
func notRun(message string) *custody.Refusal {
	return &custody.Refusal{Reason: site.ReasonUnsupportedKind, Message: message}
}

// plan checks the admitted inputs and the site's configuration. It reads
// nothing from the server or the endpoint.
func (k HTTPSBurnIn) plan(assignment site.Assignment) (burnInPlan, *custody.Refusal) {
	var spec ops.DeviceCommissioningSpec
	if err := json.Unmarshal(assignment.Inputs, &spec); err != nil {
		return burnInPlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceCommissioning spec"}
	}
	burnIn := spec.Plan.Content.BurnIn
	switch burnIn.Method {
	case ops.HTTPSBootBurnIn:
	case ops.RunningHostSSH:
		return burnInPlan{}, &custody.Refusal{Reason: custody.ReasonBurnInMethodRemoved, Message: ops.RunningHostSSHRemoved}
	default:
		// The site has no worker for any other method, and says so as it
		// did before it ran this one: capacity ignores such a refusal.
		return burnInPlan{}, &custody.Refusal{Reason: site.ReasonUnsupportedKind, Message: "this site runs only the " + ops.HTTPSBootBurnIn + " burn-in method"}
	}
	boot := k.Boot
	if boot != nil && boot.Refuse != "" {
		return burnInPlan{}, notRun(boot.Refuse)
	}
	if boot == nil || boot.Endpoint == nil || !boot.BootURL.Addr.Is4() || boot.LoaderDigest == "" || len(boot.RootSHA256) != 64 || boot.RootPEM == "" {
		return burnInPlan{}, notRun("this site has no HTTPS boot settings, so it runs no burn-in")
	}
	if fingerprint, err := redfish.BootCertificateSHA256(boot.RootPEM); err != nil || fingerprint != boot.RootSHA256 {
		return burnInPlan{}, notRun("this site's boot root is not one PEM certificate with the configured fingerprint")
	}
	if spec.Authority.ServiceRequest == nil {
		return burnInPlan{}, notRun("this site's burn-in runs only staff commissionings")
	}
	if !ops.HTTPSBurnInDuration(burnIn.Duration.Duration) {
		return burnInPlan{}, &custody.Refusal{Reason: custody.ReasonBurnInDuration, Message: "the burn-in duration is not whole seconds from 1 minute to 30 minutes"}
	}
	minCPUs, minTestedBytes, err := custody.HTTPSBurnInFloors(spec.Plan.Content.Inspection)
	if err != nil {
		return burnInPlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the plan's inspected cores or memory capacity do not parse"}
	}
	if _, ok := mib(spec.Plan.Content.Inspection.Disks.MinCapacity); !ok {
		return burnInPlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the plan's minimum disk capacity does not parse"}
	}
	// The primary interface's MAC, when the Device records one, is the first
	// the window serves. The worker adds the MACs the BMC reports.
	bootMAC := ""
	if recorded := assignment.Snapshot.BootMACAddress; recorded != "" {
		canonical, err := httpsboot.CanonicalMAC(recorded)
		if err != nil {
			return burnInPlan{}, unsupported("the admission snapshot's boot NIC MAC does not parse")
		}
		bootMAC = canonical
	}
	plan := burnInPlan{spec: spec, digest: burnIn.Image.Digest, duration: burnIn.Duration.Duration, minCPUs: minCPUs, minTestedBytes: minTestedBytes,
		boot: installPlan{key: httpsboot.WindowKey(assignment.Key()), systemUUID: strings.ToLower(assignment.Snapshot.SystemUUID), bootMAC: bootMAC}}
	// A plan whose floors the verdict check cannot hold would run and then
	// never be provable, so it is refused before anything is sent.
	if minCPUs > httpsboot.MaxBurnInCPUs || plan.expectation().Validate() != nil {
		return burnInPlan{}, &custody.Refusal{Reason: ReasonInputs, Message: fmt.Sprintf(
			"the plan's inspected cores or memory give a floor no burn-in verdict can be checked against: 1 to %d cores and at least 4Mi of memory", httpsboot.MaxBurnInCPUs)}
	}
	return plan, nil
}

// CheckInputs refuses, before a credential is read, a commissioning this
// site cannot run: another burn-in method, as a kind it has no worker for,
// a site with no HTTPS boot settings, or a duration the method does not run.
func (k HTTPSBurnIn) CheckInputs(assignment site.Assignment) *custody.Refusal {
	_, refusal := k.plan(assignment)
	return refusal
}

func (k HTTPSBurnIn) Check(_ context.Context, work *site.Work) *custody.Refusal {
	connection := conn(work)
	if connection == nil {
		return unsupported("this site does not reach the server over Redfish")
	}
	if _, refusal := k.plan(work.Assignment); refusal != nil {
		return refusal
	}
	system := connection.System
	switch {
	case !system.OffersUEFIOverride():
		return unsupported("the server does not boot in UEFI mode")
	case !contains(system.BootTargets, "UefiHttp") || !system.OffersOnce():
		return unsupported("the system does not offer a one-time UEFI HTTP boot")
	case !contains(system.ResetTypes, "On") || !contains(system.ResetTypes, "ForceOff"):
		// The burn-in always leaves the server off, whatever the image does.
		return unsupported("the system does not offer power on and ForceOff")
	}
	return nil
}

// burnInVerdict is the proven outcome of one run, journaled before the
// final power off. Its times are the boot endpoint's.
type burnInVerdict struct {
	Result      ops.BurnInResult          `json:"result"`
	StartedAt   time.Time                 `json:"startedAt"`
	CompletedAt time.Time                 `json:"completedAt"`
	Report      *ops.BurnInReportEvidence `json:"report"`
	// Refused is set when the image failed before the run, so the server
	// is not waited on before it is forced off.
	Refused bool `json:"refused,omitempty"`
}

// burnInRun is what one Run knows about its own effects, for the undo.
type burnInRun struct {
	record installRecord
	// adopted is a window an earlier run of this operation left, and
	// windowRefused an open the endpoint refused with nothing changed.
	adopted, windowRefused bool
	unsent                 unsentWrites
}

// RecoverWithin covers the window lookup, the undo and the reads between.
func (k HTTPSBurnIn) RecoverWithin() time.Duration {
	return k.windowLookup() + burnInUndoTimeout + time.Minute
}

// Recover ends a burn-in the site recorded as begun and holds no journal
// of, or one stopped here that starts again after the deadline: it looks for
// a window an earlier site process left, undoes the run it finds and reports
// the outcome unknown. It never reports that nothing ran, as began
// describes.
func (k HTTPSBurnIn) Recover(ctx context.Context, work *site.Work, refused *custody.Refusal) error {
	if refused != nil {
		return lostJournal(burnInFlow.noun, "the worker could not check the server ("+refused.Message+")", k.CloseLeftWindow(ctx, work))
	}
	if _, refusal := k.plan(work.Assignment); refusal != nil {
		return lostJournal(burnInFlow.noun, "the worker could not read the burn-in's plan ("+refusal.Message+")", k.CloseLeftWindow(ctx, work))
	}
	_, err := k.run(ctx, work, true)
	return err
}

func (k HTTPSBurnIn) CloseLeftWindow(ctx context.Context, work *site.Work) string {
	if k.Boot == nil || k.Boot.Endpoint == nil {
		return noBootEndpoint
	}
	return k.core().closeLeftWindow(ctx, work, k.windowLookup())
}

func (k HTTPSBurnIn) Run(ctx context.Context, work *site.Work) (any, error) {
	return k.run(ctx, work, false)
}

// run is Run. recovering marks a start the runner found begun by an earlier
// site process, which only looks for that run and undoes it.
func (k HTTPSBurnIn) run(ctx context.Context, work *site.Work, recovering bool) (evidence any, err error) {
	plan, refusal := k.plan(work.Assignment)
	if refusal != nil {
		return nil, refusal
	}
	core := k.core()
	var run burnInRun
	defer func() {
		if err == nil {
			return
		}
		// A worker stopped from outside undoes its run too: the site store
		// does not outlive the process, so nothing else is sure to.
		if _, requested, _ := journalEntry(work, burnInFlow.window); !run.windowRefused && (requested || run.adopted) {
			work.Undoing(ops.StepUndoing)
			undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), burnInUndoTimeout)
			defer cancel()
			err = k.undo(undo, work, core, plan, run, err)
		}
		switch {
		case run.adopted || work.Journaled(burnInFlow.window):
		case recovering:
			err = appendCauseOf(burnInFlow.noun, ctx, err, core.armPowerLeft(work))
		default:
			err = core.returnArmPower(ctx, work, &run.unsent, err)
		}
		if changed := core.firmwareChanges(work, run.unsent); len(changed) > 0 {
			err = appendCauseOf(burnInFlow.noun, ctx, err, "the worker "+strings.Join(changed, " and ")+" before failing, and that is not undone")
		}
		err = appendCauseOf(burnInFlow.noun, ctx, err, core.leftoverNote(work))
	}()
	// A run that finds its own journal follows one that was stopped. Nothing
	// is resumed: its outcome is unknown, and the undo leaves the server off
	// with its boot settings restored and the window closed.
	entry, begun, err := journalEntry(work, burnInFlow.record)
	if err != nil {
		return nil, err
	}
	if begun {
		work.Report(ops.StepResuming, nil)
		_ = json.Unmarshal(entry.Payload, &run.record)
		run.adopted = true
		return nil, &site.Cause{Message: "an earlier run of this burn-in was interrupted, and a burn-in is never resumed; its outcome is unknown"}
	}
	// A window the endpoint already holds for this operation was opened by a
	// site process whose journal is gone, which may have booted the server.
	switch status, found, err := k.lookup(ctx, core, plan, recovering); {
	case err != nil && ctx.Err() != nil && !(recovering && superseded(work)):
		return nil, err
	case err != nil && recovering:
		// Nothing says what the earlier process sent the server, so nothing
		// is powered off blind.
		return nil, &site.Cause{Message: "an earlier site process began this burn-in and its journal was lost, and this one could not reach the boot endpoint for " + k.windowLookup().String() +
			" to learn what it left. This worker sent the server nothing; " + core.closeUnread(ctx, work) + ". " +
			"Check that the server is off and its boot override is clear before commissioning again; the burn-in's outcome is unknown"}
	case err != nil:
		return nil, unsupported("the boot endpoint is unreachable or failed TLS verification")
	case found && !ownWindow(work, status):
		return nil, &site.Cause{Message: "the boot endpoint holds another operation's window under this operation's key; nothing was sent"}
	case found:
		work.Report(ops.StepResuming, nil)
		run.adopted = true
		return nil, &site.Cause{Message: "the boot endpoint already holds this operation's burn-in window, so an earlier site process may have begun the burn-in; its outcome is unknown"}
	}
	if recovering {
		// No window is not proof that nothing ran.
		return nil, began(ctx, work, burnInFlow.noun)
	}
	work.Report(ops.StepInspecting, nil)
	inspected, phase, mismatches, err := Commissioning{}.preflight(ctx, work, plan.spec)
	if err != nil {
		return nil, err
	}
	if len(mismatches) > 0 {
		inspected.Result, inspected.FailedPhase, inspected.Mismatches = ops.CommissioningFailed, phase, bound(mismatches)
		return fit(inspected), nil
	}
	// The window must still hold the run's report once the firmware is
	// prepared, so the preparation is refused before it starts when the
	// deadline leaves less.
	least := max(core.minFetch(), plan.duration+httpsboot.BurnInWindowMargin+httpsboot.WindowClockSkew)
	if run.record, err = core.prepareRecord(ctx, work, plan.boot, least, &run.unsent); err != nil {
		return nil, err
	}
	if len(run.record.MACs) == 0 {
		return nil, unsupported("the Device records no primary interface MAC and the BMC reports no NIC MAC, so no boot can be served")
	}
	if err := work.Step(ctx, site.Step{Name: burnInFlow.record, Payload: run.record, Send: func(context.Context) error { return nil }}); err != nil {
		return nil, err
	}
	// The window opens before the server is changed, so a window the
	// endpoint refuses has cost the server nothing.
	window, _, err := k.window(ctx, work, core, plan, run.record)
	if err != nil {
		var refusal *custody.Refusal
		run.windowRefused = errors.As(err, &refusal)
		return nil, err
	}
	if run.record, err = core.ready(ctx, work, plan.boot, run.record, window, &run.unsent); err != nil {
		return nil, err
	}
	if err := core.arm(ctx, work, plan.boot, run.record, window); err != nil {
		return nil, err
	}
	if err := core.bootArmed(ctx, work, plan.boot, run.record, window); err != nil {
		return nil, err
	}
	verdict, err := k.awaitRunning(ctx, work, core, plan, window)
	if err != nil {
		return nil, err
	}
	if err := core.provenArm(ctx, work, plan.boot, window); err != nil {
		return nil, err
	}
	// The image is running or has refused to: the armed boot is spent, and
	// the boot settings go back before the long wait.
	restored, err := core.restore(ctx, work, plan.boot, run.record, nil)
	if err != nil {
		return nil, unproven("the boot settings restore is unverified", err)
	}
	if verdict == nil {
		if verdict, err = k.awaitVerdict(ctx, work, core, plan, window); err != nil {
			return nil, err
		}
	}
	if err := work.Step(ctx, site.Step{Name: stepBurnInVerdict, Payload: verdict, Idempotent: true, Send: func(context.Context) error { return nil }}); err != nil {
		return nil, err
	}
	wait := core.shutdownWait()
	if verdict.Refused {
		wait = 0
	}
	retry := k.newOffRetry(work, core)
	if err := k.finalOff(ctx, work, core, wait, retry); err != nil {
		return nil, err
	}
	// The verdict is about the admitted server only if the BMC still
	// reports it.
	work.Report(ops.StepCheckingEvidence, nil)
	after, err := k.hardwareAfter(ctx, work, core, retry)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(after.SerialNumber), strings.TrimSpace(work.Snapshot.Extra[custody.SnapshotSerialNumber])) || !strings.EqualFold(after.UUID, work.Snapshot.SystemUUID) {
		return nil, &site.Cause{Message: "the BMC reports another serial number or system UUID after the burn-in than the Device records"}
	}
	// The verdict is proven from here on: a window that will not close
	// expires on its own.
	var closeFailedAt time.Time
	if err := core.closeVerified(ctx, work, plan.boot); err != nil {
		if ctx.Err() != nil && !site.DeadlinePassed(ctx) {
			return nil, err
		}
		closeFailedAt = core.now()
	}
	if err := work.Store().DeleteRecord(work.Device, burnInWindowRecord, work.Key()); err != nil {
		return nil, err
	}
	_ = work.Store().DeleteRecord(work.Device, burnInEnrollRecord, work.Key())
	evidence, err = k.evidence(work, core, plan, inspected, *verdict, run.record, restored, closeFailedAt)
	if note := joinNotes(core.leftoverNote(work), core.firmwareNote(work), core.loaderNote(ctx, plan.boot.key), core.hiddenURINote(work)); note != "" && err == nil {
		if noted, ok := evidence.(site.Noted); ok {
			return site.Noted{Evidence: noted.Evidence, Message: note + ". " + noted.Message}, nil
		}
		return site.Noted{Evidence: evidence, Message: note}, nil
	}
	return evidence, err
}

func (k HTTPSBurnIn) windowLookup() time.Duration {
	if k.WindowLookup > 0 {
		return k.WindowLookup
	}
	return burnInUndoTimeout
}

// lookup asks the endpoint for the operation's window. A late start may be
// a restart in the middle of a run, so it keeps asking an endpoint it cannot
// reach until windowLookup has passed.
func (k HTTPSBurnIn) lookup(ctx context.Context, core HTTPSInstall, plan burnInPlan, recovering bool) (httpsboot.WindowStatus, bool, error) {
	until := time.Now().Add(k.windowLookup())
	for {
		status, found, err := core.endpoint().Window(ctx, plan.boot.key)
		if err == nil || !recovering || !time.Now().Before(until) {
			return status, found, err
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return status, false, err
		}
	}
}

// window opens the operation's burn-in window for the plan's image. The
// site knows nothing of the image: it sends the plan's digest and the
// endpoint decides whether it serves it.
func (k HTTPSBurnIn) window(ctx context.Context, work *site.Work, core HTTPSInstall, plan burnInPlan, record installRecord) (installWindow, bool, error) {
	request := func(now, fetchExpires time.Time, token string) httpsboot.OpenRequest {
		config := httpsboot.BurnInConfig{Version: httpsboot.BurnInConfigVersion, Operation: plan.boot.key, SystemUUID: plan.boot.systemUUID,
			DurationSeconds: int(plan.duration / time.Second),
			Report:          httpsboot.ReportConfig{URL: httpsboot.ReportURL(core.BootURL.Addr, plan.boot.key), Token: token}, TrustPEM: core.RootPEM}
		return httpsboot.OpenRequest{Device: work.Device, Operation: work.Key(), Fence: work.Fence, MACs: record.MACs, Kind: httpsboot.WindowKindBurnIn,
			LoaderDigest: core.LoaderDigest, ImageDigest: plan.digest, FetchExpires: fetchExpires, ReportExpires: minTime(now.Add(httpsboot.MaxReportWindow), work.Deadline), BurnIn: &config}
	}
	refused := func(err error) string {
		switch {
		case errors.Is(err, httpsboot.ErrBurnInOff):
			return "the site's boot endpoint serves no burn-in image; deploy it with a burn-in image and its digest, then commission again"
		case errors.Is(err, httpsboot.ErrBurnInImage):
			return "the site's boot endpoint serves another burn-in image than the plan pins; replace the plan with one that pins the image the endpoint serves, or deploy the plan's image"
		case errors.Is(err, httpsboot.ErrLoaderImage):
			return "the boot endpoint serves another loader than this site's build expects: the endpoint and the site run different builds" +
				core.sentNothing(work, ", and nothing was sent to the server") + ". Commission again once both run the same build"
		case errors.Is(err, httpsboot.ErrWindowConflict):
			return "the boot endpoint refused the burn-in window: another window holds the key, the Device or one of its boot MACs, or it has no room"
		case errors.Is(err, httpsboot.ErrWindowDenied):
			return "the boot endpoint refused the site's token for the burn-in window"
		case errors.Is(err, httpsboot.ErrWindowInvalid):
			return "the boot endpoint found the burn-in window request invalid; an endpoint from before burn-in windows answers so"
		case errors.Is(err, httpsboot.ErrInstallsOff):
			return "the boot endpoint serves no windows"
		}
		return ""
	}
	return core.openWindow(ctx, work, plan.boot.key, record, request, refused, nil)
}

// refusalMeaning says what each code of an image that did not run means to
// the staff who read the operation.
var refusalMeaning = map[string]string{
	httpsboot.BurnInCodeDiskVisible:     "it saw a disk, which the image must not be able to reach: check the image the boot endpoint serves",
	httpsboot.BurnInCodeTrustMismatch:   "it was built for another boot root than this site's: check the image the boot endpoint serves",
	httpsboot.BurnInCodeSystemUUID:      "it could not read the server's system UUID from firmware",
	httpsboot.BurnInCodeWrongServer:     "firmware reports another system UUID to it than the admitted one",
	httpsboot.BurnInCodeSysfsUnreadable: "it could not read the kernel's list of hardware",
	httpsboot.BurnInCodeCPUAffinity:     "it could not run on every online CPU, from how it was booted or from having more CPUs than it supports",
	httpsboot.BurnInCodeMeminfo:         "it could not read how much memory the kernel has available",
	httpsboot.BurnInCodeUnmappable:      "the kernel refused it the memory to test, which does not say how much the server has",
}

// refusal is the unknown outcome of a code that is no finding about the
// hardware, and nil for one that is. An image that declined to test, or
// that reported a code this version does not know, tested nothing that can
// be recorded, so the run fails with no verdict.
func refusal(code string) error {
	switch httpsboot.ClassifyBurnInCode(code) {
	case httpsboot.BurnInHardwareFinding:
		return nil
	case httpsboot.BurnInRefusal:
		why := refusalMeaning[code]
		if why == "" {
			why = "the image declined to test the server"
		}
		return &site.Cause{Message: "the burn-in image did not run the burn-in (" + code + "): " + why + ". It tested nothing, so the burn-in's outcome is unknown"}
	}
	return &site.Cause{Message: "the burn-in image failed with a code this site does not know, so it cannot say whether the hardware failed; the burn-in's outcome is unknown"}
}

// heardBurnIn records the server's reports the boot endpoint shows: a boot
// file fetched since the last read, or a post from the burn-in image, and
// reports BurningIn once the image says its workload runs.
func heardBurnIn(work *site.Work, now time.Time, status httpsboot.WindowStatus, served *httpsboot.Served) {
	seen := status.Served
	if seen.Loader && !served.Loader || seen.Script && !served.Script || seen.Vmlinuz && !served.Vmlinuz || seen.Initrd && !served.Initrd || seen.Config && !served.Config {
		work.Heard(now)
	}
	*served = seen
	burnIn := status.BurnIn
	if burnIn == nil {
		return
	}
	if burnIn.LastStatusAt != nil {
		work.Heard(*burnIn.LastStatusAt)
	}
	if burnIn.RunStartedAt != nil && burnIn.State != httpsboot.InstallerFailed {
		work.Report(ops.StepBurningIn, nil)
	}
}

// failedStatus is the outcome of an image that posted a failed status. A
// finding about the hardware is a failed verdict with its code; anything
// else is no verdict.
func failedStatus(work *site.Work, plan burnInPlan, status httpsboot.WindowStatus, now time.Time) (*burnInVerdict, error) {
	code, served := status.BurnIn.Code, status.Served
	if err := refusal(code); err != nil {
		return nil, err
	}
	// A finding is the admitted server's only if the endpoint served this
	// window's whole boot to one pinned source: the image compares the
	// server's system UUID with the window's before it measures anything.
	if status.Source == "" || !served.Loader || !served.Script || !served.Vmlinuz || !served.Initrd || !served.Config {
		return nil, &site.Cause{Message: "the burn-in window holds a failure the endpoint did not serve the burn-in image for, so it does not prove the image ran; the burn-in's outcome is unknown"}
	}
	started, _ := work.JournaledAt(burnInFlow.powerOn)
	completed := now
	if at := status.BurnIn.LastStatusAt; at != nil {
		completed = *at
	}
	return &burnInVerdict{Result: ops.BurnInFailed, StartedAt: started.UTC(), CompletedAt: completed.UTC(), Refused: true,
		Report: &ops.BurnInReportEvidence{SystemUUID: plan.boot.systemUUID, SourceAddress: status.Source, Code: code}}, nil
}

// burnInWindow reads the window as a burn-in window.
func (k HTTPSBurnIn) burnInWindow(ctx context.Context, work *site.Work, core HTTPSInstall, plan burnInPlan, window installWindow) (httpsboot.WindowStatus, bool, error) {
	status, read, err := core.readWindow(ctx, work, plan.boot, window)
	if err != nil || !read {
		return status, read, err
	}
	if status.Kind != httpsboot.WindowKindBurnIn || status.BurnIn == nil {
		return status, false, &site.Cause{Message: "the boot endpoint's window is not a burn-in window; the burn-in's outcome is unknown"}
	}
	return status, true, nil
}

// awaitRunning waits until the image reports the workload running. It
// returns a verdict only when the image refused to start the run. Nothing
// running by the end of the fetch window, or a server that powers off
// first, is an unknown outcome.
func (k HTTPSBurnIn) awaitRunning(ctx context.Context, work *site.Work, core HTTPSInstall, plan burnInPlan, window installWindow) (*burnInVerdict, error) {
	watch := core.watchPower(work)
	var offSince time.Time
	var served httpsboot.Served
	fetchExpires := window.Request.FetchExpires
	work.Report(ops.StepAwaitingInstaller, &fetchExpires)
	for {
		power, powerErr := watch.read(ctx, false)
		if errors.Is(powerErr, redfish.ErrIdentity) {
			return nil, &site.Cause{Message: "the BMC reports another system", Err: powerErr}
		}
		status, read, err := k.burnInWindow(ctx, work, core, plan, window)
		if err != nil {
			return nil, err
		}
		if read && !status.Served.Loader && core.now().Before(window.Request.FetchExpires) {
			if err := core.armedNIC(ctx, work, window, max(core.poll(), time.Second)); err != nil {
				return nil, err
			}
		}
		if read {
			if _, err := core.servedLoader(status); err != nil {
				return nil, err
			}
			heardBurnIn(work, core.now(), status, &served)
			burnIn := status.BurnIn
			switch {
			case status.Closed:
				return nil, &site.Cause{Message: "the burn-in window closed before the image reported running; the burn-in's outcome is unknown"}
			case burnIn.State == httpsboot.InstallerFailed:
				return failedStatus(work, plan, status, core.now())
			case burnIn.Report != nil || burnIn.RunStartedAt != nil:
				return nil, nil
			case !core.now().Before(window.Request.FetchExpires):
				switch {
				case status.Served.Config:
					return nil, &site.Cause{Message: "the fetch window ended before the burn-in image reported running: it fetched its config and never started the run"}
				case status.ConfigHandedOut():
					return nil, &site.Cause{Message: "the fetch window ended before the burn-in image reported running: " + configHandedOut + ", so the image may have started the run"}
				case status.Served.Loader:
					return nil, &site.Cause{Message: "the fetch window ended before the burn-in image reported running: firmware fetched the loader, and the boot endpoint had recorded no fetch of its config"}
				}
				return nil, &site.Cause{Message: "the fetch window ended before the burn-in image reported running: firmware never fetched the loader; it may have refused it or booted something else" + k.bootNIC(work, core, plan)}
			}
		}
		if read && powerErr == nil {
			if power.State == "Off" {
				if offSince.IsZero() {
					offSince = core.now()
				}
				if core.now().Sub(offSince) > core.offGrace() {
					return nil, &site.Cause{Message: "the server powered off before the burn-in image reported running; the burn-in's outcome is unknown"}
				}
			} else {
				offSince = time.Time{}
			}
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return nil, err
		}
	}
}

func (k HTTPSBurnIn) bootNIC(work *site.Work, core HTTPSInstall, plan burnInPlan) string {
	if plan.boot.bootMAC == "" {
		return ""
	}
	if note := core.otherNIC(work, plan.boot); note != "" {
		return "; " + note
	}
	if _, recorded, err := journalEntry(work, burnInFlow.arm+armNIC); err == nil && !recorded {
		return "; the BMC listed no HTTP boot option for this window's loader, so the NIC firmware booted from is unknown"
	}
	return ""
}

// awaitVerdict waits for the image's one verdict and proves it: one report,
// from the source the window is pinned to, for the admitted server, no
// sooner after the workload began than the plan's duration, in the window
// this operation opened, after that source fetched every file
// of the boot. Anything else is an unknown outcome, never a failed burn-in:
// a lost window, a report window that ends, an image whose last status is
// stale, or a server that powers off without a verdict.
func (k HTTPSBurnIn) awaitVerdict(ctx context.Context, work *site.Work, core HTTPSInstall, plan burnInPlan, window installWindow) (*burnInVerdict, error) {
	watch := core.watchPower(work)
	var offSince time.Time
	var served httpsboot.Served
	for {
		power, powerErr := watch.read(ctx, false)
		if errors.Is(powerErr, redfish.ErrIdentity) {
			return nil, &site.Cause{Message: "the BMC reports another system", Err: powerErr}
		}
		status, read, err := k.burnInWindow(ctx, work, core, plan, window)
		if err != nil {
			return nil, err
		}
		if read {
			heardBurnIn(work, core.now(), status, &served)
			burnIn := status.BurnIn
			switch {
			case burnIn.State == httpsboot.InstallerFailed:
				return failedStatus(work, plan, status, core.now())
			case burnIn.Report != nil && burnIn.ReportReceivedAt != nil:
				return k.verified(status, plan, window)
			case status.Closed || !status.ReportOpen:
				return nil, &site.Cause{Message: "the report window ended with no burn-in verdict; the burn-in's outcome is unknown"}
			case burnIn.LastStatusAt == nil || core.now().Sub(*burnIn.LastStatusAt) > k.statusStale():
				return nil, &site.Cause{Message: "the burn-in image stopped reporting and sent no verdict: its last status is older than " + k.statusStale().String() + ", so the run hung or lost its network; the burn-in's outcome is unknown"}
			}
		}
		// The image reports before it powers off, and the window was read
		// after the power state, so a server that stays off with no verdict
		// will send none.
		if read && powerErr == nil {
			if power.State == "Off" {
				if offSince.IsZero() {
					offSince = core.now()
				}
				if core.now().Sub(offSince) > core.offGrace() {
					return nil, &site.Cause{Message: "the server powered off without a burn-in verdict; the burn-in's outcome is unknown"}
				}
			} else {
				offSince = time.Time{}
			}
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return nil, err
		}
	}
}

// verified proves the window's report and returns its verdict.
func (k HTTPSBurnIn) verified(status httpsboot.WindowStatus, plan burnInPlan, window installWindow) (*burnInVerdict, error) {
	unknown := func(why string) (*burnInVerdict, error) {
		return nil, &site.Cause{Message: "the burn-in verdict does not prove the run: " + why + "; the burn-in's outcome is unknown"}
	}
	burnIn, served := status.BurnIn, status.Served
	report, err := status.VerifyBurnIn(plan.expectation())
	if err != nil {
		if short := plan.shortfall(status); short != "" {
			return nil, &site.Cause{Message: short + ". The image did not cover the plan's hardware, so the burn-in's outcome is unknown: the server may have less than the plan lists, or the plan may list more than the model has"}
		}
		return unknown(strings.TrimPrefix(strings.TrimPrefix(err.Error(), httpsboot.ErrBurnInUnverifiable.Error()+": "), "httpsboot: "))
	}
	switch {
	case burnIn.State == httpsboot.InstallerFailed || burnIn.RunStartedAt == nil || burnIn.ReportReceivedAt == nil:
		return unknown("the window's state changed while it was read")
	case burnIn.ReportReceivedAt.After(window.Request.ReportExpires.Add(custody.FirstBootClockSkew)):
		return unknown("it was received after the report window's deadline")
	case !served.Loader || !served.Script || !served.Vmlinuz || !served.Initrd || !served.Config:
		return unknown("the endpoint did not serve the window's loader, script, kernel, image and config, so the burn-in image did not boot from it")
	}
	verdict := &burnInVerdict{StartedAt: burnIn.RunStartedAt.UTC(), CompletedAt: burnIn.ReportReceivedAt.UTC(),
		Report: &ops.BurnInReportEvidence{SystemUUID: report.SystemUUID, SourceAddress: burnIn.From, CPUs: int64(report.CPUs), TestedBytes: report.TestedBytes, Passes: report.Passes}}
	switch report.Result {
	case httpsboot.BurnInPassed:
		verdict.Result = ops.BurnInPassed
	case httpsboot.BurnInFailed:
		if err := refusal(report.Code); err != nil {
			return nil, err
		}
		verdict.Result, verdict.Report.Code = ops.BurnInFailed, report.Code
	default:
		return unknown("it names no result")
	}
	return verdict, nil
}

// offRetry spaces the reads of a BMC that does not answer once the verdict is
// in. One run has one, so a BMC that comes and goes is not read more often
// than one that stays away.
type offRetry struct {
	now            func() time.Time
	until          time.Time
	delay, longest time.Duration
}

func (k HTTPSBurnIn) newOffRetry(work *site.Work, core HTTPSInstall) *offRetry {
	first := k.offRetry()
	return &offRetry{now: core.now, until: work.Deadline.Add(-burnInCleanupAllowance), delay: first, longest: burnInOffRetryGrowth * first}
}

// again waits before one more read, and reports false when the time for
// retries is over.
func (r *offRetry) again(ctx context.Context) (bool, error) {
	left := r.until.Sub(r.now())
	if left <= 0 {
		return false, nil
	}
	err := sleep(ctx, min(r.delay, left))
	r.delay = min(2*r.delay, r.longest)
	return err == nil, err
}

// showOff shows the server off: it waits up to wait for the image's own
// power off, then sends ForceOff and reads the power state back. A BMC that
// does not answer is read again as retry allows. ForceOff is never sent while
// the BMC does not answer, nor to a server that reads Off or that a newer
// operation holds.
func (k HTTPSBurnIn) showOff(ctx context.Context, work *site.Work, core HTTPSInstall, wait time.Duration, retry *offRetry) error {
	for {
		var sent error
		off, err := core.awaitOff(ctx, work, wait)
		if !off && ctx.Err() == nil && !errors.Is(err, redfish.ErrIdentity) && !redfish.Unrenderable(err) {
			if k.superseded(work) {
				return errors.New("a newer operation holds the Device")
			}
			sent = conn(work).Reset(ctx, "ForceOff")
			if off, err = core.awaitOff(ctx, work, k.offObserve()); !off && err == nil {
				err = errors.New("power off not observed")
			}
		}
		switch {
		case off:
			return nil
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case !redfish.Unrenderable(err):
			return errors.Join(sent, err)
		}
		if again, stopped := retry.again(ctx); stopped != nil {
			return stopped
		} else if !again {
			return errors.Join(sent, err)
		}
		wait = 0
	}
}

func notShownOff(err error) error {
	return &site.Cause{Message: "the burn-in reported its verdict, but the server could not be shown powered off, so the verdict is not recorded", Err: err}
}

// finalOff is the journaled power off that ends a run with a verdict. It is
// sent again after a crash: a server that reads Off is sent nothing.
func (k HTTPSBurnIn) finalOff(ctx context.Context, work *site.Work, core HTTPSInstall, wait time.Duration, retry *offRetry) error {
	err := work.Step(ctx, site.Step{Name: stepBurnInFinalOff, Payload: powerOnPayload{SentAt: core.now().UTC()}, Idempotent: true,
		Send: func(ctx context.Context) error { return k.showOff(ctx, work, core, wait, retry) }})
	if err != nil {
		return notShownOff(err)
	}
	return nil
}

// hardwareAfter reads the server's identity after the final power off. The
// read is many requests, so after one a BMC did not answer, the power state
// alone is read until the BMC answers. An outage may also have powered the
// server on, so it is shown off again before the hardware is read again.
func (k HTTPSBurnIn) hardwareAfter(ctx context.Context, work *site.Work, core HTTPSInstall, retry *offRetry) (redfish.Hardware, error) {
	for {
		after, err := conn(work).BMC.Hardware(ctx, conn(work).System)
		if err == nil {
			return after, nil
		}
		again := false
		if ctx.Err() == nil && redfish.Unrenderable(err) {
			again, _ = retry.again(ctx)
		}
		if !again {
			return redfish.Hardware{}, &site.Cause{Message: "the server's identity could not be read after the burn-in", Err: err}
		}
		if err := k.showOff(ctx, work, core, 0, retry); err != nil {
			return redfish.Hardware{}, notShownOff(err)
		}
	}
}

// undo ends a run that failed after its window was requested: it clears a
// boot override that is still this burn-in's, closes the window and powers
// the server off. Unlike an install it changes power: a burn-in never
// leaves a server running. It never writes over boot settings someone else
// changed, and an enrolled boot root stays enrolled. It returns cause with
// what it changed and whether the server was shown off.
//
// A worker that lost its fence closes its own window and sends the BMC
// nothing: a newer operation may be driving the server, and its power and
// boot settings are that operation's now. The journal refuses a superseded
// step, so the close is sent without it.
func (k HTTPSBurnIn) undo(ctx context.Context, work *site.Work, core HTTPSInstall, plan burnInPlan, run burnInRun, cause error) error {
	if k.superseded(work) {
		// The message stands by itself: a wrapped superseded cause would be
		// reported as that and nothing else.
		note := "a newer operation superseded this burn-in and holds the Device, so this worker sent the server nothing more: its power and boot override were left as they are, and "
		if core.closeStep(plan.boot).Send(ctx) == nil {
			return &site.Cause{Message: note + "the burn-in window was closed; the burn-in's outcome is unknown"}
		}
		return &site.Cause{Message: note + "the burn-in window could not be shown closed; the burn-in's outcome is unknown"}
	}
	step := func(step site.Step) error { return work.Step(ctx, step) }
	var notes []string
	_, opened, _ := journalEntry(work, burnInFlow.window)
	windowDone := work.Journaled(burnInFlow.window)
	if _, armed, _ := journalEntry(work, burnInFlow.arm); armed || run.adopted {
		switch err := step(core.restoreStep(work, run.record.Style, core.armedSecretSHA256(ctx, work, plan.boot))); {
		case err == nil:
			notes = append(notes, core.clearedNote(work))
		case errors.Is(err, redfish.ErrBootChanged):
			notes = append(notes, "someone else's boot settings were left in place")
		default:
			notes = append(notes, "the boot override could not be shown cleared and may still be armed")
		}
	}
	if step(core.closeStep(plan.boot)) == nil {
		_ = work.Store().DeleteRecord(work.Device, burnInWindowRecord, work.Key())
		notes = append(notes, "the burn-in window was closed")
	} else {
		notes = append(notes, "the burn-in window could not be shown closed")
	}
	// A window whose open was never answered may not exist, and nothing was
	// sent to the server for it.
	switch {
	case !run.adopted && opened && !windowDone:
		if note := core.sentNothing(work, "nothing was sent to the server"); note != "" {
			notes = append(notes, note)
		}
	case k.superseded(work):
		// The fence can move while the undo runs, and the power-off is sent
		// outside the journal, so it is checked again here.
		notes = append(notes, "a newer operation took the Device during the undo, so the server's power was left as it is")
	case !run.adopted && core.onOnlyToArm(work, cause):
		// The cause says what became of the server's power.
		cause = core.returnArmPower(ctx, work, &run.unsent, cause)
	case core.forceOff(ctx, work, 0, k.offObserve()) == nil:
		notes = append(notes, "the server was shown powered off")
	default:
		notes = append(notes, "the server could not be shown powered off and may still be running")
	}
	if !run.unsent.root && work.Journaled(burnInFlow.enrollRoot) {
		notes = append(notes, "the boot root the worker enrolled stays enrolled")
	}
	return appendCauseOf(burnInFlow.noun, ctx, cause, strings.Join(notes, ", "))
}

// superseded reports whether a newer operation holds the Device. A fence
// that cannot be read counts as superseded, so the BMC is sent nothing.
func (k HTTPSBurnIn) superseded(work *site.Work) bool { return superseded(work) }

// evidence is the commissioning evidence of a run with a proven verdict.
func (k HTTPSBurnIn) evidence(work *site.Work, core HTTPSInstall, plan burnInPlan, evidence ops.CommissioningEvidence, verdict burnInVerdict,
	record installRecord, restored redfish.BootSettings, closeFailedAt time.Time) (any, error) {
	for _, step := range custody.HTTPSBurnInSteps {
		at, ok := work.JournaledAt(step.Name)
		switch {
		case ok:
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: step.Name, CompletedAt: metaNow(at)})
		case step.Name == custody.HTTPSBurnInClose && !closeFailedAt.IsZero():
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: custody.HTTPSBurnInCloseFailed, CompletedAt: metaNow(closeFailedAt)})
		case !step.Optional:
			return nil, &site.Cause{Message: "the burn-in journal is incomplete"}
		}
	}
	evidence.BurnIn = &ops.BurnInEvidence{Method: ops.HTTPSBootBurnIn, WorkloadDigest: plan.digest, RedfishOff: true, Result: verdict.Result,
		StartedAt: metaNow(verdict.StartedAt), CompletedAt: metaNow(verdict.CompletedAt), Report: verdict.Report,
		HTTPSBoot: &ops.HTTPSBootEvidence{BootURI: core.BootURL.RedactedWindowURL(), SourceAddress: verdict.Report.SourceAddress,
			OriginalURI: string(record.URIState), RestoredURI: string(restored.URIState), Restored: true, OverrideConsumed: true, PowerAfter: "Off"}}
	evidence.Result = ops.CommissioningPassed
	if verdict.Result != ops.BurnInPassed {
		evidence.Result, evidence.FailedPhase = ops.CommissioningFailed, ops.PhaseBurnIn
		evidence.Mismatches = []string{"the burn-in image reported a failure: " + verdict.Report.Code}
	}
	if !closeFailedAt.IsZero() {
		return site.Noted{Evidence: fit(evidence), Message: "the verdict is proven, but the boot endpoint could not be shown to have closed the burn-in window. " +
			"It closes by itself when its report window ends, and until then a new commissioning or installation of this server is refused"}, nil
	}
	return fit(evidence), nil
}
