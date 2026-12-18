package httpsboot

// This file is the contract of the network-booted burn-in between the boot
// endpoint, the site worker and the burn-in image. A burn-in window is an
// install window of another kind: it shares the window key, the boot secret,
// the source pin, the capability, the lifetimes and the window limit, and
// differs in the image it boots, its config, its statuses and its report.
// docs/development/https-burnin-contract.md explains each decision.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Window kinds. An OpenRequest without a kind opens an install window, and
// the WindowStatus of an install window names no kind, so a worker and an
// endpoint from before burn-in windows still agree about installs.
const (
	WindowKindInstall = "install"
	WindowKindBurnIn  = "burnin"
)

// WindowBurnInInitrd is the initrd file under WindowPrefix/<capability>/ of a
// burn-in window. Its kernel and config keep the names WindowKernel and
// WindowConfig.
const WindowBurnInInitrd = "burnin.cpio.gz"

// BurnInConfigVersion is the only BurnInConfig version.
const BurnInConfigVersion = "fleet.datumapis.com/burnin-config/v1"

// Limits and timing of one burn-in run.
const (
	// MinBurnInSeconds and MaxBurnInSeconds bound the workload's duration.
	// The longest run, with its boot and its report retries, fits
	// MaxReportWindow.
	MinBurnInSeconds = 60
	MaxBurnInSeconds = 1800

	MaxBurnInConfigBytes = 8 << 10
	MaxBurnInReportBytes = 4 << 10
	// MaxBurnInCPUs bounds the CPU count a report may claim.
	MaxBurnInCPUs = 1 << 16
	// BurnInBlockBytes is the block the workload writes and verifies.
	// TestedBytes is a multiple of it.
	BurnInBlockBytes int64 = 1 << 20

	// BurnInHeartbeatInterval is how often the image posts running.
	BurnInHeartbeatInterval = time.Minute
	// BurnInReportRetryInterval and BurnInReportRetryLimit bound the
	// image's report retries.
	BurnInReportRetryInterval = 15 * time.Second
	BurnInReportRetryLimit    = 10 * time.Minute
	// BurnInSelfDeadlineMargin is how long after its duration the image
	// powers the server off whatever state it is in.
	BurnInSelfDeadlineMargin = 15 * time.Minute
	// BurnInWindowMargin is what a burn-in window's report must stay open
	// for beyond the workload's duration, counted from the open: five
	// minutes to boot the image and BurnInReportRetryLimit to deliver the
	// verdict. The endpoint refuses a window that leaves less.
	BurnInWindowMargin = 5*time.Minute + BurnInReportRetryLimit
)

// BurnInRunning is the status the image posts when the workload starts and
// then every BurnInHeartbeatInterval. InstallerStarted and InstallerFailed
// are its other two statuses.
const BurnInRunning = "running"

// Burn-in verdicts.
const (
	BurnInPassed = "passed"
	BurnInFailed = "failed"
)

// RefusalHeader names why the endpoint refused to open a window when the
// status code alone does not say.
const (
	RefusalHeader           = "Fleet-Refusal"
	RefusalNoBurnInImage    = "no-burnin-image"
	RefusalOtherBurnInImage = "other-burnin-image"
	RefusalOtherInstaller   = "other-installer"
	RefusalOtherLoader      = "other-loader"
)

// ErrLoaderImage is HTTP 503 with RefusalOtherLoader: the endpoint process
// that answered holds no loader with the digest the request names. It is
// also ErrEndpointUnavailable, as ErrInstallerImage is.
var ErrLoaderImage = errors.New("httpsboot: the endpoint holds no such loader")

// ErrOlderEndpoint is HTTP 404 for the loaders route: the endpoint process
// that answered runs a build from before the route existed, so it cannot
// say which loaders it holds. It is also ErrEndpointUnavailable: during a
// rollout another process may run the newer build.
var ErrOlderEndpoint = errors.New("httpsboot: the endpoint runs an older build without the loaders route")

// ErrInstallerImage is HTTP 503 with RefusalOtherInstaller: the endpoint
// process that answered holds no installer with the digest the request
// names. Another process may hold it, so the error is also
// ErrEndpointUnavailable and the open is sent again; when every answer for
// as long as the worker asks is this one, no process holds the installer.
var ErrInstallerImage = errors.New("httpsboot: the endpoint serves another installer")

// Errors a WindowAPI returns for a burn-in open the endpoint refused before
// any window state changed.
var (
	// ErrBurnInOff is HTTP 501 with RefusalNoBurnInImage: the endpoint
	// serves no burn-in image.
	ErrBurnInOff = errors.New("httpsboot: the endpoint serves no burn-in image")
	// ErrBurnInImage is HTTP 503 with RefusalOtherBurnInImage: the endpoint
	// process that answered holds no burn-in image with the digest the
	// request names. It is also ErrEndpointUnavailable, as ErrInstallerImage
	// is.
	ErrBurnInImage = errors.New("httpsboot: the endpoint serves another burn-in image")
)

// Errors WindowStatus.VerifyBurnIn wraps, one per thing a worker does next.
// None of them means the burn-in failed.
var (
	// ErrBurnInPending means the window holds no verdict yet and can still
	// take one: the worker reads the status again until its own deadline.
	ErrBurnInPending = errors.New("httpsboot: the window holds no burn-in verdict")
	// ErrBurnInUnverifiable means the window will never hold a verdict that
	// can be accepted. Either it holds none and can take none, because it
	// is closed or its report window has ended, or the one it holds fails a
	// check: a second, different one arrived, it came from another source
	// or names another server, it arrived before the workload was seen
	// running or sooner than the workload lasts, or it is a pass under a
	// floor. Reading the status again cannot change that, so the outcome is
	// unknown for good.
	ErrBurnInUnverifiable = errors.New("httpsboot: the burn-in verdict cannot be accepted")
	// ErrBurnInExpectation means the caller's BurnInExpectation leaves a
	// check switched off. It says nothing about the window.
	ErrBurnInExpectation = errors.New("httpsboot: the burn-in expectation is not valid")
	// ErrNotBurnInWindow means the status is an install window's.
	ErrNotBurnInWindow = errors.New("httpsboot: the window is not a burn-in window")
)

// Codes of a burn-in's failed status and failed verdict.
const (
	BurnInCodeTrustMismatch   = "trust-root-mismatch"
	BurnInCodeSysfsUnreadable = "sysfs-unreadable"
	BurnInCodeDiskVisible     = "disk-visible"
	BurnInCodeSystemUUID      = "system-uuid-unreadable"
	BurnInCodeWrongServer     = "wrong-server"
	BurnInCodeCPUAffinity     = "cpu-affinity"
	BurnInCodeMeminfo         = "meminfo-unreadable"
	BurnInCodeUnmappable      = "memory-unmappable"
	BurnInCodeCPUPinFailed    = "cpu-pin-failed"
	BurnInCodeNoMemory        = "no-memory"
	BurnInCodeMemoryMismatch  = "memory-mismatch"
)

// BurnInFailureClass is what a failed burn-in's code says about the server.
type BurnInFailureClass string

const (
	// BurnInRefusal is the image declining to test: the code describes the
	// image, its environment or which server it booted on, and says nothing
	// about whether the server's hardware is fit.
	BurnInRefusal BurnInFailureClass = "refusal"
	// BurnInHardwareFinding is something the image measured on the server.
	BurnInHardwareFinding BurnInFailureClass = "hardware-finding"
	// BurnInUnclassified is a code this version does not know.
	BurnInUnclassified BurnInFailureClass = "unclassified"
)

// ClassifyBurnInCode sorts a failed status's or failed verdict's code.
//
// Refusals: the image trusts another root; sysfs is not readable; a block
// device exists, which the image must never see; DMI gives no system UUID,
// so the image cannot tell which server it is on; the UUID is another
// server's; an online CPU is outside the process's affinity set, which
// follows from how the image was booted or from its 1024-CPU limit, since
// a CPU the kernel found faulty is offline and is not counted at all;
// /proc/meminfo does not read or names no available memory; and memory
// the workload sized from that figure does not map, which says the kernel
// refused the mapping, not how much memory the server has.
//
// Hardware findings: memory-mismatch, where a block read back differently
// than written; no-memory, where half of the memory the kernel reports
// available gives under 1 MiB per CPU, on an image whose own footprint is
// fixed; and cpu-pin-failed, where a CPU that was online and in the
// affinity set a moment earlier would not take its thread. The usual cause
// of that is a CPU that went offline in between, so it is never classed as
// a refusal, which could hide the fault.
func ClassifyBurnInCode(code string) BurnInFailureClass {
	switch code {
	case BurnInCodeTrustMismatch, BurnInCodeSysfsUnreadable, BurnInCodeDiskVisible, BurnInCodeSystemUUID, BurnInCodeWrongServer,
		BurnInCodeCPUAffinity, BurnInCodeMeminfo, BurnInCodeUnmappable:
		return BurnInRefusal
	case BurnInCodeCPUPinFailed, BurnInCodeNoMemory, BurnInCodeMemoryMismatch:
		return BurnInHardwareFinding
	}
	return BurnInUnclassified
}

// BurnInConfig is the burn-in image's config.json.
type BurnInConfig struct {
	Version string `json:"version"`
	// Operation is the window key.
	Operation string `json:"operation"`
	// SystemUUID is the admission snapshot's UUID, lowercase. The image
	// refuses unless DMI product_uuid matches it.
	SystemUUID string `json:"systemUUID"`
	// DurationSeconds is how long the workload runs, MinBurnInSeconds to
	// MaxBurnInSeconds.
	DurationSeconds int           `json:"durationSeconds"`
	Status          *StatusConfig `json:"status,omitempty"`
	Report          ReportConfig  `json:"report"`
	// TrustPEM is the boot root, one PEM certificate. The image refuses
	// unless it is the root baked into it.
	TrustPEM string `json:"trustPEM"`
}

// Duration is the workload's duration.
func (c BurnInConfig) Duration() time.Duration {
	return time.Duration(c.DurationSeconds) * time.Second
}

// BurnInReport is the one verdict the image POSTs to its report URL.
type BurnInReport struct {
	Token string `json:"token"`
	// Result is BurnInPassed or BurnInFailed. Code is required for failed
	// and absent for passed.
	Result     string `json:"result"`
	Code       string `json:"code,omitempty"`
	SystemUUID string `json:"systemUUID"`
	// CPUs is how many CPUs ran the workload, TestedBytes the memory they
	// wrote and verified between them, and Passes the fewest complete
	// write-and-verify passes any one of them made.
	CPUs        int   `json:"cpus"`
	TestedBytes int64 `json:"testedBytes"`
	Passes      int64 `json:"passes"`
}

// BurnInVerdict is the BurnInReport the endpoint accepted, without its
// token.
type BurnInVerdict struct {
	Result      string `json:"result"`
	Code        string `json:"code,omitempty"`
	SystemUUID  string `json:"systemUUID"`
	CPUs        int    `json:"cpus"`
	TestedBytes int64  `json:"testedBytes"`
	Passes      int64  `json:"passes"`
}

// BurnInStatus is the burn-in part of a WindowStatus. Every time in it is
// the endpoint's clock at the moment the request arrived, never a time the
// image claimed.
type BurnInStatus struct {
	// State and Code are the last status the image posted. An empty state
	// means none was posted.
	State string `json:"state,omitempty"`
	Code  string `json:"code,omitempty"`
	// RunStartedAt is when the first running arrived, and LastStatusAt when
	// the latest accepted status of any state did.
	RunStartedAt *time.Time `json:"runStartedAt,omitempty"`
	LastStatusAt *time.Time `json:"lastStatusAt,omitempty"`
	// Report is the accepted verdict, ReportReceivedAt when it arrived and
	// From the source address the endpoint saw. WindowStatus.Duplicates
	// counts different verdicts carrying the window's token.
	Report           *BurnInVerdict `json:"report,omitempty"`
	ReportReceivedAt *time.Time     `json:"reportReceivedAt,omitempty"`
	From             string         `json:"from,omitempty"`
}

// BurnInExpectation is what a burn-in's verdict must say. Every field is
// required: an expectation that leaves one out is refused, since a zero
// would switch its check off.
type BurnInExpectation struct {
	// SystemUUID is the admitted server's, in either case.
	SystemUUID string
	// Duration is the workload's, MinBurnInSeconds to MaxBurnInSeconds.
	Duration time.Duration
	// MinCPUs and MinTestedBytes are the fewest CPUs and bytes a pass may
	// report. The workload runs on every online CPU and tests about half
	// of available memory, so the worker derives both from what it knows
	// of the server. A failed verdict is not held to them.
	MinCPUs        int
	MinTestedBytes int64
}

// Validate checks that the expectation switches no check off.
func (e BurnInExpectation) Validate() error {
	switch {
	case !systemUUID.MatchString(strings.ToLower(e.SystemUUID)):
		return fmt.Errorf("%w: the system UUID is not a UUID", ErrBurnInExpectation)
	case e.Duration < MinBurnInSeconds*time.Second || e.Duration > MaxBurnInSeconds*time.Second:
		return fmt.Errorf("%w: the duration is not %d to %d seconds", ErrBurnInExpectation, MinBurnInSeconds, MaxBurnInSeconds)
	case e.MinCPUs < 1 || e.MinCPUs > MaxBurnInCPUs:
		return fmt.Errorf("%w: the CPU floor is not 1 to %d", ErrBurnInExpectation, MaxBurnInCPUs)
	case e.MinTestedBytes < BurnInBlockBytes:
		return fmt.Errorf("%w: the memory floor is under %d bytes", ErrBurnInExpectation, BurnInBlockBytes)
	}
	return nil
}

func (r OpenRequest) kind() string {
	if r.Kind == "" {
		return WindowKindInstall
	}
	return r.Kind
}

// reportToken is the token of the request's one config.
func (r OpenRequest) reportToken() string {
	switch {
	case r.BurnIn != nil:
		return r.BurnIn.Report.Token
	case r.Wipe != nil || r.Erase != nil:
		return ""
	}
	return r.Config.Report.Token
}

func (r OpenRequest) validateBurnIn(key string) error {
	switch {
	case r.BurnIn == nil:
		return errors.New("httpsboot: a burn-in window carries a burn-in config")
	case r.Config != (InstallConfig{}) || r.InstallerDigest != "" || r.Wipe != nil || r.Erase != nil:
		return errors.New("httpsboot: a burn-in window carries no install, wipe or erase config and no installer digest")
	case !validDigest(r.ImageDigest):
		return errors.New("httpsboot: the window burn-in image digest is not sha256:<hex>")
	case r.BurnIn.Operation != key:
		return errors.New("httpsboot: the window config names another operation")
	}
	return r.BurnIn.ValidateRendered()
}

func (c BurnInConfig) validate(served bool) error {
	switch {
	case c.Version != BurnInConfigVersion:
		return errors.New("httpsboot: the burn-in config version is not " + BurnInConfigVersion)
	case !ValidWindowKey(c.Operation):
		return errors.New("httpsboot: the burn-in config operation is not a window key")
	case !systemUUID.MatchString(c.SystemUUID):
		return errors.New("httpsboot: the burn-in config system UUID is not a lowercase UUID")
	case c.DurationSeconds < MinBurnInSeconds || c.DurationSeconds > MaxBurnInSeconds:
		return fmt.Errorf("httpsboot: the burn-in config duration is not %d to %d seconds", MinBurnInSeconds, MaxBurnInSeconds)
	case !ValidSecret(c.Report.Token):
		return errors.New("httpsboot: the burn-in config report token is not 64 lowercase hex characters")
	case c.Report.Expires != "":
		return errors.New("httpsboot: the burn-in config report carries no expiry")
	}
	report, err := url.Parse(c.Report.URL)
	if !plainHTTPS(c.Report.URL) || strings.Contains(c.Report.URL, "%") || err != nil || report.Scheme != "https" || report.Port() != "" || report.RawQuery != "" || report.Fragment != "" || report.User != nil {
		return errors.New("httpsboot: the burn-in config report URL is not https://<IPv4>" + ReportPrefix + "<key>")
	}
	addr, err := validIPv4(report.Host)
	if err != nil || report.String() != ReportURL(addr, c.Operation) {
		return errors.New("httpsboot: the burn-in config report URL is not https://<IPv4>" + ReportPrefix + "<operation>")
	}
	if served {
		if c.Status == nil {
			return errors.New("httpsboot: the served burn-in config has no status URL")
		}
		u, err := url.Parse(c.Status.URL)
		if err != nil || u.Host != addr.String() {
			return errors.New("httpsboot: the burn-in config status URL is not on the report's endpoint")
		}
		if _, file, err := parseEndpointURL(c.Status.URL); err != nil || file != WindowStatusFile {
			return errors.New("httpsboot: the burn-in config status URL is not a window status URL")
		}
	} else if c.Status != nil {
		return errors.New("httpsboot: the worker's burn-in config carries no status URL; the endpoint sets it")
	}
	if err := validRoot(c.TrustPEM); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil || len(data) > MaxBurnInConfigBytes {
		return fmt.Errorf("httpsboot: the burn-in config is over %d bytes", MaxBurnInConfigBytes)
	}
	return nil
}

// Validate checks a config as the image receives it, with Status set.
func (c BurnInConfig) Validate() error { return c.validate(true) }

// ValidateRendered checks a config as the worker renders it, without
// Status. The served form, with the longest status URL, must still fit.
func (c BurnInConfig) ValidateRendered() error {
	if err := c.validate(false); err != nil {
		return err
	}
	widest := c.WithStatus(netip.AddrFrom4([4]byte{255, 255, 255, 255}), strings.Repeat("0", 64))
	if data, _ := json.Marshal(widest); len(data) > MaxBurnInConfigBytes {
		return fmt.Errorf("httpsboot: the served burn-in config would be over %d bytes", MaxBurnInConfigBytes)
	}
	return nil
}

// WithStatus returns the config the endpoint serves: c with the status URL
// for the window's capability.
func (c BurnInConfig) WithStatus(addr netip.Addr, capability string) BurnInConfig {
	c.Status = &StatusConfig{URL: StatusURL(addr, capability)}
	return c
}

// DecodeBurnInConfig strictly decodes and validates a served config.json.
func DecodeBurnInConfig(r io.Reader) (BurnInConfig, error) {
	var config BurnInConfig
	if err := decodeStrict(r, MaxBurnInConfigBytes, &config); err != nil {
		return BurnInConfig{}, err
	}
	return config, config.Validate()
}

// ValidateBurnInStatus checks a status the burn-in image posts. It has
// InstallerStatus's body and the states started, running and failed.
func ValidateBurnInStatus(s InstallerStatus) error {
	if s.Bootstrap != "" {
		return errors.New("httpsboot: a burn-in status names no bootstrap digest")
	}
	if s.Conflict != (DiskConflict{}) {
		return errors.New("httpsboot: a burn-in status names no disk conflict")
	}
	if len(s.Wiped) > 0 {
		return errors.New("httpsboot: a burn-in status lists no wiped disks")
	}
	if len(s.Overwritten) > 0 {
		return errors.New("httpsboot: a burn-in status lists no overwritten members")
	}
	switch s.State {
	case InstallerStarted, BurnInRunning:
		if s.Code != "" {
			return errors.New("httpsboot: a started or running burn-in status names no code")
		}
	case InstallerFailed:
		if !statusCode.MatchString(s.Code) {
			return errors.New("httpsboot: a failed burn-in status names a [a-z-]{1,32} code")
		}
	default:
		return errors.New("httpsboot: a burn-in status is started, running or failed")
	}
	return nil
}

// DecodeBurnInStatus strictly decodes and validates a burn-in status.
func DecodeBurnInStatus(r io.Reader) (InstallerStatus, error) {
	var status InstallerStatus
	if err := decodeStrict(r, MaxInstallerStatusBytes, &status); err != nil {
		return InstallerStatus{}, err
	}
	return status, ValidateBurnInStatus(status)
}

// Validate checks a verdict's form. It does not check the token against a
// window or the content against an expectation.
func (r BurnInReport) Validate() error {
	switch {
	case !ValidSecret(r.Token):
		return errors.New("httpsboot: the report token is not 64 lowercase hex characters")
	case r.Result == BurnInPassed && r.Code != "":
		return errors.New("httpsboot: a passed burn-in names no code")
	case r.Result == BurnInFailed && !statusCode.MatchString(r.Code):
		return errors.New("httpsboot: a failed burn-in names a [a-z-]{1,32} code")
	case r.Result != BurnInPassed && r.Result != BurnInFailed:
		return errors.New("httpsboot: a burn-in result is passed or failed")
	case !systemUUID.MatchString(r.SystemUUID):
		return errors.New("httpsboot: the reported system UUID is not a lowercase UUID")
	case r.CPUs < 1 || r.CPUs > MaxBurnInCPUs:
		return fmt.Errorf("httpsboot: a burn-in ran on 1 to %d CPUs", MaxBurnInCPUs)
	case r.TestedBytes < BurnInBlockBytes || r.TestedBytes%BurnInBlockBytes != 0:
		return fmt.Errorf("httpsboot: a burn-in tests a positive multiple of %d bytes", BurnInBlockBytes)
	case r.Passes < 0 || (r.Result == BurnInPassed && r.Passes < 1):
		return errors.New("httpsboot: a passed burn-in made at least one pass")
	}
	return nil
}

// DecodeBurnInReport strictly decodes and validates a verdict.
func DecodeBurnInReport(r io.Reader) (BurnInReport, error) {
	var report BurnInReport
	if err := decodeStrict(r, MaxBurnInReportBytes, &report); err != nil {
		return BurnInReport{}, err
	}
	return report, report.Validate()
}

// Verdict is the report as the endpoint records it, without the token.
func (r BurnInReport) Verdict() BurnInVerdict {
	return BurnInVerdict{Result: r.Result, Code: r.Code, SystemUUID: r.SystemUUID, CPUs: r.CPUs, TestedBytes: r.TestedBytes, Passes: r.Passes}
}

// VerifyBurnIn is the worker's check that the window holds the one verdict
// the burn-in expects and the endpoint's own evidence for it: one report,
// from the source the window is pinned to, for the admitted server, arriving
// no sooner after the first running than the workload lasts, and for a pass
// covering at least the expected CPUs and memory. It returns the verdict,
// passed or failed, only then. A window whose state is failed is a failed
// outcome whatever else it holds: the verdict returned is failed with the
// status's code and nothing else. An error means the outcome is unknown,
// never that the burn-in failed, and wraps ErrBurnInPending,
// ErrBurnInUnverifiable, ErrBurnInExpectation or ErrNotBurnInWindow. A
// window with no verdict is pending only while it can still take one. The
// worker still checks that the window is the one it opened and that
// LastStatusAt is fresh against its own deadline.
func (s WindowStatus) VerifyBurnIn(want BurnInExpectation) (BurnInVerdict, error) {
	burnIn := s.BurnIn
	if err := want.Validate(); err != nil {
		return BurnInVerdict{}, err
	}
	unverifiable := func(format string, args ...any) (BurnInVerdict, error) {
		return BurnInVerdict{}, fmt.Errorf("%w: "+format, append([]any{ErrBurnInUnverifiable}, args...)...)
	}
	switch {
	case s.Kind != WindowKindBurnIn || burnIn == nil:
		return BurnInVerdict{}, ErrNotBurnInWindow
	case burnIn.State == InstallerFailed:
		return BurnInVerdict{Result: BurnInFailed, Code: burnIn.Code}, nil
	case (burnIn.Report == nil || burnIn.ReportReceivedAt == nil) && (s.Closed || !s.ReportOpen):
		return unverifiable("the window holds no verdict and can take none any more")
	case burnIn.Report == nil || burnIn.ReportReceivedAt == nil:
		return BurnInVerdict{}, ErrBurnInPending
	case s.Duplicates != 0:
		return unverifiable("the window took a different second verdict")
	case s.Source == "" || burnIn.From != s.Source:
		return unverifiable("it did not come from the window's pinned source")
	case !strings.EqualFold(burnIn.Report.SystemUUID, want.SystemUUID):
		return unverifiable("the reported system UUID is not the admitted one")
	case burnIn.RunStartedAt == nil:
		return unverifiable("it arrived before the workload was seen running")
	case burnIn.ReportReceivedAt.Sub(*burnIn.RunStartedAt) < want.Duration:
		return unverifiable("it arrived sooner than the workload lasts")
	case burnIn.Report.Result == BurnInPassed && burnIn.Report.CPUs < want.MinCPUs:
		return unverifiable("the pass covers %d CPUs, fewer than %d", burnIn.Report.CPUs, want.MinCPUs)
	case burnIn.Report.Result == BurnInPassed && burnIn.Report.TestedBytes < want.MinTestedBytes:
		return unverifiable("the pass covers %d bytes, fewer than %d", burnIn.Report.TestedBytes, want.MinTestedBytes)
	}
	return *burnIn.Report, nil
}

func (s WindowStatus) validateBurnIn() error {
	switch {
	case (s.Kind == WindowKindErase) != (s.Erase != nil):
		return errors.New("httpsboot: the window status names a kind without its state")
	case (s.Kind == "" || s.Kind == WindowKindWipe || s.Kind == WindowKindErase) && s.BurnIn == nil:
		return nil
	case s.Kind != WindowKindBurnIn || s.BurnIn == nil:
		return errors.New("httpsboot: the window status names a kind without its state")
	}
	return nil
}

// BurnInNextScript is the iPXE script the endpoint answers on NextPath for a
// MAC in an open burn-in window. mac is in colon form.
func BurnInNextScript(addr netip.Addr, capability, mac string) []byte {
	return nextScript(addr, capability, mac, WindowBurnInInitrd)
}

type (
	burnInConfigPlain BurnInConfig
	burnInReportPlain BurnInReport
)

func (c BurnInConfig) redacted() BurnInConfig {
	c.Report = c.Report.redacted()
	return c
}

func (r BurnInReport) redacted() BurnInReport {
	r.Token = redact(r.Token)
	return r
}

// Format prints the config with its report token redacted, for every verb.
func (c BurnInConfig) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), burnInConfigPlain(c.redacted()))
}

// LogValue logs the config with its report token redacted.
func (c BurnInConfig) LogValue() slog.Value {
	return slog.AnyValue(burnInConfigPlain(c.redacted()))
}

// Format prints the verdict with its token redacted, for every verb.
func (r BurnInReport) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), burnInReportPlain(r.redacted()))
}

// LogValue logs the verdict with its token redacted.
func (r BurnInReport) LogValue() slog.Value { return slog.AnyValue(burnInReportPlain(r.redacted())) }
