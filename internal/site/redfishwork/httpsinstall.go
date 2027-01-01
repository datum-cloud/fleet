package redfishwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
)

// olderEndpoint words the refusal of an endpoint whose build cannot say
// which loaders it holds. It is made before any effect on the server.
const olderEndpoint = "the boot endpoint runs an older build than this site: it cannot say whether it holds the loader this site's build expects, " +
	"so the endpoint and the site run different builds, and nothing was sent to the server."

// InstallEndpoint is the central HTTPS boot endpoint as the install worker
// uses it: the install windows on its evidence port and whether it holds a
// loader. HoldsLoader answers httpsboot.ErrLoaderImage, which is also
// httpsboot.ErrEndpointUnavailable, when the process that answered does not
// hold the loader with the digest.
type InstallEndpoint interface {
	httpsboot.WindowAPI
	HoldsLoader(ctx context.Context, digest string) error
	// BurnInDigest is the digest of the endpoint's own burn-in image, or ""
	// when it has none or cannot say.
	BurnInDigest(ctx context.Context) (string, error)
}

// HTTPSInstall is the physical DeviceInstallation worker of a hardware site. It
// enrolls the boot root in the server's firmware trust and powers the server
// off when it has to, boots the server once from the central HTTPS boot endpoint into the
// installer, restores the boot settings, boots the installed OS from its
// disk and succeeds only on that OS's first-boot report.
type HTTPSInstall struct {
	// BootURL is the endpoint's public loader URL. The BMC is armed with
	// BootURL.WindowURL of the window's boot secret, never with this URL.
	BootURL httpsboot.BootURL
	// LoaderDigest and InstallerDigest are the sha256:<hex> digests of the
	// loader and of the installer's SHA256SUMS a window is opened for. They
	// are the site build's own: an installation's image names neither. The
	// endpoint must hold both, as its own or as an earlier generation's, so
	// a site one version behind or ahead of the endpoint still installs.
	LoaderDigest    string
	InstallerDigest string
	// RootPEM is the boot root. The worker enrolls it in Boot.Certificates
	// when it is not there, and the installer and the installed OS trust
	// only it.
	RootPEM         string
	RootSHA256      string
	EarlierRootsPEM []string
	Endpoint        InstallEndpoint
	// Refuse, when set, is why this site runs no install and no burn-in:
	// its settings contradict the build it runs, or neither names a
	// digest. Every run is refused with it before a credential is read,
	// so a digest left empty beside it is never compared with anything.
	Refuse string
	// RefuseRootRemoval, when set, is why this site runs no install and no
	// wipe: its earlier boot roots cannot be used. Burn-ins remove no root
	// and still run.
	RefuseRootRemoval string
	// Poll is how often the worker reads the endpoint and the BMC while it
	// waits. It defaults to httpsboot.WindowPollInterval.
	Poll time.Duration
	// PowerPoll is how often the worker reads a powered-on server's power
	// while it waits for the image the server booted. It defaults to six
	// times Poll.
	PowerPoll time.Duration
	// EndpointWait is how long a call the endpoint could not answer is
	// repeated, EndpointRetry apart. They default to 45 and 3 seconds.
	EndpointWait  time.Duration
	EndpointRetry time.Duration
	// Settle is how long the restored boot settings must keep reading back
	// as restored. It defaults to one minute.
	Settle time.Duration
	// OffGrace bounds how long the server may stay off before the installer
	// reports the disk written. It defaults to 30 seconds.
	OffGrace time.Duration
	// ShutdownWait bounds how long a server that was powered on may take to
	// shut down gracefully before the worker forces it off. It defaults to
	// two minutes.
	ShutdownWait time.Duration
	// EnrollObserve bounds how long an accepted enrollment is read back. It
	// defaults to ten seconds.
	EnrollObserve time.Duration
	RemoveWithin  time.Duration
	// RecoverLookup bounds how long a recovery keeps asking an unreachable
	// endpoint for the operation's window. It defaults to
	// installRecoverLookup.
	RecoverLookup time.Duration
	// MinFetch is the least fetch window an install must have left once
	// the server is prepared. It defaults to minInstallFetch.
	MinFetch time.Duration
	// FirmwareApply bounds the wait for firmware to apply the HTTP boot
	// setting after the power on into firmware setup. It defaults to
	// firmwareApply.
	FirmwareApply time.Duration
	// ArmReady bounds the wait, after a power on that arms the server on,
	// for the BMC to show HttpBootUri. It defaults to armReadyWait.
	ArmReady time.Duration
	Now      func() time.Time
	// flow is set by a kind that borrows the install's boot steps.
	flow *bootFlow
}

var (
	_ site.Kind         = HTTPSInstall{}
	_ site.StepReporter = HTTPSInstall{}
)

// reportedStep names the progress step a flow's journaled step begins, for
// the steps every flow shares: the power off before the boot, the window,
// the enrollment, the firmware and the arm, and the power on. Steps that undo
// a failed run name none: Undoing covers them.
func (f bootFlow) reportedStep(journaled string) (string, bool) {
	firmware := f.firmware
	switch {
	case strings.Contains(journaled, "undo"), f.powerReturn != "" && journaled == f.powerReturn, f.orderReturn != "" && strings.HasPrefix(journaled, f.orderReturn),
		journaled == f.record, journaled == f.close:
		return "", false
	case journaled == f.powerOff:
		return ops.StepPoweringOff, true
	case journaled == f.powerOn:
		return ops.StepPoweringOn, true
	case journaled == f.window, journaled == f.enrollRoot, strings.HasPrefix(journaled, f.arm),
		journaled == firmware.plan, journaled == firmware.enable, journaled == firmware.applyOn, journaled == firmware.applyOff:
		return ops.StepArmingBoot, true
	}
	return "", false
}

// ReportedStep names the progress step each journaled step of an install
// begins. The restore, the root's removal and the power on from the disk
// restart the server to its disk, and the verified report checks the
// result. The steps that undo a failed install name none.
func (k HTTPSInstall) ReportedStep(journaled string) (string, bool) {
	flow := k.as()
	switch {
	case strings.Contains(journaled, "undo"):
		return "", false
	case strings.HasPrefix(journaled, flow.restore), journaled == flow.removeRoot, journaled == stepDiskPowerOn, journaled == stepConfirmDiskBoot:
		return ops.StepRestartingToDisk, true
	case journaled == stepReportVerified:
		return ops.StepCheckingEvidence, true
	}
	return flow.reportedStep(journaled)
}

// heardInstall records the server's reports the boot endpoint shows: a boot
// file fetched since the last read, or a post from its installer, and
// reports the step the installer is on. Once the installer's configuration
// is fetched the installer runs; its started post means it writes the image,
// and started with the boot-data code that it writes the first-boot data.
// An installer state beyond the image write supplies that step if no read saw
// the started post. A written disk otherwise stays in its current step until
// the site restarts the server to it.
func heardInstall(work *site.Work, now time.Time, status httpsboot.WindowStatus, served *httpsboot.Served, writeReported *bool) {
	seen := status.Served
	if seen.Loader && !served.Loader || seen.Script && !served.Script || seen.Vmlinuz && !served.Vmlinuz || seen.Initrd && !served.Initrd || seen.Config && !served.Config {
		work.Heard(now)
	}
	*served = seen
	if at := status.InstallerLastStatusAt; at != nil {
		work.Heard(*at)
	}
	switch installer := status.Installer; {
	case installer.State == httpsboot.InstallerStarted && installer.Code == httpsboot.InstallerCodeBootData:
		if !*writeReported {
			*writeReported = true
			work.Report(ops.StepWritingImage, nil)
		}
		work.Report(ops.StepWritingBootData, nil)
	case installer.State == httpsboot.InstallerStarted:
		*writeReported = true
		work.Report(ops.StepWritingImage, nil)
	case installer.State == httpsboot.InstallerWritten && !*writeReported:
		*writeReported = true
		work.Report(ops.StepWritingImage, nil)
	case installer.State == "" && (seen.Config || status.ConfigHandedOut()):
		work.Report(ops.StepInstallerRunning, nil)
	}
}

// The install's journaled steps, in order. The enrollment and the power off
// are journaled only when the worker has to do them. The window opens before
// either, so everything that can refuse the install has refused before the
// server is changed.
const (
	stepInstallRecord     = "install-record"
	stepInstallWindow     = "install-window"
	stepInstallEnrollRoot = "install-enroll-root"
	stepInstallPowerOff   = "install-power-off"
	stepInstallArm        = "install-arm"
	stepInstallPowerOn    = "install-power-on"
	stepInstallRestore    = "install-restore"
	stepInstallRemoveRoot = "install-remove-root"
	stepDiskPowerOn       = "disk-power-on"
	stepConfirmDiskBoot   = "confirm-disk-boot"
	stepReportVerified    = "install-report-verified"
	stepInstallClose      = custody.InstallWindowClosedStep
	// stepInstallPowerReturn powers off a server the install found off and
	// powered on, when its fetch window ended with nothing fetched.
	stepInstallPowerReturn = "install-power-return"
	stepInstallOrderReturn = "install-order-return"
	orderRefused           = " refused"
	installWindowRecord    = "httpsinstall"
	// installEnrollRecord is the store record of how the root was enrolled.
	installEnrollRecord      = "httpsinstall-enroll"
	installOverwrittenRecord = "httpsinstall-overwritten"
	rootRemovalRecord        = "boot-root-removal"
	rootRemovalWaiting       = "waiting"
)

// The evidence names the enrollment by the POST the BMC took: the standard
// body, the body with Fleet's owner GUID, or, when a resumed worker found
// the root enrolled by a POST whose answer was lost, unknown.
const (
	enrolledWithOwner    = stepInstallEnrollRoot + " owner-guid"
	enrolledOwnerUnknown = stepInstallEnrollRoot + " owner-guid-unknown"
)

// bootFlow is what differs between the kinds that boot a server through a
// window of the HTTPS boot endpoint: the names of the journaled steps and
// store records they share, and the words their messages use.
type bootFlow struct {
	record, window, enrollRoot, powerOff, arm, powerOn, restore, close string
	windowRecord, enrollRecord                                         string
	// firmware names the steps that prepare the server's firmware for HTTP
	// boot. They are journaled only when the firmware needs it.
	firmware firmwareSteps
	// powerReturn is the power off that returns a server to the Off it was
	// found in when its boot fetched nothing. Empty, the flow has none.
	powerReturn string
	orderReturn string
	removeRoot  string
	// noun names the run in a message, and purpose what staff asked for.
	noun, purpose string
	// armOn lets the flow arm with the server on. Its power on boots the
	// OS on the disk with no override, and the restart after the arm then
	// resets it, so only the flows that erase the server or run no OS of
	// the customer's take it, never an install, whose other disks keep the
	// customer's data.
	armOn bool
	// notStarted is the cause a fetch window that ended with nothing
	// running names.
	notStarted ops.CauseReason
}

// hidesURIOff refuses a flow that does not arm on, on a BMC that hides
// HttpBootUri while the server is off.
const hidesURIOff = "this BMC hides HttpBootUri while the server is off; Fleet arms it with the server on only for wipes and burn-ins, so it cannot be armed for an install"

var installFlow = bootFlow{record: stepInstallRecord, window: stepInstallWindow, enrollRoot: stepInstallEnrollRoot, powerOff: stepInstallPowerOff,
	arm: stepInstallArm, powerOn: stepInstallPowerOn, restore: stepInstallRestore, close: stepInstallClose,
	windowRecord: installWindowRecord, enrollRecord: installEnrollRecord, firmware: firmwareStepsOf("install"), powerReturn: stepInstallPowerReturn, orderReturn: stepInstallOrderReturn,
	removeRoot: stepInstallRemoveRoot, noun: "install", purpose: "an HTTPS installation", notStarted: ops.CauseInstallerNotStarted}

// as is the flow the worker runs: the install's, unless another kind
// borrowed the worker's boot steps.
func (k HTTPSInstall) as() bootFlow {
	if k.flow != nil {
		return *k.flow
	}
	return installFlow
}

// HTTPSInstallSteps are the steps every install journals.
var HTTPSInstallSteps = []string{stepInstallRecord, stepInstallWindow, stepInstallArm, stepInstallPowerOn, stepInstallRestore, stepInstallRemoveRoot, stepDiskPowerOn, stepReportVerified, stepInstallClose}

// HTTPSInstallPrepareSteps are the steps an install journals, between the
// window and the arm, only when it changes the server to make it ready: the
// boot root it enrolled and the power off it sent. They are the install's
// first writes to the server.
var HTTPSInstallPrepareSteps = []string{stepInstallEnrollRoot, stepInstallPowerOff}

// installEvidenceSteps are the steps a success records as evidence, with
// the prepare steps it journaled after the window. The evidence adds one
// more, naming the boot order the restore left.
var installEvidenceSteps = []string{stepInstallWindow, stepInstallArm, stepInstallPowerOn, stepInstallRestore, stepDiskPowerOn, stepReportVerified, stepInstallClose}

// enrollObserve bounds how long an accepted enrollment is read back before
// it counts as not shown. Some BMCs list a new certificate a moment late.
const enrollObserve = 10 * time.Second

// powerOffObserve bounds how long a forced power off is read back before it
// counts as not observed.
const powerOffObserve = 30 * time.Second

// minInstallFetch is the least fetch window an install must have left once
// the server is prepared: time for the server to run its power-on self test
// and for firmware, the loader and the installer to fetch what they boot.
const minInstallFetch = 10 * time.Minute

// powerOnObserve bounds how long a power on is read back before it counts
// as not observed. Some BMCs report the new power state seconds late.
const powerOnObserve = 10 * time.Second

// installRecoverLookup bounds how long a recovery keeps asking an
// unreachable endpoint for the operation's window, and installRecoverWithin
// the whole recovery: the lookup, the reads of the server and the undo.
const (
	installRecoverLookup = 2 * time.Minute
	installRecoverWithin = 5 * time.Minute
)

var _ site.Recoverer = HTTPSInstall{}

func (k HTTPSInstall) RecoverWithin() time.Duration {
	if k.RecoverLookup > 0 {
		return k.RecoverLookup + installRecoverWithin - installRecoverLookup
	}
	return installRecoverWithin
}

func (k HTTPSInstall) recoverLookup() time.Duration {
	if k.RecoverLookup > 0 {
		return k.RecoverLookup
	}
	return installRecoverLookup
}

// lostJournal is the message of a recovery that could not look: the worker
// sent the server nothing, so anything an earlier process left there is still
// in place. window says what became of the operation's window.
func lostJournal(noun, why, window string) error {
	return &site.Cause{Message: "an earlier site process began this " + noun + " and its journal was lost, and " + why +
		". This worker sent the server nothing; " + window +
		". Check that the server's boot override is clear before running it again; the " + noun + "'s outcome is unknown"}
}

// Recover ends an install the site recorded as begun and holds no journal
// of: an earlier site process began it and lost its journal, perhaps with
// the one-time boot armed and the window open. It asks the endpoint for the
// operation's window. One it finds is the earlier process's: it clears a
// boot override that is still this install's, closes the window and reports
// the outcome unknown. It never changes power and never continues the
// install. When it cannot look, it still closes the operation's window, so a
// retry does not wait for that window to expire. A site that stops cancels
// that close, and the next process makes it.
//
// It never reports that nothing ran. With no window left it reads the server
// only to say what it shows, as began describes.
func (k HTTPSInstall) Recover(ctx context.Context, work *site.Work, refused *custody.Refusal) error {
	if refused != nil {
		return lostJournal(installFlow.noun, "the worker could not check the server ("+refused.Message+")", k.CloseLeftWindow(ctx, work))
	}
	plan, refusal := k.plan(work)
	if refusal != nil {
		return lostJournal(installFlow.noun, "the worker could not read the install's plan ("+refusal.Message+")", k.CloseLeftWindow(ctx, work))
	}
	// A journal of this operation was written by this process: an earlier
	// run here was stopped and this one starts after the deadline. What it
	// journaled is undone as a failed run undoes it.
	if entry, recorded, err := journalEntry(work, stepInstallRecord); err != nil {
		return err
	} else if recorded {
		var record installRecord
		_ = json.Unmarshal(entry.Payload, &record)
		cause := error(&site.Cause{Message: "the operation's deadline passed while the install was stopped; it was not continued and its outcome is unknown"})
		if _, requested, _ := journalEntry(work, stepInstallWindow); requested {
			_, armed, _ := journalEntry(work, stepInstallArm)
			cause = k.undo(ctx, work, plan, record, armed, false, cause)
			if armed {
				cause = k.returnOrder(ctx, work, plan, record, cause)
			}
		}
		return appendCause(ctx, cause, k.serverChanges(work, unsentWrites{}))
	}
	until := time.Now().Add(k.recoverLookup())
	var status httpsboot.WindowStatus
	var found bool
	for {
		var err error
		if status, found, err = k.Endpoint.Window(ctx, plan.key); err == nil {
			break
		}
		if ctx.Err() != nil && !superseded(work) {
			return err
		}
		if !time.Now().Before(until) || sleep(ctx, k.poll()) != nil {
			return lostJournal(installFlow.noun, "the worker could not reach the boot endpoint to learn what it left", k.closeUnread(ctx, work))
		}
	}
	switch {
	case found && !ownWindow(work, status):
		return &site.Cause{Message: "the boot endpoint holds another operation's window under this operation's key; nothing was sent"}
	case found:
		return k.undo(ctx, work, plan, installRecord{}, true, true, &site.Cause{Message: adoptedWindow})
	}
	return began(ctx, work, installFlow.noun)
}

// began is what a recovery reports once the endpoint has answered that it
// holds no window of the operation. The site recorded that it began the
// operation, and the endpoint forgets its windows when it restarts, so
// nothing the server shows now proves that nothing ran: a server that is
// off with its boot settings clear may hold a disk the installer wrote
// before an earlier process restored them. The outcome is always unknown.
// The server is read only so the message can say what staff will find, and
// nothing is sent.
func began(ctx context.Context, work *site.Work, noun string) error {
	// What the earlier process did is unknown, also when the reason the server
	// cannot be read is known, so the cause is named and not left to err.
	unknown := func(why string, err error) error {
		return &site.Cause{Outcome: ops.CauseUnknown, Message: "an earlier site process began this " + noun + " and its journal was lost. The boot endpoint shows this site no window of this operation, and " + why +
			". This worker sent nothing; the " + noun + "'s outcome is unknown", Err: err}
	}
	connection := conn(work)
	if connection == nil {
		return unknown("this site does not reach the server to read what it shows", nil)
	}
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	switch {
	case err != nil:
		return unknown("the server's power and boot settings could not be read", err)
	case !redfish.Cleared(settings) && !redfish.ClearedHidingURI(settings):
		return unknown("the server has a boot override or HTTP boot URI pending that nothing records as this "+noun+"'s. It was left in place: clear the boot override before running the "+noun+" again", nil)
	case settings.PowerState == "":
		return unknown("the server's power state could not be read", nil)
	case settings.PowerState != "Off":
		return unknown("the server is not powered off (its power state is "+settings.PowerState+"), so it may be running what the earlier process booted. Check what the server is running before running the "+noun+" again", nil)
	}
	if redfish.ClearedHidingURI(settings) {
		return unknown("the server is powered off with its boot override disabled. Its BMC hides HttpBootUri while the server is off, so whether a URI is still stored was not read. That does not show that nothing ran: the earlier process may have written the disk before it restored the boot settings. Check the disk before relying on it", nil)
	}
	return unknown("the server is powered off with no boot override pending, so nothing is left to undo. That does not show that nothing ran: the earlier process may have written the disk before it restored the boot settings. Check the disk before relying on it", nil)
}

// adoptedWindow is the cause of a run that found its window already open.
const adoptedWindow = "the boot endpoint already holds this operation's install window, so an earlier site process may have begun the install; power was left as it was and the outcome is unknown"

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

func (k HTTPSInstall) powerPoll() time.Duration {
	if k.PowerPoll > 0 {
		return k.PowerPoll
	}
	return 6 * k.poll()
}

// endpointWait is how long a call the endpoint could not answer is repeated.
// It covers one endpoint process being replaced by the next.
func (k HTTPSInstall) endpointWait() time.Duration {
	if k.EndpointWait > 0 {
		return k.EndpointWait
	}
	return 45 * time.Second
}

func (k HTTPSInstall) endpointRetry() time.Duration {
	if k.EndpointRetry > 0 {
		return k.EndpointRetry
	}
	return 3 * time.Second
}

func (k HTTPSInstall) settle() time.Duration {
	if k.Settle > 0 {
		return k.Settle
	}
	return time.Minute
}

func (k HTTPSInstall) removeWithin() time.Duration {
	if k.RemoveWithin > 0 {
		return k.RemoveWithin
	}
	return 2 * time.Minute
}

func (k HTTPSInstall) enrollWait() time.Duration {
	if k.EnrollObserve > 0 {
		return k.EnrollObserve
	}
	return enrollObserve
}

func (k HTTPSInstall) minFetch() time.Duration {
	if k.MinFetch > 0 {
		return k.MinFetch
	}
	return minInstallFetch
}

func (k HTTPSInstall) shutdownWait() time.Duration {
	if k.ShutdownWait > 0 {
		return k.ShutdownWait
	}
	return 2 * time.Minute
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
	pinnedBootMAC bool
	key           string
	serial        string
	imageURL      string
	imageDigest   string
	systemUUID    string
	bootMAC       string
	hostname      string
	// bootstrap is the digest the installer must verify on disk: the one
	// custody recorded for an installation that names a bootstrap Secret or
	// sets public user-data. It is empty for one with neither.
	bootstrap string
	// publicUserData is the installation's public user-data, or empty.
	publicUserData    string
	recordOverwritten bool
	absentPartners    bool
	// recordPartnerAbsent is whether the coordinator that admitted the
	// installation takes evidence that marks such a member.
	recordPartnerAbsent bool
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
	// A root that is not one certificate could never be enrolled, so it is
	// refused here, before the worker reads or journals anything.
	if fingerprint, err := redfish.BootCertificateSHA256(k.RootPEM); err != nil || fingerprint != k.RootSHA256 {
		return installPlan{}, unsupported("this site's boot root is not one PEM certificate with the configured fingerprint")
	}
	allocation := spec.Authority.AllocationRef
	switch {
	case spec.Authority.ServiceRequest != nil && allocation == nil && spec.HTTPSInstall == nil:
	case spec.Authority.ServiceRequest == nil && allocation != nil && allocation.Name != "" && spec.HTTPSInstall != nil:
		uid := work.Snapshot.Extra[custody.SnapshotInstallationUID]
		_, deviceName, ok := strings.Cut(work.Device, "/")
		if uid == "" || work.Operation.Name != custody.InstallationName(allocation.Name, uid) || !ok || spec.DeviceRef.Name == "" || spec.DeviceRef.Name != deviceName {
			return installPlan{}, unsupported("the assignment does not match the allocation's admitted Device and Installation")
		}
	default:
		return installPlan{}, unsupported("HTTPS install requires staff authority or an allocation's admitted HTTPS install inputs")
	}
	if refusal := custody.AbsentPartnersNeedNetworkBoot(spec); refusal != nil {
		return installPlan{}, refusal
	}
	if refusal := custody.OnlyNetworkBoot(spec.Delivery); refusal != nil {
		return installPlan{}, refusal
	}
	if refusal := custody.NoBootNetwork(spec.BootNetwork); refusal != nil {
		return installPlan{}, refusal
	}
	if allocation != nil && spec.OverwriteMembersWithAbsentPartners {
		return installPlan{}, &custody.Refusal{Reason: custody.ReasonServiceInstallInputs, Message: "only a staff installation overwrites members whose partners are absent"}
	}
	if spec.Bootstrap != nil || (allocation != nil && work.Bootstrap() != nil) {
		return installPlan{}, &custody.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: "this HTTPS installation does not support the supplied bootstrap data"}
	}
	bootstrap, refusal := installBootstrap(work, spec)
	if refusal != nil {
		return installPlan{}, refusal
	}
	if !slices.Equal(spec.Image.FirmwareModes, []string{httpsboot.BootModeUEFI}) {
		return installPlan{}, &custody.Refusal{Reason: custody.ReasonImageIncompatible, Message: "an HTTPS installation's image lists exactly the UEFI firmware mode"}
	}
	serial, err := custody.ServiceInstallSerial(spec)
	if err != nil {
		return installPlan{}, &custody.Refusal{Reason: ReasonTargetDisks, Message: "the installation does not name one target disk by serial"}
	}
	imageURL, imageDigest, err := custody.ServiceInstallImage(spec)
	if err != nil {
		return installPlan{}, &custody.Refusal{Reason: ReasonInputs, Message: "the installation does not list one pinned https or gs os image"}
	}
	bootMAC, err := httpsboot.CanonicalMAC(work.Snapshot.BootMACAddress)
	if err != nil {
		return installPlan{}, unsupported("the admission snapshot records no boot NIC MAC")
	}
	if allocation != nil && spec.HTTPSInstall.BootMACAddress != bootMAC {
		return installPlan{}, unsupported("the admission snapshot's boot MAC differs from the allocation pin")
	}
	return installPlan{pinnedBootMAC: allocation != nil, key: httpsboot.WindowKey(work.Key()), serial: serial, imageURL: imageURL, imageDigest: imageDigest,
		systemUUID: strings.ToLower(work.Snapshot.SystemUUID), bootMAC: bootMAC, hostname: installHostname(spec), bootstrap: bootstrap, publicUserData: spec.PublicUserData,
		recordOverwritten: work.Snapshot.Extra[custody.SnapshotInstallOverwritten] == custody.InstallOverwrittenAccepted, absentPartners: spec.OverwriteMembersWithAbsentPartners,
		recordPartnerAbsent: work.Snapshot.Extra[custody.SnapshotInstallPartnerAbsent] == custody.InstallPartnerAbsentAccepted}, nil
}

// installBootstrap is the admitted bootstrap digest of an installation: the one
// custody recorded. For an installation that names a bootstrap Secret, the
// payload the site holds must match it. For one that sets public user-data, the
// admitted inputs must. It is empty for an installation with neither.
func installBootstrap(work *site.Work, spec ops.DeviceInstallationSpec) (string, *custody.Refusal) {
	if spec.Authority.AllocationRef != nil {
		return allocationBootstrap(work.Assignment, spec)
	}
	if spec.PublicUserData != "" {
		return "", &custody.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: "only an allocation's HTTPS installation carries public user-data"}
	}
	if spec.BootstrapSecretRef == nil {
		return "", nil
	}
	record, payload := sealed.RecordFromSnapshot(&work.Snapshot), work.Bootstrap()
	switch {
	case record == nil || payload == nil:
		return "", &custody.Refusal{Reason: site.ReasonInputMismatch, Message: "the bootstrap payload was not delivered"}
	case payload.Digest != record.Digest || !payload.Matches(work.Sealed()):
		return "", &custody.Refusal{Reason: site.ReasonInputMismatch, Message: "the bootstrap payload does not match the admitted digest"}
	}
	return record.Digest, nil
}

// allocationBootstrap is the admitted bootstrap digest of an allocation's
// installation. Public user-data is the only bootstrap data it may carry, and
// custody records that data's digest, and no Secret, in the snapshot. A record
// without the data is refused, and so is the data without exactly its record.
func allocationBootstrap(assignment site.Assignment, spec ops.DeviceInstallationSpec) (string, *custody.Refusal) {
	refuse := func(message string) (string, *custody.Refusal) {
		return "", &custody.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: message}
	}
	record := sealed.RecordFromSnapshot(&assignment.Snapshot)
	if spec.Bootstrap != nil || spec.BootstrapSecretRef != nil || (record != nil && spec.PublicUserData == "") {
		return refuse("allocation-authorized HTTPS installation supports no bootstrap data but public user-data")
	}
	if spec.PublicUserData == "" {
		return "", nil
	}
	_, _, digest := sealed.PublicUserData(assignment.Operation.Name, spec.PublicUserData)
	switch {
	case record == nil:
		return refuse("the admission snapshot records no digest of the public user-data")
	case *record != (ops.ResolvedBootstrap{Digest: digest, DigestKey: sealed.PublicUserDataDigestKey}):
		return refuse("the admission snapshot's bootstrap record is not the public user-data's")
	}
	return digest, nil
}

// bootstrapConfig is the bootstrap data the window open carries: the plan's
// public user-data, or the payload the site holds for this run. It is never
// stored with the window's record. A resumed worker derives the same bytes, so
// its open is the same request.
func bootstrapConfig(work *site.Work, plan installPlan) *httpsboot.BootstrapConfig {
	if plan.publicUserData != "" {
		salt, data, digest := sealed.PublicUserData(work.Operation.Name, plan.publicUserData)
		return &httpsboot.BootstrapConfig{Digest: digest, Salt: salt, Data: data}
	}
	payload := work.Bootstrap()
	if payload == nil {
		return nil
	}
	return &httpsboot.BootstrapConfig{Digest: payload.Digest, Salt: payload.Salt, Data: payload.Data}
}

// installHostname is the installed OS's local-hostname: the one the
// installation records or, for a staff installation that records none, the
// Device's name. It is empty, so the image's default applies, when that is
// not a valid hostname. An allocation's installation never falls back to the
// Device's name: the customer would see the provider's name for the server.
func installHostname(spec ops.DeviceInstallationSpec) string {
	name := spec.Hostname
	if name == "" && spec.Authority.AllocationRef == nil {
		name = spec.DeviceRef.Name
	}
	if !httpsboot.ValidHostname(name) {
		return ""
	}
	return name
}

var _ site.PublicUserDataCarrier = HTTPSInstall{}

// CarriesPublicUserData reports whether the worker runs installs, with its
// HTTPS boot settings complete and usable. Every install it runs carries the
// installation's public user-data.
func (k HTTPSInstall) CarriesPublicUserData() bool { return wipeBoots(&k) == nil }

func (k HTTPSInstall) refusal() string {
	if k.Refuse != "" && k.RefuseRootRemoval != "" {
		return k.Refuse + "; " + k.RefuseRootRemoval
	}
	return k.Refuse + k.RefuseRootRemoval
}

// CheckInputs refuses, before a credential is read, every installation at
// a site that has a reason to run none.
func (k HTTPSInstall) CheckInputs(assignment site.Assignment) *custody.Refusal {
	if why := k.refusal(); why != "" {
		return unsupported(why)
	}
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(assignment.Inputs, &spec); err != nil {
		return &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceInstallation spec"}
	}
	if spec.Authority.AllocationRef != nil {
		_, refusal := allocationBootstrap(assignment, spec)
		return refusal
	}
	return nil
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
	case !system.OffersUEFIOverride():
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
	// ArmOn is the arm mode: the one-time HTTP boot is armed with the
	// server on and then restarted into, not armed with it off and then
	// powered on. See armsOn.
	ArmOn bool `json:"w,omitempty"`
	// read, powered and enroll are what this process read of the server:
	// that it read it at all, that the server is on, and that the boot
	// root is absent. They are not journaled, so a resumed worker reads
	// again.
	read, powered, enroll bool
}

// sameBoot reports whether two reads show the same boot settings.
func (r installRecord) sameBoot(other installRecord) bool {
	return r.Enabled == other.Enabled && r.Target == other.Target && r.Mode == other.Mode && r.URIState == other.URIState &&
		r.BootNext == other.BootNext && slices.Equal(r.BootOrder, other.BootOrder)
}

// enrollOutcome is the store record of an enrollment the BMC accepted.
type enrollOutcome struct {
	OwnerGUID bool `json:"ownerGUID"`
	Found     bool `json:"found,omitempty"`
	Dropped   bool `json:"dropped,omitempty"`
}

// installWindow is the store record of the operation's window: the open
// request, with the report token and without bootstrap data, and the boot
// secret the endpoint minted for it. That secret is unique to one open, so
// its digest is how every later step tells this window from any other the
// endpoint holds under the key. It is dropped when the window closes.
type installWindow struct {
	Request    httpsboot.OpenRequest `json:"request"`
	BootSecret string                `json:"bootSecret,omitempty"`
}

// holds reports whether status is the window this record was opened as.
func (w installWindow) holds(status httpsboot.WindowStatus) bool {
	return httpsboot.ValidBootSecret(w.BootSecret) && httpsboot.SecretMatches(w.BootSecret, status.BootSecretSHA256)
}

func (k HTTPSInstall) Run(ctx context.Context, work *site.Work) (evidence any, err error) {
	plan, refusal := k.plan(work)
	if refusal != nil {
		return nil, refusal
	}
	var record installRecord
	var verifiedAllocation bool
	adopted, windowRefused := false, false
	var unsent unsentWrites
	defer func() {
		// A worker stopped from outside leaves everything for its
		// replacement.
		if err == nil || verifiedAllocation || (ctx.Err() != nil && !site.DeadlinePassed(ctx)) {
			return
		}
		// Every failure after the window was requested, or after an earlier
		// process's window was found, undoes: it closes the window and
		// clears a boot override that is still this install's. It never
		// changes power.
		orderReturn := false
		if _, requested, _ := journalEntry(work, stepInstallWindow); !windowRefused && (requested || adopted) {
			work.Undoing(ops.StepUndoing)
			undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, armed, _ := journalEntry(work, stepInstallArm)
			var refusal *custody.Refusal
			err = k.undo(undo, work, plan, record, adopted || (armed && !errors.As(err, &refusal)), adopted, err)
			orderReturn = armed && !adopted
		}
		if errors.Is(err, errNothingFetched) {
			err = k.returnPower(ctx, work, plan, record, err)
		}
		if orderReturn {
			err = k.returnOrder(ctx, work, plan, record, err)
		}
		// A failure after the worker changed the server says what it did.
		err = appendCause(ctx, err, k.serverChanges(work, unsent))
		err = appendCause(ctx, err, k.leftoverNote(work))
		err = k.withProofs(ctx, work, plan, adopted, err)
	}()
	// A run that finds its own journal takes over one an earlier site
	// process began.
	if _, resumed, _ := journalEntry(work, stepInstallRecord); resumed {
		work.Report(ops.StepResuming, nil)
	}
	record, adopted, err = k.record(ctx, work, plan, &unsent)
	if err != nil {
		return nil, err
	}
	if adopted {
		work.Report(ops.StepResuming, nil)
	}
	// Until the arm is journaled the worker may still enroll the root or
	// power the server off. A resumed worker reads the server again first,
	// and refuses what a fresh start would refuse.
	_, armed, err := journalEntry(work, stepInstallArm)
	if err != nil {
		return nil, err
	}
	if !armed && !record.read {
		if record, err = k.reread(ctx, work, plan, record); err != nil {
			return nil, err
		}
	}
	// The window opens before the server is changed, so a window the
	// endpoint refuses has cost the server nothing. Closing it undoes it.
	window, closed, err := k.window(ctx, work, plan, record)
	if err != nil {
		var refusal *custody.Refusal
		windowRefused = errors.As(err, &refusal)
		return nil, err
	}
	if plan.pinnedBootMAC && !closed && !window.Request.RequireDiskBoot {
		return nil, &site.Cause{Message: "the allocation install window was opened without disk boot confirmation"}
	}
	// The server is made ready inside the open window. A failure here
	// closes the window, and a server powered off stays off.
	if !closed && !armed {
		if record, err = k.ready(ctx, work, plan, record, window, &unsent); err != nil {
			return nil, err
		}
	} else {
		record = k.armedOnceOff(work, record)
	}
	var closeFailedAt time.Time
	if closed && plan.pinnedBootMAC {
		verifiedAllocation = true
	}
	if !closed {
		if err := k.install(ctx, work, plan, record, window); err != nil {
			return nil, err
		}
		verifiedAllocation = plan.pinnedBootMAC
		if verifiedAllocation {
			if err := k.verifyCustomerReportPhase(ctx, work, plan, false); err != nil {
				return nil, err
			}
			for {
				if err := k.closeVerified(ctx, work, plan); err == nil {
					break
				} else if errors.Is(err, httpsboot.ErrWindowConflict) {
					return nil, err
				}
				if err := sleep(ctx, k.poll()); err != nil {
					return nil, fmt.Errorf("first boot verified; install window closure unconfirmed: %w", err)
				}
			}
		} else if err := k.closeVerified(ctx, work, plan); err != nil {
			if ctx.Err() != nil && !site.DeadlinePassed(ctx) {
				return nil, err
			}
			closeFailedAt = k.now()
		}
	}
	if verifiedAllocation {
		if err := k.verifyCustomerReportPhase(ctx, work, plan, true); err != nil {
			return nil, err
		}
	}
	k.confirmRootRemoved(ctx, work)
	if err := work.Store().DeleteRecord(work.Device, installWindowRecord, work.Key()); err != nil {
		return nil, err
	}
	root := k.rootOutcome(work)
	evidence, err = k.evidence(work, plan, closeFailedAt, root)
	if err != nil {
		return nil, err
	}
	// The enrollment's record has served the evidence. It holds no secret,
	// so one a failed delete leaves behind is harmless.
	_ = work.Store().DeleteRecord(work.Device, installEnrollRecord, work.Key())
	_ = work.Store().DeleteRecord(work.Device, installOverwrittenRecord, work.Key())
	if note := joinNotes(k.leftoverNote(work), k.firmwareNote(work), k.loaderNote(ctx, plan.key), k.rootNote(work, root), k.hiddenURINote(work)); note != "" {
		return site.Noted{Evidence: evidence, Message: note}, nil
	}
	return evidence, nil
}

func (k HTTPSInstall) rootOutcome(work *site.Work) string {
	name := k.as().removeRoot
	if name == "" {
		return ""
	}
	switch entry, begun, err := journalEntry(work, name); {
	case err != nil:
	case begun && entry.State == site.StepDone:
		return rootRemoved
	case !begun && work.Journaled(name+rootAbsent):
		return rootWasAbsent
	}
	return rootKept
}

func (k HTTPSInstall) rootNote(work *site.Work, outcome string) string {
	if outcome != rootKept {
		return ""
	}
	note := "Fleet's boot root could not be shown removed from the server's Boot.Certificates after the " + k.as().noun
	if why := k.rootKeptWhy(work); why != "" {
		note += ": " + why
	}
	return note + "; check whether it is still there and remove it by hand"
}

// serverChanges says what the worker did to the server before the arm, for
// the message of a failure: a step journaled done was done, and one
// journaled but not done may have been. unsent are writes the worker knows
// the BMC did not take. It is empty when the server was not changed.
func (k HTTPSInstall) serverChanges(work *site.Work, unsent unsentWrites) string {
	flow := k.as()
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
	var outcome enrollOutcome
	_, _ = work.Store().GetRecord(work.Device, flow.enrollRecord, work.Key(), &outcome)
	note(flow.powerOff, "powered the server off")
	if !unsent.armPowerOn && !work.Journaled(flow.arm+armPowerOnSuffix+armPowerUndoSuffix) {
		note(flow.arm+armPowerOnSuffix, "powered the server on with no boot override, to arm the HTTP boot with it on")
	}
	if !unsent.root && !outcome.Dropped && (flow.removeRoot == "" || (!work.Journaled(flow.removeRoot) && !work.Journaled(flow.removeRoot+removeStaged))) {
		note(flow.enrollRoot, "enrolled the boot root")
	}
	did = append(did, k.firmwareChanges(work, unsent)...)
	if len(did) == 0 {
		return ""
	}
	return "the worker " + strings.Join(did, " and ") + " before failing, and that is not undone"
}

// appendCause adds a clause to an install failure's message, keeping its
// reason.
func appendCause(ctx context.Context, cause error, clause string) error {
	return appendCauseOf(installFlow.noun, ctx, cause, clause)
}

// appendCauseOf is appendCause for the run noun names.
func appendCauseOf(noun string, ctx context.Context, cause error, clause string) error {
	if clause == "" {
		return cause
	}
	suffix := "; " + clause
	var refusal *custody.Refusal
	var failure *site.Cause
	switch {
	case errors.As(cause, &refusal):
		return &custody.Refusal{Reason: refusal.Reason, Message: refusal.Message + suffix}
	case errors.As(cause, &failure):
		return &site.Cause{Message: failure.Message + suffix, Err: cause, Outcome: failure.Outcome}
	case site.DeadlinePassed(ctx):
		return &site.Cause{Message: "the operation's deadline passed" + suffix, Err: cause}
	}
	return &site.Cause{Message: "the " + noun + " stopped before it finished" + suffix, Err: cause}
}

// withProofs attaches to an install's failure the evidence its disk effect
// rests on: whether the boot window was opened, and, read once more from
// the boot endpoint after the undo, the window's fate and the installer's
// last status. The coordinator reads the proofs from them, never from the
// message. A window the endpoint cannot show this run's adds nothing but
// that it was opened, which proves nothing. Only the install's own flow
// attaches it; a kind that borrows the worker's boot steps has its own
// evidence.
func (k HTTPSInstall) withProofs(ctx context.Context, work *site.Work, plan installPlan, adopted bool, cause error) error {
	if k.flow != nil || cause == nil {
		return cause
	}
	_, requested, err := journalEntry(work, stepInstallWindow)
	if err != nil {
		return cause
	}
	proofs := ops.InstallationEvidence{Window: &ops.BootWindowEvidence{Opened: requested || adopted}}
	if proofs.Window.Opened {
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), proofReadWithin)
		defer cancel()
		status, found, err := k.endpoint().Window(read, plan.key)
		if err == nil && found && ownWindow(work, status) {
			// An endpoint too old to say whether it handed the config out
			// is read as having handed it out.
			proofs.Window.Closed, proofs.Window.ConfigHandedOut = status.Closed, status.ConfigHandedOut() || status.ConfigTaken == nil
			proofs.Installer = &ops.InstallerStatusEvidence{State: status.Installer.State, Code: status.Installer.Code}
		}
	}
	return &site.FailedWith{Err: cause, Evidence: proofs}
}

// unchangedProof is the window evidence that a failed wipe's installer never
// ran: the run's journal shows that no window was ever asked for, or the boot
// endpoint shows the run's own window closed with the installer's
// configuration never handed out. It is nil without that proof. The caller
// passes opened for a window that the journal does not show but that may
// exist.
func (k HTTPSInstall) unchangedProof(ctx context.Context, work *site.Work, key string, opened bool) *ops.BootWindowEvidence {
	_, requested, err := journalEntry(work, k.as().window)
	switch {
	case err != nil:
		return nil
	case !requested && !opened:
		return &ops.BootWindowEvidence{}
	}
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), proofReadWithin)
	defer cancel()
	status, found, err := k.endpoint().Window(read, key)
	if err != nil || !found || !ownWindow(work, status) || !status.Closed || status.ConfigTaken == nil || status.ConfigHandedOut() ||
		status.Installer.State != "" || status.Erase != nil && status.Erase.State != "" {
		return nil
	}
	return &ops.BootWindowEvidence{Opened: true, Closed: true}
}

// proofReadWithin bounds the read of the boot endpoint that a failure's
// proofs rest on.
const proofReadWithin = 10 * time.Second

// closeAttempts is how often a verified install tries to close its window.
const closeAttempts = 3

func (k HTTPSInstall) closeVerified(ctx context.Context, work *site.Work, plan installPlan) error {
	var err error
	for attempt := 1; attempt <= closeAttempts; attempt++ {
		if err = work.Step(ctx, k.ownedCloseStep(work, plan)); err == nil || ctx.Err() != nil || errors.Is(err, httpsboot.ErrWindowConflict) || attempt == closeAttempts {
			return err
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
	return err
}

func (k HTTPSInstall) verifyCustomerReportPhase(ctx context.Context, work *site.Work, plan installPlan, requireClosed bool) error {
	if !work.Journaled(stepConfirmDiskBoot) {
		return &site.Cause{Message: "the install has no journaled disk boot confirmation for its report"}
	}
	arm, armed, err := k.journaledArm(work)
	if err != nil {
		return err
	}
	// The close was answered by one endpoint process and this read may be
	// answered by another, whose copy of the window is a moment behind. A
	// window that reads as open is read again before the install is failed
	// for it.
	for attempt := 1; ; attempt++ {
		status, found, err := k.endpoint().Window(ctx, plan.key)
		if err != nil || !armed || !found || !ownWindow(work, status) || status.BootSecretSHA256 != arm.BootSecretSHA256 || status.ReportPhase != httpsboot.ReportPhaseDiskBoot {
			return &site.Cause{Message: "the first-boot report window's disk boot phase is unconfirmed", Err: err}
		}
		if !requireClosed || (status.Closed && !status.FetchOpen && !status.ReportOpen) {
			return status.VerifyReport(plan.expectation())
		}
		if attempt == closeAttempts {
			return &site.Cause{Message: "the customer install window is not confirmed closed"}
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
}

// closeFailedStep is the evidence step of a verified install whose window
// would not close.
const closeFailedStep = "install-close failed; the window expires on its own"

const rootDroppedAtBoot = "the BMC dropped the boot root at this boot"

const (
	rootRemoved   = " boot-root-removed"
	rootWasAbsent = " boot-root-absent"
	rootKept      = " boot-root-kept"
	rootKeptStep  = stepInstallRestore + rootKept
)

func (k HTTPSInstall) evidence(work *site.Work, plan installPlan, closeFailedAt time.Time, root string) (any, error) {
	entry, verified, err := journalEntry(work, stepReportVerified)
	if err != nil {
		return nil, err
	}
	var first ops.FirstBootEvidence
	if !verified || entry.State != site.StepDone || json.Unmarshal(entry.Payload, &first) != nil {
		return nil, &site.Cause{Message: "the install journal holds no verified first-boot report"}
	}
	evidence := ops.InstallationEvidence{FirstBoot: &first, OverwriteMembersWithAbsentPartners: plan.absentPartners}
	// A prepare step is in the evidence exactly when the worker changed the
	// server: it enrolled the boot root, or powered the server off. They
	// follow the window, as they did in the run.
	var prepared []ops.StepEvidence
	for _, name := range HTTPSInstallPrepareSteps {
		at, ok := work.JournaledAt(name)
		if !ok {
			continue
		}
		if name == stepInstallEnrollRoot {
			var outcome enrollOutcome
			switch found, err := work.Store().GetRecord(work.Device, installEnrollRecord, work.Key(), &outcome); {
			case err != nil || !found:
				name = enrolledOwnerUnknown
			case outcome.OwnerGUID:
				name = enrolledWithOwner
			}
		}
		prepared = append(prepared, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
	}
	for _, name := range installEvidenceSteps {
		if name == stepInstallArm {
			evidence.Steps = append(evidence.Steps, prepared...)
		}
		at, ok := work.JournaledAt(name)
		if !ok && name == stepInstallClose && !closeFailedAt.IsZero() {
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: closeFailedStep, CompletedAt: metaNow(closeFailedAt)})
			continue
		}
		if !ok {
			return nil, &site.Cause{Message: "the install journal is incomplete"}
		}
		if name == stepInstallRestore {
			name += root
		}
		evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
	}
	disk, _, err := journalEntry(work, stepDiskPowerOn)
	if err != nil {
		return nil, err
	}
	var boot installPowerPayload
	restoredAt, _ := work.JournaledAt(stepInstallRestore)
	if json.Unmarshal(disk.Payload, &boot) != nil {
		return nil, &site.Cause{Message: "the install journal is incomplete"}
	}
	evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: restoredBootStep(boot.BootNext, boot.BootOrder), CompletedAt: metaNow(restoredAt)})
	evidence.InstallerVerifiedBootstrap = boot.InstallerBootstrap
	var overwritten []httpsboot.OverwrittenMember
	if _, err := work.Store().GetRecord(work.Device, installOverwrittenRecord, work.Key(), &overwritten); err != nil {
		return nil, err
	}
	for _, member := range overwritten {
		evidence.OverwrittenMembers = append(evidence.OverwrittenMembers, ops.OverwrittenMemberEvidence{Device: member.Device, Type: member.Type, UUID: member.UUID, Volume: member.Volume,
			PartnerAbsent: member.PartnerAbsent && plan.recordPartnerAbsent})
	}
	return evidence, nil
}

var bootOption = regexp.MustCompile(`^Boot[0-9A-Fa-f]{4}$`)

// restoredBootStep names the BootNext and BootOrder the restore left, as an
// evidence step name of at most 63 characters. It carries only Boot####
// option names; any other value, or an order too long to list, is replaced
// by a digest.
func restoredBootStep(next string, order []string) string {
	name := "boot-restored next=none"
	switch {
	case bootOption.MatchString(next):
		name = "boot-restored next=" + next
	case next != "":
		name = "boot-restored next=other"
	}
	listed := name + " order=" + strings.Join(order, ",")
	if len(listed) <= 63 && !slices.ContainsFunc(order, func(option string) bool { return !bootOption.MatchString(option) }) {
		return listed
	}
	sum := sha256.Sum256([]byte(strings.Join(order, "\n")))
	return name + " order=sha256:" + hex.EncodeToString(sum[:6])
}

// record journals the restore record before any effect. On a fresh start it
// first asks the endpoint for the operation's window. One that exists means
// an earlier site process, whose journal is gone, may have begun the
// install: the run is unproven, and it reports the window adopted so the
// undo closes it and clears a boot override that is still this install's.
func (k HTTPSInstall) record(ctx context.Context, work *site.Work, plan installPlan, unsent *unsentWrites) (installRecord, bool, error) {
	var record installRecord
	step := func(record installRecord) site.Step {
		return site.Step{Name: stepInstallRecord, Payload: record, Send: func(context.Context) error { return nil },
			Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }}
	}
	entry, recorded, err := journalEntry(work, stepInstallRecord)
	if err != nil {
		return record, false, err
	}
	if recorded {
		if json.Unmarshal(entry.Payload, &record) != nil || len(record.MACs) == 0 || (plan.pinnedBootMAC && !slices.Equal(record.MACs, []string{plan.bootMAC})) {
			return record, false, &site.Cause{Message: "the install record is unreadable; the restore cannot be exact"}
		}
		if entry.State != site.StepDone {
			return record, false, work.Step(ctx, step(record))
		}
		return record, false, nil
	}
	var status httpsboot.WindowStatus
	var found bool
	if status, found, err = k.endpoint().Window(ctx, plan.key); err != nil {
		return record, false, unsupported("the boot endpoint is unreachable or failed TLS verification")
	} else if found {
		if !ownWindow(work, status) {
			return record, false, &site.Cause{Message: "the boot endpoint holds another operation's window under this operation's key; nothing was sent"}
		}
		return record, true, &site.Cause{Message: "the boot endpoint already holds this operation's install window, so an earlier site process may have begun the install; power was left as it was and the outcome is unknown"}
	}
	if record, err = k.prepareRecord(ctx, work, plan, k.minFetch(), unsent); err != nil {
		return record, false, err
	}
	return record, false, work.Step(ctx, step(record))
}

// reread is a resumed worker's read of the server before it may change it.
// The journaled record says what to restore, not what the server is now:
// Secure Boot, a pending override, the boot certificates and the power
// state are read again and checked as a fresh start checks them, and boot
// settings that no longer match the record are refused.
func (k HTTPSInstall) reread(ctx context.Context, work *site.Work, plan installPlan, record installRecord) (installRecord, error) {
	now, err := k.prepare(ctx, work, plan)
	if err != nil {
		return record, err
	}
	if !record.sameBoot(now) && !(now.URIState == redfish.URIAbsent && record.sameBootButURI(now)) {
		return record, refuse(ReasonUnsupportedTarget, "the boot settings changed after they were recorded; the resumed worker sent nothing more and left them in place")
	}
	record.read, record.powered, record.enroll = true, now.powered, now.enroll
	return record, nil
}

// prepareWait bounds how long the prepare steps the server needs may take:
// every wait the steps allow, the poll and the read a wait can run past its
// end by, and each BMC call at the client's request timeout. A read that
// takes several requests is counted as one; minInstallFetch absorbs the
// rest.
func (k HTTPSInstall) prepareWait(resetTypes []string, record installRecord) time.Duration {
	const request = site.BMCRequestTimeout
	overshoot := k.poll() + request
	var wait time.Duration
	if record.enroll {
		// The read before the POST, the POST and its owner GUID retry, then
		// the read back.
		wait += request + 2*request + k.enrollWait() + overshoot
	}
	if record.powered && !record.ArmOn {
		// The read before the step and the one the step starts with.
		wait += 2 * request
		if contains(resetTypes, "GracefulShutdown") {
			wait += request + k.shutdownWait() + overshoot
		}
		if contains(resetTypes, "ForceOff") {
			wait += request + powerOffObserve + overshoot
		}
	}
	return wait
}

// fetchWindow is when the install's fetch window ends, and whether that
// leaves least after the prepare steps' bound. The window starts when it
// opens and so also spans the prepare steps, and the endpoint allows no
// longer one.
func fetchWindow(now, deadline time.Time, prepare, least time.Duration) (time.Time, bool) {
	expires := minTime(now.Add(httpsboot.InstallFetchWindow), deadline)
	return expires, !expires.Before(now.Add(prepare + least))
}

// prepare reads, with GETs only, everything the install needs before its
// first effect, and refuses unless nobody else's boot is pending, Secure
// Boot is off, the boot certificates can be read, a server that is on can be
// powered off or restarted and the endpoint serves the configured loader. A
// boot root that is not enrolled and a server that is on are not refused:
// ready changes them, once the window is open. It also picks the arm mode,
// as armsOn describes.
func (k HTTPSInstall) prepare(ctx context.Context, work *site.Work, plan installPlan) (installRecord, error) {
	connection := conn(work)
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	if err != nil {
		return installRecord{}, &site.Cause{Message: "the boot settings could not be read", Err: err}
	}
	offers := connection.System.ResetTypes
	hidden := settings.URIState == redfish.URIAbsent
	armOn := k.as().armOn && armsOn(settings, offers)
	switch {
	case settings.PowerState == "":
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the BMC reports no power state, so the server cannot be shown off")
	case settings.PowerState != "Off" && !armOn && !contains(offers, "GracefulShutdown") && !contains(offers, "ForceOff"):
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the server is powered on and the BMC offers neither GracefulShutdown nor ForceOff; power it off before "+k.as().purpose)
	case !settings.UEFIOverride():
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the system does not boot in UEFI mode")
	case hidden && settings.PowerState != "Off":
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the system does not report HttpBootUri, even with the server on")
	case hidden && !k.as().armOn:
		return installRecord{}, refuse(ReasonUnsupportedTarget, hidesURIOff)
	case hidden && !armOn:
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the system does not report HttpBootUri while the server is off, and the BMC offers no power on and ForceRestart or GracefulRestart to arm the HTTP boot with the server on and restart it")
	// A BiosSetup target, armed or already consumed by a boot into firmware
	// setup, is refused like any other until a person sets the override to
	// Disabled with target None. A BMC that hides HttpBootUri while the
	// server is off is read again once the server is on, before anything is
	// armed.
	case hidden && !redfish.ClearedHidingURI(settings):
		return installRecord{}, refuse(ReasonUnsupportedTarget, pendingOverride)
	case !hidden && !redfish.Cleared(settings):
		return installRecord{}, refuse(ReasonUnsupportedTarget, pendingOverride)
	case len(settings.AllowedTargets) > 0 && !slices.Contains(settings.AllowedTargets, "UefiHttp"):
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the system does not offer UefiHttp")
	}
	secureBoot, err := connection.BMC.SecureBoot(ctx, connection.System)
	if err != nil {
		return installRecord{}, &site.Cause{Message: "the Secure Boot state could not be read", Err: err}
	}
	if secureBoot == redfish.SecureBootEnabled {
		return installRecord{}, refuse(ReasonUnsupportedTarget, "Secure Boot is on; firmware would refuse the unsigned loader. Turn it off, which takes a boot of its own, before "+k.as().purpose)
	}
	enrolled, err := k.rootEnrolled(ctx, work)
	if err != nil {
		return installRecord{}, certificatesUnread(err, "")
	}
	waiting, err := rootRemovalWaits(work, k.RootSHA256, settings.PowerState, k.now)
	switch {
	case err != nil:
		return installRecord{}, err
	case waiting && enrolled:
		return installRecord{}, refuse(ReasonUnsupportedTarget, "an earlier install asked the BMC to remove the boot root, and the BMC does that at the server's next boot, which would also drop the boot root "+k.as().purpose+
			" needs. "+bootOnceFirst+", then create "+k.as().purpose+" again")
	case waiting:
		_ = work.Store().DeleteRecord(work.Device, rootRemovalRecord, rootRemovalWaiting)
	}
	switch err := k.endpoint().HoldsLoader(ctx, k.LoaderDigest); {
	case errors.Is(err, httpsboot.ErrOlderEndpoint):
		return installRecord{}, refuse(ReasonUnsupportedTarget, olderEndpoint+" Create "+k.as().purpose+" again once the endpoint runs this site's build or a newer one")
	case errors.Is(err, httpsboot.ErrLoaderImage):
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the boot endpoint serves another loader than this site's build expects: the endpoint and the site run different builds, "+
			"and nothing was sent to the server. Create "+k.as().purpose+" again once both run the same build")
	case err != nil:
		return installRecord{}, refuse(ReasonUnsupportedTarget, "the boot endpoint is unreachable or failed TLS verification")
	}
	var macs []string
	if plan.bootMAC != "" {
		macs = append(macs, plan.bootMAC)
	}
	if !plan.pinnedBootMAC {
		if hardware, err := connection.BMC.Hardware(ctx, connection.System); err == nil {
			for _, nic := range hardware.Interfaces {
				if canonical, err := httpsboot.CanonicalMAC(nic.MACAddress); err == nil && !slices.Contains(macs, canonical) && len(macs) < httpsboot.MaxWindowMACs {
					macs = append(macs, canonical)
				}
			}
		}
	}
	style := redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model)
	if settings.URIState == redfish.URIEmpty {
		style = redfish.ClearWithEmptyString
	}
	return installRecord{Enabled: settings.OverrideEnabled, Target: settings.OverrideTarget, Mode: settings.OverrideMode, URIState: settings.URIState,
		BootNext: settings.BootNext, BootOrder: settings.BootOrder, Style: style, MACs: macs, ArmOn: armOn,
		read: true, powered: settings.PowerState != "Off", enroll: !enrolled}, nil
}

// rootEnrolled reads whether the System's Boot.Certificates holds the boot
// root.
func (k HTTPSInstall) rootEnrolled(ctx context.Context, work *site.Work) (bool, error) {
	root, err := k.rootListing(ctx, work)
	return root.Copies > 0, err
}

func (k HTTPSInstall) rootListing(ctx context.Context, work *site.Work) (redfish.BootRootListing, error) {
	return k.listing(ctx, work, []string{k.RootPEM})
}

func (k HTTPSInstall) fleetRoots() []string {
	return append([]string{k.RootPEM}, k.EarlierRootsPEM...)
}

func (k HTTPSInstall) fleetRootListing(ctx context.Context, work *site.Work) (redfish.BootRootListing, error) {
	return k.listing(ctx, work, k.fleetRoots())
}

func (k HTTPSInstall) listing(ctx context.Context, work *site.Work, roots []string) (redfish.BootRootListing, error) {
	connection := conn(work)
	certificates, err := connection.BMC.BootCertificates(ctx, connection.System)
	if err != nil {
		return redfish.BootRootListing{}, err
	}
	return redfish.FindBootRoots(certificates, roots)
}

const (
	rootRemovalBoot = 15 * time.Minute
	bootOnceFirst   = "Boot the server once and leave it on until the BMC's Boot.Certificates no longer lists the boot root. " +
		"If it stays listed, try twice with the server on, 15 minutes apart, or restart the site process: either makes the site forget the removal"
)

type rootRemoval struct {
	RootSHA256 string    `json:"rootSHA256"`
	OnSince    time.Time `json:"onSince"`
}

func rootRemovalWaits(work *site.Work, rootSHA256, power string, now func() time.Time) (bool, error) {
	var removal rootRemoval
	found, err := work.Store().GetRecord(work.Device, rootRemovalRecord, rootRemovalWaiting, &removal)
	if err != nil || !found || removal.RootSHA256 != rootSHA256 {
		return false, err
	}
	switch {
	case power != "On":
		removal.OnSince = time.Time{}
	case removal.OnSince.IsZero():
		removal.OnSince = now()
	case now().Sub(removal.OnSince) >= rootRemovalBoot:
		return false, work.Store().DeleteRecord(work.Device, rootRemovalRecord, rootRemovalWaiting)
	}
	return true, work.Store().PutRecord(work.Device, work.Fence, rootRemovalRecord, rootRemovalWaiting, removal)
}

// ready makes the server ready for the install: the boot root enrolled and
// the server off. These are the install's first writes to the server, sent
// only inside an open window. Each change is a journaled step, and neither
// is journaled when the server needs no change. rootUnsent is set when the
// worker knows the BMC took no enrollment. A loader URL too long for some
// BMCs is refused before either.
func (k HTTPSInstall) ready(ctx context.Context, work *site.Work, plan installPlan, record installRecord, window installWindow, unsent *unsentWrites) (installRecord, error) {
	if length := len(k.BootURL.WindowURL(window.BootSecret)); length > httpsboot.MaxWindowURLLength {
		return record, refuse(ReasonUnsupportedTarget, fmt.Sprintf("the boot endpoint opened a window whose loader URL is %d characters long, and Fleet arms none over %d, because a longer one can stop a BMC from showing its boot settings until it restarts; the server was not armed. Update the boot endpoint to this site's version", length, httpsboot.MaxWindowURLLength))
	}
	if err := k.enrollRoot(ctx, work, &unsent.root); err != nil {
		return record, err
	}
	if record.ArmOn {
		// The server stays on: it is armed on and restarted.
		return record, nil
	}
	if err := k.powerOff(ctx, work); err != nil {
		return record, err
	}
	return k.armOnceOff(ctx, work, plan, record, window, unsent)
}

// enrollPayload is journaled before the enrollment: the boot root's
// fingerprint.
type enrollPayload struct {
	RootSHA256 string `json:"rootSHA256"`
}

// enrollRoot adds the boot root to the System's Boot.Certificates when it is
// not there, with one POST, and requires a read of the collection to show it
// within the enrollment's bound before the install goes on. It deletes and
// replaces nothing. A resumed worker observes the collection instead of
// posting again.
func (k HTTPSInstall) enrollRoot(ctx context.Context, work *site.Work, rootUnsent *bool) error {
	connection, flow := conn(work), k.as()
	if _, begun, err := journalEntry(work, flow.enrollRoot); err != nil {
		return err
	} else if !begun {
		enrolled, err := k.rootEnrolled(ctx, work)
		if err != nil {
			return certificatesUnread(err, "; the boot root enrollment was not sent")
		}
		if enrolled {
			return work.Store().PutRecord(work.Device, work.Fence, flow.enrollRecord, work.Key(), enrollOutcome{Found: true})
		}
	}
	// Only the answer to this worker's own POST shows the BMC enrolled
	// nothing. A read that fails while a resumed worker observes an earlier
	// POST proves nothing about that POST.
	var answer error
	err := work.Step(ctx, site.Step{Name: flow.enrollRoot, Payload: enrollPayload{RootSHA256: k.RootSHA256},
		Send: func(ctx context.Context) error {
			owner, err := connection.BMC.EnrollBootCertificate(ctx, connection.System, k.RootPEM)
			if err != nil {
				answer = err
				return err
			}
			// Which POST the BMC took is known only from its answer.
			return work.Store().PutRecord(work.Device, work.Fence, flow.enrollRecord, work.Key(), enrollOutcome{OwnerGUID: owner})
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) { return k.rootEnrolled(ctx, work) }})
	var status redfish.Status
	switch {
	case errors.Is(answer, redfish.ErrNotSent) && errors.Is(answer, redfish.ErrUnsupported):
		*rootUnsent = true
		return refuse(ReasonUnsupportedTarget, "the BMC has no Boot.Certificates to enroll the boot root in; nothing was enrolled. Enroll it by hand before "+flow.purpose)
	case errors.Is(answer, redfish.ErrNotSent):
		*rootUnsent = true
		return &site.Cause{Message: "the boot root enrollment was not sent, because the BMC could not be read first; nothing was enrolled", Err: err}
	case errors.As(answer, &status) && status.Code >= 400 && status.Code < 500:
		*rootUnsent = true
		return refuse(ReasonUnsupportedTarget, "the BMC refused to enroll the boot root in Boot.Certificates; nothing was enrolled. Enroll it by hand before "+flow.purpose)
	case err != nil:
		return &site.Cause{Message: "the boot root enrollment was sent and its outcome is unknown; the server's Boot.Certificates may hold the root", Err: err}
	}
	// A BMC may list the certificate a moment after it accepts it.
	for end := k.now().Add(k.enrollWait()); ; {
		enrolled, err := k.rootEnrolled(ctx, work)
		if enrolled {
			return nil
		}
		if !k.now().Before(end) {
			return &site.Cause{Message: "the BMC accepted the boot root but a read of its Boot.Certificates does not show it", Err: err}
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
}

// powerOffPayload is journaled before the worker powers a running server
// off: when, the power state it read, and the reset types it will use.
type powerOffPayload struct {
	SentAt   time.Time `json:"sentAt"`
	Before   string    `json:"before"`
	Graceful bool      `json:"graceful"`
	Force    bool      `json:"force"`
}

// awaitOff reads power until it is Off or wait has passed.
func (k HTTPSInstall) awaitOff(ctx context.Context, work *site.Work, wait time.Duration) (bool, error) {
	connection, end := conn(work), k.now().Add(wait)
	for {
		power, err := connection.Observe(ctx)
		switch {
		case errors.Is(err, redfish.ErrIdentity):
			return false, err
		case err == nil && power.State == "Off":
			return true, nil
		case !k.now().Before(end):
			return false, err
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return false, err
		}
	}
}

// powerOff powers a server that is on off: GracefulShutdown with a bounded
// wait when the BMC offers it, then ForceOff when the BMC offers that. It
// stops whatever the server runs, which the install would overwrite anyway.
// A server that is already off is left alone and nothing is journaled. The
// step is sent again after a crash: a resumed worker sends nothing to a
// server that reads Off, and sends the resets again to one that does not.
func (k HTTPSInstall) powerOff(ctx context.Context, work *site.Work) error {
	return k.powerOffAs(ctx, work, k.as().powerOff)
}

// powerOffAs is powerOff journaled as the step name.
func (k HTTPSInstall) powerOffAs(ctx context.Context, work *site.Work, name string) error {
	connection, flow := conn(work), k.as()
	graceful, force := contains(connection.System.ResetTypes, "GracefulShutdown"), contains(connection.System.ResetTypes, "ForceOff")
	payload := powerOffPayload{SentAt: k.now().UTC(), Graceful: graceful, Force: force}
	if _, begun, err := journalEntry(work, name); err != nil {
		return err
	} else if !begun {
		power, err := connection.Observe(ctx)
		switch {
		case err != nil:
			return &site.Cause{Message: "the power state could not be read; no power off was sent", Err: err}
		case power.State == "Off":
			return nil
		case power.State == "":
			return refuse(ReasonUnsupportedTarget, "the BMC reports no power state, so the server cannot be shown off")
		case !graceful && !force:
			return refuse(ReasonUnsupportedTarget, "the server is powered on and the BMC offers neither GracefulShutdown nor ForceOff; power it off before "+flow.purpose)
		}
		payload.Before = power.State
	}
	err := work.Step(ctx, site.Step{Name: name, Payload: payload, Idempotent: true,
		Send: func(ctx context.Context) error {
			if off, err := k.awaitOff(ctx, work, 0); off || errors.Is(err, redfish.ErrIdentity) {
				return err
			}
			if graceful {
				// Only a 4xx, or a reset type the BMC stopped offering,
				// shows the shutdown was not taken. After any other failure
				// the BMC may be shutting the server down, so it gets the
				// same bounded wait before a ForceOff.
				sent := connection.Reset(ctx, "GracefulShutdown")
				var status redfish.Status
				refused := errors.Is(sent, redfish.ErrUnsupported) || (errors.As(sent, &status) && status.Code >= 400 && status.Code < 500)
				if !refused {
					if off, err := k.awaitOff(ctx, work, k.shutdownWait()); off || ctx.Err() != nil || errors.Is(err, redfish.ErrIdentity) {
						return err
					}
				}
				if sent != nil && !force {
					return sent
				}
			}
			if !force {
				return errors.New("the server did not shut down and the BMC offers no ForceOff")
			}
			if err := connection.Reset(ctx, "ForceOff"); err != nil {
				return err
			}
			off, err := k.awaitOff(ctx, work, powerOffObserve)
			if !off && err == nil {
				err = errors.New("power off not observed")
			}
			return err
		}})
	if err != nil {
		return &site.Cause{Message: "the server was powered on and the worker could not show it powered off; it may be shutting down or off", Err: err}
	}
	return nil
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
// then it opens the window as a journaled step and stores the boot secret
// the endpoint answers with. Only the open's own answer carries that secret:
// an open whose answer was lost cannot be armed, so it is unproven and the
// undo closes it. It reports closed when an earlier run of this assignment
// already closed the window.
func (k HTTPSInstall) window(ctx context.Context, work *site.Work, plan installPlan, record installRecord) (installWindow, bool, error) {
	request := func(now, fetchExpires time.Time, token string) httpsboot.OpenRequest {
		config := httpsboot.InstallConfig{Version: httpsboot.InstallConfigVersion, Operation: plan.key, SystemUUID: plan.systemUUID, Hostname: plan.hostname,
			TargetDisk: httpsboot.TargetDiskConfig{Serial: plan.serial, MinBytes: httpsboot.DefaultMinDiskBytes, OverwriteMembersWithAbsentPartners: plan.absentPartners},
			Image:      httpsboot.ImageConfig{URL: plan.imageURL, Digest: plan.imageDigest},
			Report:     httpsboot.ReportConfig{URL: httpsboot.ReportURL(k.BootURL.Addr, plan.key), Token: token}, TrustPEM: k.RootPEM}
		return httpsboot.OpenRequest{RequireDiskBoot: plan.pinnedBootMAC, Device: work.Device, Operation: work.Key(), Fence: work.Fence, MACs: record.MACs,
			LoaderDigest: k.LoaderDigest, InstallerDigest: k.InstallerDigest, FetchExpires: fetchExpires, ReportExpires: minTime(now.Add(custody.ServiceInstallationDeadline), work.Deadline), Config: config}
	}
	refused := func(err error) string {
		switch {
		case errors.Is(err, httpsboot.ErrInstallerImage):
			return "the boot endpoint serves another installer than this site's build expects: the endpoint and the site run different builds, " +
				"and nothing was sent to the server. Create the installation again once both run the same build"
		case errors.Is(err, httpsboot.ErrLoaderImage):
			return "the boot endpoint serves another loader than this site's build expects: the endpoint and the site run different builds, " +
				"and nothing was sent to the server. Create the installation again once both run the same build"
		case errors.Is(err, httpsboot.ErrWindowConflict):
			return "the boot endpoint refused the install window: another window holds the key, the Device or one of its boot MACs, it serves another installer, or it has no room"
		case errors.Is(err, httpsboot.ErrWindowDenied):
			return "the boot endpoint refused the site's token for the install window"
		case errors.Is(err, httpsboot.ErrWindowInvalid):
			return "the boot endpoint found the install window request invalid"
		case errors.Is(err, httpsboot.ErrInstallsOff):
			return "the boot endpoint serves no install windows"
		}
		return ""
	}
	return k.openWindow(ctx, work, plan.key, record, request, refused, bootstrapConfig(work, plan))
}

// openWindow is window for the request a kind renders from the time, the
// end of the fetch window and a fresh report token. refused words the
// endpoint's refusal of the open, and is empty for an answer that does not
// show the endpoint changed nothing. bootstrap, when set, is added to the
// config the open sends and never to the stored request.
func (k HTTPSInstall) openWindow(ctx context.Context, work *site.Work, key string, record installRecord,
	request func(now, fetchExpires time.Time, token string) httpsboot.OpenRequest, refused func(error) string, bootstrap *httpsboot.BootstrapConfig) (installWindow, bool, error) {
	store, flow := work.Store(), k.as()
	var window installWindow
	found, err := store.GetRecord(work.Device, flow.windowRecord, work.Key(), &window)
	if err != nil {
		return window, false, err
	}
	if !found {
		if _, requested, err := journalEntry(work, flow.window); err != nil {
			return window, false, err
		} else if requested {
			if work.Journaled(flow.close) {
				return window, true, nil
			}
			return window, false, &site.Cause{Message: "the " + flow.noun + " window's record is gone; the " + flow.noun + "'s outcome is unknown"}
		}
		token, err := httpsboot.NewSecret()
		if err != nil {
			return window, false, err
		}
		now := k.now()
		// A window that would leave firmware too little time once the server
		// is ready is refused before anything is sent, so the server is not
		// enrolled and powered off for a boot that cannot arm.
		fetchExpires, enough := fetchWindow(now, work.Deadline, k.prepareWait(conn(work).System.ResetTypes, record), k.minFetch())
		if !enough {
			return window, false, &custody.Refusal{Reason: site.ReasonDeadline, Message: "the operation's deadline leaves too short a fetch window after the server is prepared" + k.sentNothing(work, "; nothing was sent")}
		}
		window.Request = request(now, fetchExpires, token)
		if burnIn := window.Request.BurnIn; burnIn != nil &&
			window.Request.ReportExpires.Before(now.Add(burnIn.Duration()+httpsboot.BurnInWindowMargin+httpsboot.WindowClockSkew)) {
			return window, false, &custody.Refusal{Reason: site.ReasonDeadline, Message: "the operation's deadline leaves too short a report window for the burn-in's duration" + k.sentNothing(work, "; nothing was sent")}
		}
		if err := window.Request.Validate(key); err != nil {
			return window, false, &custody.Refusal{Reason: ReasonInputs, Message: "the " + flow.noun + " window request does not validate"}
		}
		if err := store.PutRecord(work.Device, work.Fence, flow.windowRecord, work.Key(), window); err != nil {
			return window, false, err
		}
	}
	keep := func(status httpsboot.WindowStatus) error {
		switch {
		case !ownWindow(work, status):
			return errors.New("the endpoint answered with another operation's window")
		case !window.holds(status):
			return errors.New("the endpoint's window does not have the boot secret this " + flow.noun + " holds")
		}
		return store.PutRecord(work.Device, work.Fence, flow.windowRecord, work.Key(), window)
	}
	err = work.Step(ctx, site.Step{Name: flow.window,
		Send: func(ctx context.Context) error {
			send := window.Request
			send.Config.Bootstrap = bootstrap
			// An endpoint that cannot answer now is asked again: the open is
			// the same request each time, and one that did land is answered
			// with its window and boot secret.
			opened, err := k.endpoint().OpenWindow(ctx, key, send)
			if err != nil {
				return openError{err}
			}
			window.BootSecret = opened.BootSecret
			return keep(opened.WindowStatus)
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			status, found, err := k.endpoint().Window(ctx, key)
			if err != nil || !found || !ownWindow(work, status) {
				return false, err
			}
			return true, keep(status)
		}})
	if err == nil {
		if !httpsboot.ValidBootSecret(window.BootSecret) {
			return window, false, &site.Cause{Message: "the " + flow.noun + " window's boot secret is not recorded, so no boot can be armed for it"}
		}
		return window, false, nil
	}
	// Only the open's own answer shows the endpoint changed nothing. A read
	// that fails while a resumed worker observes an earlier open proves
	// nothing about that open.
	var opened openError
	if !errors.As(err, &opened) {
		return window, false, unproven("the "+flow.noun+" window was requested and its outcome is unknown", err)
	}
	reason, message := custody.ReasonMediaWindowRefused, refused(opened.err)
	if bootstrap != nil && errors.Is(opened.err, httpsboot.ErrBootstrapMismatch) {
		reason, message = site.ReasonInputMismatch, "the boot endpoint found that the bootstrap data does not match its digest, and refused the install window; nothing was sent to the server"
	}
	if message == "" {
		return window, false, unproven("the "+flow.noun+" window was requested and its outcome is unknown", err)
	}
	// The endpoint changed nothing: drop the report token now.
	if deleteErr := store.DeleteRecord(work.Device, flow.windowRecord, work.Key()); deleteErr != nil {
		return window, false, errors.Join(err, deleteErr)
	}
	return window, false, &custody.Refusal{Reason: reason, Message: message}
}

// patientEndpoint is the boot endpoint with every call repeated while the
// endpoint cannot answer, under whileUnavailable. Every call the worker
// makes once goes through it: the open, the reads before an effect, the
// disk boot confirmation and the closes. A read that a loop makes again
// until a deadline of its own uses the endpoint itself, and is repeated by
// its loop.
//
// Repeating is safe because the endpoint answers each call the same way
// however often it arrives. The open of the same request is answered with
// the window it opened. A confirmation of a disk boot that is already
// confirmed, and a close of a window that is already closed, are answered
// as the first was and change nothing.
type patientEndpoint struct{ k HTTPSInstall }

var _ InstallEndpoint = patientEndpoint{}

// endpoint is the boot endpoint for a call the worker makes once.
func (k HTTPSInstall) endpoint() patientEndpoint { return patientEndpoint{k} }

func otherImage(err error) bool {
	return errors.Is(err, httpsboot.ErrInstallerImage) || errors.Is(err, httpsboot.ErrBurnInImage) || errors.Is(err, httpsboot.ErrLoaderImage)
}

// servedLoader reads from a window's status which loader its boot was
// served. It returns the digest when it is another than the one this site's
// build named, and nothing when it is that one or no loader was served yet.
//
// An endpoint process that does not hold the window's loader serves its own,
// because firmware does not ask again after a refusal. The endpoint attests
// that loader by the window's scope: a process answers a window's loader URL
// only when its boot root and boot address are the ones the window was
// opened under, and the status carries both. The worker accepts another
// loader exactly when they are its own root and address, which is what the
// loader has to share with the one it named: it then verifies the same
// endpoint and chains to the same address. A served loader the status does
// not place in this site's scope fails the operation.
func (k HTTPSInstall) servedLoader(status httpsboot.WindowStatus) (string, error) {
	served := status.Served.LoaderDigest
	if served == "" || served == k.LoaderDigest {
		return "", nil
	}
	if status.BootRootSHA256 != k.RootSHA256 || status.BootAddress != k.BootURL.Addr.String() {
		noun := k.as().noun
		return "", &site.Cause{Message: "the boot endpoint served the loader " + served + ", which this site's build did not name, and does not report it as built for this site's boot root and boot address; the " + noun + "'s outcome is unknown"}
	}
	return served, nil
}

// loaderNote says, beside a success, that the boot was served another
// loader than the one this site's build named. The window is read once: a
// closed window still answers, and one that cannot be read adds no note.
func (k HTTPSInstall) loaderNote(ctx context.Context, key string) string {
	status, found, err := k.Endpoint.Window(ctx, key)
	if err != nil || !found {
		return ""
	}
	return k.otherLoader(status)
}

// otherLoader words a served loader that is not the one this site's build
// named, and is empty when there is none to word.
func (k HTTPSInstall) otherLoader(status httpsboot.WindowStatus) string {
	served, err := k.servedLoader(status)
	if err != nil || served == "" {
		return ""
	}
	return "firmware was served the loader " + served + " in place of the " + k.LoaderDigest + " this site's build named: the endpoint process that answered " +
		"runs another build and served its own loader, built for the same boot root and boot address"
}

// joinNotes joins the notes that are not empty.
func joinNotes(notes ...string) string {
	return strings.Join(slices.DeleteFunc(notes, func(note string) bool { return note == "" }), ". ")
}

// OpenWindow sends the same open until the endpoint answers it. A process
// that serves another image than the request names answers that it cannot
// open the window and that another process may: during a rollout from one
// image to the next, the next try reaches a process with the image. When
// every try was answered so, no process serves the image and the error says
// which image differs, as a refusal that changed nothing. When some try got
// no answer at all, that try may still open the window on a process with
// the image, so the outcome is unknown and the error says only that the
// endpoint was unavailable.
func (p patientEndpoint) OpenWindow(ctx context.Context, key string, request httpsboot.OpenRequest) (httpsboot.OpenedWindow, error) {
	var opened httpsboot.OpenedWindow
	unanswered := false
	err := p.k.whileUnavailable(ctx, func() (err error) {
		opened, err = p.k.Endpoint.OpenWindow(ctx, key, request)
		unanswered = unanswered || (errors.Is(err, httpsboot.ErrEndpointUnavailable) && !otherImage(err))
		return err
	})
	if err != nil && otherImage(err) && unanswered {
		err = fmt.Errorf("%w: a process answered that it serves another image, after a try that got no answer and may have opened the window", httpsboot.ErrEndpointUnavailable)
	}
	return opened, err
}

func (p patientEndpoint) Window(ctx context.Context, key string) (status httpsboot.WindowStatus, found bool, err error) {
	err = p.k.whileUnavailable(ctx, func() (err error) {
		status, found, err = p.k.Endpoint.Window(ctx, key)
		return err
	})
	return status, found, err
}

func (p patientEndpoint) ConfirmDiskBoot(ctx context.Context, key string, confirmation httpsboot.DiskBootConfirmation) error {
	return p.k.whileUnavailable(ctx, func() error { return p.k.Endpoint.ConfirmDiskBoot(ctx, key, confirmation) })
}

func (p patientEndpoint) AuthorizeErase(ctx context.Context, key string, authorization httpsboot.EraseAuthorization) error {
	return p.k.whileUnavailable(ctx, func() error { return p.k.Endpoint.AuthorizeErase(ctx, key, authorization) })
}

func (p patientEndpoint) CloseWindow(ctx context.Context, key string) error {
	return p.k.whileUnavailable(ctx, func() error { return p.k.Endpoint.CloseWindow(ctx, key) })
}

func (p patientEndpoint) CloseOwnedWindow(ctx context.Context, key string, owner httpsboot.DiskBootConfirmation) error {
	return p.k.whileUnavailable(ctx, func() error { return p.k.Endpoint.CloseOwnedWindow(ctx, key, owner) })
}

// HoldsLoader asks until a process answers that it holds the loader. During
// a rollout the process that answers may be the older one, which does not
// hold a newer site's loader or, older still, cannot say what it holds; the
// next try reaches one that does.
func (p patientEndpoint) HoldsLoader(ctx context.Context, digest string) error {
	return p.k.whileUnavailable(ctx, func() error { return p.k.Endpoint.HoldsLoader(ctx, digest) })
}

func (p patientEndpoint) BurnInDigest(ctx context.Context) (digest string, err error) {
	err = p.k.whileUnavailable(ctx, func() error {
		digest, err = p.k.Endpoint.BurnInDigest(ctx)
		return err
	})
	return digest, err
}

// whileUnavailable calls the endpoint until it answers something other than
// httpsboot.ErrEndpointUnavailable, for at most endpointWait. An endpoint
// process that has not loaded its windows, cannot reach the API they are
// kept in, or is being replaced answers so, as does one that cannot be
// reached or does not answer in time. It says nothing about the window: the
// answer is never read as a window that is missing.
func (k HTTPSInstall) whileUnavailable(ctx context.Context, call func() error) error {
	end := k.now().Add(k.endpointWait())
	for {
		err := call()
		if !errors.Is(err, httpsboot.ErrEndpointUnavailable) || !k.now().Before(end) {
			return err
		}
		if sleepErr := sleep(ctx, k.endpointRetry()); sleepErr != nil {
			return errors.Join(err, sleepErr)
		}
	}
}

// openError is the boot endpoint's answer to the window open itself.
type openError struct{ err error }

func (e openError) Error() string { return e.err.Error() }
func (e openError) Unwrap() error { return e.err }

// install arms the one-time HTTPS boot, powers the server on into the
// installer, waits for the disk written and the server off, restores the
// boot settings, powers the server on from its disk and verifies the
// installed OS's first-boot report. Each effect is journaled before it is
// sent and is never sent twice, except a power on the BMC answered with
// HTTP 503.
func (k HTTPSInstall) install(ctx context.Context, work *site.Work, plan installPlan, record installRecord, window installWindow) error {
	if work.Journaled(stepReportVerified) {
		return nil
	}
	if _, restoring, err := journalEntry(work, stepInstallRestore); err != nil {
		return err
	} else if !restoring {
		if err := k.arm(ctx, work, plan, record, window); err != nil {
			return err
		}
		if err := k.armedWindow(work, window); err != nil {
			return err
		}
		if err := k.bootArmed(ctx, work, plan, record, window); err != nil {
			return err
		}
		if err := k.awaitInstaller(ctx, work, plan, window); err != nil {
			return err
		}
		if err := k.provenArm(ctx, work, plan, window); err != nil {
			return err
		}
	} else if err := k.armedWindow(work, window); err != nil {
		return err
	}
	restored, err := k.restore(ctx, work, plan, record, nil)
	if err != nil {
		return unproven("the boot settings restore is unverified", err)
	}
	if err := k.removeRoot(ctx, work); err != nil && ctx.Err() != nil {
		return err
	}
	written, err := k.verifiedBootstrap(ctx, work, plan, window)
	if err != nil {
		return err
	}
	if len(written.Overwritten) > 0 {
		if err := work.Store().PutRecord(work.Device, work.Fence, installOverwrittenRecord, work.Key(), written.Overwritten); err != nil {
			return err
		}
	}
	if err := k.powerOn(ctx, work, stepDiskPowerOn, plan, window, restored, written); err != nil {
		return err
	}
	if _, err := rootRemovalWaits(work, k.RootSHA256, "On", k.now); err != nil {
		return err
	}
	if plan.pinnedBootMAC {
		confirmation := httpsboot.DiskBootConfirmation{Operation: work.Key(), Fence: work.Fence, BootSecretSHA256: httpsboot.SecretSHA256(window.BootSecret)}
		if err := work.Step(ctx, site.Step{Name: stepConfirmDiskBoot, Payload: confirmation, Idempotent: true, Send: func(ctx context.Context) error {
			err := k.endpoint().ConfirmDiskBoot(ctx, plan.key, confirmation)
			if err == nil {
				return nil
			}
			status, found, readErr := k.endpoint().Window(ctx, plan.key)
			if readErr == nil && found && status.ReportOpen && !status.Closed && ownWindow(work, status) && status.BootSecretSHA256 == confirmation.BootSecretSHA256 && status.ReportPhase == httpsboot.ReportPhaseDiskBoot {
				return nil
			}
			return err
		}}); err != nil {
			return unproven("the endpoint has not confirmed the disk boot report phase", err)
		}
	}
	first, err := k.awaitReport(ctx, work, plan, window)
	if err != nil {
		return err
	}
	if err := work.Step(ctx, site.Step{Name: stepReportVerified, Payload: first, Idempotent: true, Send: func(context.Context) error { return nil }}); err != nil {
		return err
	}
	k.clearHiddenURI(ctx, work, plan)
	return nil
}

// armPayload is journaled before the arm: the loader URL with its boot
// secret left out, and the secret's SHA-256. The journal never holds the
// secret; the digest is what later proves that the URI a BMC stores is the
// one this install armed, and that the window the endpoint holds is the one
// the arm was made for.
type armPayload struct {
	URI              string `json:"uri"`
	BootSecretSHA256 string `json:"bootSecretSHA256"`
}

// journaledArm is the arm the install journaled, if it journaled one.
func (k HTTPSInstall) journaledArm(work *site.Work) (armPayload, bool, error) {
	flow := k.as()
	entry, armed, err := journalEntry(work, flow.arm)
	if err != nil || !armed {
		return armPayload{}, false, err
	}
	var payload armPayload
	if json.Unmarshal(entry.Payload, &payload) != nil || len(payload.BootSecretSHA256) != 64 {
		return armPayload{}, true, &site.Cause{Message: "the " + flow.noun + " journal does not record the boot URL the arm used; the " + flow.noun + "'s outcome is unknown"}
	}
	return payload, true, nil
}

// armedWindow fails when the window record holds another boot secret than
// the one the journaled arm used.
func (k HTTPSInstall) armedWindow(work *site.Work, window installWindow) error {
	payload, armed, err := k.journaledArm(work)
	if err != nil || !armed {
		return err
	}
	if !httpsboot.SecretMatches(window.BootSecret, payload.BootSecretSHA256) {
		return &site.Cause{Message: "the " + k.as().noun + " window's boot secret is not the one the journaled arm used; the " + k.as().noun + "'s outcome is unknown"}
	}
	return nil
}

// lostWindow words a window the endpoint no longer holds, or holds as
// another open than this operation's.
func (k HTTPSInstall) lostWindow() *site.Cause {
	noun := k.as().noun
	return &site.Cause{Message: "the boot endpoint no longer holds the " + noun + " window this operation opened; the " + noun + "'s outcome is unknown"}
}

// confirmWindow reads the window before an effect on the server and fails
// unless it is still this operation's, the one it opened, and open for what
// the effect starts. An endpoint that cannot answer is asked again for a
// bounded time: that answer says nothing about the window, so the effect is
// neither sent on it nor refused as if the window were gone.
func (k HTTPSInstall) confirmWindow(ctx context.Context, work *site.Work, plan installPlan, window installWindow, step string) error {
	noun := k.as().noun
	status, found, err := k.endpoint().Window(ctx, plan.key)
	switch {
	case err != nil:
		return &site.Cause{Message: "the boot endpoint could not be read before " + step + "; it was not sent", Err: err}
	case !found || !window.holds(status):
		return k.lostWindow()
	case !ownWindow(work, status):
		return &site.Cause{Message: "the boot endpoint's window belongs to another operation"}
	case status.Closed:
		return &site.Cause{Message: "the " + noun + " window closed before " + step + "; it was not sent"}
	case plan.pinnedBootMAC && status.ReportPhase != httpsboot.ReportPhasePending:
		return &site.Cause{Message: "the install window is not waiting for disk boot confirmation"}
	case status.Report != nil:
		return &site.Cause{Message: "the boot endpoint took a first-boot report before the installed OS booted, so no report can prove the install"}
	case status.BurnIn != nil && (status.BurnIn.Report != nil || status.BurnIn.State != ""):
		return &site.Cause{Message: "the boot endpoint heard from a burn-in image before " + step + ", so nothing it reports can prove the burn-in; it was not sent"}
	case step != stepDiskPowerOn && !status.FetchOpen:
		return &site.Cause{Message: "the " + noun + " window's fetch window ended before " + step + "; it was not sent"}
	case step == stepDiskPowerOn && !status.ReportOpen:
		return &site.Cause{Message: "the " + noun + " window's report window ended before " + step + "; it was not sent"}
	}
	return nil
}

// arm sends a PATCH, conditional on the ETag of a read that still shows the
// recorded settings with the server off, or on for a record that arms on,
// arming a one-time UEFI HTTP boot from the window's loader URL. That URL carries the window's boot secret,
// so only its redacted form and the secret's digest are journaled. A BMC that
// refuses the precondition while a fresh read still shows those settings is
// sent the arm again, up to six times. A resumed worker never arms: it
// observes the BMC for the URL the journaled digest names, and fails if the
// window record holds another secret.
func (k HTTPSInstall) arm(ctx context.Context, work *site.Work, plan installPlan, record installRecord, window installWindow) error {
	connection, flow := conn(work), k.as()
	uri := k.BootURL.WindowURL(window.BootSecret)
	if _, intended, err := k.journaledArm(work); err != nil {
		return err
	} else if !intended {
		if err := k.confirmWindow(ctx, work, plan, window, flow.arm); err != nil {
			return err
		}
	} else if err := k.armedWindow(work, window); err != nil {
		return err
	}
	// The arm is sent only in the power state the mode arms in: off, or on
	// for a BMC that is armed on and restarted.
	power := "Off"
	if record.ArmOn {
		power = "On"
	}
	guard := func(b redfish.BootSettings) bool { return b.PowerState == power && record.unchanged(b) }
	err := work.Step(ctx, k.armStep(work, plan, window, func(ctx context.Context) error {
		for attempt := 1; ; attempt++ {
			err := connection.BMC.SetHTTPBootOnce(ctx, connection.System, uri, guard)
			if !errors.Is(err, redfish.ErrPrecondition) || attempt == armPreconditionAttempts {
				return err
			}
			if settings, readErr := connection.BMC.BootSettings(ctx, connection.System); readErr != nil || !guard(settings) {
				return err
			}
			if sleep(ctx, k.poll()) != nil {
				return err
			}
		}
	}))
	if err == nil {
		return nil
	}
	if _, intended, _ := journalEntry(work, flow.powerOn); intended {
		return unproven("the HTTP boot arm could not be shown applied", err)
	}
	if ctx.Err() == nil && (errors.Is(err, redfish.ErrUnverified) || (work.Journaled(flow.arm+armAcknowledged) && redfish.Unrenderable(err))) {
		return work.Step(ctx, site.Step{Name: flow.arm + armAcknowledged, Send: func(context.Context) error { return nil }})
	}
	var partly *redfish.NotApplied
	if errors.As(err, &partly) && (partly.After.OverrideEnabled != "Once" || partly.After.OverrideTarget != "UefiHttp" || partly.After.URIState != redfish.URIValue) {
		return k.armedPartly(ctx, work, record, partly.After, err)
	}
	var status redfish.Status
	switch {
	case errors.Is(err, redfish.ErrBootChanged):
		// A BMC that hides HttpBootUri while the server is off reads it
		// differently once the server is off.
		same := record.unchanged
		if record.ArmOn {
			same = record.unchangedButURI
		}
		if settings, readErr := connection.BMC.BootSettings(ctx, connection.System); readErr == nil && same(settings) && settings.PowerState != power {
			if record.ArmOn {
				return refuse(ReasonUnsupportedTarget, "the server powered off after the boot settings were recorded with it on; the arm was not sent")
			}
			return refuse(ReasonUnsupportedTarget, "the server powered on after the boot settings were recorded; the arm was not sent")
		}
		return refuse(ReasonUnsupportedTarget, "the boot settings changed after they were recorded; the arm was not sent and they were left in place")
	case errors.Is(err, redfish.ErrUnguarded):
		return refuse(ReasonUnsupportedTarget, "the BMC reports no ETag, so the arm could not be made conditional; the arm was not sent")
	case errors.Is(err, redfish.ErrPrecondition):
		if settings, readErr := connection.BMC.BootSettings(ctx, connection.System); readErr == nil && guard(settings) {
			return refuse(ReasonUnsupportedTarget, "the BMC refused the conditional arm although the boot settings had not changed, as with a weak ETag; it applied nothing")
		}
		return refuse(ReasonUnsupportedTarget, "the boot settings changed between the guarded read and the arm; the BMC applied nothing and they were left in place")
	case errors.As(err, &status) && status.Code >= 400 && status.Code < 500:
		if settings, readErr := connection.BMC.BootSettings(ctx, connection.System); readErr == nil && record.unchanged(settings) {
			return refuse(ReasonUnsupportedTarget, "the BMC rejected the HTTP boot override; nothing was applied")
		}
	}
	return unproven("the HTTP boot arm was sent and its outcome is unknown", err)
}

const (
	armAcknowledged         = " acknowledged"
	armPreconditionAttempts = 6
	armNIC                  = " NIC"
)

func (k HTTPSInstall) armedNIC(ctx context.Context, work *site.Work, window installWindow, within time.Duration) error {
	flow, connection := k.as(), conn(work)
	if _, recorded, err := journalEntry(work, flow.arm+armNIC); err != nil || recorded {
		return err
	}
	read, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	options, err := connection.BMC.BootOptions(read, connection.System)
	if err != nil {
		return nil
	}
	digest := httpsboot.SecretSHA256(window.BootSecret)
	armed := func(uri string) bool {
		secret, windowURL := bootURISecret(uri, k.BootURL)
		return windowURL && httpsboot.SecretMatches(secret, digest)
	}
	for _, mac := range redfish.URIBootMACs(options, armed) {
		if mac == "" {
			continue
		}
		bound, err := httpsboot.CanonicalMAC(mac[0:2] + ":" + mac[2:4] + ":" + mac[4:6] + ":" + mac[6:8] + ":" + mac[8:10] + ":" + mac[10:12])
		if err != nil {
			return nil
		}
		return work.Step(ctx, site.Step{Name: flow.arm + armNIC, Payload: bound, Send: func(context.Context) error { return nil }})
	}
	return nil
}

func (k HTTPSInstall) otherNIC(work *site.Work, plan installPlan) string {
	entry, recorded, err := journalEntry(work, k.as().arm+armNIC)
	if err != nil || !recorded {
		return ""
	}
	var bound string
	if json.Unmarshal(entry.Payload, &bound) != nil || bound == "" || bound == plan.bootMAC || plan.bootMAC == "" {
		return ""
	}
	return "the firmware's HTTP boot option was bound to NIC " + bound + ", not the boot interface " + plan.bootMAC +
		", so the network on that NIC must reach the boot endpoint, or the boot interface must be the NIC the BMC binds HTTP boot to"
}

func (k HTTPSInstall) armStep(work *site.Work, plan installPlan, window installWindow, send func(context.Context) error) site.Step {
	connection, digest := conn(work), httpsboot.SecretSHA256(window.BootSecret)
	return site.Step{Name: k.as().arm, Payload: armPayload{URI: k.BootURL.RedactedWindowURL(), BootSecretSHA256: digest}, Send: send,
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err == nil && settings.OverrideEnabled == "Once" && ownedByInstall(settings, k.BootURL, digest) {
				return true, nil
			}
			if status, found, readErr := k.endpoint().Window(ctx, plan.key); readErr == nil && found && window.holds(status) && ownWindow(work, status) && status.Served.Loader {
				return true, nil
			}
			return false, err
		}}
}

func (k HTTPSInstall) armUnverified(work *site.Work) bool {
	return work.Journaled(k.as().arm+armAcknowledged) && !work.Journaled(k.as().arm)
}

func (k HTTPSInstall) provenArm(ctx context.Context, work *site.Work, plan installPlan, window installWindow) error {
	if !k.armUnverified(work) {
		return nil
	}
	if err := work.Step(ctx, k.armStep(work, plan, window, nil)); err != nil {
		return unproven("the BMC acknowledged the HTTP boot arm and the boot endpoint never served its loader", err)
	}
	return nil
}

// installPowerPayload is journaled before a power on: when it was sent and, for
// the disk boot, the BootNext and BootOrder the restore left and the
// bootstrap digest the installer reported in its written status. The
// evidence takes that digest from here, never from the site's payload.
type installPowerPayload struct {
	SentAt             time.Time `json:"sentAt"`
	BootNext           string    `json:"bootNext,omitempty"`
	BootOrder          []string  `json:"bootOrder,omitempty"`
	InstallerBootstrap string    `json:"installerBootstrap,omitempty"`
}

// powerOn confirms the window, sends one power on and reads it back for up
// to powerOnObserve. One the BMC answers with HTTP 503 is sent again for up
// to powerOnBusy, each time only after the fence and the window are checked
// again. After a lost response it is observed, never sent again:
// power reported On, or for the installer a consumed override or a delivery
// from the window, shows the boot began. Once the BMC answered HTTP 503, a
// consumed override shows nothing: the BMC may have dropped it. An empty or Unknown power state
// proves nothing.
func (k HTTPSInstall) powerOn(ctx context.Context, work *site.Work, name string, plan installPlan, window installWindow, restored redfish.BootSettings, written httpsboot.InstallerStatus) error {
	connection := conn(work)
	payload := installPowerPayload{SentAt: k.now().UTC(), BootNext: restored.BootNext, BootOrder: restored.BootOrder, InstallerBootstrap: written.Bootstrap}
	if entry, intended, err := journalEntry(work, name); err != nil {
		return err
	} else if intended {
		var recorded installPowerPayload
		if json.Unmarshal(entry.Payload, &recorded) == nil && !recorded.SentAt.IsZero() {
			payload = recorded
		}
	} else if err := k.confirmWindow(ctx, work, plan, window, name); err != nil {
		return err
	}
	began := func(power redfish.Power) bool {
		return power.State == "On" || (name == k.as().powerOn && power.OverrideEnabled != "Once")
	}
	unverified := name == k.as().powerOn && k.armUnverified(work)
	fetched := func(ctx context.Context) (bool, error) {
		status, _, err := k.readWindowFrom(ctx, k.endpoint(), work, plan, window)
		return err == nil && name == k.as().powerOn && bootFetched(status), err
	}
	busy := false
	resend := func(ctx context.Context) (powerOnCheck, error) {
		settings, readErr := connection.BMC.BootSettings(ctx, connection.System)
		if errors.Is(readErr, redfish.ErrIdentity) {
			return powerOnWait, readErr
		}
		if readErr == nil && settings.PowerState == "On" {
			return powerOnBegan, nil
		}
		if delivered, err := fetched(ctx); err != nil {
			return powerOnWait, err
		} else if delivered {
			return powerOnBegan, nil
		}
		switch {
		case readErr != nil && !redfish.Unrenderable(readErr), readErr == nil && settings.PowerState != "Off":
			return powerOnWait, nil
		case readErr == nil && name == k.as().powerOn && !ownedByInstall(settings, k.BootURL, k.armedSecretSHA256(ctx, work, plan)):
			return powerOnWait, &site.Cause{Message: "the BMC no longer shows this " + k.as().noun + "'s boot override"}
		case readErr == nil && name != k.as().powerOn && !clearedRead(settings):
			return powerOnWait, &site.Cause{Message: "a boot override was armed"}
		case readErr == nil && name == k.as().powerOn && settings.OverrideEnabled != "Once":
			return powerOnWait, nil
		}
		if err := k.confirmWindow(ctx, work, plan, window, name); err != nil {
			return powerOnWait, err
		}
		return powerOnResend, nil
	}
	awaitBusy := func(ctx context.Context) (bool, error) {
		end := payload.SentAt.Add(powerOnBusy)
		for {
			power, err := connection.Observe(ctx)
			if errors.Is(err, redfish.ErrIdentity) || (err == nil && power.State == "On") {
				return err == nil, err
			}
			if delivered, err := fetched(ctx); err != nil || delivered {
				return delivered, err
			}
			if !k.now().Before(end) {
				return false, err
			}
			if err := sleep(ctx, k.poll()); err != nil {
				return false, err
			}
		}
	}
	err := work.Step(ctx, site.Step{Name: name, Payload: payload,
		Send: func(ctx context.Context) error {
			if begun, err := sendPowerOn(ctx, work, k.now, k.poll(), func() error {
				busy = true
				return work.Step(ctx, site.Step{Name: name + answeredBusy, Idempotent: true, Send: func(context.Context) error { return nil }})
			}, resend); err != nil || begun {
				return err
			}
			end := k.now().Add(powerOnObserve)
			for {
				power, err := connection.Observe(ctx)
				switch {
				case errors.Is(err, redfish.ErrIdentity):
					return err
				case err == nil && (power.State == "On" || (!busy && began(power))):
					return nil
				}
				if busy {
					if delivered, err := fetched(ctx); err != nil || delivered {
						return err
					}
				}
				switch {
				case !k.now().Before(end):
					if unverified && redfish.Unrenderable(err) {
						return nil
					}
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
			if work.Journaled(name + answeredBusy) {
				return awaitBusy(ctx)
			}
			power, err := connection.Observe(ctx)
			if err != nil {
				return false, err
			}
			if power.State == "On" {
				return true, nil
			}
			status, found, err := k.endpoint().Window(ctx, plan.key)
			if err == nil && found && window.holds(status) {
				if name == k.as().powerOn && (power.OverrideEnabled != "Once" || status.Served.Script || status.ConfigHandedOut() || status.Installer.State != "" || (status.BurnIn != nil && status.BurnIn.State != "")) {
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

func bootFetched(status httpsboot.WindowStatus) bool {
	return status.Served.Loader || status.Served.Script || status.ConfigHandedOut() || status.Installer.State != "" || (status.BurnIn != nil && status.BurnIn.State != "")
}

// verifiedBootstrap gates the disk boot of an installation that names a
// bootstrap Secret or sets public user-data: the installer's written status must carry exactly the
// admitted digest. It returns the written status it read. A resumed
// worker that already intended the disk boot checked it before, and its
// journaled disk boot holds the digest.
func (k HTTPSInstall) verifiedBootstrap(ctx context.Context, work *site.Work, plan installPlan, window installWindow) (httpsboot.InstallerStatus, error) {
	if plan.bootstrap == "" && !plan.recordOverwritten {
		return httpsboot.InstallerStatus{}, nil
	}
	if _, intended, err := journalEntry(work, stepDiskPowerOn); err != nil || intended {
		return httpsboot.InstallerStatus{}, err
	}
	status, read, err := k.readWindowFrom(ctx, k.endpoint(), work, plan, window)
	switch {
	case err != nil:
		return httpsboot.InstallerStatus{}, err
	case !read && plan.bootstrap == "":
		return httpsboot.InstallerStatus{}, nil
	case !read:
		return httpsboot.InstallerStatus{}, &site.Cause{Message: "the boot endpoint could not be read before " + stepDiskPowerOn + "; it was not sent"}
	case plan.bootstrap != "" && (status.Installer.State != httpsboot.InstallerWritten || status.Installer.Bootstrap != plan.bootstrap):
		return httpsboot.InstallerStatus{}, &custody.Refusal{Reason: custody.ReasonBootstrapUnverified, Message: "the installer did not verify the admitted bootstrap data on disk"}
	case status.Installer.State != httpsboot.InstallerWritten:
		return httpsboot.InstallerStatus{}, nil
	}
	written := httpsboot.InstallerStatus{Bootstrap: status.Installer.Bootstrap}
	if plan.recordOverwritten {
		written.Overwritten = status.Installer.Overwritten
	}
	return written, nil
}

// readWindow reads the window. It reports read false when the endpoint
// could not be read, and fails on a window the endpoint lost or gave to
// another operation.
func (k HTTPSInstall) readWindow(ctx context.Context, work *site.Work, plan installPlan, window installWindow) (httpsboot.WindowStatus, bool, error) {
	return k.readWindowFrom(ctx, k.Endpoint, work, plan, window)
}

// readWindowFrom is readWindow of endpoint: the endpoint itself for a read
// that a loop makes again, and k.endpoint() for a read made once.
func (k HTTPSInstall) readWindowFrom(ctx context.Context, endpoint InstallEndpoint, work *site.Work, plan installPlan, window installWindow) (httpsboot.WindowStatus, bool, error) {
	status, found, err := endpoint.Window(ctx, plan.key)
	switch {
	case errors.Is(err, httpsboot.ErrWindowUnreadable):
		return status, false, &site.Cause{Message: "the boot endpoint serves a window status this site's build cannot read, so the endpoint runs a newer build: roll the sites before or with the endpoint", Err: err}
	case err != nil:
		return status, false, nil
	case !found || !window.holds(status):
		return status, false, k.lostWindow()
	case !ownWindow(work, status):
		return status, false, &site.Cause{Message: "the boot endpoint's window belongs to another operation"}
	}
	return status, true, nil
}

// awaitInstaller waits until the installer reported the disk written and the
// server is off. The installer failing, no status within the fetch
// window, or the server off without the disk written, fails the install.
func (k HTTPSInstall) awaitInstaller(ctx context.Context, work *site.Work, plan installPlan, window installWindow) error {
	watch, written := k.watchPower(work), false
	var offSince time.Time
	var served httpsboot.Served
	var writeReported bool
	fetchExpires := window.Request.FetchExpires
	work.Report(ops.StepAwaitingInstaller, &fetchExpires)
	for {
		power, powerErr := watch.read(ctx, written)
		if errors.Is(powerErr, redfish.ErrIdentity) {
			return &site.Cause{Message: "the BMC reports another system", Err: powerErr, Outcome: ops.CauseWrongServer}
		}
		status, read, err := k.readWindow(ctx, work, plan, window)
		if err != nil {
			return err
		}
		if read && !status.Served.Loader && k.now().Before(window.Request.FetchExpires) {
			if err := k.armedNIC(ctx, work, window, max(k.poll(), time.Second)); err != nil {
				return err
			}
		}
		if read {
			if _, err := k.servedLoader(status); err != nil {
				return err
			}
			heardInstall(work, k.now(), status, &served, &writeReported)
			switch {
			case status.Closed:
				return &site.Cause{Message: "the install window closed before the installer finished", Outcome: ops.CauseTimedOut}
			case status.Report != nil:
				return &site.Cause{Message: "the boot endpoint took a first-boot report before the installed OS booted, so no report can prove the install"}
			case status.Installer.State == httpsboot.InstallerFailed:
				return &site.Cause{Message: custody.InstallerFailedPrefix + installerCode(status.Installer.Code) + blockedBy(plan.serial, status.Installer)}
			case status.Installer.State == "" && !k.now().Before(window.Request.FetchExpires):
				if status.Served.Config {
					return &site.Cause{Message: "the fetch window ended with no installer running: its config was consumed, and a failed transfer or a dead installer never used it", Outcome: k.as().notStarted}
				}
				if status.ConfigHandedOut() {
					return &site.Cause{Message: fetchEndedUnreported + configHandedOut + ", so an installer may be running"}
				}
				return &site.Cause{Message: fetchEndedUnreported + k.nothingFetched(ctx, work, plan, status), Err: errNothingFetched, Outcome: k.as().notStarted}
			}
		}
		written = read && status.Installer.State == httpsboot.InstallerWritten
		if read && powerErr == nil {
			if power.State == "Off" {
				if written {
					return nil
				}
				if offSince.IsZero() {
					offSince = k.now()
				}
				if k.now().Sub(offSince) > k.offGrace() {
					return &site.Cause{Message: "the server powered off before the installer reported the disk written", Outcome: ops.CauseServerPoweredOff}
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

const (
	fetchEndedUnreported = "the fetch window ended before an installer reported: "
	configFateUnreported = "the boot endpoint runs an older build that does not say whether the installer's config was handed out, so "
	configHandedOut      = "its config was handed out, and the boot endpoint has no record that all of it arrived"
)

// errNothingFetched marks a fetch window that ended with no fetch of the
// config on record. The read may be behind the endpoint, so it does not
// prove that no installer runs: configFate does.
var errNothingFetched = errors.New("the fetch window ended with no fetch of the installer's config on record")

// nothingFetched says what is known of a boot with no fetched config on
// record: how far the endpoint served it, whether firmware took the BMC's
// one-time override, and the NIC the firmware bound the boot to when it is
// not the boot interface. The endpoint records requests, not TLS handshakes, so a
// refused handshake and no connection at all read the same.
func (k HTTPSInstall) nothingFetched(ctx context.Context, work *site.Work, plan installPlan, status httpsboot.WindowStatus) string {
	if status.Served.Loader {
		return joinNotes("firmware fetched the loader over HTTPS, and the boot endpoint had recorded no fetch of the installer's config", k.otherLoader(status))
	}
	notes := []string{k.loaderUnfetched(ctx, work, status), k.otherNIC(work, plan), k.rootDropped(ctx, work)}
	return strings.Join(slices.DeleteFunc(notes, func(note string) bool { return note == "" }), "; ")
}

func (k HTTPSInstall) rootDropped(ctx context.Context, work *site.Work) string {
	root, err := k.rootListing(ctx, work)
	if err != nil || !root.Absent() {
		return ""
	}
	outcome := enrollOutcome{}
	_, _ = work.Store().GetRecord(work.Device, k.as().enrollRecord, work.Key(), &outcome)
	outcome.Dropped = true
	_ = work.Store().PutRecord(work.Device, work.Fence, k.as().enrollRecord, work.Key(), outcome)
	return rootDroppedAtBoot + "; create the " + k.as().noun + " again"
}

func (k HTTPSInstall) loaderUnfetched(ctx context.Context, work *site.Work, status httpsboot.WindowStatus) string {
	connection := conn(work)
	settings, err := connection.BMC.BootSettings(ctx, connection.System)
	switch {
	case err != nil && k.armUnverified(work):
		return "no request for the loader reached the boot endpoint, and the BMC accepted the HTTP boot arm but could not show its boot settings after it, so the arm may never have taken effect"
	case err != nil:
		return "no request for the loader reached the boot endpoint, and the BMC could not show its boot settings, so whether firmware took the one-time HTTP boot override is unknown"
	case settings.OverrideEnabled == "Once":
		return "no request for the loader reached the boot endpoint, and the BMC still shows the one-time HTTP boot override, which some BMCs show after firmware takes it. " +
			"Firmware either skipped the override and booted from its boot order, or tried a network boot that never reached the endpoint. " +
			"Check HTTP boot and the boot order in the BIOS, DHCP on the boot NIC, and the route and TLS to the endpoint"
	}
	return "firmware took the one-time HTTP boot override, and no request for the loader reached the boot endpoint: firmware may have refused the endpoint's certificate or could not reach it"
}

type configFate int

const (
	configUnproven configFate = iota
	configUnreported
	configTaken
	configNeverTaken
)

// configFate reads whether the install's config was ever handed out. Only a
// read that shows the window closed can say it was not: the endpoint takes
// the config and closes the window with writes to one object, and a closed
// window hands out nothing. That holds whatever the clocks of the worker and
// the endpoint say, and for a process that is behind, which is read again.
func (k HTTPSInstall) configFate(ctx context.Context, work *site.Work, plan installPlan) configFate {
	for attempt := 1; ; attempt++ {
		status, found, err := k.endpoint().Window(ctx, plan.key)
		switch {
		case err != nil || !found || !ownWindow(work, status):
			return configUnproven
		case status.ConfigHandedOut() || status.Installer.State != "":
			return configTaken
		case status.Closed && status.ConfigTaken == nil:
			return configUnreported
		case status.Closed:
			return configNeverTaken
		case attempt == closeAttempts || sleep(ctx, k.poll()) != nil:
			return configUnproven
		}
	}
}

// returnPower powers off a server the install found off and powered on,
// when the fetch window ended and its config was never handed out. No
// installer ran, so nothing the install started is writing the disk, and
// the server would otherwise be left running whatever firmware booted
// instead, such as the old OS. A server the install found on, which the
// worker powered off itself, is left as firmware left it. It is a
// journaled step, so a superseded worker sends nothing.
func (k HTTPSInstall) returnPower(ctx context.Context, work *site.Work, plan installPlan, record installRecord, cause error) error {
	flow := k.as()
	if flow.powerReturn == "" || !work.Journaled(flow.powerOn) {
		return cause
	}
	// An install that arms on found the server off only when it powered it
	// on for the arm.
	_, powered, _ := journalEntry(work, flow.arm+armPowerOnSuffix)
	if _, begun, _ := journalEntry(work, flow.powerOff); begun || (record.ArmOn && !powered) {
		return appendCause(ctx, cause, "the server was on before the install, so its power was left as firmware left it")
	}
	if superseded(work) {
		return appendCause(ctx, cause, "a newer operation holds the Device, so the server's power was left as it is")
	}
	off, cancel := context.WithTimeout(context.WithoutCancel(ctx), k.shutdownWait()+powerOffObserve+5*site.BMCRequestTimeout)
	defer cancel()
	switch k.configFate(off, work, plan) {
	case configUnproven:
		return appendCause(ctx, cause, "the install window could not be read again as this install's and closed to show whether the installer's config was handed out, so the server's power was left as it is")
	case configUnreported:
		return appendCause(ctx, cause, configFateUnreported+"the server's power was left as it is")
	case configTaken:
		return appendCause(ctx, cause, "the installer's config was handed out or the installer reported as the window ended, so the server's power was left as it is")
	}
	if err := k.powerOffAs(off, work, flow.powerReturn); err != nil {
		return appendCause(ctx, cause, "the server was off before the install, and it could not be shown powered off again; it may still be running")
	}
	return appendCause(ctx, cause, "the server was shown powered off, as it was before the install")
}

func (k HTTPSInstall) returnOrder(ctx context.Context, work *site.Work, plan installPlan, record installRecord, cause error) error {
	flow, connection := k.as(), conn(work)
	if flow.orderReturn == "" || len(record.BootOrder) == 0 {
		return cause
	}
	const restored = "the boot order was restored to the one read before the install, with the entries added since moved after it"
	const mayLead = "may still put the HTTP boot entry first"
	const refused = "this BMC refused to let Fleet change the boot order, so the HTTP boot entry may stay first. " +
		"Boots are slower while it does, but an OS on the disk should still start, and a later boot or a successful install may put the OS first again"
	if work.Journaled(flow.orderReturn) {
		return appendCause(ctx, cause, restored)
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	settings, err := connection.BMC.BootSettings(bounded, connection.System)
	if err != nil {
		return appendCause(ctx, cause, "the boot settings could not be read again, so the boot order "+mayLead)
	}
	if slices.Equal(settings.BootOrder, record.BootOrder) {
		return cause
	}
	order, added := recordedOrder(record.BootOrder, settings.BootOrder)
	if added && slices.Equal(order, settings.BootOrder) {
		return cause
	}
	if work.Journaled(flow.orderReturn + orderRefused) {
		return appendCause(ctx, cause, refused)
	}
	switch {
	case !redfish.Cleared(settings):
		return appendCause(ctx, cause, "the boot override was not shown cleared, so the boot order was left as it is and "+mayLead)
	case !added:
		return appendCause(ctx, cause, "the boot order differs from the one read before the install by more than added entries, so it was left as it is")
	case superseded(work):
		return appendCause(ctx, cause, "a newer operation holds the Device, so the boot order was left as it is")
	case !work.Journaled(flow.close):
		return appendCause(ctx, cause, "the install window was not shown closed, so the boot order was left as it is and "+mayLead)
	}
	switch k.configFate(bounded, work, plan) {
	case configUnproven:
		return appendCause(ctx, cause, "the install window could not be read again as this install's and closed, so the boot order was left as it is and "+mayLead)
	case configUnreported:
		return appendCause(ctx, cause, configFateUnreported+"the boot order was left as it is and "+mayLead)
	case configTaken:
		return appendCause(ctx, cause, "the installer's config was handed out or the installer reported, so the boot order was left as the installer may have set it")
	}
	digest := orderDigest(order)
	err = work.Step(bounded, site.Step{Name: flow.orderReturn, Payload: digest, Idempotent: true,
		Send: func(ctx context.Context) error {
			return connection.BMC.RestoreBootOrder(ctx, connection.System, order, func(b redfish.BootSettings) bool {
				return redfish.Cleared(b) && slices.Equal(b.BootOrder, settings.BootOrder)
			})
		},
		Observe: func(ctx context.Context, payload json.RawMessage) (bool, error) {
			var want string
			if err := json.Unmarshal(payload, &want); err != nil {
				return false, err
			}
			now, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && orderDigest(now.BootOrder) == want, err
		}})
	if errors.Is(err, redfish.ErrBootOrderRefused) {
		_ = work.Step(bounded, site.Step{Name: flow.orderReturn + orderRefused, Idempotent: true, Send: func(context.Context) error { return nil }})
		return appendCause(ctx, cause, refused)
	}
	if err != nil {
		return appendCause(ctx, cause, "the boot order could not be shown restored to the one read before the install, so it "+mayLead)
	}
	return appendCause(ctx, cause, restored)
}

func recordedOrder(recorded, current []string) ([]string, bool) {
	kept := slices.DeleteFunc(slices.Clone(current), func(entry string) bool { return !slices.Contains(recorded, entry) })
	if !slices.Equal(kept, recorded) {
		return nil, false
	}
	order := slices.Clone(recorded)
	for _, entry := range current {
		if !slices.Contains(recorded, entry) {
			order = append(order, entry)
		}
	}
	return order, true
}

func orderDigest(order []string) string {
	sum := sha256.Sum256([]byte(strings.Join(order, "\x00")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// superseded reports whether a newer operation holds the Device. A fence
// that cannot be read counts as superseded, so the BMC is sent nothing.
func superseded(work *site.Work) bool {
	current, err := work.Store().Current(work.Device)
	return err != nil || current > work.Fence
}

// blockedBy names the disk behind a failed installer status. A refusal about
// the target itself carries no detail, and names the target's serial here.
func blockedBy(serial string, failed httpsboot.InstallerStatus) string {
	if detail := diskConflict(failed.Code, failed.Conflict); detail != "" || !strings.HasPrefix(failed.Code, "target-") {
		return detail
	}
	return `; the target is the disk with serial "` + serial + `"`
}

func diskConflict(code string, conflict httpsboot.DiskConflict) string {
	if conflict == (httpsboot.DiskConflict{}) || conflict.ValidateFor(code) != nil {
		return ""
	}
	if conflict.Reason != "" {
		return conflictReason(conflict)
	}
	kind := "filesystem"
	if conflict.Type != "" {
		kind = conflict.Type + " filesystem"
	}
	if code == "target-disk-member" && conflict.Device == conflict.Target {
		disk, member := "", "a member"
		if conflict.Serial != "" {
			disk = `, on the disk with serial "` + conflict.Serial + `",`
		}
		if conflict.Type != "" {
			member = "a " + conflict.Type
		}
		if conflict.UUID != "" {
			member += " with UUID " + conflict.UUID
		}
		return "; the target's " + conflict.Device + disk + " is " + member + ", so erasing the target would damage the volume, array or pool it belongs to, " +
			"such as an old OS mirrored across disks. Fleet erases no disk but the target"
	}
	other := "another device, " + conflict.Device + ","
	if conflict.Serial != "" {
		other = `the disk with serial "` + conflict.Serial + `", as ` + conflict.Device + ","
	}
	switch code {
	case "fs-uuid-collision":
		return "; " + other + " already carries " + kind + " UUID " + conflict.UUID + ", which the image gives a filesystem on the target " + conflict.Target +
			", so the installed OS could mount the other disk"
	case "part-uuid-collision":
		return "; " + other + " already carries GUID " + conflict.UUID + ", which the image gives a partition or the partition table on the target " + conflict.Target +
			", so the installed OS could boot or mount the other disk"
	}
	return "; " + other + " carries " + kind + " UUID " + conflict.UUID + ", as the target's " + conflict.Target + " does, " +
		"so erasing the target would break a filesystem that spans both disks, such as an old OS mirrored across them. Fleet erases no disk but the target"
}

func conflictReason(conflict httpsboot.DiskConflict) string {
	device := conflict.Device
	if conflict.Serial != "" {
		device += `, on the disk with serial "` + conflict.Serial + `",`
	}
	holds := "a signature"
	if conflict.Type != "" {
		holds = "a " + conflict.Type
	}
	if conflict.UUID != "" {
		holds += " with UUID " + conflict.UUID
	}
	const hides = ", so a missing member of the target's volume or array may be on it"
	target := "the target's " + conflict.Target
	switch conflict.Reason {
	case httpsboot.ConflictPartnerVisible:
		return "; " + device + " holds " + holds + ", another member of the volume or array " + target + " belongs to, so erasing the target would damage it. Fleet erases no disk but the target"
	case httpsboot.ConflictPartnerAbsent:
		return "; the target's " + device + " is " + holds + ", and the rest of its volume or array is on no disk the installer can see"
	case httpsboot.ConflictNotNewest:
		return "; the target's " + device + " is " + holds + " with no active role in its array's newest generation, so a member the array is missing may be on the target"
	case httpsboot.ConflictMayHidePartner:
		return "; " + device + " holds " + holds + " the installer cannot trace through" + hides
	case httpsboot.ConflictNoCapacity:
		return "; " + device + " reports no capacity and cannot be read" + hides
	case httpsboot.ConflictPartitionsHidden:
		return "; " + device + " has a partition table but no partition the kernel shows" + hides
	case httpsboot.ConflictUnreadable:
		return "; the installer could not read " + strings.TrimSuffix(device, ",")
	case httpsboot.ConflictUntraceable:
		return "; the target's " + device + " is " + holds + ", and the installer cannot tell whether every member of its volume or array is on the target"
	case httpsboot.ConflictTooManyMembers:
		return "; the target's " + device + " is one of more stale LVM and md members than the installer can record"
	}
	return "; " + device + " blocked it: " + conflict.Reason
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
// BootNext are the installer's to change, so they are not compared; the last
// read is returned so the evidence can name them.
//
// power, when set, is the caller's record of the server's power. Each read
// that fails counts as a gap in it, as any other request does.
func (k HTTPSInstall) restore(ctx context.Context, work *site.Work, plan installPlan, record installRecord, power *wipePower) (redfish.BootSettings, error) {
	connection := conn(work)
	err := work.Step(ctx, k.restoreStep(work, record.Style, k.armedSecretSHA256(ctx, work, plan)))
	var status redfish.Status
	switch {
	case errors.As(err, &status) && status.Code == http.StatusBadRequest:
		return redfish.BootSettings{}, &site.Cause{Message: "the BMC rejected the restore", Err: err}
	case errors.Is(err, errArmedHidden):
		return redfish.BootSettings{}, &site.Cause{Message: "the boot override still reads set with the server off, and the BMC hides HttpBootUri then, so it could not be shown this " + k.as().noun + "'s and was left in place", Err: err}
	case errors.Is(err, redfish.ErrBootChanged), errors.Is(err, redfish.ErrPrecondition):
		return redfish.BootSettings{}, &site.Cause{Message: "someone else changed the boot settings after the arm; they were left in place and not restored", Err: err}
	case errors.Is(err, redfish.ErrUnguarded):
		return redfish.BootSettings{}, &site.Cause{Message: "the BMC stopped reporting an ETag; the restore was not sent", Err: err}
	case err != nil:
		return redfish.BootSettings{}, &site.Cause{Message: "the restore was sent and its outcome is unknown", Err: err}
	}
	watch := (&readOutage{now: k.now, within: bmcReadOutage}).settling(k.settle())
	if power != nil {
		power.start()
	}
	for {
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		if err != nil {
			power.missed(err)
		} else {
			power.answer()
		}
		if !watch.read(err) {
			return redfish.BootSettings{}, &site.Cause{Message: "the boot settings could not be read while the restore settled", Err: err}
		}
		if err == nil && !clearedRead(settings) {
			return redfish.BootSettings{}, &site.Cause{Message: "the boot settings did not stay restored; the override or URI came back"}
		}
		if err == nil && watch.settled() {
			return settings, nil
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return redfish.BootSettings{}, err
		}
	}
}

// armedSecretSHA256 is the SHA-256 of the boot secret in the URL this
// install armed, or "" when nothing records it. The journaled arm names it;
// before the arm is journaled the window record does; and a run that adopted
// an earlier process's window, with neither, reads it from the endpoint.
func (k HTTPSInstall) armedSecretSHA256(ctx context.Context, work *site.Work, plan installPlan) string {
	if payload, armed, err := k.journaledArm(work); err == nil && armed {
		return payload.BootSecretSHA256
	}
	var window installWindow
	if found, err := work.Store().GetRecord(work.Device, k.as().windowRecord, work.Key(), &window); err == nil && found && httpsboot.ValidBootSecret(window.BootSecret) {
		return httpsboot.SecretSHA256(window.BootSecret)
	}
	if status, found, err := k.endpoint().Window(ctx, plan.key); err == nil && found && ownWindow(work, status) {
		return status.BootSecretSHA256
	}
	return ""
}

// errUnprovenBootURI means the BMC stores an install loader URL of this
// endpoint and nothing records which secret this install armed, so the
// override can be neither called someone else's nor cleared as its own.
var errUnprovenBootURI = errors.New("the BMC stores an install loader URL and no record proves it is this install's")

// errArmedHidden means the override reads set with the server off from a BMC
// that hides HttpBootUri then, so it can be neither called this run's nor
// cleared as such. Nothing was sent.
var errArmedHidden = errors.New("the boot override reads set, and the BMC hides HttpBootUri while the server is off")

// restoreStep clears the boot override and URI if they are still this
// install's own: the URI the BMC stores must carry the boot secret whose
// SHA-256 is secretSHA256. An empty style is taken from the BMC's model. It
// is sent again after a restore that may not have applied: the PATCH is
// guarded by the ETag of a read that still shows this install's own
// settings, or the read back of an arm the BMC took only in part, and a
// cleared read sends nothing. A disabled override read from a BMC that hides
// HttpBootUri while the server is off is taken as restored, and journaled
// as such so the run says its URI could not be shown cleared.
func (k HTTPSInstall) restoreStep(work *site.Work, style redfish.ClearStyle, secretSHA256 string) site.Step {
	connection := conn(work)
	return site.Step{Name: k.as().restore, Payload: string(style), Idempotent: true,
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			if err != nil {
				return err
			}
			switch {
			case redfish.Cleared(settings):
				return nil
			case redfish.ClearedHidingURI(settings):
				// The override can no longer boot the server, and its URI
				// cannot be read until the server is on.
				return k.noteHiddenURI(ctx, work)
			case settings.HidesURI() && !k.partlyArmed(work, settings, secretSHA256):
				return errArmedHidden
			}
			if _, windowURL := bootURISecret(settings.URI, k.BootURL); secretSHA256 == "" && windowURL {
				return errUnprovenBootURI
			}
			clearStyle := style
			if clearStyle == "" {
				clearStyle = redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model)
			}
			if err := connection.BMC.ClearHTTPBoot(ctx, connection.System, clearStyle, func(b redfish.BootSettings) bool {
				return ownedByInstall(b, k.BootURL, secretSHA256) || k.partlyArmed(work, b, secretSHA256)
			}); err != nil {
				return err
			}
			if after, err := connection.BMC.BootSettings(ctx, connection.System); err == nil && redfish.ClearedHidingURI(after) {
				return k.noteHiddenURI(ctx, work)
			}
			return nil
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && clearedRead(settings), err
		}}
}

// ownedByInstall reports a boot override that is still this install's own:
// a one-time UEFI HTTP boot or one the firmware consumed, and an HTTP boot
// URI that is the endpoint's loader URL for the boot secret whose
// SHA-256 is secretSHA256. The BMC may have normalised the URI's scheme,
// host and port, but the secret in its path must hash to that digest.
func ownedByInstall(b redfish.BootSettings, loader httpsboot.BootURL, secretSHA256 string) bool {
	secret, windowURL := bootURISecret(b.URI, loader)
	return b.URIState == redfish.URIValue && windowURL && httpsboot.SecretMatches(secret, secretSHA256) && ownedOverride(b)
}

// bootURISecret returns the boot secret of a stored HTTP boot URI that is an
// install loader URL of the loader's endpoint: the same scheme, host and
// effective port, however the BMC normalised them, no user, query or
// fragment, and the path of a window loader route.
func bootURISecret(stored string, loader httpsboot.BootURL) (string, bool) {
	a, errA := url.Parse(stored)
	b, errB := url.Parse(loader.URL)
	if errA != nil || errB != nil || a.Opaque != "" || a.User != nil || a.RawQuery != "" || a.ForceQuery || a.Fragment != "" || a.RawPath != "" {
		return "", false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			return "443"
		case "http":
			return "80"
		}
		return ""
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) || !strings.EqualFold(a.Hostname(), b.Hostname()) || a.Hostname() == "" || port(a) != port(b) {
		return "", false
	}
	return httpsboot.ParseBootSecretPath(a.Path)
}

// awaitReport waits for the installed OS's first-boot report and verifies it
// against the admitted install: the server, the target disk, the image, UEFI,
// from the source the endpoint pinned the window to, received by the report deadline, and no second
// report. A report taken before the disk power on was sent already failed
// the window check before it; the two clocks are compared only against the
// deadline, with custody's first-boot clock skew allowed.
func (k HTTPSInstall) awaitReport(ctx context.Context, work *site.Work, plan installPlan, window installWindow) (ops.FirstBootEvidence, error) {
	reportExpires := window.Request.ReportExpires
	work.Report(ops.StepAwaitingFirstBoot, &reportExpires)
	for {
		status, read, err := k.readWindow(ctx, work, plan, window)
		if err != nil {
			return ops.FirstBootEvidence{}, err
		}
		if read {
			if report := status.Report; report != nil {
				if plan.pinnedBootMAC && status.ReportPhase != httpsboot.ReportPhaseDiskBoot {
					return ops.FirstBootEvidence{}, &site.Cause{Message: "the first-boot report lacks disk boot confirmation"}
				}
				if report.ReceivedAt.After(window.Request.ReportExpires.Add(custody.FirstBootClockSkew)) {
					return ops.FirstBootEvidence{}, &site.Cause{Message: "the first-boot report was received after the report window's deadline"}
				}
				if err := status.VerifyReport(plan.expectation()); err != nil {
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
	return site.Step{Name: k.as().close, Idempotent: true, Send: func(ctx context.Context) error { return k.endpoint().CloseWindow(ctx, plan.key) }}
}

func (k HTTPSInstall) ownedCloseStep(work *site.Work, plan installPlan) site.Step {
	if !plan.pinnedBootMAC {
		return k.closeStep(plan)
	}
	return site.Step{Name: k.as().close, Idempotent: true, Send: func(ctx context.Context) error {
		var window installWindow
		found, err := work.Store().GetRecord(work.Device, installWindowRecord, work.Key(), &window)
		if err != nil {
			return err
		}
		if !found || !httpsboot.ValidBootSecret(window.BootSecret) || window.Request.Operation != work.Key() || window.Request.Fence != work.Fence {
			return httpsboot.ErrWindowConflict
		}
		return k.endpoint().CloseOwnedWindow(ctx, plan.key, httpsboot.DiskBootConfirmation{Operation: work.Key(), Fence: work.Fence, BootSecretSHA256: httpsboot.SecretSHA256(window.BootSecret)})
	}}
}

// adoptedCloseStep closes a window an earlier site process opened. This
// process holds no record of it, so a window that closes only for its owner
// is closed with the boot secret digest the endpoint reports for it, once the endpoint shows it is this operation's.
func (k HTTPSInstall) adoptedCloseStep(work *site.Work, plan installPlan) site.Step {
	if !plan.pinnedBootMAC {
		return k.closeStep(plan)
	}
	return site.Step{Name: k.as().close, Idempotent: true, Send: func(ctx context.Context) error {
		status, found, err := k.endpoint().Window(ctx, plan.key)
		switch {
		case err != nil:
			return err
		case !found || status.Closed:
			return nil
		case !ownWindow(work, status):
			return httpsboot.ErrWindowConflict
		}
		return k.endpoint().CloseOwnedWindow(ctx, plan.key, httpsboot.DiskBootConfirmation{Operation: work.Key(), Fence: work.Fence, BootSecretSHA256: status.BootSecretSHA256})
	}}
}

// undo closes the window and, when clearBoot is set because the arm may have
// applied, sends the restore again unless it is done, which clears a boot
// override that is still this install's. adopted says the window is one an
// earlier site process opened. It never changes power and never writes over
// settings someone else changed; Run returns the power of a server the
// install powered on and nothing fetched from, after undo. It returns cause,
// saying so when the override or the window could not be shown cleared and
// closed.
func (k HTTPSInstall) undo(ctx context.Context, work *site.Work, plan installPlan, record installRecord, clearBoot, adopted bool, cause error) error {
	var unproven []string
	if clearBoot {
		if err := work.Step(ctx, k.restoreStep(work, record.Style, k.armedSecretSHA256(ctx, work, plan))); err != nil && !errors.Is(err, redfish.ErrBootChanged) {
			unproven = append(unproven, "the boot override could not be shown cleared and may still be armed")
		} else if note := k.hiddenURINote(work); err == nil && note != "" {
			unproven = append(unproven, note)
		}
	}
	closing := k.ownedCloseStep(work, plan)
	if adopted {
		closing = k.adoptedCloseStep(work, plan)
	}
	if work.Step(ctx, closing) == nil {
		_ = work.Store().DeleteRecord(work.Device, installWindowRecord, work.Key())
	} else {
		unproven = append(unproven, "the install window could not be shown closed")
	}
	var outcome enrollOutcome
	_, _ = work.Store().GetRecord(work.Device, k.as().enrollRecord, work.Key(), &outcome)
	if why := k.rootKeptWhy(work); why != "" {
		unproven = append(unproven, why)
	} else if outcome.Found && !outcome.Dropped && !work.Journaled(k.as().removeRoot) {
		unproven = append(unproven, "the boot root was in the server's Boot.Certificates before the "+k.as().noun+" and is still there")
	}
	return appendCause(ctx, cause, strings.Join(unproven, ", and "))
}

var (
	errRootStillListed = errors.New("the boot root is still listed in Boot.Certificates")
	errRemoveWhileOn   = errors.New("the server is not shown powered off, so the boot root was not removed")
	errRemoveRefused   = errors.New("the BMC refused to delete the boot root")
	errRemoveStaged    = errors.New("the BMC applies the removal of the boot root at the next boot")
	errRemoveSlow      = errors.New("the removal of the boot root reached its time limit")

	errRootUnidentified = errors.New("a boot certificate the BMC does not identify may be the boot root")
)

const (
	removeRefused       = " refused"
	removeStaged        = " staged"
	removeSlow          = " time-limit"
	rootAbsent          = " absent"
	rootUnidentified    = " unidentified"
	rootListedAfterBoot = " listed-after-boot"
)

func (k HTTPSInstall) removeRoot(ctx context.Context, work *site.Work) error {
	name := k.as().removeRoot
	if name == "" {
		return nil
	}
	limited, cancel := context.WithTimeout(ctx, k.removeWithin())
	defer cancel()
	if _, begun, err := journalEntry(work, name); err != nil {
		return err
	} else if !begun {
		if root, err := k.fleetRootListing(limited, work); err == nil && root.Absent() {
			_ = work.Step(ctx, site.Step{Name: name + rootAbsent, Idempotent: true, Send: func(context.Context) error { return nil }})
			return nil
		}
	}
	if work.Journaled(name + removeStaged) {
		return errRemoveStaged
	}
	connection := conn(work)
	err := work.Step(limited, site.Step{Name: name, Payload: enrollPayload{RootSHA256: k.RootSHA256}, Idempotent: true,
		Send: func(ctx context.Context) error {
			if power, err := connection.Observe(ctx); err != nil || power.State != "Off" {
				return errors.Join(errRemoveWhileOn, err)
			}
			var err, waits error
			staged := false
			for index, root := range k.fleetRoots() {
				removal, removeErr := connection.BMC.RemoveBootCertificate(ctx, connection.System, root)
				if errors.Is(removeErr, redfish.ErrDeleteRefused) {
					removeErr = errors.Join(errRemoveRefused, removeErr)
				}
				err, staged = errors.Join(err, removeErr), staged || removal.Staged > 0
				if index == 0 && removal.Staged > 0 {
					waits = work.Store().PutRecord(work.Device, work.Fence, rootRemovalRecord, rootRemovalWaiting, rootRemoval{RootSHA256: k.RootSHA256})
				}
				if ctx.Err() != nil {
					break
				}
			}
			if staged {
				if root, readErr := k.fleetRootListing(ctx, work); err == nil && readErr == nil && root.Absent() {
					return nil
				}
				return errors.Join(errRemoveStaged, err, waits)
			}
			if err != nil {
				return err
			}
			return k.awaitRootGone(ctx, work)
		}})
	if err != nil && limited.Err() != nil && ctx.Err() == nil {
		err = errors.Join(errRemoveSlow, err)
	}
	k.noteRootKept(ctx, work, err)
	return err
}

func (k HTTPSInstall) awaitRootGone(ctx context.Context, work *site.Work) error {
	for end := k.now().Add(k.enrollWait()); ; {
		root, err := k.fleetRootListing(ctx, work)
		ended := !k.now().Before(end)
		switch {
		case err == nil && root.Absent():
			return nil
		case err == nil && root.Copies == 0:
			return errRootUnidentified
		case ended && err != nil:
			return err
		case ended:
			return errRootStillListed
		}
		if err := sleep(ctx, k.poll()); err != nil {
			return err
		}
	}
}

func (k HTTPSInstall) noteRootKept(ctx context.Context, work *site.Work, err error) {
	for reason, cause := range map[string]error{removeRefused: errRemoveRefused, removeStaged: errRemoveStaged, removeSlow: errRemoveSlow, rootUnidentified: errRootUnidentified} {
		if errors.Is(err, cause) {
			_ = work.Step(context.WithoutCancel(ctx), site.Step{Name: k.as().removeRoot + reason, Idempotent: true, Send: func(context.Context) error { return nil }})
		}
	}
}

func (k HTTPSInstall) confirmRootRemoved(ctx context.Context, work *site.Work) {
	name := k.as().removeRoot
	if name == "" || work.Journaled(name) || !work.Journaled(name+removeStaged) {
		return
	}
	done := func(step string) {
		_ = work.Step(ctx, site.Step{Name: step, Idempotent: true, Send: func(context.Context) error { return nil }})
	}
	_ = work.Store().DeleteRecord(work.Device, rootRemovalRecord, rootRemovalWaiting)
	limited, cancel := context.WithTimeout(ctx, k.removeWithin())
	defer cancel()
	switch err := k.awaitRootGone(limited, work); {
	case err == nil:
		done(name)
	case errors.Is(err, errRootStillListed):
		done(name + rootListedAfterBoot)
	default:
		k.noteRootKept(ctx, work, err)
	}
}

func (k HTTPSInstall) rootKeptWhy(work *site.Work) string {
	name := k.as().removeRoot
	if name == "" || work.Journaled(name) {
		return ""
	}
	refused, why := work.Journaled(name+removeRefused), ""
	switch {
	case work.Journaled(name + rootListedAfterBoot):
		why = "the BMC accepted the removal of the boot root and still lists it after the next boot"
	case work.Journaled(name + rootUnidentified):
		why = "the BMC lists a boot certificate Fleet cannot identify, which may be or contain the boot root"
	case work.Journaled(name + removeStaged):
		why = "the removal of the boot root was accepted by the BMC, applied at the next boot, not confirmed"
	case work.Journaled(name + removeSlow):
		why = "the removal of the boot root reached its time limit"
	case refused:
		return "the BMC refused to delete the boot root from its Boot.Certificates"
	}
	if refused {
		why += ", and the BMC refused to delete another copy"
	}
	return why
}
