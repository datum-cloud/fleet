package httpsboot

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/netip"
	"slices"
	"time"
)

// Errors a WindowStore answers with. A caller tells them apart with
// errors.Is; any other error means the store could not answer, and says
// nothing about the window.
var (
	// ErrStoreNotFound means the store keeps no window under the key.
	ErrStoreNotFound = errors.New("httpsboot: no such window")
	// ErrStoreExists means Create lost to a window already kept under the
	// key. The caller reads that window and decides again.
	ErrStoreExists = errors.New("httpsboot: the window key is taken")
	// ErrStoreHeld means Create lost to a live window that holds the Device
	// or one of the MACs against it.
	ErrStoreHeld = errors.New("httpsboot: another window holds the Device or one of the MACs")
	// ErrStoreFull means Create found as many live windows as it may.
	ErrStoreFull = errors.New("httpsboot: no room for another window")
	// ErrStoreConflict means Update lost a race: the window changed after
	// the snapshot it was given was read. The caller reads the window again
	// and decides again.
	ErrStoreConflict = errors.New("httpsboot: the window changed since it was read")
	// ErrStoreNotSynced means the store has not loaded its state yet, so it
	// can say nothing about any window. A caller must not read it as a
	// window that is gone.
	ErrStoreNotSynced = errors.New("httpsboot: the window store has not loaded its state")
	// ErrStoreUnsettled means the window is kept but the store cannot hand
	// out or change what it asked for yet: its open has not finished, or its
	// plaintext is not where a finished open leaves it. It is not a window
	// that is gone, and not one whose plaintext was dropped. The caller
	// answers that it cannot answer, and the request is tried again.
	ErrStoreUnsettled = errors.New("httpsboot: the window's open has not finished")
	// ErrStoreBusy means a change kept losing to other writers and was given
	// up. Nothing was written.
	ErrStoreBusy = errors.New("httpsboot: the window kept changing")
)

// Window is one window's record as a store keeps it: an immutable snapshot.
// It holds no secret plaintext, only the SHA-256 of each secret, so it can
// be kept where the plaintext must not be. A store returns a copy nothing
// else holds, and a holder may change its copy freely: the change reaches
// the store only through Update.
type Window struct {
	// Revision names the stored state this snapshot was read from. The store
	// sets it and Update compares it; nothing else reads it.
	Revision string

	// These are set by the open and never change.
	Key       string
	Device    string
	Operation string
	Fence     int64
	// Site is the site whose token opened the window, and empty for one
	// opened with the shared token or by a build that recorded no site.
	Site string
	// Kind is WindowKindInstall, WindowKindBurnIn, WindowKindWipe or
	// WindowKindErase.
	Kind string
	MACs []string
	// LoaderDigest is sha256:<hex> of the loader the window was opened for:
	// the one its boot secret URL serves.
	LoaderDigest string
	// ImageDigest is sha256:<hex> of the boot image the window was opened
	// for: the installer's for an install window and the burn-in image's for
	// a burn-in window.
	ImageDigest string
	OSImage     string
	// RootSHA256 and BootAddress are the scope the window was opened under:
	// the fingerprint of the boot root and the boot address of the process
	// that opened it, which every loader that process holds was built for.
	// A process serves the window's loader URL only when they are its own.
	RootSHA256    string
	BootAddress   netip.Addr
	FetchExpires  time.Time
	ReportExpires time.Time
	// Request is the SHA-256 of the canonical open request, which a repeat
	// of the open must match.
	Request [sha256.Size]byte
	Opened  time.Time
	// BootSHA256, CapabilitySHA256 and TokenSHA256 are the lowercase hex
	// SHA-256 of the boot secret, the capability and the report token. They
	// outlive the plaintext. BootSHA256 is unique to one open, so it also
	// tells a window from a later one opened under the same key.
	BootSHA256       string
	CapabilitySHA256 string
	TokenSHA256      string

	// Source is the one address the window serves and takes reports from. It
	// is unset until the first GET of the window's loader URL pins it.
	Source      netip.Addr
	ConfigTaken bool
	Closed      bool
	ClosedAt    time.Time
	ReportPhase string
	Served      Served
	Installer   InstallerStatus
	// InstallerLastStatusAt is when the endpoint last took an installer
	// status, a repeated started among them: the install's heartbeat.
	InstallerLastStatusAt *time.Time
	Report                *ReceivedReport
	Duplicates            int
	Rejected              int
	// BurnIn is set for a burn-in window only.
	BurnIn *BurnInStatus
	// Erase is set for an erase window only.
	Erase *EraseStatus
	// BootEntries is set for an erase window whose installer reported it with
	// the finished erase.
	BootEntries *BootEntries
	// UnplannedDisk is set for an erase window whose installer named the
	// device that stopped the erase with EraseCodeUnplanned.
	UnplannedDisk *UnplannedDisk
}

// WindowSecrets is the plaintext a window needs while it serves: the boot
// secret, the capability and the rendered config, which carries the report
// token. A store keeps it apart from the Window. A part that was dropped is
// empty.
type WindowSecrets struct {
	Boot       string
	Capability string
	Config     []byte
}

// SecretParts names parts of a WindowSecrets.
type SecretParts uint8

const (
	SecretBoot SecretParts = 1 << iota
	SecretCapability
	SecretConfig

	SecretAll = SecretBoot | SecretCapability | SecretConfig
)

// WindowSelector picks windows. Every set field must match; the zero
// selector matches every window.
type WindowSelector struct {
	BootSHA256       string
	CapabilitySHA256 string
	Device           string
	// MAC matches a window that lists it.
	MAC string
}

// Admission is what Create checks, in one step with the write.
type Admission struct {
	// Now decides which windows are live.
	Now time.Time
	// MaxLive bounds the live windows; zero is no bound.
	MaxLive int
}

// WindowStore keeps the windows. It holds no rule of its own beyond the two
// that need the write to be atomic: one window per key, and one live window
// per MAC and per Device, as Blocks says. Everything else about a window, such as when it is
// open, what is final and who may reach it, is decided by the caller from a
// snapshot and written back with Update, which refuses a stale snapshot. A
// store is safe for concurrent use, by several processes if it is shared.
//
// A store may keep times to the whole second. A snapshot's expiries are then
// rounded up, so they can be up to a second later than the ones the store
// was given and are never earlier, and its other times can be up to a second
// earlier. A store that has not loaded its state answers every call with
// ErrStoreNotSynced.
//
// A store shared by several processes may hold a window whose open another
// process has not finished. Get and List return it, so it holds its key, and
// Secrets and Update answer ErrStoreUnsettled for it.
//
// A store shared by several processes may also answer Get and List from a
// copy of its own, which can be behind what another process wrote. A window
// it returns may then be in an older state: not yet pinned, its config not
// yet taken, its report phase not yet moved on. That is enough to serve a
// request from, because every change is written with Update, which refuses
// a stale snapshot. It is not enough to refuse one from. Before a caller
// answers that a window is missing, or that its state does not allow what
// was asked, it decides again from Fresh or FreshList.
type WindowStore interface {
	// Get returns the window kept under key, or ErrStoreNotFound.
	Get(ctx context.Context, key string) (Window, error)
	// List returns the windows the selector matches, in no order.
	List(ctx context.Context, selector WindowSelector) ([]Window, error)
	// Fresh is Get answered from the state the store is kept in, as read
	// after since: no earlier write of any process is missing from it. The
	// caller passes when its request arrived. A store that cannot make such
	// a read, or has made as many as it may, answers an error that is not
	// ErrStoreNotFound.
	Fresh(ctx context.Context, key string, since time.Time) (Window, error)
	// FreshList is List under Fresh's rules.
	FreshList(ctx context.Context, selector WindowSelector, since time.Time) ([]Window, error)
	// Secrets returns the plaintext still kept for a window, or
	// ErrStoreNotFound. A part that is empty was dropped: a store that
	// cannot tell a dropped part from one it does not hold yet answers
	// ErrStoreUnsettled instead.
	Secrets(ctx context.Context, key string) (WindowSecrets, error)

	// Create keeps a new window and its secrets and returns the stored
	// snapshot. It refuses with ErrStoreExists when a window, live or not,
	// is kept under the key; otherwise with ErrStoreHeld when a window live
	// at admission.Now Blocks the new one; otherwise with
	// ErrStoreFull when admission.MaxLive windows are live.
	Create(ctx context.Context, window Window, secrets WindowSecrets, admission Admission) (Window, error)
	// Update replaces the window kept under window.Key with window and
	// returns the stored snapshot, but only if the kept window still has
	// window.Revision. Otherwise it changes nothing and answers
	// ErrStoreConflict, or ErrStoreNotFound if the window is gone.
	Update(ctx context.Context, window Window) (Window, error)
	// DropSecrets forgets the named parts of the plaintext of the window kept
	// under key whose boot secret has the hash bootSHA256. It touches no
	// other window: one opened later under the same key has another boot
	// secret. Dropping a part twice, or from a window that is gone, is not
	// an error and writes nothing: callers repeat it freely.
	DropSecrets(ctx context.Context, key, bootSHA256 string, parts SecretParts) error
	// Delete forgets the window kept under key whose boot secret has the
	// hash bootSHA256, and its secrets. A window that is gone, or another
	// window under the key, is not an error and is left alone.
	Delete(ctx context.Context, key, bootSHA256 string) error
}

// FetchOpen reports whether the window still serves its files.
func (w Window) FetchOpen(now time.Time) bool { return !w.Closed && now.Before(w.FetchExpires) }

// ReportOpen reports whether the window still takes statuses and reports.
func (w Window) ReportOpen(now time.Time) bool { return !w.Closed && now.Before(w.ReportExpires) }

// Live windows hold their Device, their MACs and a slot.
func (w Window) Live(now time.Time) bool { return w.ReportOpen(now) }

// liveAt reports whether the window was live at a time that has passed. A store
// may keep ClosedAt up to a second early, so that second counts as live.
func (w Window) liveAt(at time.Time) bool {
	return !w.Opened.After(at) && at.Before(w.ReportExpires) && (!w.Closed || !w.ClosedAt.Add(time.Second).Before(at))
}

// HoldsSlot reports whether a live window counts against MaxLive. An erase
// runs for hours or days, serves no file once its installer has posted, and
// then leaves its slot to the installs.
func (w Window) HoldsSlot(now time.Time) bool {
	return w.Live(now) && (w.Erase == nil || w.Erase.State == "")
}

// PinnedTo reports whether the window is pinned to from. An unpinned window
// is pinned to nobody.
func (w Window) PinnedTo(from netip.Addr) bool { return w.Source.IsValid() && w.Source == from }

// Reported reports whether the window accepted its report or verdict.
func (w Window) Reported() bool {
	return w.Report != nil || (w.BurnIn != nil && w.BurnIn.Report != nil)
}

// Holds reports whether the window holds the Device or one of the MACs.
func (w Window) Holds(device string, macs []string) bool {
	return w.Device == device || slices.ContainsFunc(macs, func(mac string) bool { return slices.Contains(w.MACs, mac) })
}

// Blocks reports whether w, while it is live, keeps opening from being
// opened. A MAC names one server whichever site opened its window, so it is
// held against every site. A Device's name is its site's own, so it is held
// against the same site, and against and by a window that records no site,
// which may be any site's.
func (w Window) Blocks(opening Window) bool {
	if w.Holds("", opening.MACs) {
		return true
	}
	return w.Device == opening.Device && (w.Site == opening.Site || w.Site == "" || opening.Site == "")
}

// Matches reports whether the selector picks the window.
func (s WindowSelector) Matches(w Window) bool {
	return (s.BootSHA256 == "" || s.BootSHA256 == w.BootSHA256) &&
		(s.CapabilitySHA256 == "" || s.CapabilitySHA256 == w.CapabilitySHA256) &&
		(s.Device == "" || s.Device == w.Device) &&
		(s.MAC == "" || slices.Contains(w.MACs, s.MAC))
}

// Clone returns a copy that shares nothing with w.
func (w Window) Clone() Window {
	w.MACs = slices.Clone(w.MACs)
	w.InstallerLastStatusAt = cloneTime(w.InstallerLastStatusAt)
	if w.Report != nil {
		report := *w.Report
		w.Report = &report
	}
	if w.BurnIn != nil {
		burnIn := *w.BurnIn
		burnIn.RunStartedAt, burnIn.LastStatusAt, burnIn.ReportReceivedAt = cloneTime(burnIn.RunStartedAt), cloneTime(burnIn.LastStatusAt), cloneTime(burnIn.ReportReceivedAt)
		if burnIn.Report != nil {
			verdict := *burnIn.Report
			burnIn.Report = &verdict
		}
		w.BurnIn = &burnIn
	}
	if w.Erase != nil {
		erase := w.Erase.Clone()
		w.Erase = &erase
	}
	w.BootEntries = w.BootEntries.Clone()
	w.UnplannedDisk = w.UnplannedDisk.Clone()
	return w
}

func cloneTime(at *time.Time) *time.Time {
	if at == nil {
		return nil
	}
	copied := *at
	return &copied
}

// Clone returns a copy that shares nothing with s.
func (s WindowSecrets) Clone() WindowSecrets {
	s.Config = slices.Clone(s.Config)
	return s
}

// Without returns s with the named parts emptied.
func (s WindowSecrets) Without(parts SecretParts) WindowSecrets {
	if parts&SecretBoot != 0 {
		s.Boot = ""
	}
	if parts&SecretCapability != 0 {
		s.Capability = ""
	}
	if parts&SecretConfig != 0 {
		s.Config = nil
	}
	return s
}

// ReadCaller says whom a store read is made for. A store shared by several
// processes bounds the reads of the state it is kept in, and keeps a budget
// for each kind of caller, so that one kind cannot use up another's.
type ReadCaller struct {
	// Worker is set for a request that presented an evidence bearer token,
	// and Site is the site the token names, empty for the shared token.
	Worker bool
	Site   string
	// Verified is set once a boot-port request presented a window's boot
	// secret or its capability, which only that window's server holds.
	Verified bool
	// Source is the address a boot-port request came from. A lookup by
	// something that is no secret, a MAC or a window key, counts as the
	// window's own only from the address the window is pinned to.
	Source netip.Addr
}

type readCallerKey struct{}

// WithReadCaller returns ctx naming whom the store reads made with it are
// for.
func WithReadCaller(ctx context.Context, caller ReadCaller) context.Context {
	return context.WithValue(ctx, readCallerKey{}, caller)
}

// ReadCallerOf returns whom ctx's store reads are made for. The zero value,
// which a context that names nobody has, is a caller that proved nothing.
func ReadCallerOf(ctx context.Context) ReadCaller {
	caller, _ := ctx.Value(readCallerKey{}).(ReadCaller)
	return caller
}

// verifiedReads returns ctx for a boot-port request that has presented a
// window's boot secret or capability.
func verifiedReads(ctx context.Context) context.Context {
	caller := ReadCallerOf(ctx)
	caller.Verified = true
	return WithReadCaller(ctx, caller)
}
