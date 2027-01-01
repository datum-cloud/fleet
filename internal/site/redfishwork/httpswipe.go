package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

type HTTPSWipe struct {
	Boot         *HTTPSInstall
	OffObserve   time.Duration
	WindowLookup time.Duration
	// OffRetry is the first delay between reads of a BMC that does not
	// answer once every disk is wiped. It defaults to burnInOffRetry.
	OffRetry time.Duration
	// BriefGap is the longest gap in the BMC's answers after that which
	// counts for nothing. It defaults to wipeBriefGap.
	BriefGap time.Duration
	power    *wipePower
}

var (
	_ site.Kind         = HTTPSWipe{}
	_ site.InputChecker = HTTPSWipe{}
	_ site.Recoverer    = HTTPSWipe{}
)

const (
	stepWipeRecord   = "diskwipe-record"
	stepWipeWritten  = custody.DiskWipeWritten
	stepWipeFinalOff = custody.DiskWipeFinalOff
	stepWipeRemove   = "diskwipe-remove-earlier-roots"
	wipeWindowRecord = "httpswipe"
	wipeEnrollRecord = "httpswipe-enroll"
	wipeUndoTimeout  = 2 * time.Minute
)

var wipeFlow = bootFlow{record: stepWipeRecord, window: custody.DiskWipeWindow, enrollRoot: custody.DiskWipeEnrollRoot, powerOff: custody.DiskWipePowerOff,
	arm: custody.DiskWipeArm, powerOn: custody.DiskWipePowerOn, restore: custody.DiskWipeRestore, close: custody.DiskWipeClose,
	windowRecord: wipeWindowRecord, enrollRecord: wipeEnrollRecord, firmware: firmwareStepsOf("diskwipe"), noun: "disk wipe", purpose: "a disk wipe", armOn: true, notStarted: ops.CauseEraserNotStarted}

type wipePlan struct {
	spec ops.DeviceDiskWipeSpec
	boot installPlan
}

type wipeWritten struct {
	Disks       []httpsboot.WipedDisk `json:"disks"`
	Source      string                `json:"source"`
	CompletedAt time.Time             `json:"completedAt"`
}

type wipeRun struct {
	record                 installRecord
	adopted, windowRefused bool
	// foreign is true once the endpoint showed another window under this
	// operation's key.
	foreign bool
	unsent  unsentWrites
}

func (k HTTPSWipe) offObserve() time.Duration {
	if k.OffObserve > 0 {
		return k.OffObserve
	}
	return powerOffObserve
}

func (k HTTPSWipe) windowLookup() time.Duration {
	if k.WindowLookup > 0 {
		return k.WindowLookup
	}
	return wipeUndoTimeout
}

func (k HTTPSWipe) core() HTTPSInstall {
	core := *k.Boot
	core.flow = &wipeFlow
	return core
}

func wipeInputs(message string) *custody.Refusal {
	return &custody.Refusal{Reason: custody.ReasonDiskWipeInputs, Message: message}
}

func wipeBoots(boot *HTTPSInstall) *custody.Refusal {
	if boot != nil && boot.refusal() != "" {
		return notRun(boot.refusal())
	}
	if boot == nil || boot.Endpoint == nil || !boot.BootURL.Addr.Is4() || boot.LoaderDigest == "" || boot.InstallerDigest == "" || len(boot.RootSHA256) != 64 || boot.RootPEM == "" {
		return notRun("this site has no HTTPS boot settings, so it wipes no disks")
	}
	if fingerprint, err := redfish.BootCertificateSHA256(boot.RootPEM); err != nil || fingerprint != boot.RootSHA256 {
		return notRun("this site's boot root is not one PEM certificate with the configured fingerprint")
	}
	return nil
}

func wipeBootOffered(system redfish.System) *custody.Refusal {
	switch {
	case !system.OffersUEFIOverride():
		return unsupported("the server does not boot in UEFI mode")
	case !contains(system.BootTargets, "UefiHttp") || !system.OffersOnce():
		return unsupported("the system does not offer a one-time UEFI HTTP boot")
	case !contains(system.ResetTypes, "On") || !contains(system.ResetTypes, "ForceOff"):
		return unsupported("the system does not offer power on and ForceOff")
	}
	return nil
}

func (k HTTPSWipe) plan(assignment site.Assignment) (wipePlan, *custody.Refusal) {
	var spec ops.DeviceDiskWipeSpec
	if err := json.Unmarshal(assignment.Inputs, &spec); err != nil {
		return wipePlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceDiskWipe spec"}
	}
	if refusal := wipeBoots(k.Boot); refusal != nil {
		return wipePlan{}, refusal
	}
	if spec.Authority.ServiceRequest == nil {
		return wipePlan{}, notRun("this site wipes disks only for staff")
	}
	if err := httpsboot.WipeDisks(spec.InstallTarget, spec.Disks); err != nil {
		return wipePlan{}, wipeInputs(strings.TrimPrefix(err.Error(), "httpsboot: "))
	}
	extra := assignment.Snapshot.Extra
	requester := ops.Creator{Username: extra[custody.SnapshotWipeRequester], UID: extra[custody.SnapshotWipeRequesterUID]}
	if requester != spec.Creator {
		return wipePlan{}, &custody.Refusal{Reason: site.ReasonInputMismatch, Message: "the admission snapshot names another requester than the wipe"}
	}
	systemUUID := strings.ToLower(assignment.Snapshot.SystemUUID)
	if systemUUID == "" || systemUUID != strings.ToLower(spec.ExpectedSystemUUID) {
		return wipePlan{}, &custody.Refusal{Reason: site.ReasonInputMismatch, Message: "the admission snapshot's system UUID is not the wipe's"}
	}
	bootMAC := ""
	if recorded := assignment.Snapshot.BootMACAddress; recorded != "" {
		canonical, err := httpsboot.CanonicalMAC(recorded)
		if err != nil {
			return wipePlan{}, unsupported("the admission snapshot's boot NIC MAC does not parse")
		}
		bootMAC = canonical
	}
	return wipePlan{spec: spec,
		boot: installPlan{key: httpsboot.WindowKey(assignment.Key()), systemUUID: systemUUID, bootMAC: bootMAC}}, nil
}

func (k HTTPSWipe) CheckInputs(assignment site.Assignment) *custody.Refusal {
	_, refusal := k.plan(assignment)
	return refusal
}

func (k HTTPSWipe) Check(_ context.Context, work *site.Work) *custody.Refusal {
	connection := conn(work)
	if connection == nil {
		return unsupported("this site does not reach the server over Redfish")
	}
	if _, refusal := k.plan(work.Assignment); refusal != nil {
		return refusal
	}
	return wipeBootOffered(connection.System)
}

func (k HTTPSWipe) RecoverWithin() time.Duration {
	return k.windowLookup() + wipeUndoTimeout + time.Minute
}

func (k HTTPSWipe) Recover(ctx context.Context, work *site.Work, refused *custody.Refusal) error {
	if refused != nil {
		return lostJournal(wipeFlow.noun, "the worker could not check the server ("+refused.Message+")", k.CloseLeftWindow(ctx, work))
	}
	if _, refusal := k.plan(work.Assignment); refusal != nil {
		return lostJournal(wipeFlow.noun, "the worker could not read the wipe's plan ("+refusal.Message+")", k.CloseLeftWindow(ctx, work))
	}
	_, err := k.run(ctx, work, true)
	return err
}

func (k HTTPSWipe) CloseLeftWindow(ctx context.Context, work *site.Work) string {
	if k.Boot == nil || k.Boot.Endpoint == nil {
		return noBootEndpoint
	}
	return k.core().closeLeftWindow(ctx, work, k.windowLookup())
}

func (k HTTPSWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	return k.run(ctx, work, false)
}

func (k HTTPSWipe) run(ctx context.Context, work *site.Work, recovering bool) (evidence any, err error) {
	plan, refusal := k.plan(work.Assignment)
	if refusal != nil {
		return nil, refusal
	}
	core := k.core()
	k.power = core.newWipePower(work, k.offObserve(), k.OffRetry, k.BriefGap)
	var run wipeRun
	defer func() {
		if err == nil {
			return
		}
		if _, requested, _ := journalEntry(work, wipeFlow.window); !run.windowRefused && (requested || run.adopted) {
			undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), wipeUndoTimeout)
			defer cancel()
			err = k.undo(undo, work, core, plan, run, err)
		}
		switch {
		case run.adopted || work.Journaled(wipeFlow.window):
		case recovering:
			err = appendCauseOf(wipeFlow.noun, ctx, err, core.armPowerLeft(work))
		default:
			err = core.returnArmPower(ctx, work, &run.unsent, err)
		}
		if changed := core.firmwareChanges(work, run.unsent); len(changed) > 0 {
			err = appendCauseOf(wipeFlow.noun, ctx, err, "the worker "+strings.Join(changed, " and ")+" before failing, and that is not undone")
		}
		err = appendCauseOf(wipeFlow.noun, ctx, err, core.leftoverNote(work))
		if !recovering {
			err = k.withProof(ctx, work, core, plan, run, err)
		}
	}()
	entry, begun, err := journalEntry(work, wipeFlow.record)
	if err != nil {
		return nil, err
	}
	if begun {
		_ = json.Unmarshal(entry.Payload, &run.record)
		run.adopted = true
		return nil, &site.Cause{Message: "an earlier run of this disk wipe was interrupted, and a disk wipe is never resumed; which disks it wiped is unknown"}
	}
	switch status, found, err := k.lookup(ctx, core, plan, recovering); {
	case err != nil && ctx.Err() != nil && !(recovering && superseded(work)):
		return nil, err
	case err != nil && recovering:
		return nil, &site.Cause{Message: "an earlier site process began this disk wipe and its journal was lost, and this one could not reach the boot endpoint for " + k.windowLookup().String() +
			" to learn what it left. This worker sent the server nothing; " + core.closeUnread(ctx, work) + ". Check that the server is off and its boot override is clear; which disks were wiped is unknown"}
	case err != nil:
		return nil, unsupported("the boot endpoint is unreachable or failed TLS verification")
	case found && !ownWindow(work, status):
		run.foreign = true
		return nil, &site.Cause{Message: "the boot endpoint holds another operation's window under this operation's key; nothing was sent"}
	case found:
		run.adopted = true
		return nil, &site.Cause{Message: "the boot endpoint already holds this operation's wipe window, so an earlier site process may have begun the wipe; which disks it wiped is unknown"}
	}
	if recovering {
		return nil, began(ctx, work, wipeFlow.noun)
	}
	if run.record, err = core.prepareRecord(ctx, work, plan.boot, core.minFetch(), &run.unsent); err != nil {
		return nil, err
	}
	if len(run.record.MACs) == 0 {
		return nil, unsupported("the Device records no primary interface MAC and the BMC reports no NIC MAC, so no boot can be served")
	}
	if err := work.Step(ctx, site.Step{Name: wipeFlow.record, Payload: run.record, Send: func(context.Context) error { return nil }}); err != nil {
		return nil, err
	}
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
	written, err := k.awaitWiped(ctx, work, core, plan, window)
	if err != nil {
		return nil, err
	}
	if err := core.provenArm(ctx, work, plan.boot, window); err != nil {
		return nil, err
	}
	if _, err := core.restore(ctx, work, plan.boot, run.record, k.power); err != nil {
		return nil, unproven("the boot settings restore is unverified", err)
	}
	if err := work.Step(ctx, site.Step{Name: stepWipeWritten, Payload: written, Idempotent: true, Send: func(context.Context) error { return nil }}); err != nil {
		return nil, err
	}
	if err := k.finalOff(ctx, work, core); err != nil {
		return nil, err
	}
	if err := k.power.sameServer(ctx, "after the disk wipe", k.notShownOff); err != nil {
		return nil, err
	}
	root, err := k.earlierRoots(ctx, work, core)
	if err != nil && ctx.Err() != nil && !site.DeadlinePassed(ctx) {
		return nil, err
	}
	var closeFailedAt time.Time
	if err := core.closeVerified(ctx, work, plan.boot); err != nil {
		if ctx.Err() != nil && !site.DeadlinePassed(ctx) {
			return nil, err
		}
		closeFailedAt = core.now()
	}
	if err := work.Store().DeleteRecord(work.Device, wipeWindowRecord, work.Key()); err != nil {
		return nil, err
	}
	_ = work.Store().DeleteRecord(work.Device, wipeEnrollRecord, work.Key())
	evidence, err = k.evidence(work, plan, written, closeFailedAt, root)
	if note := joinNotes(core.leftoverNote(work), core.firmwareNote(work), core.loaderNote(ctx, plan.boot.key), root.note(), core.hiddenURINote(work)); note != "" && err == nil {
		if noted, ok := evidence.(site.Noted); ok {
			return site.Noted{Evidence: noted.Evidence, Message: note + ". " + noted.Message}, nil
		}
		return site.Noted{Evidence: evidence, Message: note}, nil
	}
	return evidence, err
}

func (k HTTPSWipe) lookup(ctx context.Context, core HTTPSInstall, plan wipePlan, recovering bool) (httpsboot.WindowStatus, bool, error) {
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

func (k HTTPSWipe) window(ctx context.Context, work *site.Work, core HTTPSInstall, plan wipePlan, record installRecord) (installWindow, bool, error) {
	request := func(now, fetchExpires time.Time, _ string) httpsboot.OpenRequest {
		config := httpsboot.WipeConfig{Version: httpsboot.WipeConfigVersion, Operation: plan.boot.key, SystemUUID: plan.boot.systemUUID,
			InstallTarget: plan.spec.InstallTarget, Disks: slices.Clone(plan.spec.Disks), TrustPEM: core.RootPEM}
		return httpsboot.OpenRequest{Device: work.Device, Operation: work.Key(), Fence: work.Fence, MACs: record.MACs, Kind: httpsboot.WindowKindWipe,
			LoaderDigest: core.LoaderDigest, InstallerDigest: core.InstallerDigest, FetchExpires: fetchExpires, ReportExpires: minTime(now.Add(custody.DiskWipeDeadline), work.Deadline), Wipe: &config}
	}
	refused := func(err error) string {
		switch {
		case errors.Is(err, httpsboot.ErrLoaderImage), otherImage(err):
			return "the boot endpoint serves another loader or installer than this site's build expects: the endpoint and the site run different builds" + core.sentNothing(work, ", and nothing was sent to the server")
		case errors.Is(err, httpsboot.ErrWindowConflict):
			return "the boot endpoint refused the wipe window: another window holds the key, the Device or one of its boot MACs, or it has no room"
		case errors.Is(err, httpsboot.ErrWindowDenied):
			return "the boot endpoint refused the site's token for the wipe window"
		case errors.Is(err, httpsboot.ErrWindowInvalid):
			return "the boot endpoint found the wipe window request invalid; an endpoint from before wipe windows answers so"
		case errors.Is(err, httpsboot.ErrInstallsOff):
			return "the boot endpoint serves no windows"
		}
		return ""
	}
	return core.openWindow(ctx, work, plan.boot.key, record, request, refused, nil)
}

func (k HTTPSWipe) awaitWiped(ctx context.Context, work *site.Work, core HTTPSInstall, plan wipePlan, window installWindow) (wipeWritten, error) {
	watch, written := core.watchPower(work), false
	k.power.start()
	// readAt is when the installer's status was last read.
	var offSince, readAt time.Time
	for {
		power, powerErr := watch.read(ctx, written)
		if errors.Is(powerErr, redfish.ErrIdentity) {
			return wipeWritten{}, &site.Cause{Message: "the BMC reports another system", Err: powerErr}
		}
		if !k.power.wiped {
			k.power.before(power, powerErr)
		} else if powerErr != nil && redfish.Unrenderable(powerErr) {
			if err := k.power.unanswered(ctx, powerErr, core.now().Add(k.power.brief)); err != nil {
				return wipeWritten{}, k.notShownOff(err)
			}
			continue
		} else if powerErr != nil {
			k.power.missed(powerErr)
		} else if err := k.power.note(power); err != nil {
			return wipeWritten{}, k.notShownOff(err)
		}
		status, read, err := core.readWindow(ctx, work, plan.boot, window)
		if err != nil {
			return wipeWritten{}, err
		}
		if read {
			if _, err := core.servedLoader(status); err != nil {
				return wipeWritten{}, err
			}
			installer := status.Installer
			switch {
			case status.Kind != httpsboot.WindowKindWipe:
				return wipeWritten{}, &site.Cause{Message: "the boot endpoint's window is not a wipe window; which disks were wiped is unknown"}
			case status.Closed:
				return wipeWritten{}, &site.Cause{Message: "the wipe window closed before the installer reported the wipe"}
			case installer.State == httpsboot.InstallerFailed:
				return wipeWritten{}, k.failed(work, plan, status)
			case installer.State == "" && !core.now().Before(window.Request.FetchExpires):
				if status.Served.Config {
					return wipeWritten{}, &site.Cause{Message: "the fetch window ended with no installer running: its config was consumed, and a failed transfer or a dead installer never used it; which disks were wiped is unknown"}
				}
				if status.ConfigHandedOut() {
					return wipeWritten{}, &site.Cause{Message: fetchEndedUnreported + configHandedOut + "; which disks were wiped is unknown"}
				}
				return wipeWritten{}, &site.Cause{Message: fetchEndedUnreported + core.nothingFetched(ctx, work, plan.boot, status) + "; no wipe was reported to have started"}
			case installer.State == httpsboot.InstallerWritten:
				if err := k.wiped(plan, installer.Wiped); err != nil {
					return wipeWritten{}, err
				}
			}
		}
		if powerErr == nil && !k.power.gap {
			// The reading may be one watch kept.
			k.power.answered = watch.at
		}
		written = read && status.Installer.State == httpsboot.InstallerWritten
		if written && !k.power.wiped {
			k.power.wiped = true
			k.power.ranUntil(readAt)
		}
		if read {
			readAt = core.now()
		}
		if read && powerErr == nil {
			if power.State == "Off" {
				if written {
					if err := k.power.note(power); err != nil {
						return wipeWritten{}, k.notShownOff(err)
					}
					return wipeWritten{Disks: status.Installer.Wiped, Source: status.Source, CompletedAt: core.now().UTC()}, nil
				}
				if offSince.IsZero() {
					offSince = core.now()
				}
				if core.now().Sub(offSince) > core.offGrace() {
					return wipeWritten{}, &site.Cause{Message: "the server powered off before the installer reported the wipe; which disks were wiped is unknown"}
				}
			} else {
				offSince = time.Time{}
			}
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return wipeWritten{}, err
		}
	}
}

func wipeOutcome(code string, wiped []httpsboot.WipedDisk) string {
	if len(wiped) == 0 && strings.HasPrefix(code, "wipe-") && !httpsboot.WipeMayHaveChanged(code) {
		return "; it refused before wiping, so no disk was changed"
	}
	if len(wiped) == 0 {
		return "; disks may have been wiped, and one may be partly wiped"
	}
	serials := make([]string, 0, len(wiped))
	for _, disk := range wiped {
		serials = append(serials, disk.Serial)
	}
	return "; disks may have been wiped: it reports " + strings.Join(serials, ", ") + " wiped before it stopped, and a later disk may be partly wiped"
}

// withProof adds to a failed wipe the proof that it changed no disk, when
// there is one and the manager that admitted the wipe reads it.
func (k HTTPSWipe) withProof(ctx context.Context, work *site.Work, core HTTPSInstall, plan wipePlan, run wipeRun, err error) error {
	var failed *site.FailedWith
	if errors.As(err, &failed) || run.foreign || work.Snapshot.Extra[custody.SnapshotWipeWindow] != custody.WipeWindowAccepted {
		return err
	}
	window := core.unchangedProof(ctx, work, plan.boot.key, run.adopted)
	if window == nil {
		return err
	}
	return &site.FailedWith{Err: err, Evidence: ops.DiskWipeEvidence{Requester: plan.spec.Creator, Window: window}}
}

func (k HTTPSWipe) failed(work *site.Work, plan wipePlan, status httpsboot.WindowStatus) error {
	installer := status.Installer
	cause := &site.Cause{Message: "the installer refused or failed the wipe: " + installerCode(installer.Code) + wipeOutcome(installer.Code, installer.Wiped)}
	if len(installer.Wiped) == 0 {
		return cause
	}
	if k.wipedSubset(plan, installer.Wiped) != nil {
		return &site.Cause{Message: cause.Message + "; the disks it reports are not ones the wipe names, so none is recorded"}
	}
	evidence := ops.DiskWipeEvidence{Requester: plan.spec.Creator, SourceAddress: status.Source}
	if started, ok := work.JournaledAt(wipeFlow.powerOn); ok {
		startedAt := metaNow(started)
		evidence.StartedAt = &startedAt
	}
	evidence.Disks = wipedEvidence(work, installer.Wiped)
	return &site.FailedWith{Err: cause, Evidence: evidence}
}

// wipedEvidence leaves out each field the manager that admitted the wipe did
// not say it reads: that manager would refuse the whole evidence.
func wipedEvidence(work *site.Work, disks []httpsboot.WipedDisk) []ops.WipedDiskEvidence {
	extra := work.Snapshot.Extra
	var out []ops.WipedDiskEvidence
	for _, disk := range disks {
		evidence := ops.WipedDiskEvidence{Serial: disk.Serial, SizeBytes: disk.SizeBytes, Device: disk.Device,
			Found: slices.Clone(disk.Found), Removed: slices.Clone(disk.Removed)}
		if extra[custody.SnapshotWipeBootEntry] == custody.WipeBootEntryAccepted {
			evidence.BootEntry = disk.BootEntry
		}
		if extra[custody.SnapshotWipeDropped] == custody.WipeDroppedAccepted {
			evidence.FoundDropped, evidence.RemovedDropped = disk.FoundDropped, disk.RemovedDropped
		}
		out = append(out, evidence)
	}
	return out
}

func (k HTTPSWipe) wipedSubset(plan wipePlan, disks []httpsboot.WipedDisk) error {
	if len(disks) > len(plan.spec.Disks) {
		return errors.New("more disks than the wipe names")
	}
	for index, disk := range disks {
		if disk.Serial != plan.spec.Disks[index] || disk.Validate() != nil {
			return errors.New("another disk than the wipe names")
		}
	}
	return nil
}

func (k HTTPSWipe) wiped(plan wipePlan, disks []httpsboot.WipedDisk) error {
	if len(disks) != len(plan.spec.Disks) || k.wipedSubset(plan, disks) != nil {
		return &site.Cause{Message: "the installer reported another set of wiped disks than the wipe names; which disks were wiped is unknown"}
	}
	return nil
}

func (k HTTPSWipe) forceOff(ctx context.Context, work *site.Work, core HTTPSInstall) error {
	return core.forceOff(ctx, work, 0, k.offObserve())
}

func (k HTTPSInstall) forceOff(ctx context.Context, work *site.Work, first, within time.Duration) error {
	if off, err := k.awaitOff(ctx, work, first); off || ctx.Err() != nil || errors.Is(err, redfish.ErrIdentity) {
		return err
	}
	sent := conn(work).Reset(ctx, "ForceOff")
	off, err := k.awaitOff(ctx, work, within)
	switch {
	case off:
		return nil
	case err == nil:
		err = errors.New("power off not observed")
	}
	return errors.Join(sent, err)
}

func (k HTTPSWipe) notShownOff(err error) error {
	return &site.Cause{Message: "the installer reported the wipe, but the server could not be shown powered off, so the wipe is not recorded" + k.power.why(), Err: err}
}

func (k HTTPSWipe) finalOff(ctx context.Context, work *site.Work, core HTTPSInstall) error {
	k.power.start()
	err := work.Step(ctx, site.Step{Name: stepWipeFinalOff, Payload: powerOnPayload{SentAt: core.now().UTC()}, Idempotent: true,
		Send: func(ctx context.Context) error { return k.power.showOff(ctx, 0) }})
	if err != nil {
		return k.notShownOff(err)
	}
	return nil
}

func (k HTTPSWipe) undo(ctx context.Context, work *site.Work, core HTTPSInstall, plan wipePlan, run wipeRun, cause error) error {
	if superseded(work) {
		note := "a newer operation superseded this disk wipe and holds the Device, so this worker sent the server nothing more: its power and boot override were left as they are, and "
		if core.closeStep(plan.boot).Send(ctx) == nil {
			return &site.Cause{Message: note + "the wipe window was closed"}
		}
		return &site.Cause{Message: note + "the wipe window could not be shown closed"}
	}
	step := func(step site.Step) error { return work.Step(ctx, step) }
	var notes []string
	_, opened, _ := journalEntry(work, wipeFlow.window)
	windowDone := work.Journaled(wipeFlow.window)
	if _, armed, _ := journalEntry(work, wipeFlow.arm); armed || run.adopted {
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
		_ = work.Store().DeleteRecord(work.Device, wipeWindowRecord, work.Key())
		notes = append(notes, "the wipe window was closed")
	} else {
		notes = append(notes, "the wipe window could not be shown closed")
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
		cause = core.returnArmPower(ctx, work, &run.unsent, cause)
	case k.power.leave(ctx):
		notes = append(notes, k.power.left())
	case k.forceOff(ctx, work, core) == nil:
		notes = append(notes, "the server was shown powered off")
	default:
		notes = append(notes, "the server could not be shown powered off and may still be running")
	}
	if !run.unsent.root && work.Journaled(wipeFlow.enrollRoot) {
		notes = append(notes, "the boot root the worker enrolled stays enrolled")
	}
	return appendCauseOf(wipeFlow.noun, ctx, cause, strings.Join(notes, ", "))
}

const (
	rootLeftForInstall    = "left for the install that follows"
	rootRemovedAtNextBoot = "an earlier build's boot root is removed at the next boot"
)

type wipeRoots struct {
	outcome ops.BootRootOutcome
	reasons []string
}

func (r wipeRoots) reason() string { return strings.Join(r.reasons, "; ") }

func (r wipeRoots) note() string {
	trouble := slices.DeleteFunc(slices.Clone(r.reasons), func(reason string) bool { return reason == rootLeftForInstall })
	if len(trouble) == 0 {
		return ""
	}
	return "Fleet's boot roots could not be shown gone from the server's Boot.Certificates after the disk wipe: " + strings.Join(trouble, "; ") + "; check the list by hand"
}

func (k HTTPSWipe) earlierRoots(ctx context.Context, work *site.Work, core HTTPSInstall) (wipeRoots, error) {
	limited, cancel := context.WithTimeout(ctx, core.removeWithin())
	defer cancel()
	connection := conn(work)
	var removed, staged int
	var removeErr error
	if len(core.EarlierRootsPEM) > 0 {
		if listing, err := core.listing(limited, work, core.EarlierRootsPEM); err != nil || listing.Copies > 0 {
			removeErr = work.Step(limited, site.Step{Name: stepWipeRemove, Idempotent: true, Send: func(ctx context.Context) error {
				if power, err := connection.Observe(ctx); err != nil || power.State != "Off" {
					return errors.Join(errRemoveWhileOn, err)
				}
				for _, root := range core.EarlierRootsPEM {
					removal, err := connection.BMC.RemoveBootCertificate(ctx, connection.System, root)
					removed, staged = removed+removal.Deleted, staged+removal.Staged
					if err != nil {
						return err
					}
				}
				return nil
			}})
		}
	}
	var roots wipeRoots
	certificates, err := connection.BMC.BootCertificates(limited, connection.System)
	var current, earlier, fleet redfish.BootRootListing
	if err == nil {
		current, err = redfish.FindBootRoot(certificates, core.RootPEM)
	}
	if err == nil && len(core.EarlierRootsPEM) > 0 {
		earlier, err = redfish.FindBootRoots(certificates, core.EarlierRootsPEM)
	}
	if err == nil {
		fleet, err = redfish.FindBootRoots(certificates, core.fleetRoots())
	}
	switch {
	case err != nil:
		roots.reasons = append(roots.reasons, "the boot certificates could not be read")
	case staged > 0:
		roots.reasons = append(roots.reasons, rootRemovedAtNextBoot)
	case earlier.Copies > 0 && errors.Is(removeErr, redfish.ErrDeleteRefused):
		roots.reasons = append(roots.reasons, "the BMC refused to delete an earlier build's boot root")
	case earlier.Copies > 0:
		roots.reasons = append(roots.reasons, "an earlier build's boot root is still listed")
	}
	if err == nil && fleet.Unidentified > 0 {
		roots.reasons = append(roots.reasons, "the BMC lists a boot certificate Fleet cannot identify, which may be or contain a Fleet boot root")
	}
	if err == nil && current.Copies > 0 {
		roots.reasons = append(roots.reasons, rootLeftForInstall)
	}
	switch {
	case len(roots.reasons) > 0:
		roots.outcome = ops.BootRootKept
	case removed > 0:
		roots.outcome = ops.BootRootRemoved
	default:
		roots.outcome = ops.BootRootAbsent
	}
	return roots, errors.Join(removeErr, err)
}

func (k HTTPSWipe) evidence(work *site.Work, plan wipePlan, written wipeWritten, closeFailedAt time.Time, root wipeRoots) (any, error) {
	evidence := ops.DiskWipeEvidence{Requester: plan.spec.Creator, SourceAddress: written.Source, PowerAfter: "Off"}
	if work.Snapshot.Extra[custody.SnapshotWipeBootRoot] == custody.WipeBootRootAccepted {
		evidence.BootRoot, evidence.BootRootReason = root.outcome, root.reason()
	}
	for _, step := range custody.DiskWipeSteps {
		at, ok := work.JournaledAt(step.Name)
		switch {
		case ok:
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: step.Name, CompletedAt: metaNow(at)})
		case step.Name == custody.DiskWipeClose && !closeFailedAt.IsZero():
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: custody.DiskWipeCloseFailed, CompletedAt: metaNow(closeFailedAt)})
		case !step.Optional:
			return nil, &site.Cause{Message: "the disk wipe journal is incomplete"}
		}
	}
	started, _ := work.JournaledAt(wipeFlow.powerOn)
	startedAt, completedAt := metaNow(started), metaNow(written.CompletedAt)
	evidence.StartedAt, evidence.CompletedAt = &startedAt, &completedAt
	evidence.Disks = wipedEvidence(work, written.Disks)
	if !closeFailedAt.IsZero() {
		return site.Noted{Evidence: evidence, Message: "the disks are wiped, but the boot endpoint could not be shown to have closed the wipe window. " +
			"It closes by itself when its report window ends, and until then a new install of this server is refused"}, nil
	}
	return evidence, nil
}
