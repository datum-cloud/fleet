package redfishwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// firmwareSteps are the journaled steps that make a server's firmware able
// to boot over HTTPS from its boot NIC. Each is one write.
type firmwareSteps struct {
	// plan is journaled before the first of them and sends nothing.
	plan string
	// enable writes the IPv4 HTTP boot setting to the BIOS settings
	// object. setupArm arms a one-time BiosSetup boot, setupOn powers the
	// server on into it so firmware applies the setting in its power-on
	// self test, setupOff powers it off again and setupClear clears a
	// BiosSetup override the BMC still holds.
	enable, setupArm, setupOn, setupOff, setupClear string
	// recoverOff and recoverClear end a preparation an earlier operation or
	// site process left: they power the server off from firmware setup and
	// clear the one-time BiosSetup boot it left.
	recoverOff, recoverClear string
}

func firmwareStepsOf(prefix string) firmwareSteps {
	return firmwareSteps{plan: prefix + "-firmware-plan", enable: prefix + "-http-boot-enable", setupArm: prefix + "-setup-arm",
		setupOn: prefix + "-setup-power-on", setupOff: prefix + "-setup-power-off", setupClear: prefix + "-setup-clear",
		recoverOff: prefix + "-setup-recover-off", recoverClear: prefix + "-setup-recover-clear"}
}

// firmwareApply bounds how long the worker waits, after it powered the
// server on into firmware setup, for the setting to apply and the HTTP boot
// option to appear. One MSI CX171-S4056 took 3 to 5 minutes per power-on
// self test.
const firmwareApply = 10 * time.Minute

func (k HTTPSInstall) firmwareApply() time.Duration {
	if k.FirmwareApply > 0 {
		return k.FirmwareApply
	}
	return firmwareApply
}

// firmwarePlan is journaled before the worker changes the server's
// firmware: what it found and what it will write. It holds no secret.
type firmwarePlan struct {
	// Attribute, DisplayName, From and To are the IPv4 HTTP boot setting the
	// BMC's registry describes, its value and the value that means enabled.
	// Write is set when From is not To. Attribute is empty when the firmware
	// lists the HTTP boot option and only needs a power-on self test.
	Attribute   string          `json:"a,omitempty"`
	DisplayName string          `json:"d,omitempty"`
	From        json.RawMessage `json:"f,omitempty"`
	To          json.RawMessage `json:"t,omitempty"`
	Write       bool            `json:"w,omitempty"`
	// Pending is set when the BMC already holds the enabled value as the
	// only pending BIOS change, as a write an earlier run sent and no power-on
	// self test applied leaves it. It is not written again.
	Pending bool `json:"p,omitempty"`
	// Option is set when firmware already listed an HTTP boot option for
	// the boot NIC, Incomplete when the BMC reported a boot certificate
	// firmware had not taken, and Enroll when the boot root is enrolled
	// first, so the same power-on self test takes it.
	Option     bool `json:"o,omitempty"`
	Incomplete bool `json:"i,omitempty"`
	Enroll     bool `json:"r,omitempty"`
	// Setup is set when the BMC offers a one-time BiosSetup boot, and Force
	// when it offers ForceOff, the only power off firmware setup answers.
	Setup bool `json:"s,omitempty"`
	Force bool `json:"x,omitempty"`
	// Baseline is the digest of the boot settings read before the plan,
	// which the BiosSetup arm requires unchanged, and Style how the BMC
	// clears HttpBootUri.
	Baseline string             `json:"b"`
	Style    redfish.ClearStyle `json:"c"`
	MACs     []string           `json:"m"`
}

// cycle reports whether the plan needs a power-on self test whatever the
// enrollment shows.
func (p firmwarePlan) cycle() bool { return !p.Option || p.Incomplete }

// setting names the setting for a message, as far as the registry's words
// are safe to repeat.
func (p firmwarePlan) setting() string {
	name := "the firmware's IPv4 HTTP boot setting"
	if display := safeText(p.DisplayName); display != "" {
		name += ` "` + display + `"`
	}
	if attribute := safeText(p.Attribute); attribute != "" {
		name += " (" + attribute + ")"
	}
	return name
}

// safeText keeps a registry string only when it is short and plain, since a
// status message never repeats arbitrary text a BMC served.
func safeText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(" ._-/()+", r)) {
			return ""
		}
	}
	return s
}

func valueText(v json.RawMessage) string {
	var s string
	if json.Unmarshal(v, &s) == nil {
		return safeText(s)
	}
	return safeText(string(v))
}

// bootDigest is the digest of the boot settings a BiosSetup arm requires
// unchanged.
func bootDigest(enabled, target, mode string, uri redfish.URIState, next string, order []string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{enabled, target, mode, string(uri), next}, order...), "\x00")))
	return hex.EncodeToString(sum[:])
}

func (r installRecord) digest() string {
	return bootDigest(r.Enabled, r.Target, r.Mode, r.URIState, r.BootNext, r.BootOrder)
}

func settingsDigest(b redfish.BootSettings) string {
	return bootDigest(b.OverrideEnabled, b.OverrideTarget, b.OverrideMode, b.URIState, b.BootNext, b.BootOrder)
}

// prepareRecord reads the server for the run's record, as prepare does,
// and first makes its firmware able to boot over HTTPS from the boot NIC
// when it cannot. Every refusal comes before the first write. least is the
// time the run needs once its window opens; a deadline that cannot hold
// the firmware preparation and that is refused before anything is sent.
// A worker that finds the preparation journaled resumes it.
func (k HTTPSInstall) prepareRecord(ctx context.Context, work *site.Work, plan installPlan, least time.Duration, unsent *unsentWrites) (installRecord, error) {
	flow := k.as()
	entry, planned, err := journalEntry(work, flow.firmware.plan)
	if err != nil {
		return installRecord{}, err
	}
	var firmware firmwarePlan
	if planned {
		if json.Unmarshal(entry.Payload, &firmware) != nil || firmware.Baseline == "" || len(firmware.MACs) == 0 {
			return installRecord{}, &site.Cause{Message: "the " + flow.noun + "'s firmware preparation record is unreadable; nothing more was sent"}
		}
	} else {
		if err := k.recoverSetup(ctx, work, least); err != nil {
			return installRecord{}, err
		}
		record, err := k.prepare(ctx, work, plan)
		if err != nil {
			return record, err
		}
		var needed bool
		if firmware, needed, err = k.planFirmware(ctx, work, plan, record, least); err != nil || !needed {
			return record, err
		}
		if err := work.Step(ctx, site.Step{Name: flow.firmware.plan, Payload: firmware, Send: func(context.Context) error { return nil },
			Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }}); err != nil {
			return record, err
		}
	}
	if err := k.firmware(ctx, work, firmware, unsent); err != nil {
		return installRecord{}, err
	}
	return k.prepare(ctx, work, plan)
}

// planFirmware decides, with GETs only, whether the server's firmware must
// be prepared before it can boot the loader over HTTPS. It must when its
// BootOptions list no UEFI HTTP boot over IPv4 for the boot NIC, the
// standard sign that HTTP boot is off, or when the BMC reports a boot
// certificate firmware has not taken. A BMC that lists no BootOptions, or
// none with a device path, shows nothing either way, and the run goes on as
// before. When the root is absent and the BootOptions can be read, the
// root is enrolled in the preparation, so a BMC that reports it incomplete
// is cycled before the window opens.
func (k HTTPSInstall) planFirmware(ctx context.Context, work *site.Work, plan installPlan, record installRecord, least time.Duration) (firmwarePlan, bool, error) {
	connection := conn(work)
	macs := record.MACs
	if plan.bootMAC != "" {
		macs = []string{plan.bootMAC}
	}
	if len(macs) == 0 {
		return firmwarePlan{}, false, nil
	}
	options, err := connection.BMC.BootOptions(ctx, connection.System)
	switch {
	case errors.Is(err, redfish.ErrUnsupported):
		return firmwarePlan{}, false, nil
	case err != nil:
		return firmwarePlan{}, false, &site.Cause{Message: "the server's boot options could not be read; nothing was sent", Err: err}
	case !redfish.DevicePathsReported(options):
		return firmwarePlan{}, false, nil
	}
	incomplete, err := connection.BMC.BootCertificatesIncomplete(ctx, connection.System)
	if err != nil {
		return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, "the firmware boot certificates could not be read")
	}
	firmware := firmwarePlan{Option: redfish.HTTPBootOption(options, macs), Incomplete: incomplete, Enroll: record.enroll,
		Baseline: record.digest(), Style: record.Style, MACs: macs}
	if !firmware.cycle() && !firmware.Enroll {
		return firmwarePlan{}, false, nil
	}
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	if err != nil {
		return firmwarePlan{}, false, &site.Cause{Message: "the boot settings could not be read; nothing was sent", Err: err}
	}
	firmware.Setup = len(settings.AllowedTargets) == 0 || slices.Contains(settings.AllowedTargets, "BiosSetup")
	firmware.Force = contains(connection.System.ResetTypes, "ForceOff")
	if firmware.cycle() && !firmware.Setup {
		return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; the BMC offers no one-time BiosSetup boot, so firmware cannot run the power-on self test that applies it without booting the installed OS. Nothing was sent")
	}
	if firmware.cycle() && !firmware.Force {
		return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; the BMC offers no ForceOff, the only power off firmware setup answers, so the server could not be powered off after the power-on self test. Nothing was sent")
	}
	otherPending := refuse(ReasonUnsupportedTarget, "another change to the BIOS settings is pending, and the power-on self test that prepares the firmware would apply it; nothing was sent")
	bios, err := connection.BMC.Bios(ctx, connection.System)
	switch {
	case errors.Is(err, redfish.ErrUnsupported) && !firmware.Option:
		return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; the BMC exposes no BIOS settings object to turn it on with. Nothing was sent")
	case errors.Is(err, redfish.ErrUnsupported):
	case err != nil:
		return firmwarePlan{}, false, &site.Cause{Message: "the BIOS settings could not be read; nothing was sent", Err: err}
	case len(bios.PendingChanges()) > 0 && firmware.Option:
		return firmwarePlan{}, false, otherPending
	}
	if !firmware.Option {
		registry, err := connection.BMC.BiosRegistry(ctx, bios.Registry)
		if err != nil {
			return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; the BMC does not serve the BIOS attribute registry that would name the setting. Nothing was sent")
		}
		setting, err := redfish.FindHTTPBootSetting(registry, bios.Attributes)
		firmware.Attribute, firmware.DisplayName = setting.Attribute, setting.DisplayName
		if err != nil {
			return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; "+settingRefusal(firmware, err)+". Nothing was sent")
		}
		firmware.To = setting.Enabled
		pending := bios.PendingChanges()
		own := len(pending) == 1 && pending[0] == setting.Attribute && redfish.SameValue(bios.Pending[setting.Attribute], setting.Enabled)
		switch {
		case len(pending) > 0 && !own:
			return firmwarePlan{}, false, otherPending
		case own:
			firmware.From, firmware.Pending = setting.Current, true
		case !setting.On():
			firmware.From, firmware.Write = setting.Current, true
		}
		if len(firmware.Attribute) > 64 || len(firmware.From) > 128 || len(firmware.To) > 128 {
			return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, "the BIOS attribute registry names the IPv4 HTTP boot setting with values too long to journal; nothing was sent")
		}
		firmware.DisplayName = safeText(firmware.DisplayName)
	}
	if work.Deadline.Before(k.now().Add(k.firmwareWait(connection.System.ResetTypes, record) + least)) {
		return firmwarePlan{}, false, &custody.Refusal{Reason: site.ReasonDeadline, Message: "the operation's deadline leaves too little time to prepare the server's firmware for HTTP boot and then boot it; nothing was sent"}
	}
	return firmware, true, nil
}

// need says why the firmware must be prepared.
func (p firmwarePlan) need() string {
	if p.Option {
		return "the BMC reports a boot certificate the firmware has not taken yet (CertificateDataIncomplete), which it takes at its next power-on self test"
	}
	return "the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings"
}

func settingRefusal(p firmwarePlan, err error) string {
	switch {
	case errors.Is(err, redfish.ErrNoHTTPBootSetting):
		return "the BMC's BIOS attribute registry describes no IPv4 HTTP boot setting. Turn UEFI HTTP boot over IPv4 on in the BIOS setup by hand"
	case errors.Is(err, redfish.ErrHTTPBootSettingAmbiguous):
		return "the BMC's BIOS attribute registry describes several settings that could be IPv4 HTTP boot support, and Fleet writes none it cannot single out. Turn UEFI HTTP boot over IPv4 on in the BIOS setup by hand"
	case errors.Is(err, redfish.ErrHTTPBootSettingLocked):
		return p.setting() + " is read-only, hidden or greyed out, by itself or because of another setting such as the network stack. Turn it on in the BIOS setup by hand"
	case errors.Is(err, redfish.ErrHTTPBootSettingValues):
		return p.setting() + " has no pair of values that plainly mean enabled and disabled. Turn it on in the BIOS setup by hand"
	}
	return p.setting() + " is not among the current BIOS attributes. Turn it on in the BIOS setup by hand"
}

// firmwareWait bounds the firmware preparation as prepareWait bounds the
// other prepare steps: every wait it allows, the poll and the read a wait
// can run past its end by, and each BMC call at the client's request
// timeout.
func (k HTTPSInstall) firmwareWait(resetTypes []string, record installRecord) time.Duration {
	const request = site.BMCRequestTimeout
	overshoot := k.poll() + request
	wait := k.prepareWait(resetTypes, record)
	// The write, the arm and the clear each read, send and read back.
	wait += 3 * 3 * request
	// The power on and its read back.
	wait += request + powerOnObserve + overshoot
	// The wait for the setting to apply: each read takes the Bios, the
	// BootOptions and the certificates.
	wait += k.firmwareApply() + 3*overshoot
	wait += request + powerOffObserve + overshoot
	// The read after the clear and the record read again.
	return wait + 2*request
}

// firmware runs the journaled preparation: it enrolls the boot root when
// the plan says to, writes the setting, powers the server off, arms a
// one-time BiosSetup boot, powers the server on into firmware setup, waits
// for the setting to apply and the HTTP boot option to appear and the boot
// certificates to be taken, then powers the server off and clears an
// override the BMC still holds. The setting stays on afterwards, as an
// enrolled root stays enrolled: it is a capability every HTTPS boot needs,
// and turning it off would take another power-on self test. A failure
// powers off a server it powered on and clears its own BiosSetup override.
func (k HTTPSInstall) firmware(ctx context.Context, work *site.Work, firmware firmwarePlan, unsent *unsentWrites) (err error) {
	flow, connection := k.as(), conn(work)
	steps := flow.firmware
	defer func() {
		if err != nil && (ctx.Err() == nil || site.DeadlinePassed(ctx)) {
			err = k.firmwareUndo(ctx, work, err)
		}
	}()
	if firmware.Enroll {
		if err := k.enrollRoot(ctx, work, &unsent.root); err != nil {
			return err
		}
	}
	cycle := firmware.cycle()
	if _, begun, err := journalEntry(work, steps.setupArm); err != nil {
		return err
	} else if begun {
		cycle = true
	}
	if !cycle && firmware.Enroll {
		incomplete, err := connection.BMC.BootCertificatesIncomplete(ctx, connection.System)
		if err != nil {
			return &site.Cause{Message: "the firmware boot certificates could not be read after the boot root was enrolled", Err: err}
		}
		if cycle = incomplete; cycle && (!firmware.Setup || !firmware.Force) {
			return refuse(ReasonUnsupportedTarget, "the firmware takes the boot root at its next power-on self test, and the BMC offers no one-time BiosSetup boot and ForceOff to run one without booting the installed OS")
		}
	}
	if !cycle {
		return nil
	}
	if firmware.Write {
		if err := k.enableHTTPBoot(ctx, work, firmware, &unsent.setting); err != nil {
			return err
		}
	}
	// A server found on is powered off for the arm. Once the arm is
	// journaled, a server that reads on is the preparation's own power on.
	if _, armed, err := journalEntry(work, steps.setupArm); err != nil {
		return err
	} else if !armed {
		if err := k.powerOff(ctx, work); err != nil {
			return err
		}
	}
	if err := k.armSetup(ctx, work, firmware); err != nil {
		return err
	}
	sentAt := k.now().UTC()
	if err := work.Step(ctx, site.Step{Name: steps.setupOn, Payload: powerOnPayload{SentAt: sentAt},
		Send: func(ctx context.Context) error {
			if err := connection.Reset(ctx, "On"); err != nil {
				return err
			}
			for end := k.now().Add(powerOnObserve); ; {
				power, err := connection.Observe(ctx)
				switch {
				case errors.Is(err, redfish.ErrIdentity):
					return err
				case err == nil && (power.State == "On" || power.OverrideEnabled != "Once"):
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
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			power, err := connection.Observe(ctx)
			return err == nil && (power.State == "On" || power.OverrideEnabled != "Once"), err
		}}); err != nil {
		return unproven("the power on into firmware setup was sent and was not observed", err)
	}
	if err := k.awaitFirmware(ctx, work, firmware); err != nil {
		return err
	}
	if err := work.Step(ctx, k.setupOffStep(work, steps.setupOff)); err != nil {
		return &site.Cause{Message: "the firmware applied the setting, and the server could not be shown powered off after it", Err: err}
	}
	if err := work.Step(ctx, k.setupClearStep(work, steps.setupClear, firmware.Style)); err != nil {
		return &site.Cause{Message: "the one-time BiosSetup boot could not be shown cleared", Err: err}
	}
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	switch {
	case err != nil:
		return &site.Cause{Message: "the boot settings could not be read after the firmware was prepared", Err: err}
	case settings.PowerState != "Off" || !redfish.Cleared(settings):
		return &site.Cause{Message: "the server did not read off with its boot override clear after the firmware was prepared"}
	}
	return nil
}

// enableHTTPBoot writes the setting's enabled value to the BIOS settings
// object with one PATCH guarded by the settings object's ETag, only while
// the setting still reads as planned and nothing else is pending.
func (k HTTPSInstall) enableHTTPBoot(ctx context.Context, work *site.Work, firmware firmwarePlan, unsent *bool) error {
	connection, steps := conn(work), k.as().firmware
	written := func(b redfish.Bios) bool {
		return redfish.SameValue(b.Pending[firmware.Attribute], firmware.To) || redfish.SameValue(b.Attributes[firmware.Attribute], firmware.To)
	}
	// Only the answer to this worker's own PATCH shows the BMC took nothing.
	var answer error
	err := work.Step(ctx, site.Step{Name: steps.enable,
		Send: func(ctx context.Context) error {
			answer = connection.BMC.SetBiosAttribute(ctx, connection.System, firmware.Attribute, firmware.To, func(b redfish.Bios) bool {
				return redfish.SameValue(b.Attributes[firmware.Attribute], firmware.From) && len(b.PendingChanges()) == 0
			})
			return answer
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			bios, err := connection.BMC.Bios(ctx, connection.System)
			return err == nil && written(bios), err
		}})
	var status redfish.Status
	if answer != nil && (errors.Is(answer, redfish.ErrNotSent) || errors.Is(answer, redfish.ErrPrecondition) || (errors.As(answer, &status) && status.Code >= 400 && status.Code < 500)) {
		*unsent = true
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, redfish.ErrNotSent) && errors.Is(err, redfish.ErrBiosChanged):
		return refuse(ReasonUnsupportedTarget, "the BIOS settings changed after they were read, or another change to them is pending; "+firmware.setting()+" was not written")
	case errors.Is(err, redfish.ErrNotSent) && errors.Is(err, redfish.ErrUnguarded):
		return refuse(ReasonUnsupportedTarget, "the BMC reports no ETag for its BIOS settings, so the write of "+firmware.setting()+" could not be made conditional; it was not sent")
	case errors.Is(err, redfish.ErrNotSent):
		return &site.Cause{Message: "the write of " + firmware.setting() + " was not sent, because the BMC could not be read first", Err: err}
	case errors.Is(err, redfish.ErrPrecondition):
		return refuse(ReasonUnsupportedTarget, "the BIOS settings changed between the guarded read and the write of "+firmware.setting()+"; the BMC applied nothing")
	case errors.As(err, &status) && status.Code >= 400 && status.Code < 500:
		return refuse(ReasonUnsupportedTarget, "the BMC rejected the write of "+firmware.setting()+"; nothing was applied. Turn it on in the BIOS setup by hand")
	}
	return &site.Cause{Message: "the write of " + firmware.setting() + " was sent and its outcome is unknown", Err: err}
}

// armSetup arms a one-time BiosSetup boot with one PATCH guarded by the
// ETag of a read that shows the server off with the boot settings the plan
// read, so the power on runs the power-on self test and stops in firmware
// setup instead of booting the installed OS.
func (k HTTPSInstall) armSetup(ctx context.Context, work *site.Work, firmware firmwarePlan) error {
	connection, steps := conn(work), k.as().firmware
	guard := func(b redfish.BootSettings) bool {
		return b.PowerState == "Off" && settingsDigest(b) == firmware.Baseline
	}
	err := work.Step(ctx, site.Step{Name: steps.setupArm,
		Send: func(ctx context.Context) error {
			return connection.BMC.SetBootOverrideOnce(ctx, connection.System, "BiosSetup", guard)
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && settings.OverrideTarget == "BiosSetup", err
		}})
	if err == nil {
		return nil
	}
	if _, sent, _ := journalEntry(work, steps.setupOn); sent {
		return unproven("the one-time BiosSetup boot could not be shown applied", err)
	}
	var status redfish.Status
	switch {
	case errors.Is(err, redfish.ErrBootChanged):
		return refuse(ReasonUnsupportedTarget, "the boot settings changed or the server powered on after they were read; the one-time BiosSetup boot was not armed")
	case errors.Is(err, redfish.ErrUnguarded):
		return refuse(ReasonUnsupportedTarget, "the BMC reports no ETag, so the one-time BiosSetup boot could not be made conditional; it was not sent")
	case errors.Is(err, redfish.ErrPrecondition):
		return refuse(ReasonUnsupportedTarget, "the boot settings changed between the guarded read and the one-time BiosSetup boot; the BMC applied nothing")
	case errors.As(err, &status) && status.Code >= 400 && status.Code < 500:
		if settings, readErr := connection.BMC.BootSettings(ctx, connection.System); readErr == nil && guard(settings) {
			return refuse(ReasonUnsupportedTarget, "the BMC rejected the one-time BiosSetup boot; nothing was applied")
		}
	}
	return unproven("the one-time BiosSetup boot was sent and its outcome is unknown", err)
}

// awaitFirmware waits, up to firmwareApply after the power on, until the
// setting reads enabled, the BootOptions list the HTTP boot option for the
// boot NIC and no boot certificate is reported incomplete.
func (k HTTPSInstall) awaitFirmware(ctx context.Context, work *site.Work, firmware firmwarePlan) error {
	connection := conn(work)
	start, ok := work.JournaledAt(k.as().firmware.setupOn)
	if !ok {
		start = k.now()
	}
	end := start.Add(k.firmwareApply())
	if now := k.now(); end.After(now.Add(k.firmwareApply())) {
		end = now.Add(k.firmwareApply())
	}
	for {
		applied, option, taken, unread := firmware.Attribute == "", false, false, false
		if !applied {
			if bios, err := connection.BMC.Bios(ctx, connection.System); err == nil {
				applied = redfish.SameValue(bios.Attributes[firmware.Attribute], firmware.To)
			}
		}
		if options, err := connection.BMC.BootOptions(ctx, connection.System); err == nil {
			option = redfish.HTTPBootOption(options, firmware.MACs)
		}
		incomplete, err := connection.BMC.BootCertificatesIncomplete(ctx, connection.System)
		taken, unread = err == nil && !incomplete, err != nil
		if applied && option && taken {
			return nil
		}
		if !k.now().Before(end) {
			bound := k.firmwareApply().String()
			switch {
			case !applied:
				return refuse(ReasonUnsupportedTarget, "the server ran its power-on self test and the firmware did not apply "+firmware.setting()+" within "+bound)
			case !option:
				return refuse(ReasonUnsupportedTarget, "the firmware applied "+firmware.setting()+" but lists no UEFI HTTP boot over IPv4 for the boot NIC within "+bound+
					", so it cannot boot the loader over HTTPS. Check that its network stack is on and the NIC offers UEFI HTTP boot")
			}
			if unread {
				return refuse(ReasonUnsupportedTarget, "the server ran its power-on self test and, after "+bound+", the BMC's boot certificates could not be read to show the firmware took them")
			}
			return refuse(ReasonUnsupportedTarget, "the server ran its power-on self test and, after "+bound+", the BMC still reports its boot certificates out of sync with the firmware (CertificateDataIncomplete), "+
				"so firmware may not trust the boot root")
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
}

// setupOffStep powers off a server in firmware setup with ForceOff, since
// firmware setup does not answer a graceful shutdown and the BiosSetup boot
// keeps the installed OS from running. Planning refuses a BMC without it. It
// is sent again after a crash: a server that reads Off is sent nothing.
func (k HTTPSInstall) setupOffStep(work *site.Work, name string) site.Step {
	connection := conn(work)
	return site.Step{Name: name, Payload: powerOffPayload{SentAt: k.now().UTC()}, Idempotent: true,
		Send: func(ctx context.Context) error {
			if off, err := k.awaitOff(ctx, work, 0); off || errors.Is(err, redfish.ErrIdentity) {
				return err
			}
			sent := connection.Reset(ctx, "ForceOff")
			off, err := k.awaitOff(ctx, work, powerOffObserve)
			switch {
			case off:
				return nil
			case err == nil:
				err = errors.New("power off not observed")
			}
			return errors.Join(sent, err)
		}}
}

// setupClearStep clears a one-time BiosSetup boot the BMC still holds,
// pending or consumed, with one PATCH guarded by the ETag of a read that
// still shows it. A cleared read sends nothing, so it is sent again after
// a crash.
func (k HTTPSInstall) setupClearStep(work *site.Work, name string, style redfish.ClearStyle) site.Step {
	connection := conn(work)
	return site.Step{Name: name, Payload: string(style), Idempotent: true,
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				return err
			}
			if redfish.Cleared(settings) {
				return nil
			}
			return connection.BMC.ClearHTTPBoot(ctx, connection.System, style, setupLeftover)
		}}
}

// setupLeftover reports a one-time BiosSetup boot, pending or consumed,
// with no HTTP boot URI: what a firmware preparation arms. A continuous one
// or one with a URI is someone else's.
func setupLeftover(b redfish.BootSettings) bool {
	return b.OverrideTarget == "BiosSetup" && (b.OverrideEnabled == "Once" || b.OverrideEnabled == "Disabled") && b.CarriesNoURI()
}

// recoverSetup ends a firmware preparation that an earlier operation or
// site process left, before the run reads the server. A server still on is
// given up to firmwareApply to apply its pending BIOS changes, then powered
// off as the install powers a server off: GracefulShutdown with its wait,
// which a person's old setup boot may have left running an OS to answer,
// then ForceOff, which firmware setup needs. The power off is not sent if
// the override no longer reads as left over just before it. Then the
// one-time BiosSetup boot is cleared under its ETag. Each is a journaled
// step, so a superseded worker sends neither. The run then reads the server
// afresh, so whatever the earlier preparation did is found again.
func (k HTTPSInstall) recoverSetup(ctx context.Context, work *site.Work, least time.Duration) error {
	connection, steps := conn(work), k.as().firmware
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	if err != nil {
		return &site.Cause{Message: "the boot settings could not be read", Err: err}
	}
	if !setupLeftover(settings) {
		return nil
	}
	powered := settings.PowerState != "Off"
	if powered && !contains(connection.System.ResetTypes, "ForceOff") {
		return refuse(ReasonUnsupportedTarget, "a one-time BiosSetup boot an interrupted firmware preparation left is set and the server is on, and the BMC offers no ForceOff to power it off from firmware setup; "+
			"nothing was sent. Power the server off and clear the override before "+k.as().purpose)
	}
	const request = site.BMCRequestTimeout
	if work.Deadline.Before(k.now().Add(k.firmwareApply() + k.shutdownWait() + powerOffObserve + 2*k.poll() + 10*request + least)) {
		return &custody.Refusal{Reason: site.ReasonDeadline, Message: "the operation's deadline leaves too little time to end the firmware preparation an earlier run left and then boot; nothing was sent"}
	}
	if powered {
		for end := k.now().Add(k.firmwareApply()); k.now().Before(end); {
			if bios, err := connection.BMC.Bios(ctx, connection.System); err != nil || len(bios.PendingChanges()) == 0 {
				break
			}
			if err := sleep(ctx, k.poll()); err != nil {
				return err
			}
		}
		switch err := k.powerOffGuarded(ctx, work, steps.recoverOff, setupLeftover); {
		case errors.Is(err, errPowerGuard):
			return nil
		case err != nil:
			return &site.Cause{Message: "the server was on with the one-time BiosSetup boot an interrupted firmware preparation left, and could not be shown powered off", Err: err}
		}
	}
	style := redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model)
	if settings.URIState == redfish.URIEmpty {
		style = redfish.ClearWithEmptyString
	}
	if err := work.Step(ctx, k.setupClearStep(work, steps.recoverClear, style)); err != nil {
		return &site.Cause{Message: "the one-time BiosSetup boot an interrupted firmware preparation left could not be shown cleared", Err: err}
	}
	return nil
}

// firmwareUndo ends a preparation that failed: it powers off a server it
// powered on into firmware setup and clears its BiosSetup override. A
// worker that lost its fence sends nothing. The setting, once written, stays
// written; the run's message says so.
func (k HTTPSInstall) firmwareUndo(ctx context.Context, work *site.Work, cause error) error {
	steps := k.as().firmware
	_, armed, _ := journalEntry(work, steps.setupArm)
	_, powered, _ := journalEntry(work, steps.setupOn)
	if !armed && !powered {
		return cause
	}
	if superseded(work) {
		return appendCauseOf(k.as().noun, ctx, cause, "a newer operation holds the Device, so this worker sent the server nothing more: a one-time BiosSetup boot may be armed and the server may be in firmware setup, "+
			"which the next install or burn-in powers off and clears")
	}
	undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), k.shutdownWait()+powerOffObserve+4*site.BMCRequestTimeout)
	defer cancel()
	var notes []string
	if powered {
		if work.Step(undo, k.setupOffStep(work, steps.setupOff)) == nil {
			notes = append(notes, "the server was powered off again")
		} else {
			notes = append(notes, "the server could not be shown powered off and may still be in firmware setup")
		}
	}
	firmware := firmwarePlan{}
	if entry, planned, _ := journalEntry(work, steps.plan); planned {
		_ = json.Unmarshal(entry.Payload, &firmware)
	}
	if firmware.Style == "" {
		firmware.Style = redfish.ClearWithNull
	}
	if work.Step(undo, k.setupClearStep(work, steps.setupClear, firmware.Style)) == nil {
		notes = append(notes, "the one-time BiosSetup boot was cleared")
	} else {
		notes = append(notes, "the one-time BiosSetup boot could not be shown cleared and may still be armed")
	}
	return appendCauseOf(k.as().noun, ctx, cause, strings.Join(notes, ", and "))
}

// unsentWrites are the writes to the server a run knows the BMC did not
// take: the boot root's enrollment and the HTTP boot setting. A failure's
// message does not name them as changes.
type unsentWrites struct{ root, setting bool }

// firmwareChanges says what the preparation changed, for a failure's
// message, in the words serverChanges uses: a step journaled done was done
// and one journaled but not done may have been.
func (k HTTPSInstall) firmwareChanges(work *site.Work, settingUnsent bool) []string {
	steps := k.as().firmware
	var did []string
	note := func(step, done string) {
		entry, begun, err := journalEntry(work, step)
		switch {
		case err != nil || !begun:
		case entry.State == site.StepDone:
			did = append(did, done)
		default:
			did = append(did, "may have "+done)
		}
	}
	note(steps.recoverOff, "powered off a server an interrupted firmware preparation left in firmware setup")
	note(steps.recoverClear, "cleared the one-time BiosSetup boot an interrupted firmware preparation left")
	entry, planned, err := journalEntry(work, steps.plan)
	if err != nil || !planned {
		return did
	}
	var firmware firmwarePlan
	_ = json.Unmarshal(entry.Payload, &firmware)
	if !settingUnsent {
		note(steps.enable, "turned on "+firmware.setting()+firmware.fromTo())
	}
	if firmware.Pending {
		note(steps.setupOn, "applied an earlier write turning on "+firmware.setting()+firmware.fromTo())
	}
	note(steps.setupOn, "run the server through one power-on self test into firmware setup")
	return did
}

func (p firmwarePlan) fromTo() string {
	from, to := valueText(p.From), valueText(p.To)
	if from == "" || to == "" {
		return ""
	}
	return ", from " + from + " to " + to
}

// firmwareNote is what a run that succeeded tells staff about the firmware
// it prepared, or "" when it changed nothing there.
func (k HTTPSInstall) firmwareNote(work *site.Work) string {
	steps := k.as().firmware
	var notes []string
	if work.Journaled(steps.recoverClear) {
		notes = append(notes, "Fleet cleared the one-time BiosSetup boot an interrupted firmware preparation left")
		if work.Journaled(steps.recoverOff) {
			notes[0] += ", after powering the server off from firmware setup"
		}
	}
	entry, planned, err := journalEntry(work, steps.plan)
	var firmware firmwarePlan
	if err == nil && planned {
		_ = json.Unmarshal(entry.Payload, &firmware)
		if work.Journaled(steps.enable) || (firmware.Pending && work.Journaled(steps.setupOn)) {
			notes = append(notes, "Fleet turned on "+firmware.setting()+firmware.fromTo()+", and left it on")
		}
		if work.Journaled(steps.setupOn) {
			notes = append(notes, "it ran the server through one power-on self test into firmware setup before the "+k.as().noun)
		}
	}
	if len(notes) == 0 {
		return ""
	}
	note := strings.Join(notes, "; ")
	return strings.ToUpper(note[:1]) + note[1:]
}
