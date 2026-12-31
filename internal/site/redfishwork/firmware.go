package redfishwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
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
	// object. applyOn powers the server on with no boot override, so its
	// firmware applies the setting in a normal power-on self test, and
	// applyOff forces it off once the setting reads applied. undoOff
	// forces off, after a failure, a server the worker powered on.
	enable, applyOn, applyOff, undoOff string
}

func firmwareStepsOf(prefix string) firmwareSteps {
	return firmwareSteps{plan: prefix + "-firmware-plan", enable: prefix + "-http-boot-enable",
		applyOn: prefix + "-firmware-power-on", applyOff: prefix + "-firmware-power-off", undoOff: prefix + "-firmware-undo-off"}
}

// firmwareApply bounds how long the worker waits, after it powered the
// server on, for the setting to apply and the HTTP boot option to appear.
// One MSI CX171-S4056 reported the applied setting 5 minutes 51 seconds
// after a normal power on, across two power-on self tests it chained.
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
	// Force is set when the BMC offers ForceOff, which stops the server as
	// soon as the setting applies.
	Force bool `json:"x,omitempty"`
	// Baseline is the digest of the boot settings read before the plan,
	// which the power on requires unchanged, so no boot override is armed.
	Baseline string   `json:"b"`
	Override string   `json:"v,omitempty"`
	MACs     []string `json:"m"`
	// ArmOn is the record's arm mode. NoURI, set with it, is the digest of
	// the boot settings with HttpBootUri left out: a BMC that hides the URI
	// while the server is off reads it differently on and off, so the plan
	// requires everything else unchanged, and no URI pending.
	ArmOn bool   `json:"n,omitempty"`
	NoURI string `json:"u,omitempty"`
}

// baseline reports whether a read shows the boot settings the plan read.
func (p firmwarePlan) baseline(b redfish.BootSettings) bool {
	if p.NoURI != "" {
		return (b.CarriesNoURI() || b.URIState == redfish.URIAbsent) && bootDigest(b.OverrideEnabled, b.OverrideTarget, b.OverrideMode, "", b.BootNext, b.BootOrder) == p.NoURI
	}
	return settingsDigest(b) == p.Baseline
}

// clearedRead reports a read with no boot override pending: Cleared, or a
// disabled override read from a BMC that hides HttpBootUri while the server
// is off.
func clearedRead(b redfish.BootSettings) bool {
	return redfish.Cleared(b) || redfish.ClearedHidingURI(b)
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

// bootDigest is the digest of the boot settings the power on that applies
// the setting requires unchanged.
func bootDigest(enabled, target, mode string, uri redfish.URIState, next string, order []string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{enabled, target, mode, string(uri), next}, order...), "\x00")))
	return hex.EncodeToString(sum[:])
}

func overrideDigest(enabled, target string) string {
	sum := sha256.Sum256([]byte(enabled + "\x00" + target))
	return hex.EncodeToString(sum[:])
}

func (p firmwarePlan) ownOverride(b redfish.BootSettings) bool {
	if b.OverrideEnabled == "Disabled" && (b.OverrideTarget == "None" || b.OverrideTarget == "") {
		return true
	}
	return p.Override != "" && overrideDigest(b.OverrideEnabled, b.OverrideTarget) == p.Override
}

func (r installRecord) digest() string {
	return bootDigest(r.Enabled, r.Target, r.Mode, r.URIState, r.BootNext, r.BootOrder)
}

const firmwareHold = "httpboot-firmware"

func biosDigest(b redfish.Bios) string {
	canonical := func(names []string, values map[string]json.RawMessage) map[string]any {
		out := map[string]any{}
		for _, name := range names {
			var value any
			_ = json.Unmarshal(values[name], &value)
			out[name] = value
		}
		return out
	}
	var current []string
	for name := range b.Attributes {
		current = append(current, name)
	}
	data, _ := json.Marshal([]any{canonical(current, b.Attributes), canonical(b.PendingChanges(), b.Pending)})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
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
	record, err := k.prepareFirmware(ctx, work, plan, least, unsent)
	if err != nil {
		return record, err
	}
	return k.readyToArmOn(ctx, work, plan, record, least, unsent)
}

// prepareFirmware is prepareRecord up to the arm mode's power on.
func (k HTTPSInstall) prepareFirmware(ctx context.Context, work *site.Work, plan installPlan, least time.Duration, unsent *unsentWrites) (installRecord, error) {
	if err := k.clearLeftover(ctx, work, k.as().record+clearLeftoverSuffix); err != nil {
		return installRecord{}, err
	}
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
		record, err := k.prepare(ctx, work, plan)
		if err != nil {
			return record, err
		}
		var needed bool
		if firmware, needed, err = k.planFirmware(ctx, work, plan, record, least); errors.Is(err, errFirmwareUnread) {
			return record, nil
		} else if err != nil {
			return record, err
		} else if !needed {
			k.releaseHold(ctx, work)
			return record, nil
		}
		if err := work.Step(ctx, site.Step{Name: flow.firmware.plan, Payload: firmware, Send: func(context.Context) error { return nil },
			Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }}); err != nil {
			return record, err
		}
	}
	if err := k.firmware(ctx, work, firmware, unsent); err != nil {
		return installRecord{}, err
	}
	// The mode is the one the plan read: a BMC that hides HttpBootUri while
	// the server is off may still report it for a while after the power off
	// that ends the preparation.
	record, err := k.prepare(ctx, work, plan)
	record.ArmOn = record.ArmOn || firmware.ArmOn
	return record, err
}

// errFirmwareUnread is planFirmware's answer when the BMC cannot show whether
// the firmware is ready for HTTP boot.
var errFirmwareUnread = errors.New("the BMC does not show whether the firmware is ready for HTTP boot")

// planFirmware decides, with GETs only, whether the server's firmware must
// be prepared before it can boot the loader over HTTPS. It must when its
// BootOptions list no UEFI HTTP boot over IPv4 for the boot NIC, the
// standard sign that HTTP boot is off, or when the BMC reports a boot
// certificate firmware has not taken. A BMC that lists no BootOptions, or
// none with a device path, shows nothing either way: planFirmware returns
// errFirmwareUnread, the run goes on as before, and a hold stays, since only
// a BMC that shows the firmware ready lifts it. When the root is absent and
// the BootOptions can be read, the root is enrolled in the preparation, so
// a BMC that reports it incomplete is cycled before the window opens.
func (k HTTPSInstall) planFirmware(ctx context.Context, work *site.Work, plan installPlan, record installRecord, least time.Duration) (firmwarePlan, bool, error) {
	connection := conn(work)
	macs := record.MACs
	if plan.bootMAC != "" {
		macs = []string{plan.bootMAC}
	}
	if len(macs) == 0 {
		return firmwarePlan{}, false, errFirmwareUnread
	}
	options, err := connection.BMC.BootOptions(ctx, connection.System)
	switch {
	case errors.Is(err, redfish.ErrUnsupported):
		return firmwarePlan{}, false, errFirmwareUnread
	case err != nil:
		return firmwarePlan{}, false, &site.Cause{Message: "the server's boot options could not be read; nothing was sent", Err: err}
	case !redfish.DevicePathsReported(options):
		return firmwarePlan{}, false, errFirmwareUnread
	}
	incomplete, err := connection.BMC.BootCertificatesIncomplete(ctx, connection.System)
	if err != nil {
		return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, "the firmware boot certificates could not be read")
	}
	firmware := firmwarePlan{Option: redfish.HTTPBootOption(options, macs), Incomplete: incomplete, Enroll: record.enroll,
		Baseline: record.digest(), Override: overrideDigest(record.Enabled, record.Target), MACs: macs, Force: contains(connection.System.ResetTypes, "ForceOff"), ArmOn: record.ArmOn}
	if record.ArmOn {
		firmware.NoURI = bootDigest(record.Enabled, record.Target, record.Mode, "", record.BootNext, record.BootOrder)
	}
	if !firmware.cycle() && !firmware.Enroll {
		return firmwarePlan{}, false, nil
	}
	if firmware.cycle() && !firmware.Force {
		return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; the BMC offers no ForceOff to stop the server as soon as the power-on self test that applies it is done. Nothing was sent")
	}
	bios, err := connection.BMC.Bios(ctx, connection.System)
	switch {
	case errors.Is(err, redfish.ErrUnsupported) && !firmware.Option:
		return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; the BMC exposes no BIOS settings object to turn it on with. Nothing was sent")
	case errors.Is(err, redfish.ErrUnsupported):
	case err != nil:
		return firmwarePlan{}, false, &site.Cause{Message: "the BIOS settings could not be read; nothing was sent", Err: err}
	case len(bios.PendingChanges()) > 0 && firmware.Option:
		return firmwarePlan{}, false, k.otherPending(bios, nil, "", nil)
	}
	if !firmware.Option {
		registry, err := connection.BMC.BiosRegistry(ctx, bios.Registry)
		if err != nil {
			return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; the BMC does not serve the BIOS attribute registry that would name the setting. Nothing was sent")
		}
		setting, err := redfish.FindHTTPBootSetting(registry, bios.Attributes)
		firmware.Attribute, firmware.DisplayName = setting.Attribute, setting.DisplayName
		if err != nil {
			return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; "+settingRefusal(firmware, setting.Current, err)+". Nothing was sent")
		}
		firmware.To = setting.Enabled
		if held, found, err := work.Held(ctx, firmwareHold); err != nil {
			return firmwarePlan{}, false, &site.Cause{Message: "the site's record of an earlier firmware preparation could not be read; nothing was sent", Err: err}
		} else if found && held.Setting == setting.Attribute && held.Digest == biosDigest(bios) {
			return firmwarePlan{}, false, refuse(ReasonUnsupportedTarget, firmware.need()+"; an earlier operation powered the server on for its firmware to apply "+firmware.setting()+
				", and it did not apply. Fleet powers the server on for it again only once the server's BIOS settings change or a person removes the site's hold: turn the setting on in the BIOS setup by hand, or discard or change the pending BIOS settings on the BMC, before "+k.as().purpose+". Nothing was sent")
		} else if found {
			_ = work.Release(ctx, firmwareHold)
		}
		pending := bios.PendingChanges()
		own := len(pending) == 1 && pending[0] == setting.Attribute && redfish.SameValue(bios.Pending[setting.Attribute], setting.Enabled)
		switch {
		case len(pending) > 0 && !own:
			return firmwarePlan{}, false, k.otherPending(bios, &registry, setting.Attribute, setting.Enabled)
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

const (
	maxPendingNamed   = 4
	maxRefusalMessage = 900
)

var secretAttributeWords = []string{"password", "secret", "key", "token", "chap", "pin", "passphrase"}

func (k HTTPSInstall) otherPending(bios redfish.Bios, registry *redfish.BiosRegistry, own string, ownValue json.RawMessage) error {
	changed := bios.PendingChanges()
	slices.Sort(changed)
	prefix := "another change to the BIOS settings is pending, and the power-on self test that prepares the firmware would apply it: "
	suffix := ". Discard each pending change on the BMC, or set it back to its current value, before " + k.as().purpose + ". Nothing was sent"
	var named []string
	unnamed, budget := 0, maxRefusalMessage-len(prefix)-len(suffix)-len("; 9999 more")
	for _, attribute := range changed {
		if attribute == own && redfish.SameValue(bios.Pending[attribute], ownValue) {
			continue
		}
		entry := safeText(attribute)
		if described, ok := repeatableAttribute(registry, attribute); ok && entry != "" {
			current := "absent from the current attributes"
			if value, ok := bios.Attributes[attribute]; ok {
				current = "currently " + allowedValue(described, value)
			}
			entry += " " + current + ", pending " + allowedValue(described, bios.Pending[attribute])
		}
		if entry == "" || len(named) == maxPendingNamed || len(entry)+2 > budget {
			unnamed++
			continue
		}
		budget -= len(entry) + 2
		named = append(named, entry)
	}
	switch {
	case unnamed > 0 && len(named) > 0:
		named = append(named, fmt.Sprintf("%d more", unnamed))
	case unnamed == 1:
		named = append(named, "an attribute Fleet does not name")
	case unnamed > 0:
		named = append(named, fmt.Sprintf("%d attributes Fleet does not name", unnamed))
	}
	return refuse(ReasonUnsupportedTarget, prefix+strings.Join(named, "; ")+suffix)
}

func repeatableAttribute(registry *redfish.BiosRegistry, attribute string) (redfish.BiosAttribute, bool) {
	lower := strings.ToLower(attribute)
	for _, word := range secretAttributeWords {
		if strings.Contains(lower, word) {
			return redfish.BiosAttribute{}, false
		}
	}
	if registry == nil {
		return redfish.BiosAttribute{}, false
	}
	for _, entry := range registry.Attributes {
		if entry.Name == attribute {
			return entry, entry.Type == "Enumeration" || entry.Type == "Boolean"
		}
	}
	return redfish.BiosAttribute{}, false
}

func allowedValue(attribute redfish.BiosAttribute, value json.RawMessage) string {
	if strings.TrimSpace(string(value)) == "null" {
		return "null"
	}
	if !attribute.Allows(value) {
		return "a value the registry does not list in that form"
	}
	text := valueText(value)
	switch {
	case text == "":
		return "a value Fleet does not repeat"
	case attribute.Type == "Boolean":
		return text
	}
	return strconv.Quote(text)
}

// need says why the firmware must be prepared.
func (p firmwarePlan) need() string {
	if p.Option {
		return "the BMC reports a boot certificate the firmware has not taken yet (CertificateDataIncomplete), which it takes at its next power-on self test"
	}
	return "the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so HTTP boot is off in its BIOS settings"
}

func settingRefusal(p firmwarePlan, current json.RawMessage, err error) string {
	switch {
	case errors.Is(err, redfish.ErrHTTPBootSettingOutOfRange):
		value := "a value Fleet does not repeat"
		if text := valueText(current); text != "" {
			value = strconv.Quote(text)
		}
		return p.setting() + " holds " + value + ", which is not among the values the BMC's BIOS attribute registry allows for it, so the BMC may refuse a write of the setting. Reset the BIOS settings to their defaults, which Fleet does not do, then try again"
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
	// The write reads, sends and reads back.
	wait += 3 * request
	// The read before the power on, the power on and its read back.
	wait += 2*request + powerOnObserve + overshoot
	// The wait for the setting to apply: each read takes the Bios, the
	// BootOptions and the certificates.
	wait += k.firmwareApply() + 3*overshoot
	// The read of the boot override, the ForceOff and its read back.
	wait += 2*request + powerOffObserve + overshoot
	// The read after the power off and the record read again.
	return wait + 2*request
}

// firmware runs the journaled preparation: it enrolls the boot root when
// the plan says to, writes the setting, powers the server off, powers it on
// with no boot override so firmware applies the setting in a normal
// power-on self test, waits for the setting to apply, the HTTP boot option
// to appear and the boot certificates to be in sync, then forces the server
// off. A boot into firmware setup applies nothing on the MSI CX171-S4056,
// so the installed OS may begin to boot before the power off. The setting
// stays on afterwards, as an enrolled root stays enrolled: it is a
// capability every HTTPS boot needs, and turning it off would take another
// power-on self test. A failure forces off a server it powered on, unless a
// person has armed a boot override since.
func (k HTTPSInstall) firmware(ctx context.Context, work *site.Work, firmware firmwarePlan, unsent *unsentWrites) (err error) {
	flow, connection := k.as(), conn(work)
	steps := flow.firmware
	// sent is a power on this worker sent. With a power on journaled done,
	// it is what lets the undo power the server off.
	var sent, unapplied bool
	defer func() {
		if err != nil && (ctx.Err() == nil || site.DeadlinePassed(ctx)) {
			entry, begun, _ := journalEntry(work, steps.applyOn)
			err = k.firmwareUndo(ctx, work, firmware, err, sent || (begun && entry.State == site.StepDone))
		}
		if unapplied {
			k.holdSetting(ctx, work, firmware)
		}
	}()
	if firmware.Enroll {
		if err := k.enrollRoot(ctx, work, &unsent.root); err != nil {
			return err
		}
	}
	cycle := firmware.cycle()
	_, poweredOn, err := journalEntry(work, steps.applyOn)
	if err != nil {
		return err
	}
	if poweredOn {
		cycle = true
	}
	if !cycle && firmware.Enroll {
		incomplete, err := connection.BMC.BootCertificatesIncomplete(ctx, connection.System)
		if err != nil {
			return &site.Cause{Message: "the firmware boot certificates could not be read after the boot root was enrolled", Err: err}
		}
		if cycle = incomplete; cycle && !firmware.Force {
			return refuse(ReasonUnsupportedTarget, "the firmware takes the boot root at its next power-on self test, and the BMC offers no ForceOff to stop the server once it has")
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
	// A server found on is powered off before the power on that applies
	// the setting, only while its boot settings are still the ones the plan
	// read: a resumed worker, which read nothing since the plan, may find a
	// person has booted it into firmware setup. Once that power on is
	// journaled, a server that reads on is its own, unless the forced power
	// off reads a boot override the plan did not.
	if !poweredOn {
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		if err != nil {
			return &site.Cause{Message: "the boot settings could not be read before the server was powered off; nothing more was sent", Err: err}
		}
		if !firmware.baseline(settings) {
			return refuse(ReasonUnsupportedTarget, "the boot settings changed after they were read, as when a person boots the server into firmware setup; nothing more was sent")
		}
		if err := k.powerOff(ctx, work); err != nil {
			return err
		}
	}
	if err := k.applyPowerOn(ctx, work, firmware, &sent, &unsent.powerOn); err != nil {
		return err
	}
	if err := k.awaitFirmware(ctx, work, firmware, poweredOn); err != nil {
		var refusal *custody.Refusal
		unapplied = firmware.Attribute != "" && errors.As(err, &refusal)
		return err
	}
	k.releaseHold(ctx, work)
	if err := work.Step(ctx, k.forceOffStep(work, steps.applyOff, firmware)); err != nil {
		if errors.Is(err, errForeignOverride) {
			return refuse(ReasonUnsupportedTarget, "the firmware applied the setting, and the server was not forced off after it")
		}
		return &site.Cause{Message: "the firmware applied the setting, and the server could not be shown powered off after it", Err: err}
	}
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	switch {
	case err != nil:
		return &site.Cause{Message: "the boot settings could not be read after the firmware was prepared", Err: err}
	case settings.PowerState != "Off" || !clearedRead(settings):
		return &site.Cause{Message: "the server did not read off with no boot override after the firmware was prepared"}
	}
	return nil
}

// errOverrideArmed is a power on applyPowerOn did not send, because the
// boot settings read just before it showed the server on, a boot override
// armed, or other boot settings than the plan read.
var errOverrideArmed = errors.New("the boot settings changed or the server powered on after they were read")

// applyPowerOn powers the server on with no boot override, after a read
// that shows it off with the boot settings the plan read, so firmware runs a
// normal power-on self test, the one that applies staged BIOS settings.
// sent is set once it sends the reset, and unsent when it knows it sent
// none.
func (k HTTPSInstall) applyPowerOn(ctx context.Context, work *site.Work, firmware firmwarePlan, sent, unsent *bool) error {
	connection := conn(work)
	on := func(power redfish.Power) bool { return power.State == "On" }
	_, replay, err := journalEntry(work, k.as().firmware.applyOn)
	if err != nil {
		return err
	}
	err = work.Step(ctx, site.Step{Name: k.as().firmware.applyOn, Payload: powerOnPayload{SentAt: k.now().UTC()},
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				*unsent = true
				return fmt.Errorf("%w: %w", redfish.ErrNotSent, err)
			}
			if settings.PowerState != "Off" || !firmware.baseline(settings) || !clearedRead(settings) {
				*unsent = true
				return errOverrideArmed
			}
			*sent = true
			resend := func(ctx context.Context) (powerOnCheck, error) {
				settings, err := connection.BMC.BootSettings(ctx, connection.System)
				switch {
				case errors.Is(err, redfish.ErrIdentity):
					return powerOnWait, err
				case err != nil:
					return powerOnWait, nil
				case settings.PowerState == "On":
					return powerOnBegan, nil
				case settings.PowerState != "Off":
					return powerOnWait, nil
				case !firmware.baseline(settings) || !clearedRead(settings):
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
				case err == nil && on(power):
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
		// with the boot settings the plan read: a server a person booted
		// into firmware setup reads on too.
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				return false, err
			}
			return settings.PowerState == "On" && firmware.baseline(settings) && clearedRead(settings), nil
		}})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errOverrideArmed):
		return refuse(ReasonUnsupportedTarget, "the boot settings changed, a boot override was armed or the server powered on after they were read; the power on that applies the setting was not sent")
	case errors.Is(err, redfish.ErrNotSent):
		return &site.Cause{Message: "the boot settings could not be read before the power on that applies the setting; it was not sent", Err: err}
	case replay && !*sent:
		return unproven("an earlier attempt journaled the power on that applies the setting, and the server does not read on with the boot settings the plan read; whether it was sent is unknown, and nothing more was sent", err)
	case !*sent:
		return err
	}
	return unproven("the power on that applies the setting was sent and was not observed", err)
}

// applyWatch is what the wait for the firmware saw: how many rounds of
// reads it made and how many the BMC failed, and whether the BIOS reported
// to the BMC, by a change to the current attributes or their ETag.
type applyWatch struct {
	rounds, failed int
	read, reported bool
	// late is a first read of the Bios taken after a failed read or by a
	// resumed worker, so it may already hold what the BIOS reported.
	late               bool
	etag               string
	value              json.RawMessage
	pending            bool
	applied, option    bool
	taken, certsUnread bool
}

func (w *applyWatch) bios(firmware firmwarePlan, bios redfish.Bios) {
	value := bios.Attributes[firmware.Attribute]
	if !w.read {
		w.read, w.etag, w.value = true, bios.CurrentETag, value
	} else if bios.CurrentETag != w.etag || !redfish.SameValue(value, w.value) {
		w.reported = true
	}
	w.value = value
	staged, ok := bios.Pending[firmware.Attribute]
	w.pending = ok && !redfish.SameValue(staged, value)
	w.applied = redfish.SameValue(value, firmware.To) && !w.pending
}

func (w *applyWatch) unread(firmware firmwarePlan) {
	w.late = w.late || (firmware.Attribute != "" && !w.read)
	w.taken, w.certsUnread = false, true
}

// unreachable says how much of the wait the BMC could not be read for.
func (w applyWatch) unreachable() string {
	if w.failed == 0 {
		return ""
	}
	return "; the BMC could not be read in " + strconv.Itoa(w.failed) + " of the wait's " + strconv.Itoa(w.rounds) + " rounds of reads"
}

// awaitFirmware waits, up to firmwareApply after the power on, until
// nothing is pending for the setting and it reads enabled, the BootOptions
// list the HTTP boot option for the boot NIC and no boot certificate is
// reported out of sync. A BMC that cannot be read, as while it restarts
// itself, is read again. Those three pages are read at each poll, at the
// links of the last System read. Some BMC firmware serves the System only so
// many times, see powerWatch, so it is read every powerPoll, also while one
// of the three cannot be read, and as the wait ends. A System read that
// fails is tried again after one poll, then after twice as long each time,
// up to powerPoll, and nothing counts as ready until one succeeds. The power
// off that follows reads the System's identity before it sends anything.
func (k HTTPSInstall) awaitFirmware(ctx context.Context, work *site.Work, firmware firmwarePlan, resumed bool) error {
	connection := conn(work)
	start, ok := work.JournaledAt(k.as().firmware.applyOn)
	if !ok {
		start = k.now()
	}
	end := start.Add(k.firmwareApply())
	if now := k.now(); end.After(now.Add(k.firmwareApply())) {
		end = now.Add(k.firmwareApply())
	}
	watch := applyWatch{applied: firmware.Attribute == "", late: resumed}
	var system redfish.BootSettings
	var systemErr error
	var systemDue time.Time
	retry := k.poll()
	for {
		watch.rounds++
		now := k.now()
		ending := !now.Add(k.poll()).Before(end)
		if ending || !now.Before(systemDue) {
			if system, systemErr = connection.BMC.BootSettings(ctx, connection.System); systemErr == nil {
				systemDue, retry = now.Add(k.powerPoll()), k.poll()
			} else {
				systemDue, retry = now.Add(retry), min(2*retry, k.powerPoll())
			}
		}
		if systemErr != nil {
			watch.failed++
			watch.unread(firmware)
		} else if !k.readFirmware(ctx, work, firmware, system, &watch) {
			watch.failed++
		}
		if watch.applied && watch.option && watch.taken {
			return nil
		}
		if !k.now().Before(end) {
			return refuse(ReasonUnsupportedTarget, k.applyObserved(firmware, watch)+watch.unreachable())
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
}

func (k HTTPSInstall) readFirmware(ctx context.Context, work *site.Work, firmware firmwarePlan, system redfish.BootSettings, watch *applyWatch) bool {
	connection, read := conn(work), true
	if firmware.Attribute != "" {
		if bios, err := connection.BMC.BiosFrom(ctx, connection.System, system); err == nil {
			watch.bios(firmware, bios)
		} else {
			read, watch.late = false, watch.late || !watch.read
		}
	}
	if options, err := connection.BMC.BootOptionsFrom(ctx, system); err == nil {
		watch.option = redfish.HTTPBootOption(options, firmware.MACs)
	} else {
		read = false
	}
	incomplete, err := connection.BMC.BootCertificatesIncompleteFrom(ctx, system)
	watch.taken, watch.certsUnread = err == nil && !incomplete, err != nil
	return read && err == nil
}

// applyObserved says what the wait saw when it ended without the firmware
// ready.
func (k HTTPSInstall) applyObserved(firmware firmwarePlan, watch applyWatch) string {
	after := "the server ran for " + k.firmwareApply().String() + " after its power on with no boot override"
	switch {
	case !watch.applied && !watch.read:
		return after + ", and the BMC could not be read to show " + firmware.setting() + " applied"
	case !watch.applied && !watch.reported && watch.pending && (watch.etag == "" || watch.late):
		return after + ", and Fleet could not tell whether its BIOS reported to the BMC: " + firmware.setting() + " is still pending, not applied"
	case !watch.applied && !watch.reported && watch.pending:
		return after + ", and its BIOS reported nothing to the BMC: " + firmware.setting() + " is still pending, not applied"
	case !watch.applied && watch.pending:
		return after + ", and its BIOS reported to the BMC while " + firmware.setting() + " stayed pending, not applied"
	case !watch.applied:
		value := valueText(watch.value)
		if value == "" {
			value = "another value"
		}
		return after + ", and its BIOS reported to the BMC with " + firmware.setting() + " still reading " + value + ", not enabled"
	case !watch.option && firmware.Attribute != "":
		return after + ", and " + firmware.setting() + " reads applied, but the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so it cannot boot the loader over HTTPS. " +
			"Check that its network stack is on and the NIC offers UEFI HTTP boot"
	case !watch.option:
		return after + ", and the firmware lists no UEFI HTTP boot over IPv4 for the boot NIC, so it cannot boot the loader over HTTPS"
	case watch.certsUnread:
		return after + ", and the BMC's boot certificates could not be read to show the firmware took them"
	}
	return after + ", and the BMC still reports its boot certificates out of sync with the firmware (CertificateDataIncomplete), so firmware may not trust the boot root"
}

var errForeignOverride = errors.New("the server reads on with a boot override Fleet did not arm")

// forceOffStep forces off a server the preparation powered on, at once:
// the installed OS may be starting, and anything it would save is about to
// be replaced or is not needed. Planning refuses a BMC without ForceOff. It
// is sent again after a crash: a server that reads Off is sent nothing, and
// one whose boot override is neither the one the plan recorded nor Disabled
// with no target, as a person's unused setup boot leaves it, is left on.
func (k HTTPSInstall) forceOffStep(work *site.Work, name string, firmware firmwarePlan) site.Step {
	connection := conn(work)
	return site.Step{Name: name, Payload: powerOffPayload{SentAt: k.now().UTC()}, Idempotent: true,
		Send: func(ctx context.Context) error {
			if off, err := k.awaitOff(ctx, work, 0); off || errors.Is(err, redfish.ErrIdentity) {
				return err
			}
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			switch {
			case err != nil:
				return fmt.Errorf("%w: %w", redfish.ErrNotSent, err)
			case !firmware.ownOverride(settings):
				return fmt.Errorf("%w: %w", redfish.ErrNotSent, errForeignOverride)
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

// firmwareUndo ends a preparation that failed. When powered, the worker
// powered the server on, and a server that reads on is forced off unless a
// boot override Fleet did not arm reads set; anything else is left as it
// is. A worker that lost its fence sends nothing. The setting, once
// written, stays written; the run's message says so.
func (k HTTPSInstall) firmwareUndo(ctx context.Context, work *site.Work, firmware firmwarePlan, cause error, powered bool) error {
	if !powered {
		return cause
	}
	noun := k.as().noun
	if superseded(work) {
		return appendCauseOf(noun, ctx, cause, "a newer operation holds the Device, so this worker sent the server nothing more: it may still be on, which the next install or burn-in powers off")
	}
	undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), powerOffObserve+6*site.BMCRequestTimeout)
	defer cancel()
	power, err := conn(work).Observe(undo)
	switch {
	case err != nil:
		return appendCauseOf(noun, ctx, cause, "the server's power could not be read, and it may still be on")
	case power.State == "Off":
		return appendCauseOf(noun, ctx, cause, "the server reads off")
	}
	// Once the worker powered the server off after the setting applied, a
	// server that reads on may have been powered on by a person.
	off, offDone, _ := journalEntry(work, k.as().firmware.applyOff)
	err = work.Step(undo, k.forceOffStep(work, k.as().firmware.undoOff, firmware))
	if errors.Is(err, errForeignOverride) {
		return appendCauseOf(noun, ctx, cause, "the server reads on with a boot override Fleet did not arm, as when a person boots it into firmware setup, and was left on")
	}
	if err == nil {
		if offDone && off.State == site.StepDone {
			return appendCauseOf(noun, ctx, cause, "the server read on after the worker had powered it off, perhaps powered on by a person, and was forced off")
		}
		return appendCauseOf(noun, ctx, cause, "the server was powered off again")
	}
	return appendCauseOf(noun, ctx, cause, "the server could not be shown powered off and may still be on")
}

func (k HTTPSInstall) holdSetting(ctx context.Context, work *site.Work, firmware firmwarePlan) {
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), site.BMCRequestTimeout)
	defer cancel()
	connection := conn(work)
	if power, err := connection.Observe(read); err != nil || power.State != "Off" {
		return
	}
	bios, err := connection.BMC.Bios(read, connection.System)
	if err != nil {
		return
	}
	write, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), site.BMCRequestTimeout)
	defer cancelWrite()
	_ = work.Hold(write, site.Hold{Name: firmwareHold, Setting: firmware.Attribute, Digest: biosDigest(bios),
		Message: "The " + k.as().noun + " powered the server on for its firmware to apply " + firmware.setting() + ", and it did not apply. Fleet powers the server on for it again only once the server's BIOS settings change or a person removes this hold"})
}

func (k HTTPSInstall) releaseHold(ctx context.Context, work *site.Work) {
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), site.BMCRequestTimeout)
	defer cancel()
	if _, found, err := work.Held(release, firmwareHold); err == nil && found {
		_ = work.Release(release, firmwareHold)
	}
}

// unsentWrites are the writes to the server a run knows the BMC did not
// take: the boot root's enrollment, the HTTP boot setting and the power on
// that applies it. A failure's message does not name them as changes.
type unsentWrites struct{ root, setting, powerOn, armPowerOn, armPowerReturned bool }

// firmwareChanges says what the preparation changed, for a failure's
// message, in the words serverChanges uses: a step journaled done was done
// and one journaled but not done may have been.
func (k HTTPSInstall) firmwareChanges(work *site.Work, unsent unsentWrites) []string {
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
	entry, planned, err := journalEntry(work, steps.plan)
	if err != nil || !planned {
		return did
	}
	var firmware firmwarePlan
	_ = json.Unmarshal(entry.Payload, &firmware)
	if !unsent.setting {
		note(steps.enable, "turned on "+firmware.setting()+firmware.fromTo())
	}
	if unsent.powerOn {
		return did
	}
	if firmware.Pending {
		note(steps.applyOn, "applied an earlier write turning on "+firmware.setting()+firmware.fromTo())
	}
	note(steps.applyOn, "powered the server on once with no boot override for its firmware to apply the setting")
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
	entry, planned, err := journalEntry(work, steps.plan)
	if err != nil || !planned {
		return ""
	}
	var firmware firmwarePlan
	_ = json.Unmarshal(entry.Payload, &firmware)
	var notes []string
	if work.Journaled(steps.enable) || (firmware.Pending && work.Journaled(steps.applyOn)) {
		notes = append(notes, "Fleet turned on "+firmware.setting()+firmware.fromTo()+", and left it on")
	}
	if work.Journaled(steps.applyOn) {
		notes = append(notes, "it powered the server on once with no boot override for its firmware to apply the setting, and off again, before the "+k.as().noun)
	}
	if len(notes) == 0 {
		return ""
	}
	note := strings.Join(notes, "; ")
	return strings.ToUpper(note[:1]) + note[1:]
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
