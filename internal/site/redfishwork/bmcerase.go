package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// The release wipe erases a drive that sits behind a RAID controller, which
// the host cannot address, through the BMC: one Redfish Drive.SecureErase per
// drive, each followed to the end of the task the BMC answers with. It runs
// while the installer holds the server: once the installer is ready, and
// before the site authorizes it to erase the others. The installer is never
// told of those drives.
//
// Each drive takes three journaled steps. The erase step journals the drive's
// path and the send time before the POST. It is never sent again: a process
// that finds it journaled but not done cannot tell whether the BMC took the
// erase, so the wipe stops with the outcome unknown. The task step journals
// the task the BMC named and only reads it, so it is followed again after a
// stop. The done step journals the task's last state as the drive's evidence,
// with the serial number and size the BMC listed at the drive's path; a
// process that finds the task step done and the done step not reads the task
// again before it journals the done step.
//
// The site store does not outlive the process. A process that resumes a wipe
// whose journal is lost finds no done step for these drives, and erases them
// again while the installer waits to be authorized, but only once the BMC
// lists no task that has not ended: a task an earlier process left running
// stops the wipe when it does not end within BMCListWait. A process that finds
// the installer authorized or done sends no erase, and the wipe fails.

const (
	stepBMCErasePrefix = "devicewipe-bmc-erase-"
	stepBMCTaskPrefix  = "devicewipe-bmc-task-"
	stepBMCDonePrefix  = "devicewipe-bmc-done-"
	// stepReleaseBMCErased is journaled once every drive behind a RAID
	// controller is erased.
	stepReleaseBMCErased = "devicewipe-bmc-erased"

	// bmcEraseWait bounds all of a wipe's BMC erases together, from when the
	// installer became ready. The installer gives up when it is not
	// authorized within httpsboot.EraseSilence, and the rest is left for the
	// authorization. The erases Fleet sends finish in seconds.
	bmcEraseWait = httpsboot.EraseSilence - 5*time.Minute
	// bmcListWait bounds the wait for the BMC to list the planned drives,
	// within bmcEraseWait.
	bmcListWait = 5 * time.Minute
	// bmcReadOutage bounds how long the BMC may fail the reads that check a
	// drive and the installer's hold around an erase, within bmcEraseWait, and
	// those that show restored boot settings settled.
	bmcReadOutage = 5 * time.Minute
	// bmcRefusedRetry is how long after a refused login an erase task is
	// read again.
	bmcRefusedRetry = time.Minute
)

type bmcErasePayload struct {
	Drive  string    `json:"drive"`
	Listed listed    `json:"listed"`
	SentAt time.Time `json:"sentAt"`
}

type bmcTaskPayload struct {
	Drive  string            `json:"drive"`
	Listed listed            `json:"listed"`
	Task   redfish.EraseTask `json:"task"`
	SentAt time.Time         `json:"sentAt"`
}

// listed is the serial number and size the BMC listed at the drive's path
// when the site chose to erase it.
type listed struct {
	SerialNumber  string `json:"serialNumber"`
	CapacityBytes int64  `json:"capacityBytes"`
}

func (k HTTPSDeviceWipe) bmcEraseWait() time.Duration {
	if k.BMCEraseWait > 0 {
		return k.BMCEraseWait
	}
	return bmcEraseWait
}

func (k HTTPSDeviceWipe) bmcListWait() time.Duration {
	if k.BMCListWait > 0 {
		return k.BMCListWait
	}
	return bmcListWait
}

// errBMCNotReady marks a refusal that a later look can clear: the BMC does
// not list a drive or its size, gives no readable answer, or runs a task.
var errBMCNotReady = errors.New("the BMC is not ready for the erase")

// bmcUnread marks a failed read that is worth another look. A refused login
// is not, since repeating it can lock the account.
func bmcUnread(err error) error {
	if redfish.Unrenderable(err) || errors.Is(err, redfish.ErrMalformed) || errors.Is(err, redfish.Status{Code: http.StatusNotFound}) {
		return errors.Join(errBMCNotReady, err)
	}
	return err
}

// bmcIdle refuses a wipe that has the BMC erase drives while the BMC runs a
// task.
func bmcIdle(ctx context.Context, work *site.Work, plan releasePlan) error {
	if len(plan.bmc) == 0 {
		return nil
	}
	return noBMCTask(ctx, work, plan.bmc[0])
}

func noBMCTask(ctx context.Context, work *site.Work, drive ops.PlannedDrive) error {
	running, err := conn(work).BMC.RunningTask(ctx)
	switch {
	case err != nil:
		return &site.Cause{Message: "the BMC's tasks could not be read; no BMC erase was sent for drive " + drive.Name, Err: bmcUnread(err)}
	case running != "":
		return &site.Cause{Message: "the BMC runs task " + running + ", which has not ended, so no BMC erase was sent for drive " + drive.Name + "; a BMC whose erase task stays Starting needs a restart", Err: errBMCNotReady}
	}
	return nil
}

// bmcBegun reports whether this process's journal shows a BMC erase begun.
func bmcBegun(work *site.Work, plan releasePlan) bool {
	return slices.ContainsFunc(plan.bmc, func(drive ops.PlannedDrive) bool {
		_, begun, err := journalEntry(work, stepBMCErasePrefix+drive.Name)
		return begun || err != nil
	})
}

// errBMCEraseEnded marks a failure that comes after the BMC reported the task
// of the erase ended.
var errBMCEraseEnded = errors.New("the BMC reported the erase ended")

// bmcMayErase reports whether the BMC may still run an erase this wipe sent,
// which a power off could cut off. An erase this process began counts as
// running until its end is shown, also when the BMC lists no task: the BMC may
// have taken one whose answer was lost, or list none. A process that took the
// wipe over from one whose journal is lost has only the BMC's tasks to go by,
// so on a BMC without a TaskService it cannot tell.
func bmcMayErase(ctx context.Context, work *site.Work, plan releasePlan, adopted bool, cause error) bool {
	if len(plan.bmc) == 0 || work.Journaled(stepReleaseBMCErased) {
		return false
	}
	switch {
	case bmcUnended(work, plan, cause):
		return true
	case !adopted && !bmcBegun(work, plan):
		return false
	}
	running, err := conn(work).BMC.RunningTask(ctx)
	return err != nil || running != ""
}

// bmcUnended reports whether this process began a BMC erase that it does not
// show ended.
func bmcUnended(work *site.Work, plan releasePlan, cause error) bool {
	if errors.Is(cause, redfish.ErrTaskFailed) || errors.Is(cause, redfish.ErrEraseRefused) || errors.Is(cause, errBMCEraseEnded) {
		return false
	}
	return slices.ContainsFunc(plan.bmc, func(drive ops.PlannedDrive) bool {
		_, begun, err := journalEntry(work, stepBMCErasePrefix+drive.Name)
		return (begun || err != nil) && !work.Journaled(stepBMCDonePrefix+drive.Name)
	})
}

// unknownErase names the cause of a failure unknown, and not the BMC that did
// not answer, while a BMC erase of this wipe is not shown ended. So does one
// of a wipe taken over from a process whose journal, which would show its
// erases, is lost.
func unknownErase(work *site.Work, plan releasePlan, adopted bool, err error) error {
	if len(plan.bmc) == 0 || work.Journaled(stepReleaseBMCErased) || !redfish.Unanswered(err) || !adopted && !bmcUnended(work, plan, err) {
		return err
	}
	var cause *site.Cause
	if errors.As(err, &cause) && cause.Outcome != "" {
		return err
	}
	unknown := &site.Cause{Message: causeMessage(err), Outcome: ops.CauseUnknown, Err: err}
	var failed *site.FailedWith
	if errors.As(err, &failed) {
		return &site.FailedWith{Err: unknown, Evidence: failed.Evidence}
	}
	return unknown
}

// bmcEraseUntil is when a wipe whose installer became ready at ready stops
// its BMC erases. ready is the endpoint's time, so one later than this site's
// counts as now.
func (k HTTPSDeviceWipe) bmcEraseUntil(core HTTPSInstall, ready *time.Time) time.Time {
	from := core.now()
	if ready != nil && ready.Before(from) {
		from = *ready
	}
	return from.Add(k.bmcEraseWait())
}

// waiting shows that the installer holds the server and is not authorized. An
// authorized one powers the server off when its own drives are erased,
// whatever the BMC still erases.
func (k HTTPSDeviceWipe) waiting(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string) error {
	erase, err := k.held(ctx, work, core, plan, secret)
	if err == nil && erase.AuthorizedAt != nil {
		return &site.Cause{Message: "the installer is already authorized to erase its drives, and may power the server off"}
	}
	return err
}

// eraseBMC erases every planned drive behind a RAID controller that this
// process's journal does not show erased, while the installer holds the
// server. Before it sends anything it
// checks the server's identity, reads every RAID controller's drives and
// volumes, and requires that the BMC run no task: it sends no erase while a
// controller holds a volume, while the BMC runs a task, or to a drive the
// controller does not list exactly once by its serial number and size under
// a path the allowlist names. It checks every drive it has yet to erase
// before the first erase it sends, so a refusal known up front leaves them
// all as they were, and each drive again just before its own erase. It waits
// up to BMCListWait for the BMC to list them all and to run no task. Just
// before each erase it also shows that the installer still holds the server
// and is not authorized.
// It sends no erase after until, and follows none past it.
func (k HTTPSDeviceWipe) eraseBMC(ctx context.Context, work *site.Work, core HTTPSInstall, plan releasePlan, secret string, until time.Time) error {
	if len(plan.bmc) == 0 || work.Journaled(stepReleaseBMCErased) {
		return nil
	}
	ready := core.now().Add(k.bmcListWait())
	if until.Before(ready) {
		ready = until
	}
	if err := untilBMCReady(ctx, work, core, ready, func() error {
		_, err := core.identity(ctx, work, "before the BMC erases")
		var cause *site.Cause
		if errors.As(err, &cause) {
			// The identity is read with the storage, which a controller that
			// still starts may not answer for.
			cause.Err = bmcUnread(cause.Err)
		}
		return err
	}); err != nil {
		return err
	}
	bmc := conn(work).BMC
	checked := false
	for index, drive := range plan.bmc {
		if work.Journaled(stepBMCDonePrefix + drive.Name) {
			continue
		}
		var path string
		var at listed
		var task redfish.EraseTask
		sent := core.now().UTC()
		_, sentBefore, err := journalEntry(work, stepBMCErasePrefix+drive.Name)
		if err != nil {
			return err
		}
		followed, followedBefore, err := journalEntry(work, stepBMCTaskPrefix+drive.Name)
		if err != nil {
			return err
		}
		switch {
		case followedBefore:
			// This process sent the erase and journaled the task; it follows
			// the task again.
			var recorded bmcTaskPayload
			if json.Unmarshal(followed.Payload, &recorded) != nil {
				return k.bmcFailed(work, plan, &site.Cause{Message: "the journaled BMC erase task of drive " + drive.Name + " cannot be read; its outcome is unknown"})
			}
			path, at, task, sent = recorded.Drive, recorded.Listed, recorded.Task, recorded.SentAt
		case sentBefore:
			return k.bmcFailed(work, plan, &site.Cause{Message: "this process began the BMC erase of drive " + drive.Name + " and did not record the task the BMC answered with; its outcome is unknown"})
		default:
			if !checked {
				// The drives are erased in the plan's order, so no drive from
				// here on has a journaled step. A task an earlier run left on
				// a drive before this one has ended by now, so it does not
				// refuse these.
				if err := pastOutage(ctx, work, core, until, func() error { return k.waiting(ctx, work, core, plan, secret) }); err != nil {
					return k.bmcFailed(work, plan, err)
				}
				if err := k.awaitBMCDrives(ctx, work, core, plan.bmc[index:], ready); err != nil {
					return k.bmcFailed(work, plan, err)
				}
				checked, sent = true, core.now().UTC()
			}
			// Both checks run again after a failed read, so neither is old
			// when the erase is sent.
			if err := pastOutage(ctx, work, core, until, func() error {
				var err error
				if path, at, err = k.locateBMCDrive(ctx, work, drive); err != nil {
					return err
				}
				return k.waiting(ctx, work, core, plan, secret)
			}); err != nil {
				return k.bmcFailed(work, plan, err)
			}
			if !core.now().Before(until) {
				return k.bmcFailed(work, plan, &site.Cause{Message: "the time for the BMC erases ended, so no BMC erase was sent for drive " + drive.Name})
			}
			if err := work.Step(ctx, site.Step{Name: stepBMCErasePrefix + drive.Name, Payload: bmcErasePayload{Drive: path, Listed: at, SentAt: sent}, Send: func(ctx context.Context) error {
				var err error
				task, err = bmc.SecureEraseDrive(ctx, path)
				return err
			}}); err != nil {
				why := "the BMC erase of drive " + drive.Name + " may have been sent, and its outcome is unknown"
				if errors.Is(err, redfish.ErrEraseRefused) {
					why = "the BMC erase of drive " + drive.Name + " was not sent"
				}
				if !errors.Is(err, redfish.ErrEraseRefused) {
					return k.bmcFailed(work, plan, &site.Cause{Message: why, Outcome: ops.CauseUnknown, Err: err})
				}
				return k.bmcFailed(work, plan, &site.Cause{Message: why, Err: err})
			}
		}
		var outcome redfish.TaskOutcome
		followedNow := false
		follow := func(ctx context.Context) error {
			var err error
			followedNow = true
			outcome, err = k.awaitBMCTask(ctx, work, core, task, until)
			return err
		}
		err = work.Step(ctx, site.Step{Name: stepBMCTaskPrefix + drive.Name, Payload: bmcTaskPayload{Drive: path, Listed: at, Task: task, SentAt: sent}, Idempotent: true, Send: follow})
		if err == nil && !followedNow {
			// The task step was done and its outcome not journaled, because
			// the done step stopped after it. The task is read again, which
			// only reads.
			err = follow(ctx)
		}
		if err != nil {
			if errors.Is(err, site.ErrLeft) {
				return err
			}
			return k.bmcFailed(work, plan, &site.Cause{Message: fmt.Sprintf("the BMC's erase task for drive %s %s", drive.Name, taskWhy(err)), Err: err})
		}
		// Check the hold again before the erase counts.
		if err := pastOutage(ctx, work, core, until, func() error { return k.waiting(ctx, work, core, plan, secret) }); err != nil {
			if errors.Is(err, site.ErrLeft) {
				return err
			}
			return k.bmcFailed(work, plan, &site.Cause{Message: "the installer is not shown to hold the server after the BMC erase of drive " + drive.Name + ": " + causeMessage(err), Err: errors.Join(errBMCEraseEnded, err)})
		}
		evidence := ops.BMCTaskEvidence{Drive: path, SerialNumber: at.SerialNumber, CapacityBytes: at.CapacityBytes, Task: task.URI, State: outcome.State, Status: outcome.Status, SentAt: metaNow(sent), CompletedAt: metaNow(core.now())}
		if err := work.Step(ctx, site.Step{Name: stepBMCDonePrefix + drive.Name, Payload: evidence, Idempotent: true, Send: func(context.Context) error { return nil }}); err != nil {
			return err
		}
	}
	return work.Step(ctx, site.Step{Name: stepReleaseBMCErased, Idempotent: true, Send: func(context.Context) error { return nil }})
}

// awaitBMCDrives checks every drive, and looks again while the BMC does not
// list one of them or its size, gives no readable answer, or runs a task. It
// reads only.
func (k HTTPSDeviceWipe) awaitBMCDrives(ctx context.Context, work *site.Work, core HTTPSInstall, drives []ops.PlannedDrive, until time.Time) error {
	for _, drive := range drives {
		if err := untilBMCReady(ctx, work, core, until, func() error {
			_, _, err := k.locateBMCDrive(ctx, work, drive)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// pastOutage runs look, which only reads, again while the BMC fails its reads
// in passing, for up to bmcReadOutage and not past until. Any other error of
// look is returned at once.
func pastOutage(ctx context.Context, work *site.Work, core HTTPSInstall, until time.Time, look func() error) error {
	outage := &readOutage{now: core.now, within: bmcReadOutage}
	for {
		err := look()
		if err == nil || !outage.passing(err) || !core.now().Before(until) {
			return err
		}
		select {
		case <-work.Leaving():
			return site.ErrLeft
		default:
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return err
		}
	}
}

// untilBMCReady runs look again while it fails with errBMCNotReady, up to
// until.
func untilBMCReady(ctx context.Context, work *site.Work, core HTTPSInstall, until time.Time, look func() error) error {
	for {
		err := look()
		if err == nil || !errors.Is(err, errBMCNotReady) || !core.now().Before(until) {
			return err
		}
		select {
		case <-work.Leaving():
			return site.ErrLeft
		default:
		}
		if err := sleep(ctx, core.poll()); err != nil {
			return err
		}
	}
}

// locateBMCDrive finds the planned drive among the drives the BMC's RAID
// controllers list now, by its serial number and size, and returns its path.
// It reads only.
func (k HTTPSDeviceWipe) locateBMCDrive(ctx context.Context, work *site.Work, drive ops.PlannedDrive) (string, listed, error) {
	path, err := k.findBMCDrive(ctx, work, drive)
	if err != nil {
		return "", listed{}, err
	}
	return path, listed{SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes}, nil
}

func (k HTTPSDeviceWipe) findBMCDrive(ctx context.Context, work *site.Work, drive ops.PlannedDrive) (string, error) {
	bmc := conn(work).BMC
	storages, err := bmc.RAIDStorage(ctx, conn(work).System)
	if err != nil {
		return "", &site.Cause{Message: "the BMC's RAID controllers could not be read; no BMC erase was sent for drive " + drive.Name, Err: bmcUnread(err)}
	}
	var found []string
	unsized := false
	for _, storage := range storages {
		for _, listed := range storage.Drives {
			if listed.SerialNumber != drive.SerialNumber {
				continue
			}
			if len(storage.Volumes) > 0 {
				return "", &site.Cause{Message: fmt.Sprintf("the RAID controller that lists drive %s holds %d volumes, and Fleet erases no drive of a controller with a volume and deletes no volume; nothing was sent", drive.Name, len(storage.Volumes))}
			}
			unsized = unsized || listed.CapacityBytes == 0
			if listed.CapacityBytes != 0 && listed.CapacityBytes != drive.CapacityBytes {
				return "", &site.Cause{Message: fmt.Sprintf("the BMC reports drive %s with another size than its plan; nothing was sent", drive.Name)}
			}
			found = append(found, listed.Path)
		}
	}
	switch {
	case len(found) == 0:
		return "", &site.Cause{Message: "no RAID controller the BMC reports lists drive " + drive.Name + " by its serial number; nothing was sent", Err: errBMCNotReady}
	case len(found) > 1:
		return "", &site.Cause{Message: "the BMC's RAID controllers list drive " + drive.Name + " more than once; nothing was sent"}
	case !redfish.SecureErasable(found[0]):
		return "", &site.Cause{Message: "drive " + drive.Name + " is listed at " + found[0] + ", which is not under a HA-RAID storage enclosure, and Fleet sends Drive.SecureErase only there; nothing was sent"}
	case unsized:
		return "", &site.Cause{Message: "the BMC reports no size for drive " + drive.Name + "; nothing was sent", Err: errBMCNotReady}
	}
	if err := noBMCTask(ctx, work, drive); err != nil {
		return "", err
	}
	return found[0], nil
}

// awaitBMCTask follows the task until it ends, until passes, or the worker
// stops. It only reads: a read that fails in passing is made again, and the
// erase is never sent again. A BMC may refuse a login for a moment, so after
// a refusal the task is read once more, refusedRetry later. A second refusal
// before a read succeeds ends the wait, as does one that leaves no time for
// that read. A BMC that presents another key ends it at once. A task does not
// name its system, so another system shows only at the next read of the
// System, once the task ended. A task that ended without completing, one the
// BMC reports no state for, and one still running at the bound are each a
// failure: the erase's outcome is not shown.
func (k HTTPSDeviceWipe) awaitBMCTask(ctx context.Context, work *site.Work, core HTTPSInstall, task redfish.EraseTask, until time.Time) (redfish.TaskOutcome, error) {
	refusedBefore := false
	for {
		outcome, err := conn(work).BMC.EraseTaskState(ctx, task)
		if redfish.Unrenderable(err) {
			k.power.missed(err)
		} else {
			k.power.answer()
		}
		refused, wait := errors.Is(err, redfish.ErrUnauthorized), core.poll()
		if refused {
			wait = max(wait, k.refusedRetry())
		}
		switch {
		case refused && (refusedBefore || !core.now().Add(wait).Before(until)):
			return outcome, err
		case err != nil && (errors.Is(err, redfish.ErrTaskFailed) || errors.Is(err, redfish.ErrTaskUnreadable) || !refused && refusedForGood(err)):
			return outcome, err
		case err == nil && outcome.Done:
			return outcome, nil
		case !core.now().Before(until):
			return outcome, fmt.Errorf("%w: %s (last read %s)", errTaskWait, task.URI, orUnread(outcome.State, err))
		}
		refusedBefore = refused || refusedBefore && err != nil
		next := time.NewTimer(wait)
		select {
		case <-work.Leaving():
			next.Stop()
			return outcome, site.ErrLeft
		case <-ctx.Done():
			next.Stop()
			return outcome, context.Cause(ctx)
		case <-next.C:
		}
	}
}

func (k HTTPSDeviceWipe) refusedRetry() time.Duration {
	if k.RefusedRetry > 0 {
		return k.RefusedRetry
	}
	return bmcRefusedRetry
}

func causeMessage(err error) string {
	var cause *site.Cause
	if errors.As(err, &cause) {
		return cause.Message
	}
	return err.Error()
}

// taskWhy says why a followed task does not show its erase done.
func taskWhy(err error) string {
	switch {
	case errors.Is(err, redfish.ErrTaskFailed):
		return "did not complete, so the drive is not shown erased"
	case errors.Is(err, redfish.ErrTaskUnreadable):
		return "did not complete readably: the BMC reports no state Fleet can read, so its outcome is unknown"
	case errors.Is(err, errTaskWait):
		return "did not end in time, so its outcome is unknown"
	}
	return "could not be followed to its end, so its outcome is unknown"
}

var errTaskWait = errors.New("the task did not end in time")

func orUnread(state string, err error) string {
	if err != nil || state == "" {
		return "unread"
	}
	return state
}

// bmcFailed fails the wipe with the evidence of the drives the BMC erased
// so far, so the result shows what was done.
func (k HTTPSDeviceWipe) bmcFailed(work *site.Work, plan releasePlan, err error) error {
	if errors.Is(err, site.ErrLeft) {
		return err
	}
	evidence := k.bmcOnlyEvidence(work, plan)
	if len(evidence.Drives) == 0 {
		return err
	}
	return &site.FailedWith{Err: &site.Cause{Message: causeMessage(err) + "; the BMC erased " + strings.Join(evidence.WipedDisks, ", ") + " before it", Outcome: namedCause(err), Err: err}, Evidence: evidence}
}

// namedCause is the cause the error's own Cause names, or none.
func namedCause(err error) ops.CauseReason {
	var cause *site.Cause
	if errors.As(err, &cause) {
		return cause.Outcome
	}
	return ""
}

func (k HTTPSDeviceWipe) bmcOnlyEvidence(work *site.Work, plan releasePlan) ops.WipeEvidence {
	evidence := ops.WipeEvidence{PolicyDigest: plan.spec.Policy.Digest, SystemUUID: plan.boot.systemUUID, Steps: releaseSteps(work)}
	for _, drive := range k.bmcEvidence(work, plan) {
		evidence.Drives = append(evidence.Drives, drive)
		evidence.WipedDisks = append(evidence.WipedDisks, drive.Name)
	}
	return evidence
}

// withBMCEvidence gives a wipe that the site fails from its own run, with no
// evidence of its own, that of the BMC erases this process followed to their
// end. Without it nothing shows that they ended, and Fleet would not order an
// IPMI reset of the server's BMC by itself for as long as one could take. A
// wipe that ends another way, such as at the coordinator's deadline or after
// the site lost its journal, still reports none.
func (k HTTPSDeviceWipe) withBMCEvidence(work *site.Work, plan releasePlan, err error) error {
	var failed *site.FailedWith
	if errors.As(err, &failed) {
		return err
	}
	evidence := k.bmcOnlyEvidence(work, plan)
	if len(evidence.Drives) == 0 {
		return err
	}
	return &site.FailedWith{Err: err, Evidence: evidence}
}

// bmcEvidence is the evidence of each planned drive behind a RAID controller
// whose done step this process journaled, in the plan's order.
func (k HTTPSDeviceWipe) bmcEvidence(work *site.Work, plan releasePlan) []ops.DriveWipeEvidence {
	var out []ops.DriveWipeEvidence
	for _, drive := range plan.bmc {
		entry, found, err := journalEntry(work, stepBMCDonePrefix+drive.Name)
		if err != nil || !found || !work.Journaled(stepBMCDonePrefix+drive.Name) {
			continue
		}
		var task ops.BMCTaskEvidence
		if json.Unmarshal(entry.Payload, &task) != nil {
			continue
		}
		method, _ := drive.BMCMethod(ops.MethodBMCSecureErase)
		out = append(out, ops.DriveWipeEvidence{Name: drive.Name, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes,
			Method: method, Verify: ops.VerifyBMCTask, BMCTask: &task})
	}
	return out
}
