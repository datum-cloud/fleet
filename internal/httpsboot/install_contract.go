package httpsboot

// This file is the frozen contract of the HTTPS OS install between the boot
// endpoint, the site worker, the installer and the installed OS. It holds
// types, paths, limits and validators only, and no behavior: the endpoint,
// the worker and the installer each build on it without reading the others.
// docs/development/https-install-contract.md explains each decision.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/utils/ptr"
)

// Boot-port routes. Each is served only to the source address the window is
// pinned to: the source of the first GET of the window's loader URL, which
// carries the window's boot secret.
const (
	// BootSecretPrefix is followed by <boot secret>/ipxe.efi, for a boot
	// secret in NewSecret's form. It and ShortBootPrefix carry the loader
	// URL the worker arms a BMC with for one window, and are the only
	// routes that pin a window to a source.
	BootSecretPrefix = "/boot/v1/b/"
	// BootSecretLoader is the file under BootSecretPrefix<boot secret>/.
	BootSecretLoader = "ipxe.efi"
	ShortBootPrefix  = "/b/"
	ShortBootSuffix  = ".efi"
	// NextPrefix is followed by a MAC in iPXE's hexhyp form. The loader
	// chains to it after the marker; the endpoint answers with NextScript
	// for a MAC in an open window already pinned to the request's source,
	// and 404 otherwise. It never pins a window.
	NextPrefix = "/boot/v1/next/"
	// WindowPrefix is followed by <capability>/<file>, one of the Window*
	// files below.
	WindowPrefix = "/boot/v1/w/"
	// ReportPrefix is followed by the window key. The installed OS posts its
	// InstallReport there.
	ReportPrefix = "/boot/v1/report/"
)

// Files under WindowPrefix/<capability>/.
const (
	WindowKernel = "vmlinuz"
	WindowInitrd = "installer.cpio.gz"
	// WindowConfig is served to the capability's holder at the pinned
	// source until the installer's first status; afterwards it answers 410
	// Gone.
	WindowConfig = "config.json"
	// WindowStatusFile takes the installer's POSTed InstallerStatus.
	WindowStatusFile = "status"
	WindowOSImage    = "os.raw"
)

const ImageStoreScheme = "gs://"

// Evidence-port routes, behind the evidence bearer token.
const (
	// EvidenceWindowsPrefix is followed by the window key. PUT opens the
	// window with an OpenRequest and GET returns its WindowStatus.
	EvidenceWindowsPrefix = "/evidence/v1/windows/"
	// EvidenceWindowCloseSuffix follows EvidenceWindowsPrefix<key>. POST
	// closes the window; closing a closed or unknown window succeeds.
	EvidenceWindowCloseSuffix = "/close"
	EvidenceDiskBootSuffix    = "/disk-boot"
	ReportPhasePending        = "awaiting-disk-boot"
	ReportPhaseDiskBoot       = "disk-boot-observed"
)

// Kernel command line keys the next script sets and the installer's /init
// reads.
const (
	CmdlineConfig = "fleet.config"
	CmdlineMAC    = "fleet.mac"
)

// InstallConfigVersion is the only InstallConfig version.
const InstallConfigVersion = "fleet.datumapis.com/install-config/v1"

// Size limits. A body over its limit is refused, never truncated. A config
// or open request that carries no bootstrap data keeps the smaller limit.
const (
	MaxInstallConfigBytes   = 8 << 10
	MaxInstallReportBytes   = 4 << 10
	MaxInstallerStatusBytes = 512
	MaxInstallStatusBytes   = 4 << 10
	MaxOverwrittenMembers   = 8
	MaxOpenRequestBytes     = 16 << 10
	MaxWindowStatusBytes    = 16 << 10
	// MaxBootstrapInstallConfigBytes and MaxBootstrapOpenRequestBytes bound
	// a config, and the open request that carries it, with bootstrap data.
	MaxBootstrapInstallConfigBytes = 192 << 10
	MaxBootstrapOpenRequestBytes   = 208 << 10
	// MaxBootstrapDataBytes bounds the encoded bootstrap payload, the sealed
	// store's MaxEncodedBytes.
	MaxBootstrapDataBytes = 96 << 10
	// BootstrapSaltBytes is the length of a sealed payload's salt.
	BootstrapSaltBytes = 32
	// MaxHostnameBytes bounds InstallConfig.Hostname, a Machine or Device name.
	MaxHostnameBytes = 253
	// MaxWindowMACs bounds the MACs one window serves.
	MaxWindowMACs = 8
	// DefaultMaxWindows is the endpoint's default bound on open windows.
	DefaultMaxWindows = 4
)

// Timing.
const (
	// InstallFetchWindow is how long after install-arm firmware, iPXE and
	// the installer may fetch from the window.
	InstallFetchWindow = 20 * time.Minute
	// ReportRetryInterval and ReportRetryLimit bound the installed OS's
	// first-boot report retries.
	ReportRetryInterval = 15 * time.Second
	ReportRetryLimit    = 30 * time.Minute
	// WindowPollInterval is how often the worker reads WindowStatus.
	WindowPollInterval = 5 * time.Second
	// DefaultMinDiskBytes is the smallest target disk the worker renders.
	DefaultMinDiskBytes int64 = 8 << 30
)

// Installer states, in the order the installer posts them. The last one
// posted wins. An empty state in WindowStatus means none was posted.
const (
	InstallerStarted = "started"
	InstallerWritten = "written"
	InstallerFailed  = "failed"
)

// InstallerStartedEvery is how often a running installer posts started
// again, so the site can tell a working install from one that stopped. The
// endpoint records each post's time.
const InstallerStartedEvery = time.Minute

// InstallerCodeBootData is the code of a started status posted once the
// installer has begun the first-boot data, after the image is written.
const InstallerCodeBootData = "boot-data"

// Report outcomes the endpoint answers in {"report":"<outcome>"}.
const (
	ReportAccepted       = "accepted"
	ReportRepeated       = "repeated"
	ReportDuplicate      = "duplicate"
	ReportRejectedToken  = "rejected-token"
	ReportRejectedWindow = "rejected-window"
)

// MaxRejectedReports bounds WindowStatus.Rejected and the events the
// endpoint emits for refused reports. Further refusals get the same answer
// and are not counted.
const MaxRejectedReports = 16

// BootModeUEFI is the only boot mode an install proves.
const BootModeUEFI = "UEFI"

// OSDownloadName is the name of the one download an install lists: the OS
// image the installer writes.
const OSDownloadName = "os"

// TargetDiskPrefix prefixes the one target disk an install names.
const TargetDiskPrefix = "serial:"

var (
	hex64       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	base32x26   = regexp.MustCompile(`^[a-z2-7]{26}$`)
	storeBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,61}[a-z0-9]$`)
	storeObject = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
	hex16       = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sha256Value = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	diskSerial  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,55}$`)
	colonMAC    = regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){5}$`)
	statusCode  = regexp.MustCompile(`^[a-z-]{1,32}$`)
	systemUUID  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hostLabel   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	deviceName  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?/[a-z0-9]([-.a-z0-9]{0,251}[a-z0-9])?$`)
)

// Errors a WindowAPI returns. Each means the endpoint refused before any
// window state changed, so the worker refuses without touching the BMC.
var (
	// ErrWindowConflict is HTTP 409: another window holds the key, the
	// Device or one of the MACs, the installer digest differs, or the
	// endpoint has no room.
	ErrWindowConflict = errors.New("httpsboot: the endpoint refused the window (conflict)")
	// ErrWindowDenied is HTTP 401 or 403: the token is refused.
	ErrWindowDenied = errors.New("httpsboot: the endpoint refused the window (denied)")
	// ErrWindowInvalid is HTTP 400: the request does not validate.
	ErrWindowInvalid = errors.New("httpsboot: the endpoint refused the window (invalid)")
	// ErrBootstrapMismatch is the HTTP 400 whose body is
	// BootstrapMismatchMessage: the config's bootstrap data does not hash
	// to its digest. It is also ErrWindowInvalid.
	ErrBootstrapMismatch = fmt.Errorf("%w: the bootstrap data does not match its digest", ErrWindowInvalid)
)

// BootstrapMismatchMessage is the body of the endpoint's 400 for a window
// config whose bootstrap data does not match its digest.
const BootstrapMismatchMessage = "the window config's bootstrap data does not match its digest"

// WindowAPI is the worker's view of the endpoint's evidence port. The
// endpoint's EvidenceClient implements it; worker tests fake it.
type WindowAPI interface {
	ConfirmDiskBoot(ctx context.Context, key string, confirmation DiskBootConfirmation) error
	// AuthorizeErase lets the installer that reported ready in an erase
	// window write to its disks. Repeating it changes nothing.
	AuthorizeErase(ctx context.Context, key string, authorization EraseAuthorization) error
	// OpenWindow PUTs request at EvidenceWindowsPrefix+key and returns the
	// window's status and boot secret. Repeating the identical request
	// returns the same window. key must be WindowKey(request.Operation).
	OpenWindow(ctx context.Context, key string, request OpenRequest) (OpenedWindow, error)
	// Window GETs the window's status. found is false on 404.
	Window(ctx context.Context, key string) (status WindowStatus, found bool, err error)
	// CloseWindow POSTs the close. It succeeds for a closed or unknown
	// window.
	CloseWindow(ctx context.Context, key string) error
	CloseOwnedWindow(ctx context.Context, key string, owner DiskBootConfirmation) error
}

// OpenRequest is the worker's request to open one operation's window.
type OpenRequest struct {
	RequireDiskBoot bool `json:"requireDiskBoot,omitempty"`
	// Device is the Device as "<namespace>/<name>".
	Device string `json:"device"`
	// Operation is custody.OperationKey for the admitted operation and its
	// fence. The window key is WindowKey(Operation).
	Operation string `json:"operation"`
	Fence     int64  `json:"fence"`
	// MACs are the boot NIC MACs in lowercase colon form, 1 to
	// MaxWindowMACs, that NextPrefix answers for.
	MACs []string `json:"macs"`
	// Kind is WindowKindInstall, which an empty kind also means,
	// WindowKindBurnIn, WindowKindWipe or WindowKindErase. An install window
	// carries InstallerDigest and Config; a burn-in window carries
	// ImageDigest and BurnIn instead, a wipe window InstallerDigest and Wipe,
	// and an erase window InstallerDigest and Erase.
	Kind string `json:"kind,omitempty"`
	// LoaderDigest is sha256:<hex> of the loader the window's boot secret
	// URL serves. InstallerDigest is sha256:<hex> of the installer's
	// SHA256SUMS. An endpoint process opens a window only for a loader and
	// an installer it holds, its own or an earlier generation's, and the
	// window is served exactly those.
	LoaderDigest    string `json:"loaderDigest"`
	InstallerDigest string `json:"installerDigest,omitempty"`
	// ImageDigest is sha256:<hex> of the burn-in image's SHA256SUMS, under
	// the same rule.
	ImageDigest string `json:"imageDigest,omitempty"`
	// FetchExpires ends fetches from the window, and ReportExpires the
	// first-boot report. FetchExpires is not after ReportExpires.
	FetchExpires  time.Time `json:"fetchExpires"`
	ReportExpires time.Time `json:"reportExpires"`
	// Config is the installer's config without Status: the endpoint mints
	// the capability and sets Status from it when it serves WindowConfig.
	// The endpoint keeps sha256 of Config.Report.Token to check reports.
	Config InstallConfig `json:"config,omitzero"`
	// BurnIn is the burn-in image's config without Status, under the same
	// rules as Config.
	BurnIn *BurnInConfig `json:"burnIn,omitempty"`
	Wipe   *WipeConfig   `json:"wipe,omitempty"`
	Erase  *EraseConfig  `json:"erase,omitempty"`
}

// InstallConfig is the installer's config.json.
type InstallConfig struct {
	Version string `json:"version"`
	// Operation is the window key.
	Operation string `json:"operation"`
	// SystemUUID is the admission snapshot's UUID, lowercase. The installer
	// refuses unless DMI product_uuid matches it.
	SystemUUID string `json:"systemUUID"`
	// Hostname is the installed OS's local-hostname: lowercase labels of
	// letters, digits and hyphens, joined by dots. The worker sends the
	// Machine's name, or the Device's for a staff installation, when it is a
	// valid hostname, and none otherwise.
	Hostname   string           `json:"hostname,omitempty"`
	TargetDisk TargetDiskConfig `json:"targetDisk"`
	Image      ImageConfig      `json:"image"`
	Status     *StatusConfig    `json:"status,omitempty"`
	Report     ReportConfig     `json:"report"`
	// TrustPEM is the boot root, one PEM certificate. The installer and the
	// installed OS trust only it for the endpoint.
	TrustPEM string `json:"trustPEM"`
	// Bootstrap is the sealed user-data for the installed OS's seed. The
	// endpoint refuses an open whose bootstrap digest does not match. The
	// worker sends it for an installation that names a bootstrap Secret and
	// never stores it; the installer writes it to the seed.
	Bootstrap *BootstrapConfig `json:"bootstrap,omitempty"`
}

// BootstrapConfig is a sealed bootstrap payload as the installer receives
// it: the encoded data, its salt, and the digest of the two. It prints and
// logs as [redacted] and marshals as JSON with its bytes.
type BootstrapConfig struct {
	Digest string `json:"digest"`
	Salt   []byte `json:"salt"`
	Data   []byte `json:"data"`
	// hidden marks the copy a redacted config holds, which marshals as
	// [redacted].
	hidden bool
}

// TargetDiskConfig names the one disk the installer writes.
type TargetDiskConfig struct {
	Serial                             string `json:"serial"`
	MinBytes                           int64  `json:"minBytes"`
	OverwriteMembersWithAbsentPartners bool   `json:"overwriteMembersWithAbsentPartners,omitempty"`
}

// ImageConfig is the OS image: an https URL and its sha256.
type ImageConfig struct {
	URL    string `json:"url"`
	Digest string `json:"digest"`
}

// StatusConfig is where the installer posts InstallerStatus.
type StatusConfig struct {
	URL string `json:"url"`
}

// ReportConfig is where, and with what token, the installed OS posts its
// InstallReport.
type ReportConfig struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	// Expires is the end of the report window, an RFC 3339 time. The
	// installer copies it into report.json; no worker sends it yet.
	Expires string `json:"expires,omitempty"`
}

// InstallerStatus is the body the installer POSTs to its status URL. Code
// is required for failed and optional otherwise. Bootstrap is the
// sha256:<hex> digest of the bootstrap data the installer verified on disk,
// and only written carries it.
type InstallerStatus struct {
	State       string              `json:"state"`
	Code        string              `json:"code,omitempty"`
	Bootstrap   string              `json:"bootstrap,omitempty"`
	Conflict    DiskConflict        `json:"conflict,omitzero"`
	Wiped       []WipedDisk         `json:"wiped,omitempty"`
	Overwritten []OverwrittenMember `json:"overwritten,omitempty"`
}

type OverwrittenMember struct {
	Device string `json:"device"`
	Type   string `json:"type"`
	UUID   string `json:"uuid"`
	Volume string `json:"volume,omitempty"`
	// PartnerAbsent marks a member overwritten although other members of its
	// volume or array were on no disk the installer could see.
	PartnerAbsent bool `json:"partnerAbsent,omitempty"`
}

func (s InstallerStatus) Equal(other InstallerStatus) bool {
	return s.State == other.State && s.Code == other.Code && s.Bootstrap == other.Bootstrap && s.Conflict == other.Conflict && slices.EqualFunc(s.Wiped, other.Wiped, func(a, b WipedDisk) bool {
		return a.Serial == b.Serial && a.SizeBytes == b.SizeBytes && a.Device == b.Device && slices.Equal(a.Found, b.Found) && slices.Equal(a.Removed, b.Removed) && a.BootEntry == b.BootEntry &&
			ptr.Equal(a.FoundDropped, b.FoundDropped) && ptr.Equal(a.RemovedDropped, b.RemovedDropped)
	}) && slices.Equal(s.Overwritten, other.Overwritten)
}

func (s InstallerStatus) IsZero() bool { return s.Equal(InstallerStatus{}) }

type DiskConflict struct {
	Target string `json:"target"`
	Device string `json:"device"`
	Serial string `json:"serial,omitempty"`
	UUID   string `json:"uuid,omitempty"`
	Type   string `json:"type,omitempty"`
	// Reason says why Device blocked the install. A reader that does not
	// know the reason still names the device.
	Reason string `json:"reason,omitempty"`
}

// Reasons a DiskConflict names.
const (
	ConflictPartnerVisible   = "partner-on-disk"
	ConflictPartnerAbsent    = "partner-absent"
	ConflictNotNewest        = "not-newest-generation"
	ConflictMayHidePartner   = "may-hide-partner"
	ConflictNoCapacity       = "no-capacity"
	ConflictPartitionsHidden = "partitions-not-shown"
	ConflictUnreadable       = "unreadable"
	ConflictUntraceable      = "untraceable"
	ConflictTooManyMembers   = "too-many-members"
	diskProbeFailed          = "disk-probe-failed"
)

var (
	conflictDevice = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9/_.:-]{0,62}$`)
	conflictSerial = regexp.MustCompile(`^[A-Za-z0-9._:+/ -]{1,64}$`)
	conflictUUID   = regexp.MustCompile(`^[0-9A-Za-z:-]{1,64}$`)
	conflictType   = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)
	conflictReason = regexp.MustCompile(`^[a-z-]{1,32}$`)
	memberType     = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)
	memberUUID     = regexp.MustCompile(`^[0-9A-Za-z:-]{1,64}$`)
	memberVolume   = regexp.MustCompile(`^[A-Za-z0-9+_.:-]{1,128}$`)
)

func ConflictCode(code string) bool {
	return code == "target-disk-member" || code == "fs-uuid-collision" || code == "part-uuid-collision" || code == diskProbeFailed
}

func (c DiskConflict) ValidateFor(code string) error {
	switch {
	case !ConflictCode(code):
		return errors.New("httpsboot: only a failed installer status with code target-disk-member, disk-probe-failed, fs-uuid-collision or part-uuid-collision names a disk conflict")
	case c.Device == c.Target && code != "target-disk-member" && code != diskProbeFailed:
		return errors.New("httpsboot: only target-disk-member and disk-probe-failed name a conflict on the target itself")
	case c.Reason == "" && code == diskProbeFailed:
		return errors.New("httpsboot: a disk conflict of disk-probe-failed names its reason")
	case c.UUID == "" && code != "target-disk-member" && code != diskProbeFailed:
		return errors.New("httpsboot: a disk conflict with another device names the identifier they share")
	}
	return c.Validate()
}

func (m OverwrittenMember) Validate() error {
	switch {
	case !conflictDevice.MatchString(m.Device):
		return errors.New("httpsboot: an overwritten member names its device by kernel name")
	case !memberType.MatchString(m.Type):
		return errors.New("httpsboot: an overwritten member's type is [A-Za-z0-9_]{1,32}")
	case !memberUUID.MatchString(m.UUID):
		return errors.New("httpsboot: an overwritten member's UUID is [0-9A-Za-z:-]{1,64}")
	case m.Volume != "" && !memberVolume.MatchString(m.Volume):
		return errors.New("httpsboot: an overwritten member's volume is [A-Za-z0-9+_.:-]{1,128}")
	}
	return nil
}

func (c DiskConflict) Validate() error {
	switch {
	case !conflictDevice.MatchString(c.Target) || !conflictDevice.MatchString(c.Device):
		return errors.New("httpsboot: a disk conflict names its devices by kernel name")
	case c.Serial != "" && !conflictSerial.MatchString(c.Serial):
		return errors.New("httpsboot: a disk conflict's serial is 1 to 64 plain characters")
	case c.Reason != "" && !conflictReason.MatchString(c.Reason):
		return errors.New("httpsboot: a disk conflict's reason is [a-z-]{1,32}")
	case c.Reason == "" && c.UUID == "" && c.Device != c.Target:
		return errors.New("httpsboot: a disk conflict with another device names the identifier they share or a reason")
	case c.UUID != "" && !conflictUUID.MatchString(c.UUID):
		return errors.New("httpsboot: a disk conflict's UUID is [0-9A-Za-z:-]{1,64}")
	case c.Type != "" && !conflictType.MatchString(c.Type):
		return errors.New("httpsboot: a disk conflict's type is [A-Za-z0-9_]{1,32}")
	}
	return nil
}

// InstallReport is the body the installed OS POSTs at first boot.
type InstallReport struct {
	Token          string `json:"token"`
	SystemUUID     string `json:"systemUUID"`
	RootDiskSerial string `json:"rootDiskSerial"`
	ImageDigest    string `json:"imageDigest"`
	BootMode       string `json:"bootMode"`
	BootID         string `json:"bootID"`
}

// ReceivedReport is the first InstallReport the endpoint accepted, without
// its token.
type ReceivedReport struct {
	SystemUUID     string    `json:"systemUUID"`
	RootDiskSerial string    `json:"rootDiskSerial"`
	ImageDigest    string    `json:"imageDigest"`
	BootMode       string    `json:"bootMode"`
	BootID         string    `json:"bootID"`
	ReceivedAt     time.Time `json:"receivedAt"`
	// From is the source address the endpoint saw.
	From string `json:"from"`
}

// Served records which window files were delivered completely. Loader is
// the loader fetched from the window's boot secret URL.
type Served struct {
	Loader bool `json:"loader"`
	// LoaderDigest is sha256:<hex> of the loader the window's loader URL
	// last delivered completely. It is the loader the open named when the
	// process that answered held it, and that process's own loader of the
	// same boot root and boot address when it did not.
	LoaderDigest string `json:"loaderDigest,omitempty"`
	Script       bool   `json:"script"`
	Vmlinuz      bool   `json:"vmlinuz"`
	Initrd       bool   `json:"initrd"`
	Config       bool   `json:"config"`
}

// DiskBootConfirmation identifies the window the worker actually armed. The
// boot secret's digest is unique to one open, so it tells the window from
// any other opened under the same key.
type DiskBootConfirmation struct {
	Operation        string `json:"operation"`
	Fence            int64  `json:"fence"`
	BootSecretSHA256 string `json:"bootSecretSHA256"`
}

// WindowStatus is the endpoint's answer about one window. It never carries
// the capability, the token or the config.
type WindowStatus struct {
	ReportPhase string `json:"reportPhase,omitempty"`
	Operation   string `json:"operation"`
	Fence       int64  `json:"fence"`
	// BootSecretSHA256 is the lowercase hex SHA-256 of the window's boot
	// secret. It is unique to one open: the worker proves with it that the
	// window it reads is the one it opened, and that the boot URI a BMC
	// stores is the one this window's install armed.
	BootSecretSHA256 string `json:"bootSecretSHA256"`
	// LoaderDigest is the loader the open named. BootRootSHA256 and
	// BootAddress are the scope the window was opened under: the lowercase
	// hex fingerprint of the boot root and the boot address. An endpoint
	// process answers the window's loader URL only when they are its own,
	// so Served.LoaderDigest always names a loader built for them, whether
	// or not it is LoaderDigest.
	LoaderDigest   string `json:"loaderDigest,omitempty"`
	BootRootSHA256 string `json:"bootRootSHA256,omitempty"`
	BootAddress    string `json:"bootAddress,omitempty"`
	// Source is the address the window is pinned to: the source of the first
	// GET of the window's loader URL. It is empty until then.
	Source     string `json:"source,omitempty"`
	FetchOpen  bool   `json:"fetchOpen"`
	ReportOpen bool   `json:"reportOpen"`
	Closed     bool   `json:"closed"`
	Served     Served `json:"served"`
	// ConfigTaken says whether the config was handed out, which is recorded
	// before its first byte is sent. Served.Config is recorded after the last
	// byte and may never be. Only a read that asks with WindowFieldsHeader is
	// told; nil says the endpoint's build does not report it.
	ConfigTaken *bool           `json:"configTaken,omitempty"`
	Installer   InstallerStatus `json:"installer"`
	// InstallerLastStatusAt is when the endpoint last took an installer
	// status, a repeated started among them. Only a read that asks with
	// WindowFieldsHeader is told.
	InstallerLastStatusAt *time.Time      `json:"installerLastStatusAt,omitempty"`
	Report                *ReceivedReport `json:"report,omitempty"`
	// Duplicates counts different reports carrying the window's token.
	// Rejected counts reports from the pinned source refused for their token
	// or after the report window, up to MaxRejectedReports. A report from
	// any other source is answered as an unknown path and not counted.
	Duplicates int `json:"duplicates"`
	Rejected   int `json:"rejected"`
	// Kind is WindowKindBurnIn for a burn-in window, WindowKindWipe for a
	// wipe window, WindowKindErase for an erase window and empty for an install window. BurnIn is set exactly
	// when Kind is WindowKindBurnIn.
	Kind   string        `json:"kind,omitempty"`
	BurnIn *BurnInStatus `json:"burnIn,omitempty"`
	// Erase is set exactly when Kind is WindowKindErase.
	Erase *EraseStatus `json:"erase,omitempty"`
	// BootEntries is what a finished erase did with the boot entries that
	// Fleet's installs left. Only a read that asks with WindowFieldsHeader is
	// told. Nil says that nothing recorded it, never that none are left.
	BootEntries *BootEntries `json:"bootEntries,omitempty"`
	// UnplannedDisk is the device that stopped an erase that failed with
	// EraseCodeUnplanned. Only a read that asks with WindowFieldsHeader is
	// told. Nil says that nothing recorded it.
	UnplannedDisk *UnplannedDisk `json:"unplannedDisk,omitempty"`
}

// OpenedWindow is the endpoint's answer to an open: the window's status and
// its boot secret. The boot secret is a secret of the report token's class:
// the worker keeps it only until the window closes, arms the BMC with
// BootURL.WindowURL of it and never logs or records it.
type OpenedWindow struct {
	WindowStatus
	BootSecret string `json:"bootSecret"`
}

// ReportExpectation is what an install's first-boot report must say.
type ReportExpectation struct {
	SystemUUID     string
	RootDiskSerial string
	ImageDigest    string
}

// WindowKey is the window key for a custody operation key: the first 16 hex
// characters of its SHA-256.
func WindowKey(operationKey string) string {
	sum := sha256.Sum256([]byte(operationKey))
	return hex.EncodeToString(sum[:])[:16]
}

// ValidWindowKey reports whether key has WindowKey's form.
func ValidWindowKey(key string) bool { return hex16.MatchString(key) }

// NewSecret returns 32 random bytes, lowercase hex encoded: a capability, a
// report token or the boot secret of a worker that takes no short one.
func NewSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// ValidSecret reports whether value has NewSecret's form.
func ValidSecret(value string) bool { return hex64.MatchString(value) }

const MaxWindowURLLength = 64

const (
	BootSecretHeader = "Fleet-Boot-Secret"
	ShortBootSecret  = "short"
)

// WindowFieldsHeader names a WindowStatus field a window read can decode
// beyond those every build knows. WindowStatus is decoded strictly, so the
// endpoint leaves the field out for a worker that does not ask. A read names
// each field on a header line of its own, WindowFieldConfigTaken first: an
// endpoint from before the second field compares only the first line.
const (
	WindowFieldsHeader     = "Fleet-Window-Fields"
	WindowFieldConfigTaken = "config-taken"
	WindowFieldBootEntries = "boot-entries"
	// WindowFieldInstallerLastStatus is InstallerLastStatusAt.
	WindowFieldInstallerLastStatus = "installer-last-status"
	// WindowFieldUnplannedDisk is UnplannedDisk.
	WindowFieldUnplannedDisk = "unplanned-disk"
)

// ConfigHandedOut reports whether the status shows that the endpoint began
// to answer with the window's config. False does not show that it did not.
func (s WindowStatus) ConfigHandedOut() bool {
	return s.Served.Config || (s.ConfigTaken != nil && *s.ConfigTaken)
}

func NewBootSecret() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])), nil
}

func validShortBootSecret(value string) bool { return base32x26.MatchString(value) }

func ValidBootSecret(value string) bool { return validShortBootSecret(value) || ValidSecret(value) }

// SecretSHA256 is the lowercase hex SHA-256 of a secret, as the endpoint
// keeps it.
func SecretSHA256(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// TargetDisk is the targetDisks entry for a disk serial.
func TargetDisk(serial string) string { return TargetDiskPrefix + serial }

// ParseTargetDisk returns the serial of a "serial:<serial>" target disk.
// The serial is 1 to 56 characters of [A-Za-z0-9._-], starting with a
// letter or digit, compared exactly.
func ParseTargetDisk(value string) (string, error) {
	serial, ok := strings.CutPrefix(value, TargetDiskPrefix)
	if !ok || !diskSerial.MatchString(serial) {
		return "", fmt.Errorf("httpsboot: target disk %q is not serial:<serial> with a serial of [A-Za-z0-9][A-Za-z0-9._-]{0,55}", value)
	}
	return serial, nil
}

// ParseOSImage splits an os download reference, https://<host>/<path>@sha256:<hex>
// or gs://<bucket>/<object>@sha256:<hex>,
// into the image URL and its digest.
func ParseOSImage(reference string) (imageURL, digest string, err error) {
	imageURL, hexDigest, ok := strings.Cut(reference, "@sha256:")
	if !ok || !hex64.MatchString(hexDigest) {
		return "", "", errors.New("httpsboot: the os image reference does not end in @sha256:<hex>")
	}
	if err := validImageSource(imageURL, false); err != nil {
		return "", "", err
	}
	return imageURL, "sha256:" + hexDigest, nil
}

func ParseStoreImage(location string) (bucket, object string, ok bool) {
	rest, found := strings.CutPrefix(location, ImageStoreScheme)
	if !found {
		return "", "", false
	}
	bucket, object, found = strings.Cut(rest, "/")
	if !found || !storeBucket.MatchString(bucket) || len(object) > 1024 || !storeObject.MatchString(object) {
		return "", "", false
	}
	for segment := range strings.SplitSeq(object, "/") {
		if segment == "." || segment == ".." {
			return "", "", false
		}
	}
	return bucket, object, true
}

func validImageSource(raw string, served bool) error {
	if !served && strings.HasPrefix(raw, ImageStoreScheme) {
		if _, _, ok := ParseStoreImage(raw); !ok {
			return errors.New("httpsboot: the os image location must be gs://<bucket>/<object> with a bucket of [a-z0-9._-]{3,63} and an object of slash-separated [A-Za-z0-9._-] segments")
		}
		return nil
	}
	return validImageURL(raw)
}

// plainHTTPS reports whether raw starts with a lowercase https:// scheme and
// is printable ASCII with no space, query or fragment, before any parsing.
func plainHTTPS(raw string) bool {
	if !strings.HasPrefix(raw, "https://") {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= ' ' || raw[i] >= 0x7f || raw[i] == '?' || raw[i] == '#' {
			return false
		}
	}
	return true
}

// validPort reports whether host carries no port, or a decimal port in
// 1-65535 written without leading zeros.
func validPort(u *url.URL) bool {
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	port := u.Port()
	if port == "" {
		return true
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

func validImageURL(raw string) error {
	u, err := url.Parse(raw)
	if !plainHTTPS(raw) || err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Path == "" || u.Path == "/" || strings.ContainsAny(raw, "@ \t\r\n") || !validPort(u) {
		return errors.New("httpsboot: the os image URL must be printable-ASCII https://<host>[:<port>]/<path> with no user, query or fragment")
	}
	return nil
}

// CanonicalMAC returns a MAC in lowercase colon form. It accepts colon or
// hyphen separators in either case.
func CanonicalMAC(value string) (string, error) {
	mac := strings.ToLower(strings.ReplaceAll(value, "-", ":"))
	if !colonMAC.MatchString(mac) {
		return "", fmt.Errorf("httpsboot: %q is not a MAC address", value)
	}
	return mac, nil
}

// HexHypMAC is a MAC in iPXE's ${netX/mac:hexhyp} form.
func HexHypMAC(mac string) string { return strings.ReplaceAll(mac, ":", "-") }

func validIPv4(value string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(value)
	if err != nil || !addr.Is4() || addr.String() != value || addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() || addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.Addr{}, fmt.Errorf("httpsboot: %q is not one IPv4 address", value)
	}
	return addr, nil
}

// NextPath is the next-script route for a colon-form MAC.
func NextPath(mac string) string { return NextPrefix + HexHypMAC(mac) }

// ParseNextPath returns the colon-form MAC of a next-script route.
func ParseNextPath(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, NextPrefix)
	if !ok || !markerMAC.MatchString(rest) {
		return "", false
	}
	return strings.ReplaceAll(rest, "-", ":"), true
}

// BootSecretPath is the loader route of a window's boot secret.
func BootSecretPath(secret string) string {
	if validShortBootSecret(secret) {
		return ShortBootPrefix + secret + ShortBootSuffix
	}
	return BootSecretPrefix + secret + "/" + BootSecretLoader
}

// ParseBootSecretPath returns the boot secret of a window loader route.
func ParseBootSecretPath(path string) (string, bool) {
	if rest, ok := strings.CutPrefix(path, ShortBootPrefix); ok {
		secret, found := strings.CutSuffix(rest, ShortBootSuffix)
		if !found || !validShortBootSecret(secret) {
			return "", false
		}
		return secret, true
	}
	rest, ok := strings.CutPrefix(path, BootSecretPrefix)
	if !ok {
		return "", false
	}
	secret, file, found := strings.Cut(rest, "/")
	if !found || file != BootSecretLoader || !ValidSecret(secret) {
		return "", false
	}
	return secret, true
}

// RedactedBootSecretPath is BootSecretPath with the secret left out, for
// journals and evidence.
const RedactedBootSecretPath = ShortBootPrefix + redactedToken + ShortBootSuffix

// WindowPath is the route of one window file.
func WindowPath(capability, file string) string {
	return WindowPrefix + capability + "/" + file
}

// ParseWindowPath returns the capability and file of a window route. The
// file is one of the Window* names.
func ParseWindowPath(path string) (capability, file string, ok bool) {
	rest, found := strings.CutPrefix(path, WindowPrefix)
	if !found {
		return "", "", false
	}
	capability, file, found = strings.Cut(rest, "/")
	if !found || !ValidSecret(capability) {
		return "", "", false
	}
	switch file {
	case WindowKernel, WindowInitrd, WindowBurnInInitrd, WindowConfig, WindowStatusFile, WindowOSImage:
		return capability, file, true
	}
	return "", "", false
}

// ReportPath is the report route of a window.
func ReportPath(key string) string { return ReportPrefix + key }

// ParseReportPath returns the window key of a report route.
func ParseReportPath(path string) (string, bool) {
	key, ok := strings.CutPrefix(path, ReportPrefix)
	return key, ok && ValidWindowKey(key)
}

// EvidenceWindowPath is the evidence route of a window.
func EvidenceWindowPath(key string) string { return EvidenceWindowsPrefix + key }

// EvidenceWindowClosePath is the evidence route that closes a window.
func EvidenceWindowClosePath(key string) string {
	return EvidenceWindowsPrefix + key + EvidenceWindowCloseSuffix
}

// ParseEvidenceWindowPath returns the window key of an evidence window
// route, and whether it is the close route.
func ParseEvidenceWindowPath(path string) (key string, closing bool, ok bool) {
	rest, found := strings.CutPrefix(path, EvidenceWindowsPrefix)
	if !found {
		return "", false, false
	}
	key, closing = strings.CutSuffix(rest, EvidenceWindowCloseSuffix)
	return key, closing, ValidWindowKey(key)
}

func endpointURL(addr netip.Addr, path string) string {
	return "https://" + addr.String() + path
}

// StatusURL is the installer's status URL.
func StatusURL(addr netip.Addr, capability string) string {
	return endpointURL(addr, WindowPath(capability, WindowStatusFile))
}

func WindowImageURL(addr netip.Addr, capability string) string {
	return endpointURL(addr, WindowPath(capability, WindowOSImage))
}

// ReportURL is the installed OS's report URL.
func ReportURL(addr netip.Addr, key string) string {
	return endpointURL(addr, ReportPath(key))
}

// NextScript is the iPXE script the endpoint answers on NextPath for a MAC
// in an open window. mac is in colon form.
func NextScript(addr netip.Addr, capability, mac string) []byte {
	return nextScript(addr, capability, mac, WindowInitrd)
}

// RolloutSkew is how long a rollout can keep an endpoint process that does
// not hold a window's boot files in service beside one that does: a rolling
// update of two replicas with the packaged 75 second shutdown delay each,
// rounded up. A boot's fetches reach either process for that long, so every
// retry budget of a boot covers it.
const RolloutSkew = 3 * time.Minute

// ScriptRetryPauses are the seconds a window's script waits before each new
// attempt at a file it could not fetch: 1, 2, 3 and 4 seconds, then 5
// seconds each, 39 pauses and 185 seconds in all, so 40 attempts spread
// over more than RolloutSkew. An endpoint process that does not hold the
// window's boot image, or cannot answer for the window at that moment,
// answers 503 at once and closes the connection, and one that is being
// replaced refuses the connection; another process, or the same one a
// moment later, answers. The loader's own tries at the next script follow
// the same schedule, in build/boot-https/diag.ipxe.in.
//
// The script's wait for one file is bounded: 185 seconds of pauses, plus
// the time its 40 attempts take, each at most the fetch's own timeout. An
// attempt that is answered 503, 404 or with a refused connection takes no
// time to speak of, and once the window's fetch has ended every attempt is
// answered 404, so a script gives up at most 185 seconds and one fetch
// timeout after the fetch window ends.
func ScriptRetryPauses() []int {
	pauses := []int{1, 2, 3, 4}
	for len(pauses) < 39 {
		pauses = append(pauses, 5)
	}
	return pauses
}

// nextScript fetches the kernel and the initrd and boots them. A fetch that
// fails is tried again after a pause, a bounded number of times, written
// out so the script only ever moves forward. A file that cannot be fetched
// at all ends the script with an error, and the loader that chained it
// decides what happens next. A fetch that fails leaves no image behind, so
// an attempt starts from what the ones before it loaded.
func nextScript(addr netip.Addr, capability, mac, initrd string) []byte {
	file := func(name string) string { return endpointURL(addr, WindowPath(capability, name)) }
	var script strings.Builder
	script.WriteString("#!ipxe\n")
	// fetch writes the attempts at one command, each going to label when it
	// succeeds, and the exit when none did.
	fetch := func(command, label string) {
		attempt := command + " && goto " + label + " ||\n"
		script.WriteString(attempt)
		for _, pause := range ScriptRetryPauses() {
			script.WriteString("sleep " + strconv.Itoa(pause) + " ||\n" + attempt)
		}
		script.WriteString("exit 1\n:" + label + "\n")
	}
	fetch("kernel --timeout 120000 "+file(WindowKernel)+" initrd="+initrd+" "+CmdlineConfig+"="+file(WindowConfig)+" "+CmdlineMAC+"="+mac+" console=tty0 quiet loglevel=3", "kernel_loaded")
	fetch("initrd --timeout 900000 "+file(initrd), "initrd_loaded")
	script.WriteString("boot\n")
	return []byte(script.String())
}

// ParseCmdline returns the config URL and the colon-form boot MAC from a
// kernel command line. Each key must appear exactly once.
func ParseCmdline(cmdline string) (configURL, mac string, err error) {
	var configs, macs []string
	for _, field := range strings.Fields(cmdline) {
		if value, ok := strings.CutPrefix(field, CmdlineConfig+"="); ok {
			configs = append(configs, value)
		}
		if value, ok := strings.CutPrefix(field, CmdlineMAC+"="); ok {
			macs = append(macs, value)
		}
	}
	if len(configs) != 1 || len(macs) != 1 {
		return "", "", errors.New("httpsboot: the command line needs fleet.config and fleet.mac exactly once")
	}
	if mac, err = CanonicalMAC(macs[0]); err != nil {
		return "", "", err
	}
	if _, file, err := parseEndpointURL(configs[0]); err != nil || file != WindowConfig {
		return "", "", errors.New("httpsboot: fleet.config is not a window config URL")
	}
	return configs[0], mac, nil
}

// parseEndpointURL accepts https://<IPv4><window path> and returns the
// capability and file. The raw URL carries no query, fragment or percent
// encoding.
func parseEndpointURL(raw string) (string, string, error) {
	u, err := url.Parse(raw)
	if !plainHTTPS(raw) || strings.Contains(raw, "%") || err != nil || u.RawPath != "" || u.ForceQuery || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return "", "", errors.New("httpsboot: not an endpoint URL")
	}
	if _, err := validIPv4(u.Host); err != nil {
		return "", "", err
	}
	capability, file, ok := ParseWindowPath(u.Path)
	if !ok {
		return "", "", errors.New("httpsboot: not a window URL")
	}
	return capability, file, nil
}

// decodeStrict decodes exactly one JSON value of at most limit bytes,
// rejecting unknown fields and trailing data.
func decodeStrict(r io.Reader, limit int, out any) error {
	_, err := decodeStrictSize(r, limit, out)
	return err
}

// decodeStrictSize is decodeStrict that also returns the body's length.
func decodeStrictSize(r io.Reader, limit int, out any) (int, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return 0, errors.New("httpsboot: the body is unreadable")
	}
	if len(data) > limit {
		return 0, fmt.Errorf("httpsboot: the body is over %d bytes", limit)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return 0, fmt.Errorf("httpsboot: the body does not match the contract: %w", err)
	}
	if decoder.More() {
		return 0, errors.New("httpsboot: the body has trailing data")
	}
	return len(data), nil
}

// DecodeInstallConfig strictly decodes and validates a served config.json.
func DecodeInstallConfig(r io.Reader) (InstallConfig, error) {
	var config InstallConfig
	size, err := decodeStrictSize(r, MaxBootstrapInstallConfigBytes, &config)
	if err != nil {
		return InstallConfig{}, err
	}
	if limit := config.maxBytes(); size > limit {
		return InstallConfig{}, fmt.Errorf("httpsboot: the body is over %d bytes", limit)
	}
	return config, config.Validate()
}

// DecodeInstallReport strictly decodes and validates a first-boot report.
func DecodeInstallReport(r io.Reader) (InstallReport, error) {
	var report InstallReport
	if err := decodeStrict(r, MaxInstallReportBytes, &report); err != nil {
		return InstallReport{}, err
	}
	return report, report.Validate()
}

// DecodeInstallerStatus strictly decodes and validates an installer status.
func DecodeInstallerStatus(r io.Reader) (InstallerStatus, error) {
	status, err := decodeInstallerStatus(r, MaxInstallStatusBytes)
	if err == nil && len(status.Wiped) > 0 {
		return InstallerStatus{}, errors.New("httpsboot: only a wipe window's status lists wiped disks")
	}
	return status, err
}

func DecodeWipeStatus(r io.Reader) (InstallerStatus, error) {
	status, err := decodeInstallerStatus(r, MaxWipeStatusBytes)
	if err == nil && status.Conflict != (DiskConflict{}) {
		return InstallerStatus{}, errors.New("httpsboot: a wipe window's status names no disk conflict")
	}
	if err == nil && len(status.Overwritten) > 0 {
		return InstallerStatus{}, errors.New("httpsboot: a wipe window's status lists no overwritten members")
	}
	return status, err
}

func decodeInstallerStatus(r io.Reader, limit int) (InstallerStatus, error) {
	var status InstallerStatus
	if err := decodeStrict(r, limit, &status); err != nil {
		return InstallerStatus{}, err
	}
	return status, status.Validate()
}

// DecodeOpenRequest strictly decodes an open request and validates it for
// the key in its route.
func DecodeOpenRequest(r io.Reader, key string) (OpenRequest, error) {
	var request OpenRequest
	size, err := decodeStrictSize(r, MaxBootstrapOpenRequestBytes, &request)
	if err != nil {
		return OpenRequest{}, err
	}
	if limit := request.maxBytes(); size > limit {
		return OpenRequest{}, fmt.Errorf("httpsboot: the body is over %d bytes", limit)
	}
	return request, request.Validate(key)
}

// maxBytes is the limit on the config's encoded size.
func (c InstallConfig) maxBytes() int {
	if c.Bootstrap != nil {
		return MaxBootstrapInstallConfigBytes
	}
	return MaxInstallConfigBytes
}

// maxBytes is the limit on the request's encoded size.
func (r OpenRequest) maxBytes() int {
	if r.Config.Bootstrap != nil {
		return MaxBootstrapOpenRequestBytes
	}
	return MaxOpenRequestBytes
}

func (s WindowStatus) validate() error {
	switch {
	case s.Operation == "":
		return errors.New("httpsboot: the window status names no operation")
	case !hex64.MatchString(s.BootSecretSHA256):
		return errors.New("httpsboot: the window status names no boot secret digest; the endpoint does not bind windows to a boot secret")
	case (s.LoaderDigest != "" && !validDigest(s.LoaderDigest)) || (s.Served.LoaderDigest != "" && !validDigest(s.Served.LoaderDigest)):
		return errors.New("httpsboot: a loader digest of the window status is not sha256:<hex>")
	case s.Served.LoaderDigest != "" && !s.Served.Loader:
		return errors.New("httpsboot: the window status names a served loader and no loader was served")
	case s.BootRootSHA256 != "" && !hex64.MatchString(s.BootRootSHA256):
		return errors.New("httpsboot: the window status's boot root is not a SHA-256")
	}
	if s.BootAddress != "" {
		if addr, err := netip.ParseAddr(s.BootAddress); err != nil || !addr.Is4() || addr.String() != s.BootAddress {
			return errors.New("httpsboot: the window status's boot address is not an IPv4 address")
		}
	}
	return s.validateBurnIn()
}

// DecodeWindowStatus strictly decodes a window status.
func DecodeWindowStatus(r io.Reader) (WindowStatus, error) {
	var status WindowStatus
	if err := decodeStrict(r, MaxWindowStatusBytes, &status); err != nil {
		return WindowStatus{}, err
	}
	return status, status.validate()
}

// DecodeOpenedWindow strictly decodes the answer to an open and refuses one
// whose boot secret is missing or is not the one its status names.
func DecodeOpenedWindow(r io.Reader) (OpenedWindow, error) {
	var opened OpenedWindow
	if err := decodeStrict(r, MaxWindowStatusBytes, &opened); err != nil {
		return OpenedWindow{}, err
	}
	if !ValidBootSecret(opened.BootSecret) || !SecretMatches(opened.BootSecret, opened.BootSecretSHA256) {
		return OpenedWindow{}, errors.New("httpsboot: the endpoint answered the open without the window's boot secret")
	}
	return opened, nil
}

// ValidDigest reports whether value is a "sha256:<hex>" digest.
func ValidDigest(value string) bool { return validDigest(value) }

func validDigest(value string) bool { return sha256Value.MatchString(value) }

// validRoot accepts exactly one PEM CA certificate.
func validRoot(rootPEM string) error {
	_, err := Root([]byte(rootPEM))
	return err
}

func (c InstallConfig) validate(served bool) error {
	switch {
	case c.Version != InstallConfigVersion:
		return errors.New("httpsboot: the install config version is not " + InstallConfigVersion)
	case !ValidWindowKey(c.Operation):
		return errors.New("httpsboot: the install config operation is not a window key")
	case !systemUUID.MatchString(c.SystemUUID):
		return errors.New("httpsboot: the install config system UUID is not a lowercase UUID")
	case !diskSerial.MatchString(c.TargetDisk.Serial):
		return errors.New("httpsboot: the install config target disk serial is not [A-Za-z0-9._-]{1,56}")
	case c.TargetDisk.MinBytes <= 0:
		return errors.New("httpsboot: the install config target disk has no minimum size")
	case !validDigest(c.Image.Digest):
		return errors.New("httpsboot: the install config image digest is not sha256:<hex>")
	case !ValidSecret(c.Report.Token):
		return errors.New("httpsboot: the install config report token is not 64 lowercase hex characters")
	case !validExpiry(c.Report.Expires):
		return errors.New("httpsboot: the install config report expiry is not an RFC 3339 time")
	case !ValidHostname(c.Hostname):
		return errors.New("httpsboot: the install config hostname is not lowercase dot-separated labels of letters, digits and hyphens, at most 63 characters each and 253 in all")
	}
	if c.Bootstrap != nil {
		if err := c.Bootstrap.validate(); err != nil {
			return err
		}
	}
	if err := validImageSource(c.Image.URL, served); err != nil {
		return err
	}
	report, err := url.Parse(c.Report.URL)
	if !plainHTTPS(c.Report.URL) || strings.Contains(c.Report.URL, "%") || err != nil || report.Scheme != "https" || report.Port() != "" || report.RawQuery != "" || report.Fragment != "" || report.User != nil {
		return errors.New("httpsboot: the install config report URL is not https://<IPv4>" + ReportPrefix + "<key>")
	}
	addr, err := validIPv4(report.Host)
	if err != nil || report.String() != ReportURL(addr, c.Operation) {
		return errors.New("httpsboot: the install config report URL is not https://<IPv4>" + ReportPrefix + "<operation>")
	}
	if served {
		if c.Status == nil {
			return errors.New("httpsboot: the served install config has no status URL")
		}
		u, err := url.Parse(c.Status.URL)
		if err != nil || u.Host != addr.String() {
			return errors.New("httpsboot: the install config status URL is not on the report's endpoint")
		}
		if _, file, err := parseEndpointURL(c.Status.URL); err != nil || file != WindowStatusFile {
			return errors.New("httpsboot: the install config status URL is not a window status URL")
		}
	} else if c.Status != nil {
		return errors.New("httpsboot: the worker's install config carries no status URL; the endpoint sets it")
	}
	if err := validRoot(c.TrustPEM); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil || len(data) > c.maxBytes() {
		return fmt.Errorf("httpsboot: the install config is over %d bytes", c.maxBytes())
	}
	return nil
}

// ValidHostname reports whether value is empty or a hostname the installer
// may write: lowercase labels of letters, digits and hyphens, each 1 to 63
// characters that start and end with a letter or digit, joined by dots, at
// most MaxHostnameBytes in all.
func ValidHostname(value string) bool {
	if value == "" {
		return true
	}
	if len(value) > MaxHostnameBytes {
		return false
	}
	for label := range strings.SplitSeq(value, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// validExpiry reports whether value is empty or an RFC 3339 time.
func validExpiry(value string) bool {
	if value == "" {
		return true
	}
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

// validate checks the bootstrap data's form. It does not recompute the
// digest. No message quotes the data or the salt.
func (b BootstrapConfig) validate() error {
	switch {
	case !validDigest(b.Digest):
		return errors.New("httpsboot: the install config bootstrap digest is not sha256:<hex>")
	case len(b.Salt) != BootstrapSaltBytes:
		return fmt.Errorf("httpsboot: the install config bootstrap salt is not %d bytes", BootstrapSaltBytes)
	case len(b.Data) == 0:
		return errors.New("httpsboot: the install config bootstrap data is empty")
	case len(b.Data) > MaxBootstrapDataBytes:
		return fmt.Errorf("httpsboot: the install config bootstrap data is over %d bytes", MaxBootstrapDataBytes)
	}
	return nil
}

// Matches reports whether Digest is sha256:<hex> of Salt followed by Data,
// the sealed store's digest, compared in constant time. It needs no key: the
// coordinator's key derives the salt, and the salt travels with the data.
func (b BootstrapConfig) Matches() bool {
	hash := sha256.New()
	hash.Write(b.Salt)
	hash.Write(b.Data)
	return subtle.ConstantTimeCompare([]byte("sha256:"+hex.EncodeToString(hash.Sum(nil))), []byte(b.Digest)) == 1
}

// Validate checks a config as the installer receives it, with Status set.
func (c InstallConfig) Validate() error { return c.validate(true) }

// ValidateRendered checks a config as the worker renders it, without
// Status. The served form, with the longest status URL, must still fit.
func (c InstallConfig) ValidateRendered() error {
	if err := c.validate(false); err != nil {
		return err
	}
	widest := c.WithStatus(netip.AddrFrom4([4]byte{255, 255, 255, 255}), strings.Repeat("0", 64))
	if data, _ := json.Marshal(widest); len(data) > c.maxBytes() {
		return fmt.Errorf("httpsboot: the served install config would be over %d bytes", c.maxBytes())
	}
	return nil
}

// WithStatus returns the config the endpoint serves: c with the status URL
// for the window's capability, and an image kept in a private store
// replaced by the window's image URL on the endpoint.
func (c InstallConfig) WithStatus(addr netip.Addr, capability string) InstallConfig {
	c.Status = &StatusConfig{URL: StatusURL(addr, capability)}
	if strings.HasPrefix(c.Image.URL, ImageStoreScheme) {
		c.Image.URL = WindowImageURL(addr, capability)
	}
	return c
}

// Validate checks an open request against the key in its route.
func (r OpenRequest) Validate(key string) error {
	switch {
	case !ValidWindowKey(key) || WindowKey(r.Operation) != key:
		return errors.New("httpsboot: the window key is not WindowKey(operation)")
	case !deviceName.MatchString(r.Device):
		return errors.New("httpsboot: the window device is not <namespace>/<name>")
	case r.Fence < 1:
		return errors.New("httpsboot: the window fence is not positive")
	case len(r.MACs) == 0 || len(r.MACs) > MaxWindowMACs:
		return fmt.Errorf("httpsboot: a window serves 1 to %d MACs", MaxWindowMACs)
	case r.FetchExpires.IsZero() || r.ReportExpires.IsZero() || r.FetchExpires.After(r.ReportExpires):
		return errors.New("httpsboot: the window's fetch must end no later than its report window")
	case !validDigest(r.LoaderDigest):
		return errors.New("httpsboot: the window loader digest is not sha256:<hex>")
	}
	seen := map[string]bool{}
	for _, mac := range r.MACs {
		if !colonMAC.MatchString(mac) || seen[mac] {
			return errors.New("httpsboot: window MACs are distinct lowercase colon-form MACs")
		}
		seen[mac] = true
	}
	switch r.kind() {
	case WindowKindBurnIn:
		if r.RequireDiskBoot {
			return errors.New("httpsboot: burn-in windows do not boot the installed disk")
		}
		return r.validateBurnIn(key)
	case WindowKindWipe:
		return r.validateWipe(key)
	case WindowKindErase:
		return r.validateErase(key)
	case WindowKindInstall:
	default:
		return errors.New("httpsboot: the window kind is not install, burnin, wipe or erase")
	}
	switch {
	case r.Wipe != nil || r.Erase != nil:
		return errors.New("httpsboot: an install window carries no wipe or erase config")
	case r.BurnIn != nil || r.ImageDigest != "":
		return errors.New("httpsboot: an install window carries no burn-in config and no burn-in image digest")
	case !validDigest(r.InstallerDigest):
		return errors.New("httpsboot: the window installer digest is not sha256:<hex>")
	case r.Config.Operation != key:
		return errors.New("httpsboot: the window config names another operation")
	}
	return r.Config.ValidateRendered()
}

// Validate checks an installer status.
func (s InstallerStatus) Validate() error {
	switch {
	case s.Bootstrap != "" && s.State != InstallerWritten:
		return errors.New("httpsboot: only a written installer status names a bootstrap digest")
	case s.Bootstrap != "" && !validDigest(s.Bootstrap):
		return errors.New("httpsboot: an installer status bootstrap digest is sha256:<hex>")
	}
	if len(s.Wiped) > 0 {
		if s.State != InstallerWritten && (s.State != InstallerFailed || !WipeMayHaveChanged(s.Code)) {
			return errors.New("httpsboot: only a written status, or a failed wipe that may have changed a disk, lists wiped disks")
		}
		if err := validWiped(s.Wiped); err != nil {
			return err
		}
	}
	if len(s.Overwritten) > 0 {
		if s.State != InstallerWritten {
			return errors.New("httpsboot: only a written installer status lists overwritten members")
		}
		if len(s.Overwritten) > MaxOverwrittenMembers {
			return fmt.Errorf("httpsboot: a status lists at most %d overwritten members", MaxOverwrittenMembers)
		}
		seen := map[string]bool{}
		for _, member := range s.Overwritten {
			if err := member.Validate(); err != nil {
				return err
			}
			if seen[member.Device] {
				return errors.New("httpsboot: a status lists each overwritten device once")
			}
			seen[member.Device] = true
		}
	}
	if s.Conflict != (DiskConflict{}) {
		if s.State != InstallerFailed {
			return errors.New("httpsboot: only a failed installer status with code target-disk-member, disk-probe-failed, fs-uuid-collision or part-uuid-collision names a disk conflict")
		}
		if err := s.Conflict.ValidateFor(s.Code); err != nil {
			return err
		}
	}
	switch s.State {
	case InstallerStarted, InstallerWritten:
		if s.Code != "" && !statusCode.MatchString(s.Code) {
			return errors.New("httpsboot: an installer status code is [a-z-]{1,32}")
		}
	case InstallerFailed:
		if !statusCode.MatchString(s.Code) {
			return errors.New("httpsboot: a failed installer status names a [a-z-]{1,32} code")
		}
	default:
		return errors.New("httpsboot: an installer status is started, written or failed")
	}
	return nil
}

// Validate checks a first-boot report's form. It does not check the token
// against a window or the content against an expectation.
func (r InstallReport) Validate() error {
	switch {
	case !ValidSecret(r.Token):
		return errors.New("httpsboot: the report token is not 64 lowercase hex characters")
	case !systemUUID.MatchString(r.SystemUUID):
		return errors.New("httpsboot: the reported system UUID is not a lowercase UUID")
	case !diskSerial.MatchString(r.RootDiskSerial):
		return errors.New("httpsboot: the reported root disk serial is not [A-Za-z0-9._-]{1,56}")
	case !validDigest(r.ImageDigest):
		return errors.New("httpsboot: the reported image digest is not sha256:<hex>")
	case r.BootMode != BootModeUEFI && r.BootMode != "BIOS":
		return errors.New("httpsboot: the reported boot mode is not UEFI or BIOS")
	case !systemUUID.MatchString(r.BootID):
		return errors.New("httpsboot: the reported boot ID is not a lowercase UUID")
	}
	return nil
}

// Received is the report as the endpoint records it, without the token.
func (r InstallReport) Received(from netip.Addr, at time.Time) ReceivedReport {
	return ReceivedReport{SystemUUID: r.SystemUUID, RootDiskSerial: r.RootDiskSerial, ImageDigest: r.ImageDigest, BootMode: r.BootMode, BootID: r.BootID,
		ReceivedAt: at.UTC(), From: from.String()}
}

// Repeats reports whether r carries the same content as the accepted
// report, so the endpoint answers it ReportRepeated rather than
// ReportDuplicate. The caller has already matched r's token to the window.
// BootID is informational and not compared: an OS that rebooted after its
// first answer was lost retries with a new boot ID, and that retry is the
// same install reporting again.
func (r InstallReport) Repeats(accepted ReceivedReport) bool {
	return r.SystemUUID == accepted.SystemUUID && r.RootDiskSerial == accepted.RootDiskSerial && r.ImageDigest == accepted.ImageDigest &&
		r.BootMode == accepted.BootMode
}

// VerifyReport is the worker's check that the window holds the one report
// the install expects, from the source the window is pinned to, and no
// other.
func (s WindowStatus) VerifyReport(want ReportExpectation) error {
	report := s.Report
	switch {
	case report == nil:
		return errors.New("httpsboot: the window holds no first-boot report")
	case s.Duplicates != 0:
		return errors.New("httpsboot: the window took a different second report, so two installs reported")
	case s.Source == "" || report.From != s.Source:
		return errors.New("httpsboot: the report did not come from the window's pinned source")
	case !strings.EqualFold(report.SystemUUID, want.SystemUUID):
		return errors.New("httpsboot: the reported system UUID is not the admitted one")
	case report.RootDiskSerial != want.RootDiskSerial:
		return errors.New("httpsboot: the reported root disk is not the target disk")
	case report.ImageDigest != want.ImageDigest:
		return errors.New("httpsboot: the reported image is not the admitted one")
	case report.BootMode != BootModeUEFI:
		return errors.New("httpsboot: the installed OS did not boot in UEFI mode")
	}
	return nil
}

// SecretMatches reports, in constant time, whether secret hashes to
// wantSHA256, the lowercase hex SHA-256 the endpoint keeps.
func SecretMatches(secret, wantSHA256 string) bool {
	return subtle.ConstantTimeCompare([]byte(SecretSHA256(secret)), []byte(wantSHA256)) == 1
}

// redactedToken stands in for a report token wherever a config, request or
// report is printed or logged through fmt or slog. JSON marshaling is
// unchanged and carries the token, so a wrapper, slice or map holding one of
// these values must not be logged through a JSON handler: it marshals the
// value as JSON and the token appears.
const redactedToken = "[redacted]"

func redact(token string) string {
	if token == "" {
		return ""
	}
	return redactedToken
}

type (
	openedWindowPlain  OpenedWindow
	reportConfigPlain  ReportConfig
	installConfigPlain InstallConfig
	openRequestPlain   OpenRequest
	installReportPlain InstallReport
)

func (c ReportConfig) redacted() ReportConfig {
	c.Token = redact(c.Token)
	return c
}

func (c InstallConfig) redacted() InstallConfig {
	c.Report = c.Report.redacted()
	if c.Bootstrap != nil {
		c.Bootstrap = &BootstrapConfig{hidden: true}
	}
	return c
}

func (r OpenRequest) redacted() OpenRequest {
	r.Config = r.Config.redacted()
	if r.BurnIn != nil {
		burnIn := r.BurnIn.redacted()
		r.BurnIn = &burnIn
	}
	return r
}

func (r InstallReport) redacted() InstallReport {
	r.Token = redact(r.Token)
	return r
}

// Format prints the config with its token redacted, for every verb.
func (c ReportConfig) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), reportConfigPlain(c.redacted()))
}

// Format prints the config with its report token redacted, for every verb.
func (c InstallConfig) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), installConfigPlain(c.redacted()))
}

// Format prints the request with its report token redacted, for every verb.
func (r OpenRequest) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), openRequestPlain(r.redacted()))
}

// LogValue logs the config with its token redacted.
func (c ReportConfig) LogValue() slog.Value { return slog.AnyValue(reportConfigPlain(c.redacted())) }

// LogValue logs the config with its report token redacted.
func (c InstallConfig) LogValue() slog.Value {
	return slog.AnyValue(installConfigPlain(c.redacted()))
}

// LogValue logs the request with its report token redacted.
func (r OpenRequest) LogValue() slog.Value { return slog.AnyValue(openRequestPlain(r.redacted())) }

// Format prints the report with its token redacted, for every verb.
func (r InstallReport) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), installReportPlain(r.redacted()))
}

// LogValue logs the report with its token redacted.
func (r InstallReport) LogValue() slog.Value { return slog.AnyValue(installReportPlain(r.redacted())) }

func (o OpenedWindow) redacted() OpenedWindow {
	o.BootSecret = redact(o.BootSecret)
	return o
}

// Format prints the opened window with its boot secret redacted, for every
// verb.
func (o OpenedWindow) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), openedWindowPlain(o.redacted()))
}

// LogValue logs the opened window with its boot secret redacted.
func (o OpenedWindow) LogValue() slog.Value { return slog.AnyValue(openedWindowPlain(o.redacted())) }

type bootstrapConfigWire BootstrapConfig

// MarshalJSON marshals the bootstrap data with its bytes, except in a
// redacted config, where it is [redacted].
func (b BootstrapConfig) MarshalJSON() ([]byte, error) {
	if b.hidden {
		return json.Marshal(redactedToken)
	}
	return json.Marshal(bootstrapConfigWire(b))
}

// Format prints [redacted] for every verb.
func (b BootstrapConfig) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactedToken) }

// LogValue logs [redacted].
func (b BootstrapConfig) LogValue() slog.Value { return slog.StringValue(redactedToken) }
