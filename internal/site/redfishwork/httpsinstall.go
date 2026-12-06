package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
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

// InstallEndpoint is the central HTTPS boot endpoint as the install worker
// uses it: the install windows on its evidence port and the digest of the
// loader it serves.
type InstallEndpoint interface {
	httpsboot.WindowAPI
	LoaderDigest(context.Context) (string, error)
}

// HTTPSInstall is the staff DeviceInstallation worker of a hardware site. It
// boots the server once from the central HTTPS boot endpoint into the
// installer, restores the boot settings, boots the installed OS from its
// disk and succeeds only on that OS's first-boot report.
type HTTPSInstall struct {
	// BootURL is the loader URL the BMC stores for the one-time boot.
	BootURL httpsboot.BootURL
	// LoaderDigest and InstallerDigest are the sha256:<hex> digests of the
	// loader and of the installer's SHA256SUMS the endpoint must serve.
	LoaderDigest    string
	InstallerDigest string
	// RootPEM is the boot root. Firmware must hold it in Boot.Certificates,
	// and the installer and the installed OS trust only it.
	RootPEM    string
	RootSHA256 string
	Endpoint   InstallEndpoint
	// Sources is each opted-in Device's address, as the endpoint sees its
	// firmware, installer and installed OS. A Device absent from it is not
	// installed here.
	Sources map[string]netip.Addr
	// Poll is how often the worker reads the endpoint and the BMC while it
	// waits. It defaults to httpsboot.WindowPollInterval.
	Poll time.Duration
	// Settle is how long the restored boot settings must keep reading back
	// as restored. It defaults to one minute.
	Settle time.Duration
	// OffGrace bounds how long the server may stay off before the installer
	// reports the disk written. It defaults to 30 seconds.
	OffGrace time.Duration
	Now      func() time.Time
}

var _ site.Kind = HTTPSInstall{}

// The install's journaled steps, in order. There are never more than eight.
const (
	stepInstallRecord   = "install-record"
	stepInstallWindow   = "install-window"
	stepInstallArm      = "install-arm"
	stepInstallPowerOn  = "install-power-on"
	stepInstallRestore  = "install-restore"
	stepDiskPowerOn     = "disk-power-on"
	stepReportVerified  = "install-report-verified"
	stepInstallClose    = "install-close"
	installWindowRecord = "httpsinstall"
)

// HTTPSInstallSteps are every step the install journals.
var HTTPSInstallSteps = []string{stepInstallRecord, stepInstallWindow, stepInstallArm, stepInstallPowerOn, stepInstallRestore, stepDiskPowerOn, stepReportVerified, stepInstallClose}

// installEvidenceSteps are the steps a success records as evidence.
var installEvidenceSteps = HTTPSInstallSteps[1:]

func (k HTTPSInstall) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

func (k HTTPSInstall) poll() time.Duration {
	if k.Poll > 0 {
		return k.Poll
	}
	return httpsboot.WindowPollInterval
}

func (k HTTPSInstall) settle() time.Duration {
	if k.Settle > 0 {
		return k.Settle
	}
	return time.Minute
}

func (k HTTPSInstall) offGrace() time.Duration {
	if k.OffGrace > 0 {
		return k.OffGrace
	}
	return 30 * time.Second
}

// installPlan is what the admitted inputs and the site's enrollment say the
// install is.
type installPlan struct {
	key         string
	source      netip.Addr
	serial      string
	imageURL    string
	imageDigest string
	systemUUID  string
	bootMAC     string
}

func (p installPlan) expectation() httpsboot.ReportExpectation {
	return httpsboot.ReportExpectation{SystemUUID: p.systemUUID, RootDiskSerial: p.serial, ImageDigest: p.imageDigest}
}

func unsupported(message string) *custody.Refusal {
	return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: message}
}

// plan checks the inputs and the site's configuration for this Device. It
// reads nothing from the server or the endpoint.
func (k HTTPSInstall) plan(work *site.Work) (installPlan, *custody.Refusal) {
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return installPlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceInstallation spec"}
	}
	if k.Endpoint == nil || !k.BootURL.Addr.Is4() || k.LoaderDigest == "" || k.InstallerDigest == "" || len(k.RootSHA256) != 64 || k.RootPEM == "" {
		return installPlan{}, unsupported("this site serves no HTTPS install")
	}
	if spec.Authority.ServiceRequest == nil {
		return installPlan{}, unsupported("this site's HTTPS install runs only staff installations")
	}
	source, ok := k.Sources[work.Device]
	if !ok {
		return installPlan{}, unsupported("the site's enrollment does not opt the Device into HTTPS install")
	}
	if refusal := custody.OnlyNetworkBoot(spec.Delivery); refusal != nil {
		return installPlan{}, refusal
	}
	if refusal := custody.NoBootNetwork(spec.BootNetwork); refusal != nil {
		return installPlan{}, refusal
	}
	if spec.Bootstrap != nil {
		return installPlan{}, &custody.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: "a staff installation carries no bootstrap data"}
	}
	if !slices.Equal(spec.Image.FirmwareModes, []string{httpsboot.BootModeUEFI}) {
		return installPlan{}, &custody.Refusal{Reason: custody.ReasonImageIncompatible, Message: "a staff installation's image lists exactly the UEFI firmware mode"}
	}
	if spec.Image.Digest != k.InstallerDigest {
		return installPlan{}, unsupported("the site's boot endpoint serves another installer")
	}
	serial, err := custody.ServiceInstallSerial(spec)
	if err != nil {
		return installPlan{}, &custody.Refusal{Reason: ReasonTargetDisks, Message: "the installation does not name one target disk by serial"}
	}
	imageURL, imageDigest, err := custody.ServiceInstallImage(spec)
	if err != nil {
		return installPlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the installation does not list one pinned https os image"}
	}
	bootMAC, err := httpsboot.CanonicalMAC(work.Snapshot.BootMACAddress)
	if err != nil {
		return installPlan{}, unsupported("the admission snapshot records no boot NIC MAC")
	}
	return installPlan{key: httpsboot.WindowKey(work.Key()), source: source, serial: serial, imageURL: imageURL, imageDigest: imageDigest,
		systemUUID: strings.ToLower(work.Snapshot.SystemUUID), bootMAC: bootMAC}, nil
}

func (k HTTPSInstall) Check(_ context.Context, work *site.Work) *custody.Refusal {
	connection := conn(work)
	if connection == nil {
		return unsupported("this site does not reach the server over Redfish")
	}
	if _, refusal := k.plan(work); refusal != nil {
		return refusal
	}
	system := connection.System
	switch {
	case system.BootMode != httpsboot.BootModeUEFI:
		return &custody.Refusal{Reason: custody.ReasonImageIncompatible, Message: "the server does not boot in UEFI mode"}
	case !contains(system.BootTargets, "UefiHttp") || !system.OffersOnce():
		return unsupported("the system does not offer a one-time UEFI HTTP boot")
	case !contains(system.ResetTypes, "On"):
		return unsupported("the system does not offer power on")
	}
	return nil
}

// installRecord is journaled before the first effect: the boot settings to
// restore and the MACs the window serves. It holds no secret.
type installRecord struct {
	Enabled   string             `json:"e"`
	Target    string             `json:"t"`
	Mode      string             `json:"m"`
	URIState  redfish.URIState   `json:"u"`
	BootNext  string             `json:"n"`
	BootOrder []string           `json:"o"`
	Style     redfish.ClearStyle `json:"c"`
	MACs      []string           `json:"a"`
}

// installWindow is the store record of the operation's window: the open
// request, with the report token, and the endpoint instance that opened it.
// It is dropped when the window closes.
type installWindow struct {
	Request  httpsboot.OpenRequest `json:"request"`
	Instance string                `json:"instance,omitempty"`
}

func (k HTTPSInstall) Run(ctx context.Context, work *site.Work) (evidence any, err error) {
	plan, refusal := k.plan(work)
	if refusal != nil {
		return nil, refusal
	}
	record, err := k.record(ctx, work, plan)
	if err != nil {
		return nil, err
	}
	windowRefused := false
	defer func() {
		// Every failure after the window was requested tries to undo: close
		// the window and clear a boot override that is still this install's.
		// It never changes power. A worker stopped from outside leaves
		// everything for its replacement.
		if err == nil || windowRefused || (ctx.Err() != nil && !site.DeadlinePassed(ctx)) {
			return
		}
		if _, requested, _ := journalEntry(work, stepInstallWindow); !requested {
			return
		}
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		var refusal *custody.Refusal
		k.undo(undo, work, plan, record, !errors.As(err, &refusal))
	}()
	window, closed, err := k.window(ctx, work, plan, record)
	if err != nil {
		var refusal *custody.Refusal
		windowRefused = errors.As(err, &refusal)
		return nil, err
	}
	if !closed {
		if err := k.install(ctx, work, plan, record, window); err != nil {
			return nil, err
		}
		if err := work.Step(ctx, k.closeStep(plan)); err != nil {
			return nil, unproven("the install window could not be closed", err)
		}
	}
	if err := work.Store().DeleteRecord(work.Device, installWindowRecord, work.Key()); err != nil {
		return nil, err
	}
	return k.evidence(work)
}

func (k HTTPSInstall) evidence(work *site.Work) (any, error) {
	entry, verified, err := journalEntry(work, stepReportVerified)
	if err != nil {
		return nil, err
	}
	var first ops.FirstBootEvidence
	if !verified || entry.State != site.StepDone || json.Unmarshal(entry.Payload, &first) != nil {
		return nil, &site.Cause{Message: "the install journal holds no verified first-boot report"}
	}
	evidence := ops.InstallationEvidence{FirstBoot: &first}
	for _, name := range installEvidenceSteps {
		at, ok := work.JournaledAt(name)
		if !ok {
			return nil, &site.Cause{Message: "the install journal is incomplete"}
		}
		evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
	}
	return evidence, nil
}

// record journals the restore record before any effect. On a fresh start it
// first asks the endpoint for the operation's window: one that exists means
// an earlier site process, whose journal is gone, may have begun the install,
// so the run is unproven and sends nothing.
func (k HTTPSInstall) record(ctx context.Context, work *site.Work, plan installPlan) (installRecord, error) {
	var record installRecord
	step := func(record installRecord) site.Step {
		return site.Step{Name: stepInstallRecord, Payload: record, Send: func(context.Context) error { return nil },
			Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }}
	}
	entry, recorded, err := journalEntry(work, stepInstallRecord)
	if err != nil {
		return record, err
	}
	if recorded {
		if json.Unmarshal(entry.Payload, &record) != nil || len(record.MACs) == 0 {
			return record, &site.Cause{Message: "the install record is unreadable; the restore cannot be exact"}
		}
		if entry.State != site.StepDone {
			return record, work.Step(ctx, step(record))
		}
		return record, nil
	}
	if _, found, err := k.Endpoint.Window(ctx, plan.key); err != nil {
		return record, unsupported("the boot endpoint is unreachable or failed TLS verification")
	} else if found {
		return record, &site.Cause{Message: "the boot endpoint already holds this operation's install window, so an earlier site process may have begun the install; nothing was sent and the outcome is unknown"}
	}
	if record, err = k.prepare(ctx, work, plan); err != nil {
		return record, err
	}
	return record, work.Step(ctx, step(record))
}

// prepare reads, with GETs only, everything the install needs before its
// first effect, and refuses unless the server is off, nobody else's boot is
// pending, firmware trusts the boot root and the endpoint serves the
// configured loader.
func (k HTTPSInstall) prepare(ctx context.Context, work *site.Work, plan installPlan) (installRecord, error) {
	connection := conn(work)
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	if err != nil {
		return installRecord{}, &site.Cause{Message: "the boot settings could not be read", Err: err}
	}
	switch {
	case settings.PowerState != "Off":
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the server is not powered off; power it off before a staff installation")
	case settings.OverrideMode != httpsboot.BootModeUEFI:
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the system does not boot in UEFI mode")
	case settings.URIState == redfish.URIAbsent:
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the system does not report HttpBootUri")
	case settings.OverrideEnabled != "Disabled" || (settings.OverrideTarget != "None" && settings.OverrideTarget != "") || !settings.CarriesNoURI():
		return installRecord{}, refuse(ReasonUnsupportedTarget, "another boot override or HTTP boot URI is pending")
	case len(settings.AllowedTargets) > 0 && !slices.Contains(settings.AllowedTargets, "UefiHttp"):
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the system does not offer UefiHttp")
	}
	secureBoot, err := connection.BMC.SecureBoot(ctx, connection.System)
	if err != nil {
		return installRecord{}, &site.Cause{Message: "the Secure Boot state could not be read", Err: err}
	}
	if secureBoot == redfish.SecureBootEnabled {
		return installRecord{}, refuse(ReasonUnsupportedTarget, "Secure Boot is on; firmware would refuse the unsigned loader")
	}
	certificates, err := connection.BMC.BootCertificates(ctx, connection.System)
	if err != nil {
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the firmware boot certificates could not be read")
	}
	if !slices.ContainsFunc(certificates, func(c redfish.BootCertificate) bool { return c.SHA256 == k.RootSHA256 }) {
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the firmware boot certificates do not hold the boot root")
	}
	digest, err := k.Endpoint.LoaderDigest(ctx)
	if err != nil {
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the boot endpoint is unreachable or failed TLS verification")
	}
	if digest != k.LoaderDigest {
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the boot endpoint serves another loader")
	}
	macs := []string{plan.bootMAC}
	if hardware, err := connection.BMC.Hardware(ctx, connection.System); err == nil {
		for _, nic := range hardware.Interfaces {
			if canonical, err := httpsboot.CanonicalMAC(nic.MACAddress); err == nil && !slices.Contains(macs, canonical) && len(macs) < httpsboot.MaxWindowMACs {
				macs = append(macs, canonical)
			}
		}
	}
	style := redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model)
	if settings.URIState == redfish.URIEmpty {
		style = redfish.ClearWithEmptyString
	}
	return installRecord{Enabled: settings.OverrideEnabled, Target: settings.OverrideTarget, Mode: settings.OverrideMode, URIState: settings.URIState,
		BootNext: settings.BootNext, BootOrder: settings.BootOrder, Style: style, MACs: macs}, nil
}

func (r installRecord) unchanged(settings redfish.BootSettings) bool {
	return settings.OverrideEnabled == r.Enabled && settings.OverrideTarget == r.Target && settings.OverrideMode == r.Mode &&
		settings.URIState == r.URIState && settings.BootNext == r.BootNext && slices.Equal(settings.BootOrder, r.BootOrder)
}

func ownWindow(work *site.Work, status httpsboot.WindowStatus) bool {
	return status.Operation == work.Key() && status.Fence == work.Fence
}

// window renders the installer's config with a fresh report token and stores
// it, with the open request, under the stored fence before anything is sent;
// then it opens the window as a journaled step. It reports closed when an
// earlier run of this assignment already closed the window.
func (k HTTPSInstall) window(ctx context.Context, work *site.Work, plan installPlan, record installRecord) (installWindow, bool, error) {
	store := work.Store()
	var window installWindow
	found, err := store.GetRecord(work.Device, installWindowRecord, work.Key(), &window)
	if err != nil {
		return window, false, err
	}
	if !found {
		if _, requested, err := journalEntry(work, stepInstallWindow); err != nil {
			return window, false, err
		} else if requested {
			if work.Journaled(stepInstallClose) {
				return window, true, nil
			}
			return window, false, &site.Cause{Message: "the install window's record is gone; the install's outcome is unknown"}
		}
		token, err := httpsboot.NewSecret()
		if err != nil {
			return window, false, err
		}
		config := httpsboot.InstallConfig{Version: httpsboot.InstallConfigVersion, Operation: plan.key, SystemUUID: plan.systemUUID,
			TargetDisk: httpsboot.TargetDiskConfig{Serial: plan.serial, MinBytes: httpsboot.DefaultMinDiskBytes},
			Image:      httpsboot.ImageConfig{URL: plan.imageURL, Digest: plan.imageDigest},
			Report:     httpsboot.ReportConfig{URL: httpsboot.ReportURL(k.BootURL.Addr, plan.key), Token: token}, TrustPEM: k.RootPEM}
		now := k.now()
		window.Request = httpsboot.OpenRequest{Device: work.Device, Operation: work.Key(), Fence: work.Fence, Source: plan.source.String(), MACs: record.MACs,
			InstallerDigest: k.InstallerDigest, FetchExpires: minTime(now.Add(httpsboot.InstallFetchWindow), work.Deadline).UTC(), ReportExpires: work.Deadline.UTC(), Config: config}
		if err := window.Request.Validate(plan.key); err != nil {
			return window, false, &custody.Refusal{Reason: ReasonInputs, Message: "the install window request does not validate"}
		}
		if err := store.PutRecord(work.Device, work.Fence, installWindowRecord, work.Key(), window); err != nil {
			return window, false, err
		}
	}
	keep := func(status httpsboot.WindowStatus) error {
		if !ownWindow(work, status) {
			return errors.New("the endpoint answered with another operation's window")
		}
		window.Instance = status.Instance
		return store.PutRecord(work.Device, work.Fence, installWindowRecord, work.Key(), window)
	}
	err = work.Step(ctx, site.Step{Name: stepInstallWindow,
		Send: func(ctx context.Context) error {
			status, err := k.Endpoint.OpenWindow(ctx, plan.key, window.Request)
			if err != nil {
				return err
			}
			return keep(status)
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			status, found, err := k.Endpoint.Window(ctx, plan.key)
			if err != nil || !found || !ownWindow(work, status) {
				return false, err
			}
			return true, keep(status)
		}})
	var message string
	switch {
	case err == nil:
		if window.Instance == "" {
			return window, false, &site.Cause{Message: "the install window's endpoint instance is not recorded"}
		}
		return window, false, nil
	case errors.Is(err, httpsboot.ErrWindowConflict):
		message = "the boot endpoint refused the install window: another window holds the key, source or Device, it serves another installer, or it has no room"
	case errors.Is(err, httpsboot.ErrWindowDenied):
		message = "the boot endpoint refused the site's token or address for the install window"
	case errors.Is(err, httpsboot.ErrWindowInvalid):
		message = "the boot endpoint found the install window request invalid"
	default:
		return window, false, unproven("the install window was requested and its outcome is unknown", err)
	}
	// The endpoint changed nothing: drop the report token now.
	if deleteErr := store.DeleteRecord(work.Device, installWindowRecord, work.Key()); deleteErr != nil {
		return window, false, errors.Join(err, deleteErr)
	}
	return window, false, &custody.Refusal{Reason: custody.ReasonMediaWindowRefused, Message: message}
}

// install arms the one-time HTTPS boot, powers the server on into the
// installer, waits for the disk written and the server off, restores the
// boot settings, powers the server on from its disk and verifies the
// installed OS's first-boot report. Each effect is journaled before it is
// sent and is never sent twice.
func (k HTTPSInstall) install(ctx context.Context, work *site.Work, plan installPlan, record installRecord, window installWindow) error {
	if work.Journaled(stepReportVerified) {
		return nil
	}
	if _, restoring, err := journalEntry(work, stepInstallRestore); err != nil {
		return err
	} else if !restoring {
		if err := k.arm(ctx, work, record); err != nil {
			return err
		}
		if err := k.powerOn(ctx, work, stepInstallPowerOn, plan, window); err != nil {
			return err
		}
		if err := k.awaitInstaller(ctx, work, plan, window); err != nil {
			return err
		}
	}
	if err := k.restore(ctx, work, record); err != nil {
		return unproven("the boot settings restore is unverified", err)
	}
	if err := k.powerOn(ctx, work, stepDiskPowerOn, plan, window); err != nil {
		return err
	}
	first, err := k.awaitReport(ctx, work, plan, window)
	if err != nil {
		return err
	}
	return work.Step(ctx, site.Step{Name: stepReportVerified, Payload: first, Idempotent: true, Send: func(context.Context) error { return nil }})
}

// arm sends one PATCH, conditional on the ETag of a read that still shows the
// recorded settings, arming a one-time UEFI HTTP boot from the loader URL.
func (k HTTPSInstall) arm(ctx context.Context, work *site.Work, record installRecord) error {
	connection, uri := conn(work), k.BootURL.URL
	err := work.Step(ctx, site.Step{Name: stepInstallArm, Payload: uri,
		Send: func(ctx context.Context) error {
			return connection.BMC.SetHTTPBootOnce(ctx, connection.System, uri, record.unchanged)
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && ownedByDiagnostic(settings, uri), err
		}})
	if err == nil {
		return nil
	}
	if _, intended, _ := journalEntry(work, stepInstallPowerOn); intended {
		return unproven("the HTTP boot arm could not be shown applied", err)
	}
	var status redfish.Status
	switch {
	case errors.Is(err, redfish.ErrBootChanged):
		return refuse(ReasonUnsupportedTarget, "the boot settings changed after they were recorded; nothing was sent and they were left in place")
	case errors.Is(err, redfish.ErrUnguarded):
		return refuse(ReasonUnsupportedTarget, "the BMC reports no ETag, so the arm could not be made conditional; nothing was sent")
	case errors.Is(err, redfish.ErrPrecondition):
		return refuse(ReasonUnsupportedTarget, "the boot settings changed between the guarded read and the arm; the BMC applied nothing and they were left in place")
	case errors.As(err, &status) && status.Code >= 400 && status.Code < 500:
		if settings, readErr := connection.BMC.BootSettings(ctx, connection.System); readErr == nil && record.unchanged(settings) {
			return refuse(ReasonUnsupportedTarget, "the BMC rejected the HTTP boot override; nothing was applied")
		}
	}
	return unproven("the HTTP boot arm was sent and its outcome is unknown", err)
}

// powerOn sends one power on and observes it. After a lost response it is
// observed, never sent again: power not off, a consumed override or a
// delivery from the window shows the boot began.
func (k HTTPSInstall) powerOn(ctx context.Context, work *site.Work, name string, plan installPlan, window installWindow) error {
	connection := conn(work)
	sentAt := k.now().UTC()
	if entry, intended, err := journalEntry(work, name); err != nil {
		return err
	} else if intended {
		var payload powerOnPayload
		if json.Unmarshal(entry.Payload, &payload) == nil && !payload.SentAt.IsZero() {
			sentAt = payload.SentAt
		}
	}
	err := work.Step(ctx, site.Step{Name: name, Payload: powerOnPayload{SentAt: sentAt},
		Send: func(ctx context.Context) error {
			if err := connection.Reset(ctx, "On"); err != nil {
				return err
			}
			power, err := connection.Observe(ctx)
			if err == nil && power.State == "Off" && (name == stepDiskPowerOn || power.OverrideEnabled == "Once") {
				err = errors.New("power on not observed")
			}
			return err
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			power, err := connection.Observe(ctx)
			if err != nil {
				return false, err
			}
			if power.State != "Off" {
				return true, nil
			}
			status, found, err := k.Endpoint.Window(ctx, plan.key)
			if err == nil && found && status.Instance == window.Instance {
				if name == stepInstallPowerOn && (power.OverrideEnabled != "Once" || status.Served.Script || status.Installer.State != "") {
					return true, nil
				}
				if name == stepDiskPowerOn && status.Report != nil {
					return true, nil
				}
			}
			return false, nil
		}})
	if err != nil {
		return unproven("the power on was sent and was not observed", err)
	}
	return nil
}

// readWindow reads the window. It reports read false when the endpoint
// could not be read, and fails on a window the endpoint lost or gave to
// another operation.
func (k HTTPSInstall) readWindow(ctx context.Context, work *site.Work, plan installPlan, window installWindow) (httpsboot.WindowStatus, bool, error) {
	status, found, err := k.Endpoint.Window(ctx, plan.key)
	switch {
	case err != nil:
		return status, false, nil
	case !found || status.Instance != window.Instance:
		return status, false, &site.Cause{Message: "the boot endpoint restarted or lost the install window; the install's outcome is unknown"}
	case !ownWindow(work, status):
		return status, false, &site.Cause{Message: "the boot endpoint's window belongs to another operation"}
	}
	return status, true, nil
}

// awaitInstaller waits until the installer reported the disk written and the
// server is off. The installer failing, no config fetched within the fetch
// window, or the server off without the disk written, fails the install.
func (k HTTPSInstall) awaitInstaller(ctx context.Context, work *site.Work, plan installPlan, window installWindow) error {
	connection := conn(work)
	var offSince time.Time
	for {
		power, powerErr := connection.Observe(ctx)
		if errors.Is(powerErr, redfish.ErrIdentity) {
			return &site.Cause{Message: "the BMC reports another system", Err: powerErr}
		}
		status, read, err := k.readWindow(ctx, work, plan, window)
		if err != nil {
			return err
		}
		if read {
			switch {
			case status.Closed:
				return &site.Cause{Message: "the install window closed before the installer finished"}
			case status.Installer.State == httpsboot.InstallerFailed:
				return &site.Cause{Message: "the installer failed before writing the disk: " + installerCode(status.Installer.Code)}
			case !status.Served.Config && !k.now().Before(window.Request.FetchExpires):
				return &site.Cause{Message: "no installer fetched its config within the fetch window; firmware may have refused the loader"}
			}
		}
		if read && powerErr == nil {
			if power.State == "Off" {
				if status.Installer.State == httpsboot.InstallerWritten {
					return nil
				}
				if offSince.IsZero() {
					offSince = k.now()
				}
				if k.now().Sub(offSince) > k.offGrace() {
					return &site.Cause{Message: "the server powered off before the installer reported the disk written"}
				}
			} else {
				offSince = time.Time{}
			}
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
}

func installerCode(code string) string {
	if err := (httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: code}).Validate(); err != nil {
		return "unreported"
	}
	return code
}

// restore clears the override and the URI with one PATCH guarded by the ETag
// of a read that still shows this install's own settings, then re-reads them
// until they have read back as cleared for the settle window. BootOrder and
// BootNext are the installer's to change, so they are not compared.
func (k HTTPSInstall) restore(ctx context.Context, work *site.Work, record installRecord) error {
	connection := conn(work)
	err := work.Step(ctx, k.restoreStep(work, record))
	var status redfish.Status
	switch {
	case errors.As(err, &status) && status.Code == http.StatusBadRequest:
		return &site.Cause{Message: "the BMC rejected the restore; the override may still be armed", Err: err}
	case errors.Is(err, redfish.ErrBootChanged), errors.Is(err, redfish.ErrPrecondition):
		return &site.Cause{Message: "someone else changed the boot settings after the arm; they were left in place and not restored", Err: err}
	case errors.Is(err, redfish.ErrUnguarded):
		return &site.Cause{Message: "the BMC stopped reporting an ETag; the restore was not sent", Err: err}
	case err != nil:
		return &site.Cause{Message: "the restore was sent and its outcome is unknown", Err: err}
	}
	end := k.now().Add(k.settle())
	for reads := 1; ; reads++ {
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		if err != nil {
			return &site.Cause{Message: "the boot settings could not be read while the restore settled", Err: err}
		}
		if !redfish.Cleared(settings) {
			return &site.Cause{Message: "the boot settings did not stay restored; the override or URI came back"}
		}
		if reads >= 2 && !k.now().Before(end) {
			return nil
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
}

func (k HTTPSInstall) restoreStep(work *site.Work, record installRecord) site.Step {
	connection, uri := conn(work), k.BootURL.URL
	return site.Step{Name: stepInstallRestore, Payload: string(record.Style),
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				return err
			}
			if redfish.Cleared(settings) {
				return nil
			}
			return connection.BMC.ClearHTTPBoot(ctx, connection.System, record.Style, func(b redfish.BootSettings) bool { return ownedByDiagnostic(b, uri) })
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && redfish.Cleared(settings), err
		}}
}

// awaitReport waits for the installed OS's first-boot report and verifies it
// against the admitted install: the server, the target disk, the image, UEFI,
// from the Device's source and no second report.
func (k HTTPSInstall) awaitReport(ctx context.Context, work *site.Work, plan installPlan, window installWindow) (ops.FirstBootEvidence, error) {
	for {
		status, read, err := k.readWindow(ctx, work, plan, window)
		if err != nil {
			return ops.FirstBootEvidence{}, err
		}
		if read {
			if report := status.Report; report != nil {
				if err := status.VerifyReport(plan.expectation(), plan.source.String()); err != nil {
					return ops.FirstBootEvidence{}, &site.Cause{Message: "the first-boot report does not prove the install: " + strings.TrimPrefix(err.Error(), "httpsboot: ")}
				}
				return ops.FirstBootEvidence{SystemUUID: report.SystemUUID, RootDiskSerial: report.RootDiskSerial, ImageDigest: report.ImageDigest, BootMode: report.BootMode,
					ReportedAt: metaNow(report.ReceivedAt), From: report.From}, nil
			}
			if status.Closed || !status.ReportOpen {
				return ops.FirstBootEvidence{}, &site.Cause{Message: "the report window closed with no first-boot report"}
			}
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return ops.FirstBootEvidence{}, err
		}
	}
}

func (k HTTPSInstall) closeStep(plan installPlan) site.Step {
	return site.Step{Name: stepInstallClose, Idempotent: true, Send: func(ctx context.Context) error { return k.Endpoint.CloseWindow(ctx, plan.key) }}
}

// undo closes the window and, when the arm may have applied and the restore
// was never requested, clears a boot override that is still this install's.
// It never changes power and never writes over settings someone else
// changed.
func (k HTTPSInstall) undo(ctx context.Context, work *site.Work, plan installPlan, record installRecord, restoreBoot bool) {
	if _, armed, _ := journalEntry(work, stepInstallArm); armed && restoreBoot {
		if _, restoring, _ := journalEntry(work, stepInstallRestore); !restoring {
			_ = work.Step(ctx, k.restoreStep(work, record))
		}
	}
	if work.Step(ctx, k.closeStep(plan)) == nil {
		_ = work.Store().DeleteRecord(work.Device, installWindowRecord, work.Key())
	}
}
