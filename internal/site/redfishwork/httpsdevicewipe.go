package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// HTTPSDeviceWipe is the release wipe worker of a hardware site. It boots the
// server once from the HTTPS boot endpoint into the installer, which finds
// every planned drive by its serial number, waits until the worker has
// rechecked the fence, the BMC, the server and the boot window, and then
// erases every drive at once and checks it. A drive is overwritten and read
// back in full, or has the drive block erase itself when its plan prefers
// that and the manager that admitted the wipe takes the evidence. A block
// erase is read back in full, or by a Canary check of sampled ranges when
// the drive's plan names one and the manager takes Canary evidence. The evidence records the method the
// installer reports for each drive, so a site process that takes over a wipe
// another build began records what that build asked for. The erase goes on without the
// worker: a worker that stops leaves it running, and the next one follows it.
type HTTPSDeviceWipe struct {
	Boot *HTTPSInstall
	// Off refuses every wipe as a kind the site has no worker for, and stops
	// one that an earlier site process began while this was not set.
	Off          bool
	OffObserve   time.Duration
	WindowLookup time.Duration
	// OffRetry is the first delay between reads of a BMC that does not
	// answer once every disk is wiped. It defaults to burnInOffRetry.
	OffRetry time.Duration
	// BriefGap is the longest gap in the BMC's answers after that which
	// counts for nothing. It defaults to wipeBriefGap.
	BriefGap time.Duration
	// Follow is how often the worker reads the endpoint while the erase runs.
	// It defaults to 30 seconds. The BMC is not read meanwhile.
	Follow time.Duration
	// Silence is how long the worker waits for the next accepted post of a
	// running erase. It defaults to httpsboot.EraseSilence and five minutes.
	Silence time.Duration
	// BMCEraseWait bounds how long the BMC erases of all drives behind a
	// RAID controller may take, from when the installer became ready. It
	// defaults to 25 minutes, less than the installer waits.
	BMCEraseWait time.Duration
	// BMCListWait bounds how long the worker waits, with the server held in
	// the installer, for the BMC to list every planned drive behind a RAID
	// controller and to run no task. It defaults to five minutes.
	BMCListWait time.Duration
	// RefusedRetry is how long after a refused login the worker reads a BMC
	// erase task again, once. It defaults to one minute.
	RefusedRetry time.Duration
	power        *wipePower
}

var (
	_ site.StepReporter = HTTPSDeviceWipe{}
	_ site.Kind         = HTTPSDeviceWipe{}
	_ site.InputChecker = HTTPSDeviceWipe{}
	_ site.Resumer      = HTTPSDeviceWipe{}
)

const (
	stepReleaseAuthorize = "devicewipe-authorize"
	stepReleaseErased    = "devicewipe-erased"
	stepReleaseFinalOff  = "devicewipe-final-off"

	releaseResume = httpsboot.EraseSilence

	releaseIdentityWait = 10 * time.Minute
)

var releaseFlow = bootFlow{record: "devicewipe-record", window: "devicewipe-window", enrollRoot: "devicewipe-enroll-root", powerOff: "devicewipe-power-off",
	arm: "devicewipe-arm", powerOn: "devicewipe-power-on", restore: "devicewipe-restore", close: "devicewipe-close",
	windowRecord: "httpsdevicewipe", enrollRecord: "httpsdevicewipe-enroll", firmware: firmwareStepsOf("devicewipe"), noun: "release wipe", purpose: "a release wipe", armOn: true, notStarted: ops.CauseEraserNotStarted}

// ReportedStep names the progress step each journaled step of the wipe
// begins. The steps that undo a failed wipe name none: Undoing covers them.
func (HTTPSDeviceWipe) ReportedStep(journaled string) (string, bool) {
	firmware := releaseFlow.firmware
	switch {
	case strings.Contains(journaled, "undo"), strings.HasPrefix(journaled, releaseFlow.restore), journaled == releaseFlow.close, journaled == releaseFlow.record:
		return "", false
	case strings.HasPrefix(journaled, "devicewipe-bmc-"):
		return ops.StepBMCErasing, true
	case journaled == releaseFlow.powerOff, journaled == stepReleaseFinalOff:
		return ops.StepPoweringOff, true
	case journaled == releaseFlow.powerOn:
		return ops.StepPoweringOn, true
	case journaled == stepReleaseAuthorize:
		return ops.StepErasing, true
	case journaled == releaseFlow.window, journaled == releaseFlow.enrollRoot, strings.HasPrefix(journaled, releaseFlow.arm),
		journaled == firmware.plan, journaled == firmware.enable, journaled == firmware.applyOn, journaled == firmware.applyOff:
		return ops.StepArmingBoot, true
	}
	return "", false
}

// eraseMethods maps each method this site runs to the installer's name for it.
var eraseMethods = map[ops.CleaningMethod]string{ops.MethodOverwrite: httpsboot.EraseOverwrite, ops.MethodBlockErase: httpsboot.EraseBlockErase}

// erasedBy is the method the installer reports for a disk, or false for one
// this site does not run.
func erasedBy(disk httpsboot.ErasedDisk) (ops.CleaningMethod, bool) {
	for method, name := range eraseMethods {
		if name == disk.Method {
			return method, true
		}
	}
	return "", false
}

var releaseEvidenceSteps = []string{releaseFlow.window, releaseFlow.arm, releaseFlow.powerOn, releaseFlow.restore, stepReleaseBMCErased, stepReleaseAuthorize, stepReleaseErased, stepReleaseFinalOff, releaseFlow.close}

// releaseSteps is the evidence of each of the wipe's journaled steps.
func releaseSteps(work *site.Work) []ops.StepEvidence {
	var steps []ops.StepEvidence
	for _, name := range releaseEvidenceSteps {
		if at, ok := work.JournaledAt(name); ok {
			steps = append(steps, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
		}
	}
	return steps
}

type releasePlan struct {
	spec ops.DeviceWipeSpec
	// disks is what this process asks the installer for, and runs the
	// methods it may count under the wipe's admission. opened says this
	// process opened the window, so disks is what the installer was told.
	// host are the planned drives disks names, in the same order, and bmc
	// the drives behind a RAID controller, which the BMC erases.
	disks  []httpsboot.EraseDisk
	host   []ops.PlannedDrive
	bmc    []ops.PlannedDrive
	runs   []ops.CleaningMethod
	canary []ops.CleaningMethod
	opened bool
	boot   installPlan
}

type releaseRun struct {
	record                 installRecord
	adopted, windowRefused bool
	// foreign is true once the endpoint showed another window under this
	// operation's key.
	foreign bool
	unsent  unsentWrites
}

func (k HTTPSDeviceWipe) offObserve() time.Duration {
	if k.OffObserve > 0 {
		return k.OffObserve
	}
	return powerOffObserve
}

func (k HTTPSDeviceWipe) windowLookup() time.Duration {
	if k.WindowLookup > 0 {
		return k.WindowLookup
	}
	return wipeUndoTimeout
}

func (k HTTPSDeviceWipe) follow() time.Duration {
	if k.Follow > 0 {
		return k.Follow
	}
	return 30 * time.Second
}

func (k HTTPSDeviceWipe) silence() time.Duration {
	if k.Silence > 0 {
		return k.Silence
	}
	return httpsboot.EraseSilence + httpsboot.EraseLease
}

func (k HTTPSDeviceWipe) core() HTTPSInstall {
	core := *k.Boot
	core.flow = &releaseFlow
	return core
}

func (k HTTPSDeviceWipe) plan(assignment site.Assignment) (releasePlan, *custody.Refusal) {
	var spec ops.DeviceWipeSpec
	if err := json.Unmarshal(assignment.Inputs, &spec); err != nil {
		return releasePlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceWipe spec"}
	}
	if refusal := wipeBoots(k.Boot); refusal != nil {
		return releasePlan{}, refusal
	}
	// A release wipe names the allocation it cleans up after. A free
	// server's wipe names the staff DeviceWipeRequest it is for instead, and
	// the coordinator admits it only while nobody holds the server.
	released := spec.Authority.AllocationRef != nil && spec.Authority.AllocationRef.Name != "" && spec.WipeRequest == nil
	requested := spec.Authority.AllocationRef == nil && spec.Authority.ServiceRequest != nil && spec.WipeRequest != nil && spec.WipeRequest.Name != ""
	if !released && !requested {
		return releasePlan{}, unsupported("a release wipe names the allocation it cleans up after, and a free server's wipe its wipe request")
	}
	if assignment.Snapshot.Extra[custody.SnapshotWipeDrives] != custody.WipeDrivesAccepted {
		return releasePlan{}, unsupported("the manager that admitted the wipe does not read evidence for each drive, or gave the wipe no deadline for its drives; nothing was sent")
	}
	if refusal := custody.NoBootNetwork(spec.BootNetwork); refusal != nil {
		return releasePlan{}, refusal
	}
	// The site runs block erase only where the manager that admitted the
	// wipe takes its evidence.
	// Its Canary check likewise runs only where that manager takes Canary
	// evidence.
	accepted := []ops.CleaningMethod{ops.MethodOverwrite}
	if assignment.Snapshot.Extra[custody.SnapshotWipeBlockErase] == custody.WipeBlockEraseAccepted {
		accepted = append(accepted, ops.MethodBlockErase)
	}
	var canary []ops.CleaningMethod
	if assignment.Snapshot.Extra[custody.SnapshotWipeCanary] == custody.WipeCanaryAccepted {
		canary = custody.ProvenCanaryMethods
	}
	// The BMC erases a drive behind a RAID controller only where the
	// manager that admitted the wipe takes the BMC's task as its proof.
	if assignment.Snapshot.Extra[custody.SnapshotWipeBMCErase] == custody.WipeBMCEraseAccepted {
		accepted = append(accepted, ops.MethodBMCSecureErase)
	}
	capability := httpsEraseCapability.Accepting(accepted...).AcceptingCanary(canary...)
	disks, err := custody.PlanErase(capability, spec.Drives)
	if err != nil {
		return releasePlan{}, &custody.Refusal{Reason: custody.ReasonTargetDisks, Message: err.Error()}
	}
	bmc, host := custody.BMCDrives(spec.Drives)
	plan := releasePlan{spec: spec, runs: capability.Methods, canary: capability.CanaryMethods, disks: disks, host: host, bmc: bmc}
	systemUUID := strings.ToLower(assignment.Snapshot.SystemUUID)
	if systemUUID == "" {
		return releasePlan{}, &custody.Refusal{Reason: site.ReasonInputMismatch, Message: "the admission snapshot names no system UUID"}
	}
	bootMAC, err := httpsboot.CanonicalMAC(assignment.Snapshot.BootMACAddress)
	if err != nil {
		return releasePlan{}, unsupported("the admission snapshot names no boot NIC MAC for the wipe's boot interface")
	}
	plan.boot = installPlan{key: httpsboot.WindowKey(assignment.Key()), systemUUID: systemUUID, bootMAC: bootMAC}
	return plan, nil
}

// httpsEraseCapability is what the HTTPS release wipe erases: NVMe drives,
// by overwrite or by the drive's block erase, each read back in full, or a
// block erase checked by Canary samples, as many as one erase config names,
// each named to the installer; and drives behind a RAID controller, which
// the BMC erases.
var httpsEraseCapability = custody.WipeCapability{
	Protocols:     []ops.DriveProtocol{ops.ProtocolNVMe},
	Methods:       []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase},
	CanaryMethods: []ops.CleaningMethod{ops.MethodBlockErase},
	MaxDrives:     httpsboot.MaxEraseDisks,
	BMCMethods:    []ops.CleaningMethod{ops.MethodBMCSecureErase},
	Installer:     true,
}

// WipeCapability is what the worker erases. The site reports it while the
// worker is Enabled, and plan refuses exactly what custody.PlanErase refuses
// for it.
func (k HTTPSDeviceWipe) WipeCapability() custody.WipeCapability {
	return httpsEraseCapability.Clone()
}

var _ site.WipeCapable = HTTPSDeviceWipe{}

// Enabled reports whether the worker wipes released servers: the site's
// setting for it is on and its HTTPS boot settings are complete.
func (k HTTPSDeviceWipe) Enabled() bool {
	return !k.Off && wipeBoots(k.Boot) == nil
}

var _ site.Switchable = HTTPSDeviceWipe{}

func (k HTTPSDeviceWipe) CheckInputs(assignment site.Assignment) *custody.Refusal {
	if k.Off {
		return notRun("this site does not erase released servers: its setting for that is off")
	}
	_, refusal := k.plan(assignment)
	return refusal
}

func (k HTTPSDeviceWipe) Check(_ context.Context, work *site.Work) *custody.Refusal {
	connection := conn(work)
	if connection == nil {
		return unsupported("this site does not reach the server over Redfish")
	}
	if _, refusal := k.plan(work.Assignment); refusal != nil {
		return refusal
	}
	return wipeBootOffered(connection.System)
}

func (k HTTPSDeviceWipe) RecoverWithin() time.Duration {
	return k.windowLookup() + wipeUndoTimeout + time.Minute
}

// takeoverBMCWait is how long a process that takes a wipe over asks a BMC that
// does not answer again. A failed wipe is followed by the release's next one,
// which custody admits only while discovery's last complete read is no older
// than DefaultDiscoveryMaxAge. So the wait is longer than that: the next wipe
// then stays queued until the BMC is read again. After a shorter wait, such as
// wipeBMCWait, it could be admitted against the same silent BMC and fail at
// once, and the release would use up its wipes.
const takeoverBMCWait = custody.DefaultDiscoveryMaxAge + custody.DefaultSkewMargin

func (k HTTPSDeviceWipe) ResumeWithin() time.Duration { return takeoverBMCWait }

// refusedWhy says why a process that took a wipe over could not check the
// server. The wipe ends with it, so a BMC that does not answer can be reset
// from then on.
func refusedWhy(plan releasePlan, refused *custody.Refusal) string {
	why := "this one could not check the server (" + refused.Message + ")"
	switch refused.Reason {
	case site.ReasonBMCUnavailable:
		why = "the server's BMC does not answer this one"
	case site.ReasonSystemUnanswered:
		why = "the server's BMC answers this one, but not for its System"
	default:
		return why
	}
	why += ". This wipe no longer holds the server, so staff can reset the BMC now"
	if len(plan.bmc) > 0 {
		why += ", but it may still be erasing a drive, which a reset can cut off"
	}
	return why
}

func (k HTTPSDeviceWipe) Recover(ctx context.Context, work *site.Work, refused *custody.Refusal) error {
	work.Report(ops.StepResuming, nil)
	plan, unplanned := k.plan(work.Assignment)
	if unplanned != nil {
		return lostJournal(releaseFlow.noun, "the worker could not read the wipe's plan ("+unplanned.Message+")", k.CloseLeftWindow(ctx, work))
	}
	core := k.core()
	if refused != nil {
		message := "an earlier site process began this release wipe, and " + refusedWhy(plan, refused) + ". This process sent the server nothing"
		// The endpoint answers the close of a window this site cannot reach
		// as it answers one already closed, so only a window it was shown
		// first is known to be closed. closeLeft sends the close either way.
		shown, err := core.closeLeft(context.WithoutCancel(ctx), work.Key(), work.Fence, k.windowLookup())
		if err == nil && shown {
			return &site.Cause{Message: message + ", and closed the erase window, which stops an erase that still runs; which drives were erased is unknown"}
		}
		return &site.Cause{Message: message + ", and the erase window could not be shown closed, so an erase may still run; which drives were erased is unknown"}
	}
	run := releaseRun{adopted: true}
	_, found, err := k.lookup(ctx, work, core, plan, k.windowLookup())
	switch {
	case err != nil:
		return k.undo(ctx, work, core, plan, run, err)
	case !found:
		return began(ctx, work, releaseFlow.noun)
	}
	return k.undo(ctx, work, core, plan, run, &site.Cause{Message: "an earlier site process began this release wipe and its deadline passed; which drives were erased is unknown"})
}

// CloseLeftWindow closes the wipe's window also at a site whose setting for
// the wipe is off now.
func (k HTTPSDeviceWipe) CloseLeftWindow(ctx context.Context, work *site.Work) string {
	if k.Boot == nil || k.Boot.Endpoint == nil {
		return noBootEndpoint
	}
	return k.core().closeLeftWindow(ctx, work, k.windowLookup())
}

func (k HTTPSDeviceWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	if _, begun, err := journalEntry(work, releaseFlow.record); err != nil {
		return nil, err
	} else if begun {
		return k.Resume(ctx, work)
	}
	plan, refusal := k.plan(work.Assignment)
	if refusal != nil {
		return nil, refusal
	}
	core, run := k.core(), releaseRun{}
	k.power = core.newWipePower(work, k.offObserve(), k.OffRetry, k.BriefGap)
	evidence, err := k.begin(ctx, work, core, plan, &run)
	return k.settle(ctx, work, core, plan, run, evidence, err)
}

func (k HTTPSDeviceWipe) Resume(ctx context.Context, work *site.Work) (any, error) {
	plan, refusal := k.plan(work.Assignment)
	if refusal != nil {
		return nil, refusal
	}
	core, run := k.core(), releaseRun{adopted: true}
	k.power = core.newWipePower(work, k.offObserve(), k.OffRetry, k.BriefGap)
	work.Report(ops.StepResuming, nil)
	status, found, err := k.lookup(ctx, work, core, plan, releaseResume)
	if err == nil && !found {
		return nil, began(ctx, work, releaseFlow.noun)
	}
	var evidence any
	if err == nil {
		evidence, err = k.resume(ctx, work, core, plan, status)
	}
	return k.settle(ctx, work, core, plan, run, evidence, err)
}

func (k HTTPSDeviceWipe) settle(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, run releaseRun, evidence any, err error) (any, error) {
	if err == nil {
		if note := joinNotes(core.leftoverNote(work), core.firmwareNote(work), core.loaderNote(ctx, plan.boot.key), core.hiddenURINote(work)); note != "" {
			return withNote(evidence, note), nil
		}
		return evidence, nil
	}
	if errors.Is(err, site.ErrLeft) {
		return nil, err
	}
	if ctx.Err() != nil && !site.DeadlinePassed(ctx) && !superseded(work) && (run.adopted || work.Journaled(stepReleaseAuthorize) || bmcBegun(work, plan)) {
		return nil, err
	}
	if _, requested, _ := journalEntry(work, releaseFlow.window); !run.windowRefused && (requested || run.adopted) {
		err = k.undo(ctx, work, core, plan, run, err)
	}
	if !run.adopted && !work.Journaled(releaseFlow.window) {
		err = core.returnArmPower(ctx, work, &run.unsent, err)
	}
	if changed := core.firmwareChanges(work, run.unsent); len(changed) > 0 {
		err = appendCauseOf(releaseFlow.noun, ctx, err, "the worker "+strings.Join(changed, " and ")+" before failing, and that is not undone")
	}
	err = k.withBMCEvidence(work, plan, appendCauseOf(releaseFlow.noun, ctx, err, core.leftoverNote(work)))
	return nil, k.withProof(ctx, work, core, plan, run, unknownErase(work, plan, run.adopted, err))
}

// withProof adds to a failed wipe the proof that it changed no drive, when
// there is one. A BMC erases its drives only once the installer runs, but one
// this process began is never claimed as no change. A manager that does not say
// it reads the window gets none.
func (k HTTPSDeviceWipe) withProof(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, run releaseRun, err error) error {
	var failed *site.FailedWith
	if errors.As(err, &failed) || run.foreign || bmcBegun(work, plan) || work.Snapshot.Extra[custody.SnapshotWipeWindow] != custody.WipeWindowAccepted {
		return err
	}
	window := core.unchangedProof(ctx, work, plan.boot.key, run.adopted)
	if window == nil {
		return err
	}
	return &site.FailedWith{Err: err, Evidence: ops.WipeEvidence{PolicyDigest: plan.spec.Policy.Digest, Window: window}}
}

func (k HTTPSDeviceWipe) begin(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, run *releaseRun) (any, error) {
	switch status, found, err := core.endpoint().Window(ctx, plan.boot.key); {
	case err != nil && ctx.Err() != nil:
		return nil, err
	case err != nil:
		return nil, unsupported("the boot endpoint is unreachable or failed TLS verification")
	case found && !ownWindow(work, status):
		run.foreign = true
		return nil, &site.Cause{Message: "the boot endpoint holds another operation's window under this operation's key; nothing was sent"}
	case found:
		run.adopted = true
		return nil, &site.Cause{Message: "the boot endpoint already holds this operation's erase window, which nothing here opened; which drives were erased is unknown"}
	}
	if err := core.closeUnclosed(ctx, work); err != nil {
		return nil, err
	}
	// The boot powers the server off, which could cut off an erase the BMC
	// still runs.
	if err := bmcIdle(ctx, work, plan); err != nil {
		return nil, err
	}
	var err error
	if run.record, err = core.prepareRecord(ctx, work, plan.boot, core.minFetch(), &run.unsent); err != nil {
		return nil, err
	}
	run.record.MACs = []string{plan.boot.bootMAC}
	if err := work.Step(ctx, site.Step{Name: releaseFlow.record, Payload: run.record, Send: func(context.Context) error { return nil }}); err != nil {
		return nil, err
	}
	window, err := k.window(ctx, work, core, plan, run.record)
	if err != nil {
		var refusal *custody.Refusal
		run.windowRefused = errors.As(err, &refusal)
		return nil, err
	}
	plan.opened = true
	if run.record, err = core.ready(ctx, work, plan.boot, run.record, window, &run.unsent); err != nil {
		return nil, err
	}
	if err := core.arm(ctx, work, plan.boot, run.record, window); err != nil {
		return nil, err
	}
	if err := core.bootArmed(ctx, work, plan.boot, run.record, window); err != nil {
		return nil, err
	}
	secret := httpsboot.SecretSHA256(window.BootSecret)
	if err := k.awaitReady(ctx, work, core, plan, secret, window.Request.FetchExpires); err != nil {
		return nil, err
	}
	until := k.bmcEraseUntil(core, nil)
	if err := core.provenArm(ctx, work, plan.boot, window); err != nil {
		return nil, err
	}
	// The reading that the ones around the erase are compared with.
	if power, err := conn(work).Observe(ctx); err == nil {
		k.power.before(power, nil)
	}
	if _, err := core.restore(ctx, work, plan.boot, run.record, k.power); err != nil {
		return nil, unproven("the boot settings restore is unverified", err)
	}
	// The installer waits for its authorization and holds the server
	// meanwhile, so the BMC erases the drives the host cannot see now.
	if err := k.eraseBMC(ctx, work, core, plan, secret, until); err != nil {
		return nil, err
	}
	return k.erase(ctx, work, core, plan, secret)
}

// lostBMCProof says why a wipe is not recorded once its installer is
// authorized and this process's journal does not show the BMC's erases.
const lostBMCProof = "the site process that had the BMC erase the others is gone, and with it the proof of those erases, so the wipe is not recorded"

func (k HTTPSDeviceWipe) resume(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, status httpsboot.WindowStatus) (any, error) {
	erase := status.Erase
	// The BMC erases its drives before the installer is authorized. Once it
	// is, it powers the server off when its own drives are erased, so nothing
	// may have the BMC erase again, and only the journal holds the proof.
	lost := len(plan.bmc) > 0 && !work.Journaled(stepReleaseBMCErased)
	switch {
	case status.Kind != httpsboot.WindowKindErase || erase == nil:
		return nil, &site.Cause{Message: "the boot endpoint's window is not an erase window; which drives were erased is unknown"}
	case erase.State == "":
		return nil, &site.Cause{Message: "an earlier site process was interrupted while the server booted for this release wipe; no drive was erased"}
	case erase.State == httpsboot.EraseReady && erase.AuthorizedAt == nil && status.Closed:
		return nil, &site.Cause{Message: "an earlier site process was interrupted before it authorized this erase, and the erase window is closed; " + unauthorized(plan)}
	case erase.State == httpsboot.EraseReady && erase.AuthorizedAt == nil:
		// The authorize step reports the erase before awaitErased reads the
		// installer's last post.
		if erase.LastStatusAt != nil {
			work.Heard(*erase.LastStatusAt)
		}
		if err := work.Step(ctx, core.restoreStep(work, "", status.BootSecretSHA256)); err != nil {
			return nil, unproven("the boot settings restore is unverified", err)
		}
		if err := k.eraseBMC(ctx, work, core, plan, status.BootSecretSHA256, k.bmcEraseUntil(core, erase.LastStatusAt)); err != nil {
			return nil, err
		}
		return k.erase(ctx, work, core, plan, status.BootSecretSHA256)
	case erase.State == httpsboot.EraseDone && status.Closed:
		k.power.wiped, k.power.lost = true, true
		erased := "every drive was erased"
		if lost {
			erased = "the installer erased its drives"
		}
		return nil, &site.Cause{Message: erased + ", but an earlier site process closed the erase window and left no result, so what the server did since is unknown and the wipe is not recorded"}
	case erase.State == httpsboot.EraseDone && lost:
		k.power.wiped, k.power.lost = true, true
		return nil, &site.Cause{Message: "the installer erased its drives, but " + lostBMCProof}
	case erase.State == httpsboot.EraseDone:
		// Whether a server that is on still runs the installer is unknown.
		k.power.untouched = true
	default:
		// The reading that the ones after the erase are compared with.
		if power, err := conn(work).Observe(ctx); err == nil {
			k.power.before(power, nil)
		}
		if !lost || status.Closed || erase.State == httpsboot.InstallerFailed {
			break
		}
		if err := plannedOnly(plan, erase.Disks); err != nil {
			return nil, err
		}
		return nil, &site.FailedWith{Err: &site.Cause{Message: "the installer is erasing its drives, but " + lostBMCProof}, Evidence: k.evidence(work, plan, status)}
	}
	return k.finish(ctx, work, core, plan, status.BootSecretSHA256)
}

func (k HTTPSDeviceWipe) erase(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string) (any, error) {
	if err := work.Step(ctx, site.Step{Name: stepReleaseAuthorize, Idempotent: true, Send: func(ctx context.Context) error {
		return k.authorize(ctx, work, core, plan, secret)
	}}); err != nil {
		return nil, unproven("the erase was not authorized", err)
	}
	return k.finish(ctx, work, core, plan, secret)
}

func (k HTTPSDeviceWipe) authorize(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string) error {
	if _, err := core.identity(ctx, work, "before the erase"); err != nil {
		return err
	}
	erase, err := k.held(ctx, work, core, plan, secret)
	if err != nil {
		return err
	}
	return core.endpoint().AuthorizeErase(ctx, plan.boot.key, httpsboot.EraseAuthorization{Operation: work.Key(), Fence: work.Fence, BootSecretSHA256: secret, Run: erase.Run})
}

// held checks what the BMC and the boot endpoint show of the installer's hold
// of the server: the server is on, its LastResetTime is the one of this
// process's last reading, and the open window's installer last reported ready,
// or erasing. It does not prove that the installer still runs. The endpoint
// does not record a repeated ready post, a BMC may report no LastResetTime,
// and a process that took the wipe over has no earlier reading. It reads only.
func (k HTTPSDeviceWipe) held(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string) (*httpsboot.EraseStatus, error) {
	power, err := conn(work).Observe(ctx)
	if err != nil || power.State != "On" {
		return nil, &site.Cause{Message: "the server could not be shown on before the erase", Err: err}
	}
	if last := k.power.last.LastResetTime; !last.IsZero() && !power.LastResetTime.IsZero() && !power.LastResetTime.Equal(last) {
		return nil, &site.Cause{Message: "the server was reset while the installer waited for the erase"}
	}
	k.power.before(power, nil)
	status, read, err := k.read(ctx, work, core, plan, secret, true)
	if err != nil {
		return nil, err
	}
	if !read {
		return nil, &site.Cause{Message: "the boot endpoint could not be read before the erase"}
	}
	erase := status.Erase
	waits := erase.State == httpsboot.EraseReady || erase.State == httpsboot.EraseRunning && erase.AuthorizedAt != nil
	if status.Closed || !status.ReportOpen || !waits {
		return nil, &site.Cause{Message: "the installer is not waiting for the erase"}
	}
	if err := plannedOnly(plan, erase.Disks); err != nil {
		return nil, err
	}
	if superseded(work) {
		return nil, &site.Cause{Message: "a newer operation holds the Device"}
	}
	return erase, nil
}

// evidenceMethod is the method the evidence records for a disk. Evidence is
// written only for disks plannedOnly took, so the method is known.
func evidenceMethod(disk httpsboot.ErasedDisk) ops.CleaningMethod {
	method, _ := erasedBy(disk)
	return method
}

// plannedOnly checks that the installer reports the planned drives, each to
// be erased by a method its plan lists and the wipe's admission accepts. A
// process that took the wipe over cannot know which of those an earlier one
// asked for; one that opened the window requires the method it asked for.
func plannedOnly(plan releasePlan, disks []httpsboot.ErasedDisk) error {
	if !slices.EqualFunc(plan.disks, disks, func(planned httpsboot.EraseDisk, disk httpsboot.ErasedDisk) bool {
		return planned.Serial == disk.Serial && planned.SizeBytes == disk.SizeBytes
	}) {
		return &site.Cause{Message: "the installer reports other drives than the wipe plans"}
	}
	for index, disk := range disks {
		method, known := erasedBy(disk)
		runs := plan.runs
		if disk.Verify == httpsboot.EraseVerifyCanary {
			runs = plan.canary
		}
		switch {
		case !known || !slices.Contains(runs, method) || !slices.Contains(plan.host[index].Methods, method):
			return &site.Cause{Message: "the installer reports erasing drive " + disk.Serial + " by a method its plan does not list or the manager that admitted the wipe does not accept"}
		case disk.Verify != plan.disks[index].Verify || disk.Samples != plan.disks[index].Samples:
			return &site.Cause{Message: "the installer reports checking drive " + disk.Serial + " another way than its plan says"}
		case plan.opened && disk.Method != plan.disks[index].Method:
			return &site.Cause{Message: "the installer reports erasing drive " + disk.Serial + " by another method than this site asked for"}
		}
	}
	return nil
}

func (k HTTPSDeviceWipe) lookup(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, within time.Duration) (httpsboot.WindowStatus, bool, error) {
	until := core.now().Add(within)
	for {
		status, found, err := core.endpoint().Window(ctx, plan.boot.key)
		switch {
		case err == nil && found && !ownWindow(work, status):
			return status, false, &site.Cause{Message: "the boot endpoint holds another operation's window under this operation's key"}
		case err == nil:
			return status, found, nil
		case !core.now().Before(until):
			return status, false, &site.Cause{Message: "an earlier site process began this release wipe, and the boot endpoint could not be read for " + within.String() + " to learn what it left; which drives were erased is unknown", Err: err}
		}
		select {
		case <-work.Leaving():
			return status, false, site.ErrLeft
		default:
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return status, false, err
		}
	}
}

func (k HTTPSDeviceWipe) window(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, record installRecord) (installWindow, error) {
	request := func(now, fetchExpires time.Time, _ string) httpsboot.OpenRequest {
		config := httpsboot.EraseConfig{Version: httpsboot.EraseConfigVersion, Operation: plan.boot.key, SystemUUID: plan.boot.systemUUID, Disks: slices.Clone(plan.disks),
			LimitSeconds: int64(work.Deadline.Add(-httpsboot.EraseMargin).Sub(now) / time.Second), TrustPEM: core.RootPEM}
		return httpsboot.OpenRequest{Device: work.Device, Operation: work.Key(), Fence: work.Fence, MACs: record.MACs, Kind: httpsboot.WindowKindErase,
			LoaderDigest: core.LoaderDigest, InstallerDigest: core.InstallerDigest, FetchExpires: fetchExpires, ReportExpires: work.Deadline, Erase: &config}
	}
	refused := func(err error) string {
		switch {
		case errors.Is(err, httpsboot.ErrLoaderImage), otherImage(err):
			return "the boot endpoint serves another loader or installer than this site's build expects: the endpoint and the site run different builds" + core.sentNothing(work, ", and nothing was sent to the server")
		case errors.Is(err, httpsboot.ErrWindowConflict):
			return "the boot endpoint refused the erase window: another window holds the key, the Device or its boot MAC, or it has no room"
		case errors.Is(err, httpsboot.ErrWindowDenied):
			return "the boot endpoint refused the site's token for the erase window"
		case errors.Is(err, httpsboot.ErrWindowInvalid):
			return "the boot endpoint found the erase window request invalid; an endpoint from before erase windows answers so"
		case errors.Is(err, httpsboot.ErrInstallsOff):
			return "the boot endpoint serves no windows"
		}
		return ""
	}
	window, closed, err := core.openWindow(ctx, work, plan.boot.key, record, request, refused, nil)
	if err == nil && closed {
		err = core.lostWindow()
	}
	return window, err
}

func (k HTTPSDeviceWipe) read(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string, patient bool) (httpsboot.WindowStatus, bool, error) {
	endpoint := core.Endpoint
	if patient {
		endpoint = core.endpoint()
	}
	status, found, err := endpoint.Window(ctx, plan.boot.key)
	switch {
	case errors.Is(err, httpsboot.ErrWindowUnreadable):
		return status, false, &site.Cause{Message: "the boot endpoint serves a window status this site's build cannot read, so the endpoint runs a newer build: roll the sites before or with the endpoint", Err: err}
	case err != nil:
		return status, false, nil
	case !found || secret == "" || status.BootSecretSHA256 != secret || !ownWindow(work, status):
		return status, false, core.lostWindow()
	case status.Kind != httpsboot.WindowKindErase || status.Erase == nil:
		return status, false, &site.Cause{Message: "the boot endpoint's window is not an erase window; which drives were erased is unknown"}
	}
	if _, err := core.servedLoader(status); err != nil {
		return status, false, err
	}
	return status, true, nil
}

func (k HTTPSDeviceWipe) awaitReady(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string, fetchExpires time.Time) error {
	watch := core.watchPower(work)
	var offSince time.Time
	var served httpsboot.Served
	work.Report(ops.StepAwaitingInstaller, &fetchExpires)
	for {
		power, powerErr := watch.read(ctx, false)
		if errors.Is(powerErr, redfish.ErrIdentity) {
			return &site.Cause{Message: "the BMC reports another system", Err: powerErr}
		}
		status, read, err := k.read(ctx, work, core, plan, secret, false)
		if err != nil {
			return err
		}
		if read {
			k.heard(work, core, status, &served)
			switch erase := status.Erase; {
			case status.Closed:
				return &site.Cause{Message: "the erase window closed before the installer was ready; no drive was erased"}
			case erase.State == httpsboot.InstallerFailed:
				return k.failed(work, plan, status)
			case erase.State == httpsboot.EraseReady:
				return plannedOnly(plan, erase.Disks)
			case erase.State != "":
				return &site.Cause{Message: "the installer reports an erase this worker did not authorize"}
			case !core.now().Before(fetchExpires) && status.Served.Config:
				return &site.Cause{Message: "the fetch window ended with no installer running: its config was fetched and nothing reported back; no drive was erased"}
			case !core.now().Before(fetchExpires) && status.ConfigHandedOut():
				return &site.Cause{Message: fetchEndedUnreported + configHandedOut + "; no drive was erased"}
			case !core.now().Before(fetchExpires):
				return &site.Cause{Message: fetchEndedUnreported + core.nothingFetched(ctx, work, plan.boot, status) + "; no drive was erased"}
			}
		}
		if read && powerErr == nil && power.State == "Off" {
			if offSince.IsZero() {
				offSince = core.now()
			}
			if core.now().Sub(offSince) > core.offGrace() {
				return &site.Cause{Message: "the server powered off before the installer was ready; no drive was erased"}
			}
		} else if powerErr == nil {
			offSince = time.Time{}
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return err
		}
	}
}

func (k HTTPSDeviceWipe) awaitErased(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string) (httpsboot.WindowStatus, error) {
	heard, last := core.now(), time.Time{}
	drives := driveTimes{}
	for {
		status, read, err := k.read(ctx, work, core, plan, secret, false)
		if err != nil {
			return status, err
		}
		if read {
			erase := status.Erase
			switch {
			case erase.State == httpsboot.InstallerFailed:
				return status, k.failed(work, plan, status)
			case erase.AuthorizedAt == nil:
				return status, &site.Cause{Message: "the boot endpoint does not hold the authorization of this erase; which drives were erased is unknown"}
			case plannedOnly(plan, erase.Disks) != nil:
				return status, plannedOnly(plan, erase.Disks)
			case erase.State == httpsboot.EraseDone:
				// The drives' last state, which a fast erase never showed.
				work.Drives(drives.progress(work, plan, erase.Disks, core.now()))
				return status, nil
			case status.Closed || !status.ReportOpen:
				return status, k.partly(work, plan, status, "the erase window closed before every drive was erased")
			}
			// Heard comes first, so the first step a resumed run reports carries
			// the installer's last post.
			if erase.LastStatusAt != nil {
				work.Heard(*erase.LastStatusAt)
			}
			work.Report(eraseStep(erase.Disks), nil)
			work.Drives(drives.progress(work, plan, erase.Disks, core.now()))
			if erase.LastStatusAt != nil && !erase.LastStatusAt.Equal(last) {
				heard, last = core.now(), *erase.LastStatusAt
			}
		}
		if core.now().Sub(heard) > k.silence() {
			return status, k.partly(work, plan, status, "the installer reported nothing for "+k.silence().String())
		}
		waiting := time.NewTimer(k.follow())
		select {
		case <-work.Leaving():
			waiting.Stop()
			return status, site.ErrLeft
		case <-ctx.Done():
			waiting.Stop()
			return status, k.partly(work, plan, status, "the erase did not finish in time")
		case <-waiting.C:
		}
	}
}

func (k HTTPSDeviceWipe) failed(work *site.Work, plan releasePlan, status httpsboot.WindowStatus) error {
	code := installerCode(status.Erase.Code) + unplannedDisk(status)
	if status.Erase.AuthorizedAt == nil {
		return &site.Cause{Message: "the installer refused the erase: " + code + "; " + unauthorized(plan)}
	}
	return k.partly(work, plan, status, "the installer stopped the erase: "+code)
}

// unplannedDisk names the device that stopped an erase with
// erase-disk-unplanned, when the endpoint recorded it. An endpoint or an
// installer from before the record leaves it out.
func unplannedDisk(status httpsboot.WindowStatus) string {
	disk := status.UnplannedDisk
	if disk == nil || status.Erase.Code != httpsboot.EraseCodeUnplanned || disk.Validate() != nil {
		return ""
	}
	return " (" + disk.Describe() + ")"
}

// unauthorized says what an erase that was never authorized left erased. The
// BMC erases its drives before the authorization, so a process that took the
// wipe over cannot tell whether an earlier one had it do so.
func unauthorized(plan releasePlan) string {
	if len(plan.bmc) > 0 && !plan.opened {
		return "which drives were erased is unknown"
	}
	return "no drive was erased"
}

func (k HTTPSDeviceWipe) partly(work *site.Work, plan releasePlan, status httpsboot.WindowStatus, why string) error {
	if status.Erase == nil || plannedOnly(plan, status.Erase.Disks) != nil {
		return &site.Cause{Message: why + "; which drives were erased is unknown"}
	}
	var done, left []string
	for _, disk := range status.Erase.Disks {
		if disk.Complete() {
			done = append(done, disk.Serial)
		} else {
			left = append(left, disk.Serial)
		}
	}
	message := why + fmt.Sprintf("; %d of %d drives were erased and read back", len(done), len(plan.disks))
	if len(left) > 0 {
		message += ", and not " + strings.Join(left, ", ")
	}
	return &site.FailedWith{Err: &site.Cause{Message: message}, Evidence: k.evidence(work, plan, status)}
}

// evidence is what the installer reports for each drive it erased, and what
// this process's journal records of each drive the BMC erased.
func (k HTTPSDeviceWipe) evidence(work *site.Work, plan releasePlan, status httpsboot.WindowStatus) ops.WipeEvidence {
	evidence := ops.WipeEvidence{PolicyDigest: plan.spec.Policy.Digest, SystemUUID: plan.boot.systemUUID, SourceAddress: status.Source, Steps: releaseSteps(work)}
	for _, drive := range k.bmcEvidence(work, plan) {
		evidence.Drives = append(evidence.Drives, drive)
		evidence.WipedDisks = append(evidence.WipedDisks, drive.Name)
	}
	for index, disk := range status.Erase.Disks {
		planned := plan.host[index]
		verify := ops.VerifyFull
		if disk.Verify == httpsboot.EraseVerifyCanary {
			verify = ops.VerifyCanary
		}
		evidence.Drives = append(evidence.Drives, ops.DriveWipeEvidence{Name: planned.Name, SerialNumber: disk.Serial, CapacityBytes: disk.SizeBytes,
			Method: evidenceMethod(disk), Verify: verify, Samples: disk.Samples, OverwrittenBytes: disk.WrittenBytes, VerifiedBytes: disk.VerifiedBytes})
		if disk.Complete() {
			evidence.WipedDisks = append(evidence.WipedDisks, planned.Name)
		}
	}
	if takesBootEntries(work) {
		evidence.BootEntries = bootEntriesEvidence(status)
	}
	return evidence
}

func (k HTTPSDeviceWipe) finish(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string) (any, error) {
	status, err := k.awaitErased(ctx, work, core, plan, secret)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(status.Erase.Disks, func(disk httpsboot.ErasedDisk) bool { return !disk.Complete() }) {
		return nil, k.partly(work, plan, status, "the installer reported an erase that did not finish")
	}
	// The erase is over, so nothing needs the window. Closed, it tells a
	// process that takes over that this one was gone before it left a result.
	k.power.wiped, k.power.step = true, ops.StepPoweringOff
	k.power.start()
	closeWindow := func(ctx context.Context) error { return work.Step(ctx, core.closeStep(plan.boot)) }
	if closeWindow(ctx) != nil {
		k.power.silent = closeWindow
	}
	if err := work.Step(ctx, site.Step{Name: stepReleaseErased, Idempotent: true, Send: func(context.Context) error { return nil }}); err != nil {
		return nil, err
	}
	notOff := func(err error) error {
		return &site.Cause{Message: "every drive was erased, but the server could not be shown powered off, so the wipe is not recorded" + k.power.why(), Err: err}
	}
	k.power.start()
	if err := work.Step(ctx, site.Step{Name: stepReleaseFinalOff, Payload: powerOnPayload{SentAt: core.now().UTC()}, Idempotent: true,
		Send: func(ctx context.Context) error { return k.power.showOff(ctx, k.offObserve()) }}); err != nil {
		return nil, notOff(err)
	}
	k.power.step, k.power.repeats = ops.StepCheckingEvidence, k.power.brief
	work.Report(ops.StepCheckingEvidence, nil)
	if err := k.power.sameServer(ctx, "after the erase", notOff); err != nil {
		return nil, err
	}
	evidence := withNote(k.evidence(work, plan, status), bootEntriesNote(work, status))
	if err := core.closeVerified(ctx, work, plan.boot); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return withNote(evidence, "every drive was erased, but the boot endpoint could not be shown to have closed the erase window, and until it closes by itself the server cannot boot for an install"), nil
	}
	if err := work.Store().DeleteRecord(work.Device, releaseFlow.windowRecord, work.Key()); err != nil {
		return nil, err
	}
	_ = work.Store().DeleteRecord(work.Device, releaseFlow.enrollRecord, work.Key())
	return withNote(k.evidence(work, plan, status), bootEntriesNote(work, status)), nil
}

func (k HTTPSDeviceWipe) undo(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, run releaseRun, cause error) error {
	work.Undoing(ops.StepUndoing)
	undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), wipeUndoTimeout)
	defer cancel()
	closing := core.closeStep(plan.boot)
	if superseded(work) {
		note := "a newer operation superseded this release wipe and holds the Device, so this worker sent the server nothing more, and "
		if closing.Send(undo) == nil {
			return &site.Cause{Message: note + "the erase window was closed, which stops the erase", Err: cause}
		}
		return &site.Cause{Message: note + "the erase window could not be shown closed", Err: cause}
	}
	var notes []string
	_, opened, _ := journalEntry(work, releaseFlow.window)
	windowDone := work.Journaled(releaseFlow.window)
	secret := core.armedSecretSHA256(undo, work, plan.boot)
	if work.Step(undo, closing) == nil {
		_ = work.Store().DeleteRecord(work.Device, releaseFlow.windowRecord, work.Key())
		notes = append(notes, "the erase window was closed")
	} else {
		notes = append(notes, "the erase window could not be shown closed")
	}
	if _, armed, _ := journalEntry(work, releaseFlow.arm); armed || run.adopted {
		switch err := work.Step(undo, core.restoreStep(work, run.record.Style, secret)); {
		case err == nil:
			notes = append(notes, core.clearedNote(work))
		case errors.Is(err, redfish.ErrBootChanged):
			notes = append(notes, "someone else's boot settings were left in place")
		default:
			notes = append(notes, "the boot override could not be shown cleared and may still be armed")
		}
	}
	switch {
	case !run.adopted && opened && !windowDone:
		if note := core.sentNothing(work, "nothing was sent to the server"); note != "" {
			notes = append(notes, note)
		}
	case superseded(work):
		notes = append(notes, "a newer operation took the Device during the undo, so the server's power was left as it is")
	case !run.adopted && core.onOnlyToArm(work, cause):
		// The cause says what became of the server's power.
		cause = core.returnArmPower(undo, work, &run.unsent, cause)
	case k.power.leave(undo):
		notes = append(notes, k.power.left())
	case bmcMayErase(undo, work, plan, run.adopted, cause):
		note := "the BMC may still be erasing a drive, so the undo sent the server no power off"
		if power, err := conn(work).Observe(undo); err == nil && power.State != "" {
			note += ", and it reads " + power.State
		}
		notes = append(notes, note)
	case core.forceOff(undo, work, 0, k.offObserve()) == nil:
		notes = append(notes, "the server was shown powered off")
	default:
		notes = append(notes, "the server could not be shown powered off and may still be running")
	}
	if !run.unsent.root && work.Journaled(releaseFlow.enrollRoot) {
		notes = append(notes, "the boot root the worker enrolled stays enrolled")
	}
	return appendCauseOf(releaseFlow.noun, ctx, cause, strings.Join(notes, ", "))
}

// heard records the server's reports the boot endpoint shows: a boot file
// fetched since the last read, or a post from the installer. Once the
// installer's configuration is fetched, the installer runs.
func (k HTTPSDeviceWipe) heard(work *site.Work, core HTTPSInstall, status httpsboot.WindowStatus, served *httpsboot.Served) {
	now := status.Served
	if now.Loader && !served.Loader || now.Script && !served.Script || now.Vmlinuz && !served.Vmlinuz || now.Initrd && !served.Initrd || now.Config && !served.Config {
		work.Heard(core.now())
	}
	*served = now
	if status.Erase != nil && status.Erase.LastStatusAt != nil {
		work.Heard(*status.Erase.LastStatusAt)
	}
	if now.Config {
		work.Report(ops.StepInstallerRunning, nil)
	}
}

// driveTimes is, by planned drive name, when this process first saw the
// drive leave Waiting and reach Complete. A process that takes the wipe over
// starts again; the coordinator keeps the times it already holds.
type driveTimes map[string][2]*time.Time

// progress is each planned drive's erase as the installer's byte counts and
// the BMC's erases show it: the installer's drives in the plan's order, then
// the drives behind a RAID controller, which the BMC erased before the
// installer began. It is progress, never proof.
func (t driveTimes) progress(work *site.Work, plan releasePlan, disks []httpsboot.ErasedDisk, now time.Time) []custody.SiteDrive {
	out := make([]custody.SiteDrive, 0, len(disks)+len(plan.bmc))
	// The installer names each disk by serial; the plan names the drive.
	names := map[string]string{}
	for index, disk := range plan.disks {
		if index < len(plan.host) {
			names[disk.Serial] = plan.host[index].Name
		}
	}
	for _, disk := range disks {
		name, ok := names[disk.Serial]
		if !ok {
			continue
		}
		drive := custody.SiteDrive{Name: name, State: ops.DriveWaiting}
		if method, ok := erasedBy(disk); ok {
			drive.Method = method
		}
		if disk.SizeBytes > 0 {
			drive.ErasedPercent = int32(min(disk.WrittenBytes, disk.SizeBytes) * 100 / disk.SizeBytes)
		}
		if verify := disk.VerifyBytes(); verify > 0 {
			drive.VerifiedPercent = int32(min(disk.VerifiedBytes, verify) * 100 / verify)
		}
		switch {
		case disk.Complete():
			drive.State = ops.DriveComplete
		case disk.SizeBytes > 0 && disk.WrittenBytes >= disk.SizeBytes:
			drive.State = ops.DriveVerifying
		case disk.WrittenBytes > 0:
			drive.State = ops.DriveErasing
		}
		out = append(out, t.stamp(drive, now))
	}
	erased := work.Journaled(stepReleaseBMCErased)
	for _, planned := range plan.bmc {
		drive := custody.SiteDrive{Name: planned.Name, State: ops.DriveComplete, ErasedPercent: 100, VerifiedPercent: 100}
		if !erased {
			drive = custody.SiteDrive{Name: planned.Name, State: ops.DriveErasing}
		}
		out = append(out, t.stamp(drive, now))
	}
	return out
}

func (t driveTimes) stamp(drive custody.SiteDrive, now time.Time) custody.SiteDrive {
	held := t[drive.Name]
	if drive.State != ops.DriveWaiting && held[0] == nil {
		at := now.UTC()
		held[0] = &at
	}
	if drive.State == ops.DriveComplete && held[1] == nil {
		at := now.UTC()
		held[1] = &at
	}
	t[drive.Name] = held
	drive.StartedAt, drive.CompletedAt = held[0], held[1]
	if drive.State != ops.DriveComplete {
		drive.CompletedAt = nil
	}
	return drive
}

// eraseStep is Verifying once the installer reports every drive fully
// written, and Erasing before.
func eraseStep(disks []httpsboot.ErasedDisk) string {
	if len(disks) == 0 {
		return ops.StepErasing
	}
	for _, disk := range disks {
		if disk.SizeBytes <= 0 || disk.WrittenBytes < disk.SizeBytes {
			return ops.StepErasing
		}
	}
	return ops.StepVerifying
}
