package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// The two arm modes. A run arms off: it powers a server that is on off,
// arms the one-time UEFI HTTP boot with the server off and powers it on.
// Or it arms on: it powers a server that is off on with no boot override,
// waits for the BMC to show HttpBootUri, arms with the server on and
// restarts it into the armed boot. Some BMCs, an AST2600 among them, leave
// HttpBootUri out of the System while the server is off, and may still
// report it for a while after a power off; an arm sent while the server is
// off can apply only in part on them. Their boot settings read reliably
// only while the server is on.
//
// The journaled steps the mode adds are named after the flow's arm step: the
// power on before the arm, the power off that undoes it, the read back of an
// arm the BMC took only in part and, after the restore, the record that the
// BMC hid the URI and the clear of that URI once the server is on.
const (
	armPowerOnSuffix   = "-power-on"
	armPowerSeenSuffix = " seen"
	armPowerUndoSuffix = " undo"
	armReadBack        = " read-back"
	uriHidden          = " uri-hidden"
	uriClearedOn       = " uri"
	armOnSuffix        = " on"
)

// armReadyWait bounds how long the worker waits, after it powered a server
// on to arm it on, for the BMC to show HttpBootUri, the firmware to list
// the HTTP boot option for the boot NIC and the boot certificates to be in
// sync. It is the firmware preparation's bound: a server on its power-on
// self test reports them only once it reaches firmware.
const armReadyWait = firmwareApply

func (k HTTPSInstall) armReadyWait() time.Duration {
	if k.ArmReady > 0 {
		return k.ArmReady
	}
	return armReadyWait
}

// restartType is the reset that restarts a server armed on: ForceRestart,
// or GracefulRestart when it is the only one the BMC offers. A server armed
// on is at the end of its power-on self test or runs an OS the run
// replaces, so nothing it would save is needed.
func restartType(offers []string) string {
	for _, kind := range []string{"ForceRestart", "GracefulRestart"} {
		if contains(offers, kind) {
			return kind
		}
	}
	return ""
}

// armsOn picks the arm mode from one read of the boot settings, taken with
// the server off, and the reset types the BMC offers. The server is armed
// on only when the BMC leaves HttpBootUri out of that read and offers a
// power on and a restart. Any other read is armed off. A server read on is
// never armed on from that read: it is powered off first and read again.
// Only a flow that arms on asks.
func armsOn(settings redfish.BootSettings, offers []string) bool {
	return settings.URIState == redfish.URIAbsent && settings.PowerState == "Off" && armableOn(offers)
}

// armableOn reports a BMC that offers what arming on takes: a power on and
// a restart.
func armableOn(offers []string) bool {
	return restartType(offers) != "" && contains(offers, resetOn)
}

// inactiveOverride reports an override that cannot boot the server, read
// whatever HttpBootUri shows: disabled in UEFI mode or in none, with no
// target, a factory default target or the UefiHttp a consumed one-time HTTP
// boot leaves.
func inactiveOverride(b redfish.BootSettings) bool {
	return b.OverrideEnabled == "Disabled" && slices.Contains([]string{"None", "", "Cd", "Pxe", "Hdd", "UefiHttp"}, b.OverrideTarget) &&
		(b.OverrideMode == "UEFI" || b.OverrideMode == "")
}

// unchangedButURI is unchanged without HttpBootUri.
func (r installRecord) unchangedButURI(settings redfish.BootSettings) bool {
	return settings.OverrideEnabled == r.Enabled && settings.OverrideTarget == r.Target && settings.OverrideMode == r.Mode &&
		settings.BootNext == r.BootNext && slices.Equal(settings.BootOrder, r.BootOrder)
}

// readyToArmOn makes a server the record arms on ready to be read for its
// record: a server found off is powered on with no boot override, and the
// worker waits for the BMC to show HttpBootUri, the HTTP boot option and
// the boot certificates. It then clears a URI an earlier Fleet run left,
// which the BMC hid while the server was off, and reads the server again
// as prepare does; that read is the record. A server found on is left as it
// is: prepare read it on, and the firmware plan read its boot options. A
// failure after the power on powers the server off again. Every other
// record is returned as it is.
func (k HTTPSInstall) readyToArmOn(ctx context.Context, work *site.Work, plan installPlan, record installRecord, least time.Duration, unsent *unsentWrites) (installRecord, error) {
	flow := k.as()
	name := flow.arm + armPowerOnSuffix
	_, begun, err := journalEntry(work, name)
	switch {
	case err != nil:
		return installRecord{}, err
	case !begun && (!record.ArmOn || record.powered):
		return record, nil
	case !begun && work.Deadline.Before(k.now().Add(k.armOnWait(connResetTypes(work), record)+least)):
		return installRecord{}, &custody.Refusal{Reason: site.ReasonDeadline, Message: "the operation's deadline leaves too little time to power the server on, read its HTTP boot settings and then boot it; nothing was sent"}
	}
	fail := func(err error) (installRecord, error) {
		return installRecord{}, k.returnArmPower(ctx, work, unsent, err)
	}
	if err := k.armPowerOn(ctx, work, record, &unsent.armPowerOn); err != nil {
		return fail(err)
	}
	if err := k.awaitArmReady(ctx, work, plan, record, k.armReadyWait()); err != nil {
		return fail(err)
	}
	if err := k.clearLeftover(ctx, work, flow.record+clearLeftoverSuffix+armOnSuffix); err != nil {
		return fail(err)
	}
	now, err := k.prepare(ctx, work, plan)
	switch {
	case err != nil:
		return fail(err)
	case !now.powered:
		return fail(refuse(ReasonUnsupportedTarget, "the server did not stay on after the worker powered it on to read its HTTP boot settings; nothing was armed"))
	}
	now.ArmOn = true
	return now, nil
}

func connResetTypes(work *site.Work) []string { return conn(work).System.ResetTypes }

// armOnWait bounds readyToArmOn as firmwareWait bounds the firmware
// preparation, with the prepare steps that follow it.
func (k HTTPSInstall) armOnWait(resetTypes []string, record installRecord) time.Duration {
	wait := k.armReadyWait() + k.armOnOverhead()
	ready := record
	ready.powered = true
	return wait + k.prepareWait(resetTypes, ready)
}

// armOnOverhead is what readyToArmOn and armOnceOff take besides the wait
// for the BMC to show the HTTP boot settings.
func (k HTTPSInstall) armOnOverhead() time.Duration {
	const request = site.BMCRequestTimeout
	overshoot := k.poll() + request
	// The read before the power on, the power on and its read back.
	wait := 2*request + powerOnObserve + overshoot
	// Each round of the wait reads the System, the BootOptions and the
	// certificates, and the last can run past its end.
	wait += 3 * overshoot
	// The leftover's read and the record read again, each counted as one
	// request as firmwareWait counts them.
	return wait + 2*request
}

// armOnceOff is the arm mode of a server found on: ready has powered it
// off as the armed-off mode does, and it is read again off. A BMC that
// reports HttpBootUri with the server off is armed off, as before. One
// that leaves it out is armed on, as a server found off is: powered on
// with no boot override, waited for until the BMC shows the HTTP boot
// settings, cleared of an earlier Fleet run's override and read again. The
// window is open by then, so the wait is what the fetch window leaves
// after the time firmware needs to boot the loader, never that time. A
// failure after the power on powers the server off again.
func (k HTTPSInstall) armOnceOff(ctx context.Context, work *site.Work, plan installPlan, record installRecord, window installWindow, unsent *unsentWrites) (installRecord, error) {
	flow, connection := k.as(), conn(work)
	name := flow.arm + armPowerOnSuffix
	_, begun, err := journalEntry(work, name)
	if err != nil {
		return record, err
	}
	if !begun {
		if _, off, err := journalEntry(work, flow.powerOff); err != nil || !off {
			// Found off: prepare picked the mode.
			return record, err
		}
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		switch {
		case err != nil:
			return record, &site.Cause{Message: "the boot settings could not be read after the server was powered off", Err: err}
		case settings.URIState != redfish.URIAbsent || settings.PowerState != "Off":
			// The arm reads the server again and refuses what changed.
			return record, nil
		case !flow.armOn:
			return record, refuse(ReasonUnsupportedTarget, hidesURIOff+"; nothing was armed")
		case !armableOn(connection.System.ResetTypes):
			return record, refuse(ReasonUnsupportedTarget, "the system does not report HttpBootUri while the server is off, and the BMC offers no power on and ForceRestart or GracefulRestart to arm the HTTP boot with the server on and restart it; nothing was armed")
		}
	}
	wait := min(k.armReadyWait(), window.Request.FetchExpires.Sub(k.now())-k.minFetch()-k.armOnOverhead())
	if !begun && wait < k.powerPoll() {
		return record, &custody.Refusal{Reason: site.ReasonDeadline, Message: "the BMC hides HttpBootUri while the server is off, and the fetch window leaves too little time to power the server on and read its HTTP boot settings before firmware must boot the loader; nothing was armed"}
	}
	fail := func(err error) (installRecord, error) {
		return record, k.returnArmPower(ctx, work, unsent, err)
	}
	if err := k.armPowerOn(ctx, work, record, &unsent.armPowerOn); err != nil {
		return fail(err)
	}
	if err := k.awaitArmReady(ctx, work, plan, record, max(wait, 0)); err != nil {
		return fail(err)
	}
	if err := k.clearLeftover(ctx, work, flow.record+clearLeftoverSuffix+armOnSuffix); err != nil {
		return fail(err)
	}
	now, err := k.prepare(ctx, work, plan)
	switch {
	case err != nil:
		return fail(err)
	case !now.powered:
		return fail(refuse(ReasonUnsupportedTarget, "the server did not stay on after the worker powered it on to read its HTTP boot settings; nothing was armed"))
	case !record.sameBootButURI(now):
		return fail(refuse(ReasonUnsupportedTarget, "the boot settings changed after the worker powered the server on to read its HTTP boot settings; nothing was armed"))
	}
	return k.armedOnceOff(work, record), nil
}

// armedOnceOff is the record of a server armed on after its power off, for
// a resumed worker that finds the arm journaled: its journaled record was
// read with the server on, before the mode was known.
func (k HTTPSInstall) armedOnceOff(work *site.Work, record installRecord) installRecord {
	if _, powered, _ := journalEntry(work, k.as().arm+armPowerOnSuffix); powered {
		record.ArmOn = true
	}
	return record
}

// sameBootButURI is sameBoot without HttpBootUri.
func (r installRecord) sameBootButURI(other installRecord) bool {
	return r.Enabled == other.Enabled && r.Target == other.Target && r.Mode == other.Mode &&
		r.BootNext == other.BootNext && slices.Equal(r.BootOrder, other.BootOrder)
}

// armPowerOn powers a server the record arms on on with no boot override,
// after a read that shows it off with the recorded override and boot order,
// so firmware runs a normal power-on self test and the BMC reads its boot
// settings from it. unsent is set when it knows it sent no power on. A
// resumed worker observes the power on and never sends it again.
func (k HTTPSInstall) armPowerOn(ctx context.Context, work *site.Work, record installRecord, unsent *bool) error {
	connection, name := conn(work), k.as().arm+armPowerOnSuffix
	ready := func(b redfish.BootSettings) bool { return record.unchangedButURI(b) && inactiveOverride(b) }
	entry, replay, err := journalEntry(work, name)
	if err != nil {
		return err
	}
	sent := replay && entry.State == site.StepDone
	err = work.Step(ctx, site.Step{Name: name, Payload: powerOnPayload{SentAt: k.now().UTC()},
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				*unsent = true
				return fmt.Errorf("%w: %w", redfish.ErrNotSent, err)
			}
			if settings.PowerState != "Off" || !ready(settings) {
				*unsent = true
				return errOverrideArmed
			}
			sent = true
			resend := func(ctx context.Context) (powerOnCheck, error) {
				settings, err := connection.BMC.BootSettings(ctx, connection.System)
				switch {
				case errors.Is(err, redfish.ErrIdentity):
					return powerOnWait, err
				case err != nil:
					return powerOnWait, nil
				case settings.PowerState == "On":
					// After an answer that the BMC was busy, a server that
					// reads on counts as this run's power on, although
					// someone else may have powered it on.
					return powerOnBegan, nil
				case settings.PowerState != "Off":
					return powerOnWait, nil
				case !ready(settings):
					return powerOnWait, &site.Cause{Message: "the boot settings changed or a boot override was armed"}
				}
				return powerOnResend, nil
			}
			if begun, err := sendPowerOn(ctx, work, k.now, k.poll(), nil, resend); err != nil || begun {
				return err
			}
			for end := k.now().Add(powerOnObserve); ; {
				power, err := connection.Observe(ctx)
				switch {
				case errors.Is(err, redfish.ErrIdentity):
					return err
				case err == nil && power.State == "On":
					return nil
				case !k.now().Before(end):
					if err == nil {
						err = errors.New("power on not observed")
					}
					return err
				}
				if err := sleep(ctx, k.poll()); err != nil {
					return err
				}
			}
		},
		// A replay counts the power on sent only while the server reads on
		// with the recorded override and boot order: a server a person
		// booted into firmware setup reads on too.
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				return false, err
			}
			return settings.PowerState == "On" && ready(settings), nil
		}})
	switch {
	case err == nil && !replay:
		return k.armPowerSeen(ctx, work, record)
	case err == nil:
		return nil
	case errors.Is(err, errOverrideArmed):
		return refuse(ReasonUnsupportedTarget, "the boot settings changed, a boot override was armed or the server powered on after they were read; the power on that reads the HTTP boot settings was not sent")
	case errors.Is(err, redfish.ErrNotSent):
		return &site.Cause{Message: "the boot settings could not be read before the power on that reads the HTTP boot settings; it was not sent", Err: err}
	case replay && !sent:
		return unproven("an earlier attempt journaled the power on that reads the HTTP boot settings, and the server does not read on with the recorded boot settings; whether it was sent is unknown, and nothing more was sent", err)
	case !sent:
		return err
	}
	return unproven("the power on that reads the HTTP boot settings was sent and was not observed", err)
}

// armWatch is what the wait for a server powered on to be armed on saw.
type armWatch struct {
	read, on, uri, option, taken, certsUnread bool
}

// awaitArmReady waits, up to armReadyWait, until the server reads on, the
// BMC shows HttpBootUri, the firmware lists the HTTP boot option for the
// boot NIC, when its BootOptions carry device paths, and no boot
// certificate is reported out of sync. The System is read every powerPoll,
// as awaitFirmware reads it.
func (k HTTPSInstall) awaitArmReady(ctx context.Context, work *site.Work, plan installPlan, record installRecord, wait time.Duration) error {
	connection := conn(work)
	macs := record.MACs
	if plan.bootMAC != "" {
		macs = []string{plan.bootMAC}
	}
	end := k.now().Add(wait)
	var watch armWatch
	for {
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		if errors.Is(err, redfish.ErrIdentity) {
			return &site.Cause{Message: "the BMC reports another system", Err: err}
		}
		if err == nil {
			watch = armWatch{read: true, on: settings.PowerState == "On", uri: settings.URIState != redfish.URIAbsent}
			if watch.on && watch.uri {
				options, err := connection.BMC.BootOptionsFrom(ctx, settings)
				watch.option = errors.Is(err, redfish.ErrUnsupported) || (err == nil && (!redfish.DevicePathsReported(options) || redfish.HTTPBootOption(options, macs)))
				incomplete, err := connection.BMC.BootCertificatesIncompleteFrom(ctx, settings)
				watch.taken, watch.certsUnread = err == nil && !incomplete, err != nil
				if watch.option && watch.taken {
					return nil
				}
			}
		}
		if !k.now().Before(end) {
			return notReadyToArm(wait, watch, err)
		}
		if err := sleep(ctx, min(k.powerPoll(), max(end.Sub(k.now()), k.poll()))); err != nil {
			return err
		}
	}
}

func notReadyToArm(wait time.Duration, watch armWatch, err error) error {
	after := "the server ran for " + wait.String() + " after its power on with no boot override"
	switch {
	case !watch.read:
		return &site.Cause{Message: after + ", and the BMC could not be read to show its HTTP boot settings; nothing was armed", Err: err}
	case !watch.on:
		return &site.Cause{Message: after + ", and the BMC does not read it on; nothing was armed"}
	case !watch.uri:
		return refuse(ReasonUnsupportedTarget, after+", and the BMC still does not report HttpBootUri, so the HTTP boot cannot be armed; nothing was armed")
	case !watch.option:
		return refuse(ReasonUnsupportedTarget, after+", and the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so it cannot boot the loader over HTTPS. Turn UEFI HTTP boot over IPv4 on in the BIOS setup; nothing was armed")
	case watch.certsUnread:
		return &site.Cause{Message: after + ", and the BMC's boot certificates could not be read; nothing was armed"}
	}
	return refuse(ReasonUnsupportedTarget, after+", and the BMC still reports its boot certificates out of sync with the firmware (CertificateDataIncomplete), so firmware may not trust the boot root; nothing was armed")
}

// armPowered is journaled right after the worker saw the server on that it
// powered on to arm it on: the BMC's LastResetTime then, and the digest of
// the boot override it had. A later reset by someone else moves the time.
type armPowered struct {
	ResetAt  time.Time `json:"resetAt,omitzero"`
	Override string    `json:"override"`
}

// armPowerSeen journals armPowered. A time that cannot be read is journaled
// as none, and returnArmPower then leaves the server on.
func (k HTTPSInstall) armPowerSeen(ctx context.Context, work *site.Work, record installRecord) error {
	seen := armPowered{Override: overrideDigest(record.Enabled, record.Target)}
	if power, err := conn(work).Observe(ctx); err == nil && power.State == "On" {
		seen.ResetAt = power.LastResetTime
	}
	return work.Step(ctx, site.Step{Name: k.as().arm + armPowerOnSuffix + armPowerSeenSuffix, Payload: seen, Send: func(context.Context) error { return nil }})
}

// returnArmPower ends a run that failed after the worker powered the server
// on to arm it on: it powers the server off again when the journal and the
// BMC's LastResetTime show that nothing changed its power since. Otherwise
// it leaves the server as it is and says so. A server whose power it cannot
// show makes the outcome unknown, whatever cause was. It acts once in a run,
// so a later call adds nothing.
func (k HTTPSInstall) returnArmPower(ctx context.Context, work *site.Work, unsent *unsentWrites, cause error) error {
	if unsent.armPowerOn || unsent.armPowerReturned || (ctx.Err() != nil && !site.DeadlinePassed(ctx)) {
		return cause
	}
	entry, begun, err := journalEntry(work, k.as().arm+armPowerOnSuffix)
	if err != nil || !begun {
		return cause
	}
	unsent.armPowerReturned = true
	noun := k.as().noun
	note, unknown := k.armPowerOff(ctx, work, entry.State == site.StepDone)
	ended := appendCauseOf(noun, ctx, cause, note)
	var refusal *custody.Refusal
	if unknown && errors.As(ended, &refusal) {
		// A refusal says that the server's power is known. The cause is left
		// out, since an error that wraps a refusal counts as one.
		return &site.Cause{Message: refusal.Message + ", so the " + noun + "'s outcome is unknown"}
	}
	return ended
}

// armPowerOff is the power off of returnArmPower. It says what was done, and
// whether the server's power is unknown after it. shown says that the power
// on was observed. A worker that lost its fence sends nothing.
func (k HTTPSInstall) armPowerOff(ctx context.Context, work *site.Work, shown bool) (note string, unknown bool) {
	poweredOn := "the worker powered the server on to read its HTTP boot settings, and "
	if !shown {
		poweredOn = "the worker may have powered the server on to read its HTTP boot settings, and "
	}
	name := k.as().arm + armPowerOnSuffix
	if superseded(work) {
		return "a newer operation holds the Device, so this worker sent the server nothing more: it may still be on", false
	}
	undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), powerOffObserve+7*site.BMCRequestTimeout)
	defer cancel()
	var seen armPowered
	if entry, found, err := journalEntry(work, name+armPowerSeenSuffix); err != nil || !found || json.Unmarshal(entry.Payload, &seen) != nil {
		seen = armPowered{}
	}
	undone, _, _ := journalEntry(work, name+armPowerUndoSuffix)
	power, err := conn(work).Observe(undo)
	switch {
	case err != nil:
		return poweredOn + "its power could not be read again, so nothing more was sent and it may still be on", true
	case power.State == "Off" && undone.State == site.StepDone:
		return poweredOn + "powered it off again", false
	case power.State == "Off":
		return poweredOn + "the server now reads off, with no power off by this worker shown", false
	case seen.ResetAt.IsZero() || power.LastResetTime.IsZero():
		return poweredOn + "nothing shows whether someone else reset it since, so it was left on", false
	case !power.LastResetTime.Equal(seen.ResetAt):
		return poweredOn + "something else reset the server since, so it was left as it is", false
	case !contains(connResetTypes(work), "ForceOff"):
		return poweredOn + "the BMC offers no ForceOff, so it was left on", false
	}
	err = work.Step(undo, k.forceOffStep(work, name+armPowerUndoSuffix, firmwarePlan{Override: seen.Override}))
	switch {
	case errors.Is(err, errForeignOverride) && k.mayStayArmed(work):
		return "the server reads on with a boot override that may be this run's own, since the one it sent could not be shown cleared, and was left on", false
	case errors.Is(err, errForeignOverride):
		return "the server reads on with another boot override than before the worker powered it on, as when a person boots it into firmware setup, and was left on", false
	case err != nil:
		return poweredOn + "it could not be shown powered off again; it may still be on", true
	}
	return poweredOn + "powered it off again", false
}

// mayStayArmed reports whether this run may have armed the server and did not
// show its boot settings restored.
func (k HTTPSInstall) mayStayArmed(work *site.Work) bool {
	_, armed, err := journalEntry(work, k.as().arm)
	return (err != nil || armed) && !work.Journaled(k.as().restore)
}

// armPowerLeft is the note of a recovery that leaves on a server an earlier
// run of the operation powered on to arm it on.
func (k HTTPSInstall) armPowerLeft(work *site.Work) string {
	name := k.as().arm + armPowerOnSuffix
	if _, begun, err := journalEntry(work, name); err != nil || !begun || work.Journaled(name+armPowerUndoSuffix) {
		return ""
	}
	return "an earlier run of this " + k.as().noun + " may have powered the server on to read its HTTP boot settings, and this one left its power as it is"
}

// onOnlyToArm reports whether the last power command this run sent the server
// is the power on that arms it on, so the run's undo leaves the server's
// power to returnArmPower. Once the restart into the armed boot was sent or
// may have been, it does not hold.
func (k HTTPSInstall) onOnlyToArm(work *site.Work, cause error) bool {
	flow := k.as()
	_, powered, err := journalEntry(work, flow.arm+armPowerOnSuffix)
	if err != nil || !powered {
		return false
	}
	_, restarted, err := journalEntry(work, flow.powerOn)
	return err == nil && (!restarted || errors.Is(cause, errNotRestarted))
}

// sentNothing is clause for a run that sent the server nothing, and empty for
// one that powered it on to arm it on.
func (k HTTPSInstall) sentNothing(work *site.Work, clause string) string {
	if _, powered, err := journalEntry(work, k.as().arm+armPowerOnSuffix); err != nil || powered {
		return ""
	}
	return clause
}

// bootArmed boots the server into the armed one-time HTTP boot: a power on
// for a record that arms off, a restart for one that arms on. Both are
// journaled as the flow's power on.
func (k HTTPSInstall) bootArmed(ctx context.Context, work *site.Work, plan installPlan, record installRecord, window installWindow) error {
	if record.ArmOn {
		return k.restart(ctx, work, plan, window)
	}
	return k.powerOn(ctx, work, k.as().powerOn, plan, window, redfish.BootSettings{}, httpsboot.InstallerStatus{})
}

// restartPayload is journaled before the restart into the armed boot: when
// it was sent and the reset type.
type restartPayload struct {
	SentAt    time.Time `json:"sentAt"`
	ResetType string    `json:"resetType"`
}

var errNotRestarted = errors.New("the server does not read on with this operation's boot override armed")

// restart confirms the window and sends one restart, ForceRestart or
// GracefulRestart, after a read that shows the server on with this run's
// one-time HTTP boot armed. The BMC's answer is the step's outcome: what the
// server boots is shown by the window. A restart whose answer is lost is
// observed, never sent again: a consumed override or a delivery from the
// window shows the boot began. A server that stays on proves nothing.
func (k HTTPSInstall) restart(ctx context.Context, work *site.Work, plan installPlan, window installWindow) error {
	connection, flow := conn(work), k.as()
	digest := httpsboot.SecretSHA256(window.BootSecret)
	payload := restartPayload{SentAt: k.now().UTC(), ResetType: restartType(connection.System.ResetTypes)}
	if entry, intended, err := journalEntry(work, flow.powerOn); err != nil {
		return err
	} else if intended {
		var recorded restartPayload
		if json.Unmarshal(entry.Payload, &recorded) == nil && !recorded.SentAt.IsZero() {
			payload = recorded
		}
	} else if err := k.confirmWindow(ctx, work, plan, window, flow.powerOn); err != nil {
		return err
	} else if payload.ResetType == "" {
		return &site.Cause{Message: "the BMC no longer offers ForceRestart or GracefulRestart, so the server armed on was not restarted"}
	}
	var answer error
	unsent := false
	err := work.Step(ctx, site.Step{Name: flow.powerOn, Payload: payload,
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			switch {
			case err != nil:
				unsent = true
				return fmt.Errorf("%w: %w", redfish.ErrNotSent, err)
			case settings.PowerState != "On" || settings.OverrideEnabled != "Once" || !ownedByInstall(settings, k.BootURL, digest):
				unsent = true
				return errNotRestarted
			case superseded(work):
				unsent = true
				return &site.Cause{Message: "it was not sent: a newer operation holds the Device"}
			}
			answer = connection.Reset(ctx, payload.ResetType)
			return answer
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			// Only a consumed override counts: one that reads anything
			// else may have been changed by someone, and proves nothing.
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err == nil && settings.OverrideEnabled == "Disabled" && settings.OverrideTarget == "UefiHttp" {
				return true, nil
			}
			if status, found, readErr := k.endpoint().Window(ctx, plan.key); readErr == nil && found && window.holds(status) && bootFetched(status) {
				return true, nil
			}
			return false, err
		}})
	var status redfish.Status
	switch {
	case err == nil:
		return nil
	case unsent && errors.Is(err, errNotRestarted):
		return &site.Cause{Message: "the server did not read on with this " + flow.noun + "'s boot override armed just before the restart; the restart was not sent", Err: errNotRestarted}
	case unsent:
		return &site.Cause{Message: "the restart into the armed HTTP boot was not sent", Err: errors.Join(errNotRestarted, err)}
	case answer != nil && (errors.Is(answer, redfish.ErrUnsupported) || (errors.As(answer, &status) && status.Code >= 400 && status.Code < 500)):
		return &site.Cause{Message: "the BMC refused the " + payload.ResetType + " into the armed HTTP boot; the server was not restarted", Err: errors.Join(errNotRestarted, err)}
	}
	return unproven("the "+payload.ResetType+" into the armed HTTP boot was sent and was not shown taken", err)
}

// armedPartly is the failure of an arm the BMC accepted and a read right
// after it does not show. The read is journaled, so the undo may clear that
// override as this run's own. The arm's outcome stays unknown: the BMC may
// apply the rest later.
func (k HTTPSInstall) armedPartly(ctx context.Context, work *site.Work, record installRecord, after redfish.BootSettings, cause error) error {
	_ = work.Step(ctx, site.Step{Name: k.as().arm + armReadBack, Payload: settingsDigest(after), Idempotent: true, Send: func(context.Context) error { return nil }})
	message := "the HTTP boot arm was sent and its outcome is unknown: the BMC accepted it, and a read right after it shows BootSourceOverrideEnabled " + quoted(after.OverrideEnabled) +
		", BootSourceOverrideTarget " + quoted(after.OverrideTarget) + " and HttpBootUri " + uriWords(after.URIState)
	if !record.ArmOn && after.PowerState != "On" && (after.URIState == redfish.URIAbsent || after.OverrideTarget != "UefiHttp") {
		message += ". A BMC that reports HttpBootUri only while the server is on can take only part of an arm sent while it is off: " +
			"Fleet arms such a BMC with the server on when it finds the server on, or finds HttpBootUri missing with the server off"
	}
	return unproven(message, cause)
}

// partlyArmed reports boot settings that are still the read back of an arm
// the BMC took only in part, with no URI of anyone else's.
func (k HTTPSInstall) partlyArmed(work *site.Work, b redfish.BootSettings, secretSHA256 string) bool {
	entry, recorded, err := journalEntry(work, k.as().arm+armReadBack)
	var digest string
	if err != nil || !recorded || json.Unmarshal(entry.Payload, &digest) != nil || digest != settingsDigest(b) {
		return false
	}
	if b.URIState != redfish.URIValue {
		return true
	}
	secret, windowURL := bootURISecret(b.URI, k.BootURL)
	return windowURL && httpsboot.SecretMatches(secret, secretSHA256)
}

func quoted(value string) string {
	if text := safeText(value); text != "" {
		return `"` + text + `"`
	}
	if value == "" {
		return "empty"
	}
	return "a value Fleet does not repeat"
}

func uriWords(state redfish.URIState) string {
	switch state {
	case redfish.URIAbsent:
		return "missing"
	case redfish.URINull:
		return "null"
	case redfish.URIEmpty:
		return "empty"
	}
	return "set to a URI"
}

// noteHiddenURI journals that the restore read the override disabled from a
// BMC that hid HttpBootUri, so the URI could not be shown cleared.
func (k HTTPSInstall) noteHiddenURI(ctx context.Context, work *site.Work) error {
	return work.Step(ctx, site.Step{Name: k.as().restore + uriHidden, Idempotent: true, Send: func(context.Context) error { return nil }})
}

// hiddenURINote is what a run tells staff when its restore could not show
// the HTTP boot URI cleared because the BMC hid it, and nothing cleared it
// once the server was on. It is "" otherwise.
func (k HTTPSInstall) hiddenURINote(work *site.Work) string {
	flow := k.as()
	if !work.Journaled(flow.restore+uriHidden) || work.Journaled(flow.restore+uriClearedOn) {
		return ""
	}
	return "the BMC leaves HttpBootUri out of the System while the server is off, so after the " + flow.noun +
		" Fleet showed the boot override disabled but could not show its HTTP boot URI cleared. That URI names this " + flow.noun +
		"'s window, which no longer serves a boot, and the next HTTPS boot Fleet runs on the server clears it once the server is on"
}

// clearedNote is how an undo words a restore that took.
func (k HTTPSInstall) clearedNote(work *site.Work) string {
	if work.Journaled(k.as().restore + uriHidden) {
		return "the boot override reads disabled, and the BMC hides HttpBootUri while the server is off, so its HTTP boot URI could not be shown cleared"
	}
	return "the boot override was cleared"
}

// clearHiddenURI clears, once the installed OS has reported and the server
// is on, the HTTP boot URI a restore could not show cleared because the BMC
// hid it. It clears only this install's own URI, with the restore's guarded
// PATCH. Its outcome is told by hiddenURINote; it never fails the install.
func (k HTTPSInstall) clearHiddenURI(ctx context.Context, work *site.Work, plan installPlan) {
	flow, connection := k.as(), conn(work)
	if !work.Journaled(flow.restore+uriHidden) || work.Journaled(flow.restore+uriClearedOn) {
		return
	}
	bounded, cancel := context.WithDeadline(ctx, minTime(k.now().Add(k.armReadyWait()), work.Deadline))
	defer cancel()
	for {
		settings, err := connection.BMC.BootSettings(bounded, connection.System)
		if err == nil && settings.PowerState == "On" && settings.URIState != redfish.URIAbsent {
			break
		}
		if sleep(bounded, k.powerPoll()) != nil {
			return
		}
	}
	secret := k.armedSecretSHA256(bounded, work, plan)
	_ = work.Step(bounded, site.Step{Name: flow.restore + uriClearedOn, Idempotent: true,
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			switch {
			case err != nil:
				return err
			case settings.OverrideEnabled == "Disabled" && settings.CarriesNoURI():
				return nil
			case secret == "" || !ownedByInstall(settings, k.BootURL, secret):
				return redfish.ErrBootChanged
			}
			return connection.BMC.ClearHTTPBoot(ctx, connection.System, redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model), func(b redfish.BootSettings) bool {
				return ownedByInstall(b, k.BootURL, secret)
			})
		}})
}
