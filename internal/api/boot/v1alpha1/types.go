// Package v1alpha1 holds BootWindow in boot.fleet.datumapis.com: one window
// of the HTTPS boot endpoint, as proposed in datum-cloud/fleet#506.
//
// A BootWindow lives in the cluster the boot endpoint runs in, in a
// namespace kept for windows and their Secrets, and is named by the window
// key. The endpoint is its
// only writer. Spec is written once, when the window opens, and is immutable.
// Status holds everything that changes afterwards.
//
// The kind holds no secret. The boot secret, the capability and the rendered
// config, which carries the report token, are plaintext the endpoint keeps
// in a Secret beside the window; the window holds only their SHA-256.
//
// The store in internal/httpsboot/apistore reads and writes this kind. The
// endpoint does not use that store yet.
package v1alpha1

import (
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: "boot.fleet.datumapis.com", Version: "v1alpha1"}

// BootWindow is one window of the boot endpoint: what one server may fetch
// and report, and what it has done so far.
type BootWindow struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BootWindowSpec   `json:"spec"`
	Status            BootWindowStatus `json:"status,omitzero"`
}

type BootWindowList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BootWindow `json:"items"`
}

// Purpose is what a window boots.
type Purpose string

const (
	PurposeInstall Purpose = "Install"
	PurposeBurnIn  Purpose = "BurnIn"
	PurposeWipe    Purpose = "Wipe"
	PurposeErase   Purpose = "Erase"
)

// Device reference constants: the only object a window names.
const (
	DeviceAPIGroup = "fleet.datumapis.com"
	DeviceKind     = "Device"
)

// DeviceReference names the Device the window serves, in the provider
// project the site worker reads it from. It holds no object UID.
type DeviceReference struct {
	APIGroup  string `json:"apiGroup"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// BootWindowSpec is what the open recorded. It never changes.
type BootWindowSpec struct {
	Purpose   Purpose         `json:"purpose"`
	DeviceRef DeviceReference `json:"deviceRef"`
	// Operation is the site's key for the admitted operation, and Fence its
	// fence. The window's name is the window key of Operation.
	Operation string `json:"operation"`
	Fence     int64  `json:"fence"`
	// Site is the site whose evidence token opened the window, as the
	// endpoint's site token file names it. It is empty for a window opened
	// with the token sites share, or by an endpoint that recorded no site.
	Site string `json:"site,omitempty"`
	// MACs are the boot NIC MACs in lowercase colon form.
	MACs []string `json:"macs"`
	// LoaderDigest is sha256:<hex> of the loader the open named for the
	// window's boot secret URL. A process that holds it serves it. One that
	// does not serves its own loader, and status.served.loaderDigest
	// records which loader a boot was served.
	LoaderDigest string `json:"loaderDigest"`
	// BootRootSHA256 and BootAddress are the scope the window was opened
	// under: the lowercase hex SHA-256 of the boot root certificate and the
	// IPv4 boot address of the endpoint process that opened it. A process
	// answers the window's loader URL only when both are its own, so every
	// loader the window is served was built for them.
	BootRootSHA256 string `json:"bootRootSHA256"`
	BootAddress    string `json:"bootAddress"`
	// ImageDigest is sha256:<hex> of the SHA256SUMS of the boot image the
	// window serves: the installer's for an install window and the burn-in
	// image's for a burn-in window.
	ImageDigest string `json:"imageDigest"`
	OSImage     string `json:"osImage,omitempty"`
	// OpenedAt is the endpoint's clock when the window opened. FetchExpires
	// ends fetches from the window and ReportExpires its report.
	OpenedAt      metav1.Time `json:"openedAt"`
	FetchExpires  metav1.Time `json:"fetchExpires"`
	ReportExpires metav1.Time `json:"reportExpires"`
	// RequireDiskBoot holds the report back until the worker has confirmed
	// that the server booted the installed disk.
	RequireDiskBoot bool `json:"requireDiskBoot,omitempty"`
	// RequestDigest is sha256:<hex> of the open request. A repeated open is
	// answered only when it carries the same request.
	RequestDigest string `json:"requestDigest"`
	// BootSecretSHA256, CapabilitySHA256 and ReportTokenSHA256 are the
	// lowercase hex SHA-256 of the window's boot secret, capability and
	// report token.
	BootSecretSHA256  string `json:"bootSecretSHA256"`
	CapabilitySHA256  string `json:"capabilitySHA256"`
	ReportTokenSHA256 string `json:"reportTokenSHA256"`
}

// ReportPhase is where a window that requires a disk boot stands.
//
// A create stores no status, so the phase is written after the window
// exists. A window whose spec requires a disk boot and whose phase is empty
// must be read as awaiting the disk boot, never as free to report.
type ReportPhase string

const (
	ReportPhaseAwaitingDiskBoot ReportPhase = "AwaitingDiskBoot"
	ReportPhaseDiskBootObserved ReportPhase = "DiskBootObserved"
)

// MaxRejectedReports is where the rejected counter stops. The duplicate
// counter has no limit.
const MaxRejectedReports = 16

// BootWindowStatus is everything that changes after the open. Once written
// it is never removed, and the API server refuses a change that takes back
// what is settled: the source, a served file, a taken config, a report phase,
// an accepted report or verdict, a counter, or the close. BootEntries and
// UnplannedDisk are the exceptions: a write may drop them, though not change
// them.
type BootWindowStatus struct {
	// SecretWritten is set by the write that ends the open, once the window
	// was admitted and its Secret written, and stays set. A window without
	// it serves nothing: its open is still running, or stopped partway.
	SecretWritten bool `json:"secretWritten,omitempty"`
	// Source is the one address the window serves and takes reports from.
	// It is unset until the first fetch of the window's loader pins it.
	Source string `json:"source,omitempty"`
	Served Served `json:"served,omitzero"`
	// ConfigTaken is set when the window's config was handed out to the
	// source the window is pinned to. That source is served it again until
	// the installer or the burn-in image posts its first status.
	ConfigTaken bool `json:"configTaken,omitempty"`
	// Installer is nil until the installer posts its first status.
	Installer *InstallerStatus `json:"installer,omitempty"`
	// BurnIn is set for a burn-in window only.
	BurnIn *BurnInStatus `json:"burnIn,omitempty"`
	// Erase is set for an erase window only, once its installer posted.
	Erase *EraseStatus `json:"erase,omitempty"`
	// BootEntries is what a finished erase did with the firmware boot entries
	// that Fleet's installs left. It stands beside Erase, not in it, because a
	// final Erase never changes: an endpoint process that does not know this
	// field drops it when it writes the window, and that write must still be
	// able to close the window.
	BootEntries *BootEntries `json:"bootEntries,omitempty"`
	// UnplannedDisk is the device that stopped an erase that failed with
	// erase-disk-unplanned: a disk the erase's plan does not name. It stands
	// beside Erase for the reason BootEntries does.
	UnplannedDisk *UnplannedDisk `json:"unplannedDisk,omitempty"`
	// ReportPhase is set only on a window that requires a disk boot, and
	// never goes backwards. Empty on such a window reads as
	// AwaitingDiskBoot. DiskBootObserved records that the worker confirmed
	// the disk boot.
	ReportPhase ReportPhase `json:"reportPhase,omitempty"`
	// Report is the first install report the window accepted.
	Report *AcceptedReport `json:"report,omitempty"`
	// Duplicates counts different reports carrying the window's token, and
	// Rejected the reports from the pinned source that were refused, up to
	// MaxRejectedReports. Neither decreases.
	Duplicates int32 `json:"duplicates,omitempty"`
	Rejected   int32 `json:"rejected,omitempty"`
	// Closed is set once, with ClosedAt, and both stay as set.
	Closed   bool         `json:"closed,omitempty"`
	ClosedAt *metav1.Time `json:"closedAt,omitempty"`
}

// Served records which window files were delivered completely. A flag that
// is set stays set.
type Served struct {
	Loader bool `json:"loader,omitempty"`
	// LoaderDigest is sha256:<hex> of the loader last delivered completely
	// from the window's loader URL. It is set with Loader and stays set. It
	// differs from spec.loaderDigest when the process that answered did not
	// hold that loader and served its own.
	LoaderDigest string `json:"loaderDigest,omitempty"`
	Script       bool   `json:"script,omitempty"`
	Vmlinuz      bool   `json:"vmlinuz,omitempty"`
	Initrd       bool   `json:"initrd,omitempty"`
	Config       bool   `json:"config,omitempty"`
}

// InstallerState is the last state the booted image posted.
type InstallerState string

const (
	InstallerStarted InstallerState = "Started"
	InstallerWritten InstallerState = "Written"
	InstallerFailed  InstallerState = "Failed"
)

// InstallerStatus is the last status the installer posted. State is
// required, so an installer that has posted no status is left out of the
// window's status entirely, never written empty. Written and Failed are
// final: the API server refuses any change to a status that holds one.
type InstallerStatus struct {
	State InstallerState `json:"state"`
	Code  string         `json:"code,omitempty"`
	// Bootstrap is the digest of the bootstrap data a written installer
	// says it wrote.
	Bootstrap   string              `json:"bootstrap,omitempty"`
	Conflict    *DiskConflict       `json:"conflict,omitempty"`
	Wiped       []WipedDisk         `json:"wiped,omitempty"`
	Overwritten []OverwrittenMember `json:"overwritten,omitempty"`
	// LastStatusAt is when the latest accepted status arrived, a repeated
	// started among them: the install's heartbeat.
	LastStatusAt *metav1.Time `json:"lastStatusAt,omitempty"`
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

type WipedDisk struct {
	Serial    string   `json:"serial"`
	SizeBytes int64    `json:"sizeBytes"`
	Device    string   `json:"device"`
	Found     []string `json:"found,omitempty"`
	Removed   []string `json:"removed,omitempty"`
	BootEntry string   `json:"bootEntry,omitempty"`
	// FoundDropped and RemovedDropped count the kinds the status signature
	// limit left out of Found and Removed. Nil means nobody recorded it, so
	// the list may be trimmed.
	FoundDropped   *int32 `json:"foundDropped,omitempty"`
	RemovedDropped *int32 `json:"removedDropped,omitempty"`
}

type DiskConflict struct {
	Target string `json:"target"`
	Device string `json:"device"`
	Serial string `json:"serial,omitempty"`
	UUID   string `json:"uuid,omitempty"`
	Type   string `json:"type,omitempty"`
	// Reason says why Device blocked the install.
	Reason string `json:"reason,omitempty"`
}

// EraseState is the last state the installer posted in an erase window.
type EraseState string

const (
	EraseReady   EraseState = "Ready"
	EraseRunning EraseState = "Erasing"
	EraseDone    EraseState = "Erased"
	EraseFailed  EraseState = "Failed"
)

// EraseStatus is the erase part of a window's status. Erased and Failed are
// final. Its times are the endpoint's clock.
type EraseStatus struct {
	// Run names the one start of the installer the window takes posts from.
	Run   string       `json:"run"`
	State EraseState   `json:"state"`
	Code  string       `json:"code,omitempty"`
	Disks []ErasedDisk `json:"disks,omitempty"`
	// AuthorizedAt is when the site worker let the installer write. No disk
	// is written before it.
	AuthorizedAt *metav1.Time `json:"authorizedAt,omitempty"`
	// LastStatusAt is when the latest accepted post arrived: the heartbeat.
	LastStatusAt *metav1.Time `json:"lastStatusAt,omitempty"`
}

// ErasedDisk is how far the erase of one planned disk has come. Method is
// BlockErase for a disk the drive erases itself, and empty for an overwrite.
// Verify is Canary for a block erase checked by sampled markers, with the
// number of Samples, and empty for a check of every byte. VerifiedBytes is
// how much was read back: the whole disk for a full check, the sampled
// ranges for a Canary one.
type ErasedDisk struct {
	Serial        string `json:"serial"`
	SizeBytes     int64  `json:"sizeBytes"`
	Method        string `json:"method,omitempty"`
	Verify        string `json:"verify,omitempty"`
	Samples       int32  `json:"samples,omitempty"`
	WrittenBytes  int64  `json:"writtenBytes"`
	VerifiedBytes int64  `json:"verifiedBytes"`
}

// DiskTransport is how an unplanned disk is attached, as far as the installer
// can tell.
type DiskTransport string

const (
	DiskTransportNVMe DiskTransport = "NVMe"
	DiskTransportSATA DiskTransport = "SATA"
	DiskTransportUSB  DiskTransport = "USB"
)

// UnplannedDisk is a device the installer found that an erase's plan does not
// name. Device is its kernel name, a block device such as sda or an NVMe
// controller that shows no namespace. SizeBytes is absent when the installer
// read no size. Serial, Model and Vendor are what the kernel shows.
type UnplannedDisk struct {
	Device    string        `json:"device"`
	SizeBytes int64         `json:"sizeBytes,omitempty"`
	Serial    string        `json:"serial,omitempty"`
	Model     string        `json:"model,omitempty"`
	Vendor    string        `json:"vendor,omitempty"`
	Transport DiskTransport `json:"transport,omitempty"`
}

// BootEntriesOutcome is how the cleanup of Fleet's boot entries ended: Clean
// when the last read found none, Incomplete when it found one, and Unknown
// when the entries could not be read.
type BootEntriesOutcome string

const (
	BootEntriesClean      BootEntriesOutcome = "Clean"
	BootEntriesIncomplete BootEntriesOutcome = "Incomplete"
	BootEntriesUnknown    BootEntriesOutcome = "Unknown"
)

// BootEntries is the cleanup of the firmware boot entries that Fleet's
// installs left. Deleted and Left hold at most 16 entries each, and
// DeletedMore and LeftMore count the rest. BootNext is Cleared or Left when a
// one-time boot setting named a deleted entry, and empty otherwise.
type BootEntries struct {
	Outcome     BootEntriesOutcome `json:"outcome"`
	Deleted     []BootEntry        `json:"deleted,omitempty"`
	DeletedMore int32              `json:"deletedMore,omitempty"`
	Left        []BootEntry        `json:"left,omitempty"`
	LeftMore    int32              `json:"leftMore,omitempty"`
	BootNext    string             `json:"bootNext,omitempty"`
}

// BootEntry is one firmware boot entry.
type BootEntry struct {
	Number string `json:"number"`
	Label  string `json:"label"`
}

// BurnInState is the last state the burn-in image posted.
type BurnInState string

const (
	BurnInStarted BurnInState = "Started"
	BurnInRunning BurnInState = "Running"
	BurnInFailed  BurnInState = "Failed"
)

// BurnInResult is a burn-in verdict.
type BurnInResult string

const (
	BurnInResultPassed BurnInResult = "Passed"
	BurnInResultFailed BurnInResult = "Failed"
)

// BurnInStatus is the burn-in part of a window's status. Every time in it
// is the endpoint's clock when the request arrived. The state never goes
// backwards: Started, then Running, then Failed, and Failed is final with
// its code.
type BurnInStatus struct {
	State BurnInState `json:"state,omitempty"`
	Code  string      `json:"code,omitempty"`
	// RunStartedAt is when the first running status arrived, and
	// LastStatusAt when the latest accepted status did: the heartbeat.
	RunStartedAt *metav1.Time `json:"runStartedAt,omitempty"`
	LastStatusAt *metav1.Time `json:"lastStatusAt,omitempty"`
	// Report is the accepted verdict, ReportReceivedAt when it arrived and
	// From the source address the endpoint saw. None changes once set.
	Report           *BurnInVerdict `json:"report,omitempty"`
	ReportReceivedAt *metav1.Time   `json:"reportReceivedAt,omitempty"`
	From             string         `json:"from,omitempty"`
}

// BurnInVerdict is the burn-in report the endpoint accepted, without its
// token.
type BurnInVerdict struct {
	Result      BurnInResult `json:"result"`
	Code        string       `json:"code,omitempty"`
	SystemUUID  string       `json:"systemUUID"`
	CPUs        int32        `json:"cpus"`
	TestedBytes int64        `json:"testedBytes"`
	Passes      int64        `json:"passes"`
}

// AcceptedReport is the first install report the endpoint accepted, without
// its token.
type AcceptedReport struct {
	SystemUUID     string      `json:"systemUUID"`
	RootDiskSerial string      `json:"rootDiskSerial"`
	ImageDigest    string      `json:"imageDigest"`
	BootMode       string      `json:"bootMode"`
	BootID         string      `json:"bootID"`
	ReceivedAt     metav1.Time `json:"receivedAt"`
	// From is the source address the endpoint saw.
	From string `json:"from"`
}

func addKnown(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &BootWindow{}, &BootWindowList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

var AddToScheme = addKnown

func (in *BootWindow) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *BootWindowList) DeepCopyObject() runtime.Object { return deepCopy(in) }

// DeepCopy returns a copy of the window.
func (in *BootWindow) DeepCopy() *BootWindow { return deepCopy(in) }

func deepCopy[T any](in *T) *T {
	out := new(T)
	b, _ := json.Marshal(in)
	_ = json.Unmarshal(b, out)
	return out
}
