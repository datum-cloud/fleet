package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// FirmwareTrust says what the System's Redfish Boot.Certificates must hold
// before a diagnostic boot is armed.
type FirmwareTrust string

const (
	// TrustEnrolled requires the loader's root in Boot.Certificates.
	TrustEnrolled FirmwareTrust = "Enrolled"
	// TrustUnenrolledControl requires the root absent: a negative control
	// whose expected result is firmware refusing the loader.
	TrustUnenrolledControl FirmwareTrust = "UnenrolledControl"
)

// EvidenceSource is the boot service's evidence listener.
type EvidenceSource interface {
	Deliveries(context.Context) (httpsboot.Snapshot, error)
	LoaderDigest(context.Context) (string, error)
}

// HTTPSBoot is the site's HTTPS boot endpoint as the diagnostic worker uses
// it. Nothing in it is secret: the boot URL is stored by the BMC.
type HTTPSBoot struct {
	// Device is the one Device the endpoint is configured for. Source is
	// that Device's address, so no other Device runs the diagnostic here.
	Device       string
	BootURL      httpsboot.BootURL
	LoaderDigest string
	RootPEM      string
	RootSHA256   string
	Trust        FirmwareTrust
	// Source is the address the Device's firmware reaches the endpoint
	// from.
	Source   netip.Addr
	Evidence EvidenceSource
	// Settle is how long the restored settings must keep reading back as
	// restored before the diagnostic reports them restored. It defaults to
	// one minute.
	Settle time.Duration
}

func (b *HTTPSBoot) settle() time.Duration {
	if b.Settle > 0 {
		return b.Settle
	}
	return time.Minute
}

// diagRecord is journaled before the first effect. A resumed worker restores
// and correlates from it, never from a read made after an effect.
type diagRecord struct {
	Enabled   string             `json:"e"`
	Target    string             `json:"t"`
	Mode      string             `json:"m"`
	URIState  redfish.URIState   `json:"u"`
	BootNext  string             `json:"n"`
	BootOrder []string           `json:"o"`
	Style     redfish.ClearStyle `json:"c"`
	Power     string             `json:"p"`
	Instance  string             `json:"i"`
	Next      uint64             `json:"q"`
	MACs      []string           `json:"a"`
	Serial    string             `json:"s"`
	UUID      string             `json:"d"`
	// SecureBoot is redfish.SecureBootDisabled or SecureBootUnreported;
	// the diagnostic refuses an Enabled System before recording.
	SecureBoot string `json:"b,omitempty"`
}

type powerOnPayload struct {
	SentAt time.Time `json:"sentAt"`
}

// httpsBootServed refuses a diagnostic this site does not serve for the
// Device, from the site's configuration and the admitted inputs alone.
func (k Commissioning) httpsBootServed(assignment site.Assignment, content ops.CommissioningPlanContent) *custody.Refusal {
	boot := k.HTTPSBoot
	switch {
	case boot == nil || boot.Evidence == nil || !boot.Source.Is4() || boot.LoaderDigest == "" || (boot.Trust != TrustEnrolled && boot.Trust != TrustUnenrolledControl) || len(boot.RootSHA256) != 64:
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "this site serves no HTTPS boot diagnostic"}
	case boot.Device != assignment.Device || assignment.Snapshot.SystemUUID == "":
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the site's HTTPS boot endpoint is not configured for this Device"}
	case content.BurnIn.Image.Digest != boot.LoaderDigest:
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the site does not serve the plan's loader"}
	case content.BurnIn.Duration.Duration%time.Second != 0:
		return &custody.Refusal{Reason: ReasonInputs, Message: "the diagnostic bound is not whole seconds"}
	}
	return nil
}

func (k Commissioning) checkHTTPSBoot(work *site.Work) *custody.Refusal {
	system := conn(work).System
	switch {
	case !system.OffersUEFIOverride() || !contains(system.BootTargets, "UefiHttp") || !system.OffersOnce():
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the system does not offer a one-time UEFI HTTP boot"}
	case !contains(system.ResetTypes, "On") || !contains(system.ResetTypes, "GracefulShutdown"):
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the system does not offer graceful shutdown and power on"}
	}
	return nil
}

func journalEntry(work *site.Work, step string) (site.Entry, bool, error) {
	journal, err := work.Store().Journal(work.Device)
	if err != nil {
		return site.Entry{}, false, err
	}
	for _, entry := range journal {
		if entry.Operation == work.Key() && entry.Fence == work.Fence && entry.Step == step {
			return entry, true, nil
		}
	}
	return site.Entry{}, false, nil
}

// unproven names the stage a diagnostic stopped in and, when the
// diagnostic named it, why. The operation's status carries that message.
func unproven(stage string, err error) error {
	if err == nil {
		return nil
	}
	message := stage
	var cause *site.Cause
	if errors.As(err, &cause) {
		message += ": " + cause.Message
	}
	return &site.Cause{Message: message, Err: err}
}

func refuse(reason, message string) error {
	return &custody.Refusal{Reason: reason, Message: message}
}

// prepareHTTPSBoot reads, with GETs only, everything the diagnostic needs
// before its first effect, and refuses unless the boot can be restored
// exactly and nobody else's boot is pending.
func (k Commissioning) prepareHTTPSBoot(ctx context.Context, work *site.Work, evidence ops.CommissioningEvidence) (diagRecord, error) {
	boot, connection := k.HTTPSBoot, conn(work)
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	if err != nil {
		return diagRecord{}, fmt.Errorf("the boot settings could not be read: %w", err)
	}
	switch {
	case !settings.UEFIOverride():
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the system does not boot in UEFI mode")
	case settings.URIState == redfish.URIAbsent:
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the system does not report HttpBootUri")
	case !redfish.Cleared(settings):
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "another boot override or HTTP boot URI is pending")
	case settings.PowerState != "On" && settings.PowerState != "Off":
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the system is neither On nor Off")
	case len(settings.AllowedTargets) > 0 && !slices.Contains(settings.AllowedTargets, "UefiHttp"):
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the system does not offer UefiHttp")
	}
	certificates, err := connection.BMC.BootCertificates(ctx, connection.System)
	if err != nil {
		return diagRecord{}, fmt.Errorf("the firmware boot certificates could not be read: %w", err)
	}
	root, err := redfish.FindBootRoot(certificates, boot.RootPEM)
	if err != nil {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the site's boot root is not one PEM certificate")
	}
	if (boot.Trust == TrustEnrolled && root.Copies == 0) || (boot.Trust == TrustUnenrolledControl && !root.Absent()) {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the firmware boot certificates do not match the configured trust")
	}
	if boot.Trust == TrustEnrolled {
		switch waiting, err := rootRemovalWaits(work, boot.RootSHA256, settings.PowerState, k.now); {
		case err != nil:
			return diagRecord{}, err
		case waiting:
			return diagRecord{}, refuse(ReasonUnsupportedTarget, "an earlier install asked the BMC to remove the boot root, and the BMC does that at the server's next boot. "+bootOnceFirst+", then enroll the boot root if it is gone and run the diagnostic again")
		}
	}
	digest, err := boot.Evidence.LoaderDigest(ctx)
	if err != nil {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the boot service is unreachable or failed TLS verification")
	}
	if digest != boot.LoaderDigest {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the boot service serves another loader")
	}
	baseline, err := boot.Evidence.Deliveries(ctx)
	if err != nil || baseline.LoaderSHA256 != boot.LoaderDigest {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the boot service evidence is unavailable")
	}
	var macs []string
	if evidence.Hardware != nil {
		for _, nic := range evidence.Hardware.Interfaces {
			if nic.MACAddress != "" && len(macs) < 8 {
				macs = append(macs, strings.ToLower(nic.MACAddress))
			}
		}
	}
	if len(macs) == 0 {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the server reports no NIC MAC addresses")
	}
	// The diagnostic changes no firmware setting: it reads whether firmware
	// can HTTP boot and refuses when it cannot. An HTTPS install or burn-in
	// prepares the firmware.
	options, err := connection.BMC.BootOptions(ctx, connection.System)
	switch {
	case errors.Is(err, redfish.ErrUnsupported):
	case err != nil:
		return diagRecord{}, fmt.Errorf("the boot options could not be read: %w", err)
	case redfish.DevicePathsReported(options) && !redfish.HTTPBootOption(options, macs):
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the firmware lists no UEFI HTTP boot over IPv4 for the server's NICs, so HTTP boot is off in its BIOS settings; "+
			"the diagnostic changes no firmware setting, and an HTTPS install or burn-in turns it on")
	}
	if incomplete, err := connection.BMC.BootCertificatesIncomplete(ctx, connection.System); err != nil {
		return diagRecord{}, fmt.Errorf("the firmware boot certificates could not be read: %w", err)
	} else if incomplete {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "the BMC reports a boot certificate the firmware has not taken yet (CertificateDataIncomplete), which it takes at its next power-on self test")
	}
	secureBoot, err := connection.BMC.SecureBoot(ctx, connection.System)
	if err != nil {
		return diagRecord{}, fmt.Errorf("the Secure Boot state could not be read: %w", err)
	}
	if secureBoot == redfish.SecureBootEnabled {
		return diagRecord{}, refuse(ReasonUnsupportedTarget, "Secure Boot is on; firmware would refuse the unsigned diagnostic loader")
	}
	style := redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model)
	if settings.URIState == redfish.URIEmpty {
		style = redfish.ClearWithEmptyString
	}
	return diagRecord{Enabled: settings.OverrideEnabled, Target: settings.OverrideTarget, Mode: settings.OverrideMode, URIState: settings.URIState,
		BootNext: settings.BootNext, BootOrder: settings.BootOrder, Style: style, Power: settings.PowerState, Instance: baseline.Instance, Next: baseline.Next,
		MACs: macs, Serial: evidence.SerialNumber, UUID: evidence.SystemUUID, SecureBoot: secureBoot}, nil
}

// runHTTPSBoot boots the server once from the HTTPS endpoint and restores
// its boot settings. The verdict is about delivery only; the commissioning
// result is always Failed so it cannot make the Device Prepared.
func (k Commissioning) runHTTPSBoot(ctx context.Context, work *site.Work, spec ops.DeviceCommissioningSpec) (any, error) {
	evidence := ops.CommissioningEvidence{Plan: spec.Plan.ApprovedPlanReference, BMCPublicKeySHA256: work.Snapshot.BMCPublicKeySHA256}
	entry, recorded, err := journalEntry(work, "diag-record")
	if err != nil {
		return nil, err
	}
	var record diagRecord
	recordStep := func(record diagRecord) site.Step {
		return site.Step{Name: "diag-record", Payload: record, Send: func(context.Context) error { return nil },
			Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }}
	}
	if recorded {
		// The payload is journaled with the intent, before anything is
		// sent, so an intent alone still holds the whole record.
		if json.Unmarshal(entry.Payload, &record) != nil || record.Instance == "" || len(record.MACs) == 0 {
			return nil, &site.Cause{Message: "the diagnostic record is unreadable; restore cannot be exact"}
		}
		if entry.State != site.StepDone {
			if err := work.Step(ctx, recordStep(record)); err != nil {
				return nil, err
			}
		}
	} else {
		inspected, phase, mismatches, err := k.preflight(ctx, work, spec)
		if err != nil {
			return nil, err
		}
		if len(mismatches) > 0 {
			inspected.Result, inspected.FailedPhase, inspected.Mismatches = ops.CommissioningFailed, phase, bound(mismatches)
			return fit(inspected), nil
		}
		if record, err = k.prepareHTTPSBoot(ctx, work, inspected); err != nil {
			return nil, err
		}
		if err := work.Step(ctx, recordStep(record)); err != nil {
			return nil, err
		}
	}
	evidence.SerialNumber, evidence.SystemUUID = record.Serial, record.UUID

	correlation, consumed, effectErr := k.httpsBootEffects(ctx, work, record)
	var unsent *armUnsent
	if errors.As(effectErr, &unsent) {
		return nil, &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: unsent.message}
	}
	restoreCtx := ctx
	if ctx.Err() != nil {
		if !site.DeadlinePassed(ctx) {
			// The worker is being stopped; its replacement resumes and
			// restores from the journal.
			return nil, context.Cause(ctx)
		}
		var cancel context.CancelFunc
		restoreCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Minute+k.HTTPSBoot.settle())
		defer cancel()
	}
	restored, settled, restoreErr := k.restoreHTTPSBoot(restoreCtx, work, record)
	switch {
	case restoreErr != nil:
		return nil, unproven("the boot settings restore is unverified", restoreErr)
	case effectErr != nil:
		return nil, effectErr
	case correlation.Lost:
		return nil, &site.Cause{Message: "the boot service lost its delivery records; the delivery is unknown"}
	}
	startedAt, _ := work.JournaledAt("diag-power-on")
	completedAt := k.now()
	result, mismatch := ops.BurnInFailed, "no complete loader delivery and marker from the server within the bound"
	if correlation.Delivered() {
		result, completedAt, mismatch = ops.BurnInPassed, correlation.MarkerAt, "diagnostic only: the HTTPS boot was delivered and the settings restored; this is not a commissioning"
	} else if !correlation.LoaderAt.IsZero() {
		mismatch = "the loader was delivered but its marker never arrived within the bound"
	} else if k.HTTPSBoot.Trust == TrustEnrolled {
		if certificates, err := conn(work).BMC.BootCertificates(restoreCtx, conn(work).System); err == nil {
			if root, err := redfish.FindBootRoot(certificates, k.HTTPSBoot.RootPEM); err == nil && root.Absent() {
				mismatch += "; " + rootDroppedAtBoot + "; enroll it and run the diagnostic again"
			}
		}
	}
	report := &ops.HTTPSBootEvidence{BootURI: k.HTTPSBoot.BootURL.URL, SourceAddress: k.HTTPSBoot.Source.String(), LoaderBytes: correlation.LoaderBytes, MarkerMAC: correlation.MarkerMAC,
		OriginalURI: string(record.URIState), RestoredURI: string(restored.URIState), Restored: true, OverrideConsumed: consumed,
		SettledReads: settled.reads, PowerAfter: settled.power, SecureBoot: record.SecureBoot, SecureBootAfter: settled.secureBoot}
	if !correlation.LoaderAt.IsZero() {
		at := metaNow(correlation.LoaderAt)
		report.LoaderDeliveredAt = &at
	}
	if !correlation.MarkerAt.IsZero() {
		at := metaNow(correlation.MarkerAt)
		report.MarkerAt = &at
	}
	evidence.BurnIn = &ops.BurnInEvidence{Method: ops.HTTPSBootDiagnostic, WorkloadDigest: spec.Plan.Content.BurnIn.Image.Digest, Result: result,
		StartedAt: metaNow(startedAt), CompletedAt: metaNow(completedAt), HTTPSBoot: report}
	for _, name := range custody.HTTPSBootDiagnosticSteps {
		at, ok := work.JournaledAt(name)
		if !ok {
			return nil, &site.Cause{Message: "the diagnostic journal is incomplete"}
		}
		evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
	}
	evidence.Result, evidence.FailedPhase, evidence.Mismatches = ops.CommissioningFailed, ops.PhaseBurnIn, []string{mismatch}
	return fit(evidence), nil
}

// armUnsent is an arm that the journal and the BMC show never applied.
type armUnsent struct{ message string }

func (a *armUnsent) Error() string { return a.message }

// ownedByDiagnostic reports settings this diagnostic armed: its URI with its
// one-time UefiHttp override, still pending or consumed by firmware. Anything
// else belongs to someone else and is never written.
func ownedByDiagnostic(b redfish.BootSettings, uri string) bool {
	return b.URIState == redfish.URIValue && b.URI == uri && ownedOverride(b)
}

// ownedOverride reports a one-time UefiHttp override, pending or consumed by
// firmware, in UEFI mode or in none: a BMC may report no mode, and the URI
// the caller matches is what proves the override is the operation's. Only
// the arm's own read-back requires UEFI. A consumed override keeps its
// target on some BMCs and goes back to None, Cd, Pxe or Hdd on others.
func ownedOverride(b redfish.BootSettings) bool {
	if b.OverrideMode != "UEFI" && b.OverrideMode != "" {
		return false
	}
	switch b.OverrideEnabled {
	case "Once":
		return b.OverrideTarget == "UefiHttp"
	case "Disabled":
		return slices.Contains([]string{"UefiHttp", "None", "", "Cd", "Pxe", "Hdd"}, b.OverrideTarget)
	}
	return false
}

// httpsBootEffects arms the boot, shuts the server down gracefully, powers
// it on once and waits for the delivery. Every effect is journaled before it
// is sent and is never sent twice, except a power on the BMC answered with
// HTTP 503: a step found journaled but not done is
// observed, and one that cannot be shown done is unknown.
func (k Commissioning) httpsBootEffects(ctx context.Context, work *site.Work, record diagRecord) (httpsboot.Correlation, bool, error) {
	boot, connection := k.HTTPSBoot, conn(work)
	armed := func(b redfish.BootSettings) bool {
		return b.OverrideEnabled == "Once" && b.OverrideTarget == "UefiHttp" && b.OverrideMode == "UEFI" && b.URIState == redfish.URIValue && b.URI == boot.BootURL.URL
	}
	err := work.Step(ctx, site.Step{Name: "diag-arm", Payload: boot.BootURL.URL,
		Send: func(ctx context.Context) error {
			return connection.BMC.SetHTTPBootOnce(ctx, connection.System, boot.BootURL.URL, func(b redfish.BootSettings) bool { return unchanged(b, record) })
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && armed(settings), err
		}})
	if err != nil {
		if _, intended, _ := journalEntry(work, "diag-power-on"); intended {
			return httpsboot.Correlation{}, false, unproven("the HTTP boot arm could not be shown applied", err)
		}
		var status redfish.Status
		switch {
		case errors.Is(err, redfish.ErrBootChanged):
			return httpsboot.Correlation{}, false, &armUnsent{"the boot settings changed after they were recorded; nothing was sent and they were left in place"}
		case errors.Is(err, redfish.ErrUnguarded):
			return httpsboot.Correlation{}, false, &armUnsent{"the BMC reports no ETag, so the arm could not be made conditional; nothing was sent"}
		case errors.Is(err, redfish.ErrPrecondition):
			return httpsboot.Correlation{}, false, &armUnsent{"the boot settings changed between the guarded read and the arm; the BMC applied nothing and they were left in place"}
		case errors.As(err, &status) && status.Code >= 400 && status.Code < 500:
			if settings, readErr := connection.BMC.BootSettings(ctx, connection.System); readErr == nil && unchanged(settings, record) {
				return httpsboot.Correlation{}, false, &armUnsent{"the BMC rejected the HTTP boot override; nothing was applied"}
			}
		}
		return httpsboot.Correlation{}, false, unproven("the HTTP boot arm was sent and its outcome is unknown", err)
	}
	if err := work.Step(ctx, site.Step{Name: "diag-shutdown", Payload: record.Power,
		Send: func(ctx context.Context) error { return k.gracefulShutdown(ctx, work) },
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			power, err := connection.Observe(ctx)
			return err == nil && power.State == "Off", err
		}}); err != nil {
		return httpsboot.Correlation{}, false, unproven("the graceful shutdown was sent and Off was not observed", err)
	}
	sentAt := k.now().UTC()
	if entry, intended, err := journalEntry(work, "diag-power-on"); err != nil {
		return httpsboot.Correlation{}, false, err
	} else if intended {
		var payload powerOnPayload
		if json.Unmarshal(entry.Payload, &payload) == nil && !payload.SentAt.IsZero() {
			sentAt = payload.SentAt
		}
	}
	if err := work.Step(ctx, site.Step{Name: "diag-power-on", Payload: powerOnPayload{SentAt: sentAt},
		Send: func(ctx context.Context) error {
			poll, _, _, _ := k.durations()
			if begun, err := sendPowerOn(ctx, work, k.now, poll, nil, func(ctx context.Context) (powerOnCheck, error) {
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
				case !armed(settings):
					return powerOnWait, &site.Cause{Message: "the BMC no longer shows the diagnostic's boot override"}
				}
				return powerOnResend, nil
			}); err != nil || begun {
				return err
			}
			outage := k.readOutage()
			for {
				power, err := connection.Observe(ctx)
				switch {
				case !outage.passing(err):
					return err
				case err == nil && power.State == "Off":
					return errors.New("power on not observed")
				case err == nil:
					return nil
				}
				if err := sleep(ctx, poll); err != nil {
					return err
				}
			}
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			power, err := connection.Observe(ctx)
			if err != nil {
				return false, err
			}
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return power.State != "Off" || (err == nil && settings.OverrideEnabled != "Once"), nil
		}}); err != nil {
		return httpsboot.Correlation{}, false, unproven("the power on was sent and was not observed", err)
	}
	return k.awaitDelivery(ctx, work, record, sentAt)
}

// awaitDelivery polls the boot service until this boot's loader and marker
// arrive or the plan's bound passes. Records before the baseline, from
// another source or for a MAC the server does not report are not this
// boot's.
func (k Commissioning) awaitDelivery(ctx context.Context, work *site.Work, record diagRecord, sentAt time.Time) (httpsboot.Correlation, bool, error) {
	boot, connection := k.HTTPSBoot, conn(work)
	spec, err := commissioningSpec(work)
	if err != nil {
		return httpsboot.Correlation{}, false, err
	}
	deadline := sentAt.Add(spec.Plan.Content.BurnIn.Duration.Duration)
	baseline := httpsboot.Snapshot{Instance: record.Instance, Next: record.Next}
	notBefore := sentAt.Add(-5 * time.Second)
	poll, _, _, _ := k.durations()
	var correlation httpsboot.Correlation
	read := false
	for {
		snapshot, err := boot.Evidence.Deliveries(ctx)
		if err == nil {
			read = true
			correlation = httpsboot.Correlate(baseline, snapshot, boot.Source, record.MACs, notBefore)
			if correlation.Delivered() || correlation.Lost {
				break
			}
		}
		if !k.now().Before(deadline) {
			break
		}
		if err := sleep(ctx, poll); err != nil {
			return correlation, false, err
		}
	}
	if !read {
		return correlation, false, &site.Cause{Message: "the boot service evidence was never readable after power on"}
	}
	// After a restore was sent, a read cannot show what firmware did.
	if _, restoring, err := journalEntry(work, "diag-restore"); err != nil || restoring {
		return correlation, false, err
	}
	// Firmware writes the consumed override back on its own schedule, so the
	// restore waits for it, up to the bound, rather than racing it.
	outage := k.readOutage()
	for {
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		unread := &site.Cause{Message: "the boot settings could not be read after the boot", Err: err}
		if !outage.passing(err) {
			return correlation, false, unread
		}
		if err == nil && settings.OverrideEnabled != "Once" {
			return correlation, true, nil
		}
		// The bound may have passed while the delivery was awaited, so a
		// failed read is made again past it, for as long as the outage may
		// last.
		if err == nil && !k.now().Before(deadline) {
			return correlation, false, nil
		}
		if err := sleep(ctx, poll); err != nil {
			return correlation, false, err
		}
	}
}

func unchanged(settings redfish.BootSettings, record diagRecord) bool {
	return settings.OverrideEnabled == record.Enabled && settings.OverrideTarget == record.Target && settings.OverrideMode == record.Mode &&
		settings.URIState == record.URIState && settings.BootNext == record.BootNext && slices.Equal(settings.BootOrder, record.BootOrder)
}

type settledBoot struct {
	reads      int
	power      string
	secureBoot string
}

// restoreHTTPSBoot clears the override and the URI with one PATCH guarded
// by the ETag of a read that still shows this diagnostic's own settings. It
// sends nothing when no override or URI is pending, and refuses to write
// over settings someone else changed. It then re-reads the settings until
// they have read back as restored, with BootOrder and BootNext byte for byte
// as recorded, for the settle window. A mismatch is reported, never repaired
// with further writes.
func (k Commissioning) restoreHTTPSBoot(ctx context.Context, work *site.Work, record diagRecord) (redfish.BootSettings, settledBoot, error) {
	connection, url := conn(work), k.HTTPSBoot.BootURL.URL
	err := work.Step(ctx, site.Step{Name: "diag-restore", Payload: string(record.Style),
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				return err
			}
			if redfish.Cleared(settings) {
				return nil
			}
			return connection.BMC.ClearHTTPBoot(ctx, connection.System, record.Style, func(b redfish.BootSettings) bool { return ownedByDiagnostic(b, url) })
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && redfish.Cleared(settings), err
		}})
	var status redfish.Status
	switch {
	case errors.As(err, &status) && status.Code == http.StatusBadRequest:
		return redfish.BootSettings{}, settledBoot{}, &site.Cause{Message: "the BMC rejected the restore; the override may still be armed", Err: err}
	case errors.Is(err, redfish.ErrBootChanged), errors.Is(err, redfish.ErrPrecondition):
		return redfish.BootSettings{}, settledBoot{}, &site.Cause{Message: "someone else changed the boot settings after the arm; they were left in place and not restored", Err: err}
	case errors.Is(err, redfish.ErrUnguarded):
		return redfish.BootSettings{}, settledBoot{}, &site.Cause{Message: "the BMC stopped reporting an ETag; the restore was not sent", Err: err}
	case err != nil:
		return redfish.BootSettings{}, settledBoot{}, &site.Cause{Message: "the restore was sent and its outcome is unknown", Err: err}
	}
	poll, _, _, _ := k.durations()
	outage := k.readOutage()
	end := k.now().Add(k.HTTPSBoot.settle())
	limit := end.Add(k.HTTPSBoot.settle() + outage.within)
	var settled settledBoot
	var settings redfish.BootSettings
	gap, restarted := false, false
	for {
		settings, err = connection.BMC.BootSettings(ctx, connection.System)
		if !outage.passing(err) || (err != nil && !k.now().Before(limit)) {
			return redfish.BootSettings{}, settled, &site.Cause{Message: "the boot settings could not be read while the restore settled", Err: err}
		}
		if err != nil {
			gap = true
			if err := sleep(ctx, poll); err != nil {
				return redfish.BootSettings{}, settled, err
			}
			continue
		}
		// Nothing was read in a gap, so the settle window starts again after
		// the first one. A later gap does not restart it.
		if gap && !restarted {
			restarted, settled.reads, end = true, 0, k.now().Add(k.HTTPSBoot.settle())
		}
		settled.reads++
		if !redfish.Cleared(settings) || settings.BootNext != record.BootNext || !slices.Equal(settings.BootOrder, record.BootOrder) {
			return settings, settled, &site.Cause{Message: "the boot settings after the restore differ from the record; BootOrder, BootNext or the override changed"}
		}
		if settled.reads >= 2 && !k.now().Before(end) {
			break
		}
		if err := sleep(ctx, poll); err != nil {
			return settings, settled, err
		}
	}
	settled.power = settings.PowerState
	if settled.secureBoot, err = connection.BMC.SecureBoot(ctx, connection.System); err != nil {
		return settings, settled, &site.Cause{Message: "the Secure Boot state could not be read after the restore", Err: err}
	}
	return settings, settled, nil
}

func (worker Commissioning) gracefulShutdown(ctx context.Context, work *site.Work) error {
	bound := worker.PowerOffBound
	if bound <= 0 {
		bound = defaultPowerOffBound
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	connection := conn(work)
	power, err := connection.Observe(ctx)
	if err != nil || power.State == "Off" {
		return err
	}
	if power.State != "On" {
		return errors.New("unexpected power state before graceful shutdown")
	}
	err = connection.Reset(ctx, "GracefulShutdown")
	if errors.Is(err, redfish.ErrUnauthorized) || errors.Is(err, redfish.ErrUnsupported) {
		return err
	}
	poll, _, _, _ := worker.durations()
	outage := worker.readOutage()
	for {
		power, err = connection.Observe(ctx)
		if !outage.passing(err) || (err == nil && power.State == "Off") {
			return err
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}
