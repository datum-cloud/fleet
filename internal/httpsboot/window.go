package httpsboot

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Installer file names under the endpoint's installer directory.
const (
	InstallerKernelFile = WindowKernel
	InstallerInitrdFile = WindowInitrd
	InstallerSumsFile   = "SHA256SUMS"
)

// Burn-in image file names under the endpoint's burn-in directory.
const (
	BurnInKernelFile = WindowKernel
	BurnInInitrdFile = WindowBurnInInitrd
	BurnInSumsFile   = InstallerSumsFile
)

// Delivery routes of the install windows on the boot port.
const (
	RouteWindowLoaderHead = "window-loader-head"
	RouteWindowLoader     = "window-loader"
	RouteNext             = "next"
	RouteInstallKernel    = "install-kernel"
	RouteInstallInitrd    = "install-initrd"
	RouteInstallConfig    = "install-config"
	RouteInstallImage     = "install-image"
	RouteInstallStatus    = "install-status"
	RouteReport           = "report"
	RouteBurnInKernel     = "burnin-kernel"
	RouteBurnInInitrd     = "burnin-initrd"
	RouteBurnInConfig     = "burnin-config"
	RouteBurnInStatus     = "burnin-status"
	RouteBurnInReport     = "burnin-report"
)

const (
	// MaxWindowsLimit bounds -max-windows.
	MaxWindowsLimit = 64
	// MaxInstallerKernelBytes and MaxInstallerInitrdBytes bound the
	// installer files the endpoint serves from disk.
	MaxInstallerKernelBytes int64 = 64 << 20
	MaxInstallerInitrdBytes int64 = 512 << 20
	// WindowClockSkew is how far a worker's clock may run ahead of the
	// endpoint's when it sets a window's expiries.
	WindowClockSkew = 2 * time.Minute
	// MaxReportWindow bounds a window's report expiry: the 60 minute
	// deadline of a staff installation.
	MaxReportWindow = 60 * time.Minute
	// retainedWindows bounds the windows kept for each site after they close
	// or expire, so the worker can still read their status.
	retainedWindows = 64
	// installerWriteTimeout replaces the boot listener's deadlines for the
	// kernel and initrd, so they cover the next script's initrd --timeout.
	installerWriteTimeout = 16 * time.Minute
)

// ErrInstallsOff means the endpoint answered 501: it serves no install
// windows, so a missing window says nothing about the operation.
var ErrInstallsOff = errors.New("httpsboot: the endpoint serves no install windows")

var sumsLine = regexp.MustCompile(`^([0-9a-f]{64}) [ *]([A-Za-z0-9._-]+)$`)

// InstallerFile is one verified installer file, served from the handle
// that was hashed, so a file swapped in by name is never served.
type InstallerFile struct {
	file    *os.File
	size    int64
	modTime time.Time
}

// Size is the verified file's length.
func (f *InstallerFile) Size() int64 { return f.size }

// reader returns the verified bytes, or an error if the file changed in
// place since it was hashed.
func (f *InstallerFile) reader() (*io.SectionReader, error) {
	info, err := f.file.Stat()
	if err != nil || info.Size() != f.size || !info.ModTime().Equal(f.modTime) {
		return nil, errors.New("httpsboot: an installer file changed after it was verified")
	}
	return io.NewSectionReader(f.file, 0, f.size), nil
}

// Installer is one boot image the endpoint serves, the installer or the
// burn-in image: its kernel and initrd, and the digest of the SHA256SUMS
// that lists them.
type Installer struct {
	Kernel *InstallerFile
	Initrd *InstallerFile
	Digest string
}

// Close releases the installer files.
func (i *Installer) Close() {
	i.Kernel.file.Close()
	i.Initrd.file.Close()
}

// LoadInstaller reads dir/SHA256SUMS, refuses it unless it lists exactly the
// kernel and the initrd, and refuses either file unless it has its listed
// sha256 and is within its size bound. The image's digest is the sha256 of
// that SHA256SUMS. wantDigest is an optional assertion: when it is set, an
// image with another digest is refused. The files stay open and are served
// from those handles.
func LoadInstaller(dir, wantDigest string) (*Installer, error) {
	return loadImage("installer", dir, wantDigest, InstallerKernelFile, InstallerInitrdFile)
}

// LoadBurnIn loads the burn-in image under LoadInstaller's rules.
func LoadBurnIn(dir, wantDigest string) (*Installer, error) {
	return loadImage("burn-in image", dir, wantDigest, BurnInKernelFile, BurnInInitrdFile)
}

func loadImage(what, dir, wantDigest, kernelFile, initrdFile string) (*Installer, error) {
	if wantDigest != "" && !validDigest(wantDigest) {
		return nil, errors.New("httpsboot: the " + what + " digest is not sha256:<hex>")
	}
	sums, err := os.ReadFile(filepath.Join(dir, InstallerSumsFile))
	if err != nil {
		return nil, errors.New("httpsboot: the " + what + " " + InstallerSumsFile + " is unreadable")
	}
	digest := Digest(sums)
	if wantDigest != "" && digest != wantDigest {
		return nil, errors.New("httpsboot: the " + what + " " + InstallerSumsFile + " does not have the pinned digest")
	}
	listed := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		match := sumsLine.FindStringSubmatch(scanner.Text())
		if match == nil {
			return nil, errors.New("httpsboot: the " + what + " " + InstallerSumsFile + " has a malformed line")
		}
		if _, dup := listed[match[2]]; dup {
			return nil, errors.New("httpsboot: the " + what + " " + InstallerSumsFile + " lists a file twice")
		}
		listed[match[2]] = match[1]
	}
	if len(listed) != 2 || listed[kernelFile] == "" || listed[initrdFile] == "" {
		return nil, fmt.Errorf("httpsboot: the %s %s must list exactly %s and %s", what, InstallerSumsFile, kernelFile, initrdFile)
	}
	kernel, err := openVerified(what, dir, kernelFile, listed[kernelFile], MaxInstallerKernelBytes)
	if err != nil {
		return nil, err
	}
	initrd, err := openVerified(what, dir, initrdFile, listed[initrdFile], MaxInstallerInitrdBytes)
	if err != nil {
		kernel.file.Close()
		return nil, err
	}
	return &Installer{Kernel: kernel, Initrd: initrd, Digest: digest}, nil
}

func openVerified(what, dir, name, wantHex string, limit int64) (*InstallerFile, error) {
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, errors.New("httpsboot: the " + what + " " + name + " is unreadable")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > limit {
		file.Close()
		return nil, fmt.Errorf("httpsboot: the %s %s is not a regular file of 1 to %d bytes", what, name, limit)
	}
	hash := sha256.New()
	if n, err := io.Copy(hash, io.NewSectionReader(file, 0, info.Size())); err != nil || n != info.Size() {
		file.Close()
		return nil, errors.New("httpsboot: the " + what + " " + name + " is unreadable")
	}
	verified := &InstallerFile{file: file, size: info.Size(), modTime: info.ModTime()}
	if hex.EncodeToString(hash.Sum(nil)) != wantHex {
		file.Close()
		return nil, errors.New("httpsboot: the " + what + " " + name + " does not match " + InstallerSumsFile)
	}
	if _, err := verified.reader(); err != nil {
		file.Close()
		return nil, err
	}
	return verified, nil
}

// InstallOptions turn on install windows.
type InstallOptions struct {
	// BootAddress is the address firmware is armed with; the next script,
	// the status URL and the report URL all name it.
	BootAddress netip.Addr
	// RootPEM is the root built into the loader. A window's config must
	// carry the same root.
	RootPEM   []byte
	Installer *Installer
	// BurnIn is the burn-in image. Without it the endpoint refuses every
	// burn-in window.
	BurnIn *Installer
	// EarlierInstallers and EarlierBurnIns are the images of the earlier
	// generations the endpoint's image carries. A window is served the
	// image whose digest its open named, whichever generation holds it.
	EarlierInstallers []*Installer
	EarlierBurnIns    []*Installer
	// MaxWindows bounds the open windows of both kinds together.
	MaxWindows int
	// Store keeps the windows. It is required: the endpoint keeps them in
	// the API of its cluster, shared by every endpoint process.
	Store  WindowStore
	Images ImageStore
	// Event receives window lifecycle events, never while a lock is held.
	// They never carry a capability, a token or a config.
	Event func(map[string]string)
}

// WithInstalls serves install windows next to the diagnostic.
func WithInstalls(options InstallOptions) Option {
	return func(s *Server) error {
		if !options.BootAddress.Is4() || options.BootAddress.IsUnspecified() || options.BootAddress.IsLoopback() {
			return errors.New("httpsboot: installs need an IPv4 boot address")
		}
		if options.Installer == nil || options.Installer.Kernel == nil || options.Installer.Initrd == nil || !validDigest(options.Installer.Digest) {
			return errors.New("httpsboot: installs need a loaded installer")
		}
		if burnIn := options.BurnIn; burnIn != nil && (burnIn.Kernel == nil || burnIn.Initrd == nil || !validDigest(burnIn.Digest)) {
			return errors.New("httpsboot: burn-in needs a loaded burn-in image")
		}
		for _, earlier := range slices.Concat(options.EarlierInstallers, options.EarlierBurnIns) {
			if earlier == nil || earlier.Kernel == nil || earlier.Initrd == nil || !validDigest(earlier.Digest) {
				return errors.New("httpsboot: an earlier generation's image is not loaded")
			}
		}
		if options.BurnIn == nil && len(options.EarlierBurnIns) != 0 {
			return errors.New("httpsboot: earlier burn-in images need a current one")
		}
		fingerprint, err := RootFingerprint(options.RootPEM)
		if err != nil {
			return err
		}
		if options.MaxWindows < 1 || options.MaxWindows > MaxWindowsLimit {
			return fmt.Errorf("httpsboot: max windows is 1 to %d", MaxWindowsLimit)
		}
		if options.Store == nil {
			return errors.New("httpsboot: installs need a window store")
		}
		if options.Event == nil {
			options.Event = func(map[string]string) {}
		}
		s.installs = &installs{options: options, root: fingerprint, server: s, store: options.Store}
		return nil
	}
}

// installs holds the rules of the window routes: when a window is open, what
// is final, and who may reach it. It keeps no window itself. Every handler
// reads snapshots from the store, decides from them, and writes a change back
// with change, so the rules are the same over any store.
//
// A snapshot may be behind what another process wrote. A handler serves a
// request from it, and never refuses one from it: before it answers that no
// window matches, or that the window's state does not allow the request, it
// decides again from a read the store made after the request arrived. A
// booting server is therefore never told 404 or 410 because this process had
// not yet heard that another one opened or pinned its window. When that read
// cannot be made the answer is 503.
type installs struct {
	options InstallOptions
	root    string
	server  *Server
	store   WindowStore

	streamsMu sync.Mutex
	streams   map[string]bool
}

func initrdFile(kind string) string {
	if kind == WindowKindBurnIn {
		return WindowBurnInInitrd
	}
	return WindowInitrd
}

// image is the boot image of the kind with the digest, from whichever
// generation holds it, or nil if the endpoint holds none. The kernel and the
// initrd of one image are listed by the one SHA256SUMS the digest is of, so
// a window is never served files of two generations.
func (i *installs) image(kind, digest string) *Installer {
	current, earlier := i.options.Installer, i.options.EarlierInstallers
	if kind == WindowKindBurnIn {
		current, earlier = i.options.BurnIn, i.options.EarlierBurnIns
	}
	if current != nil && current.Digest == digest {
		return current
	}
	for _, image := range earlier {
		if image.Digest == digest {
			return image
		}
	}
	return nil
}

// ImageDigests are the digests of the images of the kind the endpoint
// holds, the current one first.
func (o InstallOptions) ImageDigests(kind string) []string {
	current, earlier := o.Installer, o.EarlierInstallers
	if kind == WindowKindBurnIn {
		current, earlier = o.BurnIn, o.EarlierBurnIns
	}
	var digests []string
	if current != nil {
		digests = append(digests, current.Digest)
	}
	for _, image := range earlier {
		if !slices.Contains(digests, image.Digest) {
			digests = append(digests, image.Digest)
		}
	}
	return digests
}

func stamp(at time.Time) *time.Time {
	at = at.UTC()
	return &at
}

// pendingEvents collects events while a handler decides and emits them after.
type pendingEvents []map[string]string

func (e *pendingEvents) add(event map[string]string) { *e = append(*e, event) }

func (i *installs) emit(e *pendingEvents) {
	for _, event := range *e {
		i.options.Event(event)
	}
}

// changeAttempts bounds how often one change, or one open, decides again
// after losing to another writer.
const changeAttempts = 8

// reachable hides a window of another site from an evidence request, as one
// that does not exist. A boot request is not limited to a site: it proves
// itself to the window.
func reachable(ctx context.Context, found Window, err error) (Window, error) {
	if caller := ReadCallerOf(ctx); err == nil && caller.Worker && caller.Site != found.Site {
		return Window{}, ErrStoreNotFound
	}
	return found, err
}

// get and fresh are the store's Get and Fresh of a window the caller may
// reach. Every route that acts on a window by its key reads it with them.
func (i *installs) get(ctx context.Context, key string) (Window, error) {
	found, err := i.store.Get(ctx, key)
	return reachable(ctx, found, err)
}

func (i *installs) fresh(ctx context.Context, key string, since time.Time) (Window, error) {
	found, err := i.store.Fresh(ctx, key, since)
	return reachable(ctx, found, err)
}

// change applies decide to the newest snapshot of a window and writes the
// result back with a compare-and-swap. decide returns false to write
// nothing, and must then leave the snapshot as it was. When the write loses
// to another writer, change reads the window again and decides again, so
// decide may run several times and must reset whatever it reports. change
// returns the snapshot decide last saw, as stored if it was written, or
// ErrStoreNotFound if the window is gone. It gives up with the context's
// error once ctx ends, and with ErrStoreBusy after changeAttempts lost
// writes: the caller answers 503 for both, having written nothing.
func (i *installs) change(ctx context.Context, key string, decide func(*Window) bool) (Window, error) {
	found, _, err := i.changeFrom(ctx, key, i.get, decide)
	return found, err
}

// changeFrom is change with the read it decides from, and reports whether it
// wrote.
func (i *installs) changeFrom(ctx context.Context, key string, read func(context.Context, string) (Window, error), decide func(*Window) bool) (Window, bool, error) {
	for range changeAttempts {
		if err := ctx.Err(); err != nil {
			return Window{}, false, err
		}
		found, err := read(ctx, key)
		if err != nil {
			return Window{}, false, err
		}
		if !decide(&found) {
			return found, false, nil
		}
		stored, err := i.store.Update(ctx, found)
		if errors.Is(err, ErrStoreConflict) {
			continue
		}
		return stored, err == nil, err
	}
	return Window{}, false, ErrStoreBusy
}

// settle is change for a decision that may refuse the request. refused
// reports whether what decide last reached is a refusal. A refusal that was
// reached without a write, and a window that was not found, may come from a
// snapshot that is behind another process's write, so settle then decides
// again from a read the store made after arrived, when the request came in.
// A decision that was written needs no second look: the store accepted the
// write, so the snapshot it was made from was the newest. A write that kept
// losing was decided from snapshots that stayed behind, so it is decided
// from such a read too, before it is given up.
func (i *installs) settle(ctx context.Context, arrived time.Time, key string, decide func(*Window) bool, refused func() bool) (Window, error) {
	found, wrote, err := i.changeFrom(ctx, key, i.get, decide)
	if wrote || (err != nil && !errors.Is(err, ErrStoreNotFound) && !errors.Is(err, ErrStoreBusy)) || (err == nil && !refused()) {
		return found, err
	}
	found, _, err = i.changeFrom(ctx, key, func(ctx context.Context, key string) (Window, error) { return i.fresh(ctx, key, arrived) }, decide)
	return found, err
}

// windowList is List or FreshList of the store.
type windowList func(context.Context, WindowSelector) ([]Window, error)

// confirmed runs look against what the store holds and, when it finds no
// window to answer from, against a read the store made after arrived: the
// lookup that refuses a request is never the one that may be behind.
func confirmed[T any](i *installs, arrived time.Time, look func(windowList) (T, bool, error)) (T, bool, error) {
	found, ok, err := look(i.store.List)
	if err != nil || ok {
		return found, ok, err
	}
	return look(func(ctx context.Context, selector WindowSelector) ([]Window, error) {
		return i.store.FreshList(ctx, selector, arrived)
	})
}

// servesImage reports whether this process holds the boot image the window
// was opened for. A window kept in a shared store outlives the process that
// opened it, and a process serves it only the image whose digest the open
// recorded: the current one, or one of an earlier generation its image
// carries. Nothing is served in place of an image the process does not hold.
func (i *installs) servesImage(w Window) bool {
	return i.image(w.Kind, w.ImageDigest) != nil
}

// refuseOtherImage answers 503 and returns true when this process does not
// hold the window's boot image, so the request is tried again and reaches a
// process that does. It answers nothing and returns false otherwise.
//
// It guards what a window's image is made of: the script, the kernel, the
// initrd and the config rendered for them. An endpoint image carries the
// boot files of the generations before its own, so across a rolling update
// every process holds the image of a window the version before it opened,
// and this answer is for a process that is older than the window, or for a
// window more generations old than an image carries. The answer closes the
// connection, so the next try can reach another process, and the loader,
// the script and the booted image each try again for longer than a rolling
// update keeps an older process serving (ScriptRetryPauses). Once no process
// holds the image, a server that has not fetched all four cannot boot: its
// fetches answer 503 until the script gives up, and the worker fails the
// install when the fetch window ends. The loader is not guarded this way,
// because firmware does not try a refused loader again: windowLoader
// answers it. The statuses and the reports are not guarded either: an
// installer that already runs from memory must still be able to report, so
// an install past its fetch finishes on whatever processes are left.
func (i *installs) refuseOtherImage(w http.ResponseWriter, from netip.Addr, found Window) (Delivery, bool) {
	if i.servesImage(found) {
		return Delivery{}, false
	}
	w.Header().Set("Connection", "close")
	http.Error(w, "this endpoint process does not hold the window's boot image", http.StatusServiceUnavailable)
	kind := GenerationInstaller
	if found.Kind == WindowKindBurnIn {
		kind = GenerationBurnInImage
	}
	i.options.Event(map[string]string{"event": EventGenerationNotHeld, "window": found.Key, "device": found.Device, "source": from.String(),
		"kind": kind, "named": found.ImageDigest, "outcome": GenerationRefused})
	return Delivery{Route: RouteOther, Source: from.String()}, true
}

// EventGenerationNotHeld is the event of a request for a window that names
// a boot file this process does not hold: a loader, an installer or a
// burn-in image of a generation its image does not carry. The event's kind
// is which, named is the digest the window names, and outcome is what the
// process did: it served its own loader in place of the named one, and
// served says which, or it refused the request with 503. One event is
// written for each such request, so a loader or a script that asks again
// writes one for every try.
const (
	EventGenerationNotHeld = "generation-not-held"

	GenerationLoader      = "loader"
	GenerationInstaller   = "installer"
	GenerationBurnInImage = "burn-in-image"

	GenerationOwnLoaderServed = "own-loader-served"
	GenerationRefused         = "refused"
)

// storeFailed answers a request the store could not serve. It says nothing
// about the window, so the caller must not read it as one that is gone.
func storeFailed(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	http.Error(w, "the window store did not answer", http.StatusServiceUnavailable)
}

// bootStoreFailed is storeFailed for a boot route.
func bootStoreFailed(w http.ResponseWriter, from netip.Addr) (Delivery, bool) {
	storeFailed(w)
	return Delivery{Route: RouteOther, Source: from.String()}, true
}

func (i *installs) status(w Window, now time.Time) WindowStatus {
	var source string
	if w.Source.IsValid() {
		source = w.Source.String()
	}
	var address string
	if w.BootAddress.IsValid() {
		address = w.BootAddress.String()
	}
	status := WindowStatus{Operation: w.Operation, Fence: w.Fence, BootSecretSHA256: w.BootSHA256, LoaderDigest: w.LoaderDigest, BootRootSHA256: w.RootSHA256, BootAddress: address, Source: source, FetchOpen: w.FetchOpen(now), ReportOpen: w.ReportOpen(now),
		Closed: w.Closed, ReportPhase: w.ReportPhase, Served: w.Served, Installer: w.Installer, Report: w.Report, Duplicates: w.Duplicates, Rejected: w.Rejected}
	if w.BurnIn != nil {
		status.Kind, status.BurnIn = WindowKindBurnIn, w.BurnIn
	}
	if w.Kind == WindowKindWipe {
		status.Kind = WindowKindWipe
	}
	if w.Erase != nil {
		status.Kind, status.Erase = WindowKindErase, w.Erase
	}
	return status
}

// begun reports whether what the window booted has posted a status: the
// installer, or the burn-in image. It has its config by then.
func begun(w Window) bool {
	return w.Installer.State != "" || (w.BurnIn != nil && w.BurnIn.State != "") || (w.Erase != nil && w.Erase.State != "")
}

// sweep drops the config, which carries the report token, once the installer
// has posted its first status, the config and the boot secret once a
// window's fetch has ended, and the capability once it no longer holds a
// slot.
func (i *installs) sweep(ctx context.Context, now time.Time) error {
	windows, err := i.store.List(ctx, WindowSelector{})
	if err != nil {
		return err
	}
	for _, w := range windows {
		var drop SecretParts
		if !w.FetchOpen(now) {
			drop |= SecretBoot | SecretConfig
		}
		if !w.Live(now) {
			drop |= SecretAll
		}
		if w.ConfigTaken && begun(w) {
			// The drop that follows the first status did not land.
			drop |= SecretConfig
		}
		if drop == 0 {
			continue
		}
		if err := i.store.DropSecrets(ctx, w.Key, w.BootSHA256, drop); err != nil {
			return err
		}
	}
	return nil
}

func reply(w http.ResponseWriter, code int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	w.Write(data)
}

// serveEvidence serves the worker's window routes behind the bearer token,
// which names site.
func (i *installs) serveEvidence(w http.ResponseWriter, r *http.Request, site string) {
	// The caller presented the bearer token: the reads of the store its
	// request needs draw on the worker's budget, which nobody without the
	// token can spend.
	ctx, arrived := WithReadCaller(r.Context(), ReadCaller{Worker: true, Site: site}), time.Now()
	r = r.WithContext(ctx)
	if path, closing := strings.CutSuffix(r.URL.Path, closeOwnedSuffix); closing && r.Method == http.MethodPost {
		if key, nested, ok := ParseEvidenceWindowPath(path); ok && !nested {
			var owner DiskBootConfirmation
			if err := decodeStrict(r.Body, 2048, &owner); err != nil {
				http.Error(w, "invalid window owner", http.StatusBadRequest)
				return
			}
			i.close(ctx, arrived, w, key, &owner)
			return
		}
	}
	if path, confirm := strings.CutSuffix(r.URL.Path, EvidenceDiskBootSuffix); confirm && r.Method == http.MethodPost {
		if key, closing, ok := ParseEvidenceWindowPath(path); ok && !closing {
			i.confirmDiskBoot(w, r, arrived, key)
			return
		}
	}
	if path, authorize := strings.CutSuffix(r.URL.Path, EvidenceAuthorizeEraseSuffix); authorize && r.Method == http.MethodPost {
		if key, closing, ok := ParseEvidenceWindowPath(path); ok && !closing {
			i.authorizeErase(w, r, arrived, key)
			return
		}
	}
	key, closing, ok := ParseEvidenceWindowPath(r.URL.Path)
	switch {
	case !ok:
		http.NotFound(w, r)
	case closing && r.Method == http.MethodPost:
		i.close(ctx, arrived, w, key, nil)
	case !closing && r.Method == http.MethodPut:
		i.open(w, r, arrived, key)
	case !closing && r.Method == http.MethodGet:
		now := i.server.now()
		if err := i.sweep(ctx, now); err != nil {
			storeFailed(w)
			return
		}
		found, err := i.get(ctx, key)
		if errors.Is(err, ErrStoreNotFound) {
			found, err = i.fresh(ctx, key, arrived)
		}
		switch {
		case errors.Is(err, ErrStoreNotFound):
			http.NotFound(w, r)
		case err != nil:
			storeFailed(w)
		default:
			status := i.status(found, now)
			if asksFor(r.Header, WindowFieldConfigTaken) {
				status.ConfigTaken = &found.ConfigTaken
			}
			if asksFor(r.Header, WindowFieldBootEntries) {
				status.BootEntries = found.BootEntries
			}
			if asksFor(r.Header, WindowFieldInstallerLastStatus) {
				status.InstallerLastStatusAt = cloneTime(found.InstallerLastStatusAt)
			}
			if asksFor(r.Header, WindowFieldUnplannedDisk) {
				status.UnplannedDisk = found.UnplannedDisk.Clone()
			}
			reply(w, http.StatusOK, status)
		}
	default:
		http.NotFound(w, r)
	}
}

// owns reports whether a confirmation names the window: its operation, its
// fence and the boot secret of this one open. Any endpoint process answers
// for a window, so the confirmation names no process.
func owns(confirm DiskBootConfirmation, w Window) bool {
	return confirm.Operation == w.Operation && confirm.Fence == w.Fence && confirm.BootSecretSHA256 == w.BootSHA256
}

func (i *installs) confirmDiskBoot(w http.ResponseWriter, r *http.Request, arrived time.Time, key string) {
	var confirm DiskBootConfirmation
	if err := decodeStrict(r.Body, 2048, &confirm); err != nil {
		http.Error(w, "invalid disk boot confirmation", http.StatusBadRequest)
		return
	}
	now := i.server.now()
	var confirmed bool
	_, err := i.settle(r.Context(), arrived, key, func(found *Window) bool {
		confirmed = found.ReportOpen(now) && found.ReportPhase != "" && found.Installer.State == InstallerWritten && owns(confirm, *found)
		if !confirmed || found.ReportPhase == ReportPhaseDiskBoot {
			return false
		}
		found.ReportPhase = ReportPhaseDiskBoot
		return true
	}, func() bool { return !confirmed })
	switch {
	case err != nil && !errors.Is(err, ErrStoreNotFound):
		storeFailed(w)
	case err != nil || !confirmed:
		http.Error(w, "disk boot confirmation does not match a live written window", http.StatusConflict)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// lifetime refuses expiries outside what one staff installation needs, so
// a window cannot hold a slot, its MACs and a Device indefinitely.
func lifetime(request OpenRequest, now time.Time) error {
	switch {
	case !now.Before(request.FetchExpires):
		return errors.New("the window's fetch has already ended")
	case request.ReportExpires.Before(request.FetchExpires):
		return errors.New("the window's report ends before its fetch")
	case request.FetchExpires.After(now.Add(InstallFetchWindow + WindowClockSkew)):
		return errors.New("the window's fetch is longer than the install fetch window")
	case request.Erase != nil && request.ReportExpires.After(now.Add(MaxEraseWindow+WindowClockSkew)):
		return errors.New("the window's report is longer than the longest erase")
	case request.Erase == nil && request.ReportExpires.After(now.Add(MaxReportWindow+WindowClockSkew)):
		return errors.New("the window's report is longer than a staff installation")
	case request.BurnIn != nil && request.ReportExpires.Before(now.Add(request.BurnIn.Duration()+BurnInWindowMargin)):
		return errors.New("the window's report ends before the burn-in could deliver its verdict")
	}
	return nil
}

func (i *installs) open(w http.ResponseWriter, r *http.Request, arrived time.Time, key string) {
	request, err := DecodeOpenRequest(http.MaxBytesReader(w, r.Body, MaxBootstrapOpenRequestBytes+1), key)
	if err != nil {
		http.Error(w, "the window request does not validate", http.StatusBadRequest)
		return
	}
	if bootstrap := request.Config.Bootstrap; bootstrap != nil && !bootstrap.Matches() {
		http.Error(w, BootstrapMismatchMessage, http.StatusBadRequest)
		return
	}
	kind := request.kind()
	canonical, err := json.Marshal(request)
	if err != nil {
		http.Error(w, "the window request does not encode", http.StatusBadRequest)
		return
	}
	digest := sha256.Sum256(canonical)
	now := i.server.now()
	ctx := r.Context()

	var emitted pendingEvents
	defer i.emit(&emitted)
	if err := i.sweep(ctx, now); err != nil {
		storeFailed(w)
		return
	}
	site := ReadCallerOf(ctx).Site
	var opening Window
	var secrets WindowSecrets
	var prepared, exists bool
	// An open that keeps losing the key to a window it then cannot read is
	// given up, as a change is.
	for range changeAttempts {
		if ctx.Err() != nil {
			break
		}
		// The window this request already opened is looked for first, by its
		// key and the request's digest, and answered whatever image this
		// process serves: the answer does not depend on the image. During a
		// rollout to another image the repeat of an open may reach a process
		// that would refuse the open itself, and must still get its window.
		//
		// taken reports whether the window under the key is not this open's. A
		// key has one window whichever site opened it, so the store is read
		// past the caller's site.
		taken := func(existing Window) bool {
			return !existing.Live(now) || existing.Site != site || subtle.ConstantTimeCompare(existing.Request[:], digest[:]) != 1
		}
		existing, err := i.store.Get(ctx, key)
		if (err == nil && taken(existing)) || (exists && errors.Is(err, ErrStoreNotFound)) {
			// Another process may have replaced that window since, or have
			// opened the one the store refused this open for.
			existing, err = i.store.Fresh(ctx, key, arrived)
		}
		if err == nil {
			if taken(existing) {
				http.Error(w, "the window key is taken", http.StatusConflict)
				return
			}
			kept, err := i.store.Secrets(ctx, key)
			if errors.Is(err, ErrStoreNotFound) {
				continue
			}
			if err != nil {
				storeFailed(w)
				return
			}
			// The repeat is answered with the window's boot secret or not at
			// all: a window whose fetch ended keeps none, and no boot can be
			// armed for it.
			if kept.Boot == "" {
				http.Error(w, "the window no longer keeps its boot secret", http.StatusConflict)
				return
			}
			reply(w, http.StatusOK, OpenedWindow{WindowStatus: i.status(existing, now), BootSecret: kept.Boot})
			return
		}
		if !errors.Is(err, ErrStoreNotFound) {
			storeFailed(w)
			return
		}
		if !prepared {
			if opening, secrets, prepared = i.prepare(w, request, key, digest, now, r.Header.Get(BootSecretHeader) == ShortBootSecret); !prepared {
				return
			}
			opening.Site = site
		}
		if err := lifetime(request, now); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		opened, err := i.store.Create(ctx, opening, secrets, Admission{Now: now, MaxLive: i.options.MaxWindows})
		switch {
		case errors.Is(err, ErrStoreExists):
			// Another open took the key first: answer from its window.
			exists = true
			continue
		case errors.Is(err, ErrStoreHeld):
			http.Error(w, "another window holds the Device or one of the MACs", http.StatusConflict)
			return
		case errors.Is(err, ErrStoreFull):
			http.Error(w, "the endpoint has no room for another window", http.StatusConflict)
			return
		case err != nil:
			storeFailed(w)
			return
		}
		if opened.OSImage != opening.OSImage {
			if err := i.store.Delete(ctx, key, opened.BootSHA256); err != nil {
				storeFailed(w)
				return
			}
			emitted.add(map[string]string{"event": "window-os-image-dropped", "window": key})
			http.Error(w, OSImageDroppedMessage, http.StatusInternalServerError)
			return
		}
		if opened.Site != opening.Site {
			// The site could not reach the window it just opened.
			if err := i.store.Delete(ctx, key, opened.BootSHA256); err != nil {
				storeFailed(w)
				return
			}
			emitted.add(map[string]string{"event": "window-site-dropped", "window": key, "site": opening.Site})
			http.Error(w, SiteDroppedMessage, http.StatusInternalServerError)
			return
		}
		// The window is open whether or not older ones could be dropped.
		_ = i.evict(ctx, now)
		event := map[string]string{"event": "window-opened", "window": key, "device": request.Device, "fence": strconv.FormatInt(request.Fence, 10),
			"fetchExpires": request.FetchExpires.UTC().Format(time.RFC3339), "reportExpires": request.ReportExpires.UTC().Format(time.RFC3339)}
		if kind != WindowKindInstall {
			event["kind"] = kind
		}
		if opened.Site != "" {
			event["site"] = opened.Site
		}
		emitted.add(event)
		reply(w, http.StatusOK, OpenedWindow{WindowStatus: i.status(opened, now), BootSecret: secrets.Boot})
		return
	}
	storeFailed(w)
}

// refuseOtherOpen answers an open that names a loader or a boot image this
// process does not hold. The answer is 503 and names what it lacks: another
// process may hold it, as a newer one does during a rollout, so the worker
// sends the open again on a new connection. When every process answers so
// for as long as the worker asks, no process holds it, and the worker reads
// the answer as the refusal it is. Nothing was written for the open.
func refuseOtherOpen(w http.ResponseWriter, refusal, message string) {
	w.Header().Set(RefusalHeader, refusal)
	w.Header().Set("Connection", "close")
	http.Error(w, message, http.StatusServiceUnavailable)
}

// prepare makes the window a new open writes, and its plaintext. It refuses
// what this process cannot open, answers the refusal and returns false.
func (i *installs) prepare(w http.ResponseWriter, request OpenRequest, key string, digest [sha256.Size]byte, now time.Time, shortBoot bool) (Window, WindowSecrets, bool) {
	kind, wanted, trust := request.kind(), request.InstallerDigest, request.Config.TrustPEM
	if kind == WindowKindWipe {
		trust = request.Wipe.TrustPEM
	}
	if kind == WindowKindErase {
		trust = request.Erase.TrustPEM
	}
	if kind == WindowKindBurnIn {
		if wanted, trust = request.ImageDigest, request.BurnIn.TrustPEM; i.options.BurnIn == nil {
			w.Header().Set(RefusalHeader, RefusalNoBurnInImage)
			http.Error(w, "the endpoint serves no burn-in image", http.StatusNotImplemented)
			return Window{}, WindowSecrets{}, false
		}
	}
	if fingerprint, err := RootFingerprint([]byte(trust)); err != nil || fingerprint != i.root {
		http.Error(w, "the window config trusts another root", http.StatusBadRequest)
		return Window{}, WindowSecrets{}, false
	}
	var osImage string
	if kind == WindowKindInstall && strings.HasPrefix(request.Config.Image.URL, ImageStoreScheme) {
		if osImage = request.Config.Image.URL; i.options.Images == nil || !i.options.Images.Holds(osImage) {
			http.Error(w, "the endpoint reads no private image store that holds the window's image", http.StatusBadRequest)
			return Window{}, WindowSecrets{}, false
		}
	}
	image := i.image(kind, wanted)
	switch _, loader := i.server.loaders[request.LoaderDigest]; {
	case !loader:
		refuseOtherOpen(w, RefusalOtherLoader, "this endpoint process holds no loader with the digest the window names")
		return Window{}, WindowSecrets{}, false
	case image == nil && kind == WindowKindBurnIn:
		refuseOtherOpen(w, RefusalOtherBurnInImage, "this endpoint process holds no burn-in image with the digest the window names")
		return Window{}, WindowSecrets{}, false
	case image == nil:
		refuseOtherOpen(w, RefusalOtherInstaller, "this endpoint process holds no installer with the digest the window names")
		return Window{}, WindowSecrets{}, false
	}
	capability, err := NewSecret()
	if err != nil {
		http.Error(w, "no capability", http.StatusInternalServerError)
		return Window{}, WindowSecrets{}, false
	}
	newBoot := NewSecret
	if shortBoot {
		newBoot = NewBootSecret
	}
	boot, err := newBoot()
	if err != nil {
		http.Error(w, "no boot secret", http.StatusInternalServerError)
		return Window{}, WindowSecrets{}, false
	}
	var served interface{ Validate() error } = request.Config.WithStatus(i.options.BootAddress, capability)
	switch kind {
	case WindowKindBurnIn:
		served = request.BurnIn.WithStatus(i.options.BootAddress, capability)
	case WindowKindWipe:
		served = request.Wipe.WithStatus(i.options.BootAddress, capability)
	case WindowKindErase:
		served = request.Erase.WithStatus(i.options.BootAddress, capability)
	}
	if err := served.Validate(); err != nil {
		http.Error(w, "the window config does not name this endpoint", http.StatusBadRequest)
		return Window{}, WindowSecrets{}, false
	}
	config, err := json.Marshal(served)
	if err != nil {
		http.Error(w, "the window config does not encode", http.StatusBadRequest)
		return Window{}, WindowSecrets{}, false
	}
	opening := Window{Key: key, Device: request.Device, Operation: request.Operation, Fence: request.Fence, Kind: kind, MACs: slices.Clone(request.MACs),
		LoaderDigest: request.LoaderDigest, ImageDigest: image.Digest, OSImage: osImage, RootSHA256: i.root, BootAddress: i.options.BootAddress, FetchExpires: request.FetchExpires, ReportExpires: request.ReportExpires, Request: digest, Opened: now,
		BootSHA256: SecretSHA256(boot), CapabilitySHA256: SecretSHA256(capability), TokenSHA256: SecretSHA256(request.reportToken())}
	if kind == WindowKindBurnIn {
		opening.BurnIn = &BurnInStatus{}
	}
	if kind == WindowKindErase {
		opening.Erase = &EraseStatus{}
	}
	if request.RequireDiskBoot {
		opening.ReportPhase = ReportPhasePending
	}
	return opening, WindowSecrets{Boot: boot, Capability: capability, Config: config}, true
}

// evict drops a site's oldest windows that no longer hold a slot once more
// than retainedWindows of them are kept. Each site's are counted apart, so
// one site's opens never drop what another has yet to read.
func (i *installs) evict(ctx context.Context, now time.Time) error {
	windows, err := i.store.List(ctx, WindowSelector{})
	if err != nil {
		return err
	}
	ended := slices.DeleteFunc(windows, func(w Window) bool { return w.Live(now) })
	slices.SortFunc(ended, func(a, b Window) int { return b.Opened.Compare(a.Opened) })
	kept := map[string]int{}
	for _, w := range ended {
		if kept[w.Site]++; kept[w.Site] <= retainedWindows {
			continue
		}
		if err := i.store.Delete(ctx, w.Key, w.BootSHA256); err != nil {
			return err
		}
	}
	return nil
}

func (i *installs) close(ctx context.Context, arrived time.Time, w http.ResponseWriter, key string, owner *DiskBootConfirmation) {
	var mismatch, closed bool
	found, err := i.settle(ctx, arrived, key, func(found *Window) bool {
		mismatch = (owner == nil && found.ReportPhase != "") || (owner != nil && !owns(*owner, *found))
		closed = !mismatch && !found.Closed
		if closed {
			found.Closed, found.ClosedAt = true, i.server.now()
		}
		return closed
	}, func() bool { return mismatch })
	switch {
	case errors.Is(err, ErrStoreNotFound):
		// A window that is gone has no owner to match, and nothing to close.
		mismatch, closed = owner != nil, false
	case err != nil:
		storeFailed(w)
		return
	}
	if mismatch {
		http.Error(w, "window ownership mismatch", http.StatusConflict)
		return
	}
	// The close is recorded before the plaintext is dropped, and the drop is
	// made for a window that was already closed too: a close whose drop
	// failed answered 503, and its repeat finishes it. Dropping what is
	// already dropped writes nothing.
	if closed {
		i.options.Event(map[string]string{"event": "window-closed", "window": key, "device": found.Device})
	}
	if err == nil {
		if err := i.store.DropSecrets(ctx, key, found.BootSHA256, SecretAll); err != nil {
			storeFailed(w)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveBoot answers the install routes on the boot port. It writes nothing and returns false when no window
// answers, so the caller answers 404 exactly as it does for an unknown path.
func (i *installs) serveBoot(w http.ResponseWriter, r *http.Request, from netip.Addr) (Delivery, bool) {
	// The caller has proved nothing yet. The store counts its lookups as a
	// window's own only when they name the window's boot secret or
	// capability, or come from the address the window is pinned to.
	ctx, arrived := WithReadCaller(r.Context(), ReadCaller{Source: from}), time.Now()
	var site string
	r = r.WithContext(context.WithValue(ctx, answeredSiteKey{}, &site))
	d, ok := i.routeBoot(w, r, arrived, from)
	d.site = site
	return d, ok
}

type answeredSiteKey struct{}

// answersFrom records that a boot request is answered from found, so that its
// delivery record goes to the site that opened the window.
func answersFrom(ctx context.Context, found Window) {
	if site, ok := ctx.Value(answeredSiteKey{}).(*string); ok {
		*site = found.Site
	}
}

func (i *installs) routeBoot(w http.ResponseWriter, r *http.Request, arrived time.Time, from netip.Addr) (Delivery, bool) {
	ctx := r.Context()
	if secret, ok := ParseBootSecretPath(r.URL.Path); ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return i.loader(ctx, arrived, w, from, secret, r.Method == http.MethodHead)
	}
	if mac, ok := ParseNextPath(r.URL.Path); ok && r.Method == http.MethodGet {
		return i.next(ctx, arrived, w, from, mac)
	}
	if capability, file, ok := ParseWindowPath(r.URL.Path); ok {
		switch {
		case file == WindowStatusFile && r.Method == http.MethodPost:
			return i.installerStatus(w, r, arrived, from, capability)
		case file == WindowOSImage && r.Method == http.MethodGet:
			return i.osImage(ctx, arrived, w, r, from, capability)
		case file != WindowStatusFile && r.Method == http.MethodGet:
			return i.file(ctx, arrived, w, from, capability, file)
		}
		return Delivery{}, false
	}
	if key, ok := ParseReportPath(r.URL.Path); ok && r.Method == http.MethodPost {
		return i.report(w, r, arrived, from, key)
	}
	return Delivery{}, false
}

// one returns the single window a selector matches in what list answers,
// and false if none does.
func one(ctx context.Context, list windowList, selector WindowSelector) (Window, bool, error) {
	windows, err := list(ctx, selector)
	if err != nil || len(windows) != 1 {
		return Window{}, false, err
	}
	return windows[0], true, nil
}

// delivered records that a file of the window found was written out
// completely. The request is already answered, so a record that cannot be
// written leaves the file unrecorded, which claims nothing.
//
// The record is written over found, the snapshot the request was answered
// from, and then over what the store's cache holds. A cache that is behind
// another process's write loses each of those writes or holds no window at
// all, so the record is last written over a fresh read.
func (i *installs) delivered(ctx context.Context, found Window, mark func(*Served)) {
	ctx = context.WithoutCancel(ctx)
	decide := func(w *Window) bool {
		before := w.Served
		if w.BootSHA256 == found.BootSHA256 {
			mark(&w.Served)
		}
		return w.Served != before
	}
	first := true
	_, _, err := i.changeFrom(ctx, found.Key, func(ctx context.Context, key string) (Window, error) {
		if first {
			first = false
			return found.Clone(), nil
		}
		return i.store.Get(ctx, key)
	}, decide)
	if errors.Is(err, ErrStoreNotFound) || errors.Is(err, ErrStoreBusy) {
		i.changeFrom(ctx, found.Key, func(ctx context.Context, key string) (Window, error) { return i.store.Fresh(ctx, key, time.Now()) }, decide)
	}
}

// windowLoader is the loader this process answers a window's loader URL
// with, and its digest: the loader the open named when the process holds it,
// and the process's own loader when it does not.
//
// Firmware fetches the loader once and does not try again after a refusal,
// and by then the worker has powered the server off and armed it, so this
// route answers with a loader whenever one can boot the window. Every loader
// of one boot root and one boot address verifies the same endpoint and
// chains to the same next route, and those two are what an image and every
// generation it carries share. A window opened by a newer process, whose
// loader this one does not hold, therefore boots from this process's loader,
// and the window records the digest that was served. Only a window opened
// under another root or address is refused: this process's loader would
// trust another certificate or chain to another address.
func (i *installs) windowLoader(w Window) ([]byte, string, bool) {
	if w.RootSHA256 != i.root || w.BootAddress != i.options.BootAddress {
		return nil, "", false
	}
	if loader, held := i.server.loaders[w.LoaderDigest]; held {
		return loader, w.LoaderDigest, true
	}
	return i.server.loader, i.server.digest, true
}

// loader serves the loader from a window's boot secret URL, the URL the
// worker armed the server's BMC with. A GET is the only request that pins a
// window: it binds an unpinned window whose fetch is open to from with a
// compare-and-swap, so of two sources presenting the same secret at once
// exactly one is pinned and the other is answered as an unknown path. A
// window already pinned to from is served again, for firmware that retries.
// The loader is windowLoader's, and a complete delivery records its digest.
// A HEAD, which firmware may send for the size first, is answered for the
// same sources and pins nothing. An unknown secret and a window pinned to
// another source return false with nothing written; so does a window that
// closed or whose fetch ended, whose secret close and sweep also drop.
func (i *installs) loader(ctx context.Context, arrived time.Time, w http.ResponseWriter, from netip.Addr, secret string, head bool) (Delivery, bool) {
	now := i.server.now()
	if err := i.sweep(ctx, now); err != nil {
		return bootStoreFailed(w, from)
	}
	hash := SecretSHA256(secret)
	// opens reports whether the secret still opens the window for from.
	opens := func(w *Window) bool {
		return w.BootSHA256 == hash && w.FetchOpen(now) && (!w.Source.IsValid() || w.Source == from)
	}
	found, ok, err := confirmed(i, arrived, func(list windowList) (Window, bool, error) {
		found, ok, err := one(ctx, list, WindowSelector{BootSHA256: hash})
		if err != nil || !ok {
			return Window{}, false, err
		}
		kept, err := i.store.Secrets(ctx, found.Key)
		switch {
		case errors.Is(err, ErrStoreNotFound):
			return Window{}, false, nil
		case err != nil:
			return Window{}, false, err
		}
		return found, subtle.ConstantTimeCompare([]byte(kept.Boot), []byte(secret)) == 1 && opens(&found), nil
	})
	if err != nil {
		return bootStoreFailed(w, from)
	}
	if !ok {
		return Delivery{}, false
	}
	answersFrom(ctx, found)
	ctx = verifiedReads(ctx)
	loader, digest, ok := i.windowLoader(found)
	if !ok {
		w.Header().Set("Connection", "close")
		http.Error(w, "this endpoint process serves another boot root or boot address than the window's", http.StatusServiceUnavailable)
		return Delivery{Route: RouteOther, Source: from.String()}, true
	}
	if !head && !found.Source.IsValid() {
		var open, pinned bool
		found, err = i.settle(ctx, arrived, found.Key, func(w *Window) bool {
			open = opens(w)
			pinned = open && !w.Source.IsValid()
			if pinned {
				w.Source = from
			}
			return pinned
		}, func() bool { return !open })
		switch {
		case errors.Is(err, ErrStoreNotFound):
			return Delivery{}, false
		case err != nil:
			return bootStoreFailed(w, from)
		case !opens(&found):
			// Another source was pinned first, or the window ended.
			return Delivery{}, false
		case pinned:
			i.options.Event(map[string]string{"event": "window-pinned", "window": found.Key, "device": found.Device, "source": from.String()})
		}
	}
	w.Header().Set("Content-Type", "application/efi")
	w.Header().Set("Content-Length", strconv.Itoa(len(loader)))
	if head {
		w.WriteHeader(http.StatusOK)
		return Delivery{Route: RouteWindowLoaderHead, Source: from.String()}, true
	}
	n, err := w.Write(loader)
	complete := err == nil && n == len(loader)
	if complete {
		i.delivered(ctx, found, func(served *Served) { served.Loader, served.LoaderDigest = true, digest })
	}
	if digest != found.LoaderDigest {
		i.options.Event(map[string]string{"event": EventGenerationNotHeld, "window": found.Key, "device": found.Device, "source": from.String(),
			"kind": GenerationLoader, "named": found.LoaderDigest, "outcome": GenerationOwnLoaderServed, "served": digest})
	}
	return Delivery{Route: RouteWindowLoader, Source: from.String(), Bytes: int64(n), Complete: complete}, true
}

// markerOwner returns the site of the live window that holds the MAC of a
// marker, and open when none does. When the windows cannot be read the owner is
// unknown: only a caller with the shared token reads the marker until
// resolveMarkers finds its window. The marker is already answered.
func (i *installs) markerOwner(ctx context.Context, arrived time.Time, from netip.Addr, mac string) (site string, open, unknown bool) {
	ctx, now := WithReadCaller(context.WithoutCancel(ctx), ReadCaller{Source: from}), i.server.now()
	found, ok, err := confirmed(i, arrived, func(list windowList) (Window, bool, error) {
		windows, err := list(ctx, WindowSelector{MAC: mac})
		if err != nil {
			return Window{}, false, err
		}
		at := slices.IndexFunc(windows, func(w Window) bool { return w.Live(now) })
		if at < 0 {
			return Window{}, false, nil
		}
		return windows[at], true, nil
	})
	return found.Site, err == nil && !ok, err != nil
}

// next answers the loader's chain request with the window's script. It
// never pins: it matches only a window already pinned to from whose MACs
// hold mac, so a caller that only knows or guesses a MAC learns nothing and
// changes nothing. The store keeps one live window per MAC. If more than one
// matches all the same, none is served: nothing says which is the server's.
func (i *installs) next(ctx context.Context, arrived time.Time, w http.ResponseWriter, from netip.Addr, mac string) (Delivery, bool) {
	now := i.server.now()
	if err := i.sweep(ctx, now); err != nil {
		return bootStoreFailed(w, from)
	}
	// The process that pinned the window may not be this one, and the script
	// is asked for a moment after the pin, so this is the lookup most likely
	// to be decided from a window this process still holds unpinned.
	found, ok, err := confirmed(i, arrived, func(list windowList) (Window, bool, error) {
		windows, err := list(ctx, WindowSelector{MAC: mac})
		if err != nil {
			return Window{}, false, err
		}
		windows = slices.DeleteFunc(windows, func(candidate Window) bool { return !candidate.FetchOpen(now) || !candidate.PinnedTo(from) })
		if len(windows) != 1 {
			return Window{}, false, nil
		}
		return windows[0], true, nil
	})
	if err != nil {
		return bootStoreFailed(w, from)
	}
	if !ok {
		return Delivery{}, false
	}
	answersFrom(ctx, found)
	if refused, other := i.refuseOtherImage(w, from, found); other {
		return refused, true
	}
	kept, err := i.store.Secrets(ctx, found.Key)
	switch {
	case err != nil && !errors.Is(err, ErrStoreNotFound):
		return bootStoreFailed(w, from)
	case err != nil || kept.Capability == "":
		return Delivery{}, false
	}
	script := NextScript(i.options.BootAddress, kept.Capability, mac)
	if found.Kind == WindowKindBurnIn {
		script = BurnInNextScript(i.options.BootAddress, kept.Capability, mac)
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Length", strconv.Itoa(len(script)))
	n, err := w.Write(script)
	complete := err == nil && n == len(script)
	if complete {
		i.delivered(ctx, found, func(served *Served) { served.Script = true })
	}
	return Delivery{Route: RouteNext, Source: from.String(), MAC: mac, Bytes: int64(n), Complete: complete}, true
}

// byCapabilityFrom returns the window a capability opens for the source the
// window is pinned to, and the plaintext it still keeps. It never pins.
func (i *installs) byCapabilityFrom(ctx context.Context, arrived time.Time, capability string, from netip.Addr) (Window, WindowSecrets, bool, error) {
	type opened struct {
		window Window
		kept   WindowSecrets
	}
	found, ok, err := confirmed(i, arrived, func(list windowList) (opened, bool, error) {
		found, ok, err := one(ctx, list, WindowSelector{CapabilitySHA256: SecretSHA256(capability)})
		if err != nil || !ok {
			return opened{}, false, err
		}
		kept, err := i.store.Secrets(ctx, found.Key)
		switch {
		case errors.Is(err, ErrStoreNotFound):
			return opened{}, false, nil
		case err != nil:
			return opened{}, false, err
		case subtle.ConstantTimeCompare([]byte(kept.Capability), []byte(capability)) != 1 || !found.PinnedTo(from):
			return opened{}, false, nil
		}
		return opened{found, kept}, true, nil
	})
	if ok {
		answersFrom(ctx, found.window)
	}
	return found.window, found.kept, ok, err
}

// file serves a window file. served.config means the config was written to
// the socket, not that the installer received it. A transfer that fails
// partway does not use the config up: the installer asks again and is
// served again, until its first status.
func (i *installs) file(ctx context.Context, arrived time.Time, w http.ResponseWriter, from netip.Addr, capability, file string) (Delivery, bool) {
	now := i.server.now()
	if err := i.sweep(ctx, now); err != nil {
		return bootStoreFailed(w, from)
	}
	found, kept, ok, err := i.byCapabilityFrom(ctx, arrived, capability, from)
	if err != nil {
		return bootStoreFailed(w, from)
	}
	if !ok || !found.FetchOpen(now) {
		return Delivery{}, false
	}
	ctx = verifiedReads(ctx)
	if refused, other := i.refuseOtherImage(w, from, found); other {
		return refused, true
	}
	image := i.image(found.Kind, found.ImageDigest)
	var config []byte
	var installer *InstallerFile
	var route, contentType string
	routes := [3]string{RouteInstallKernel, RouteInstallInitrd, RouteInstallConfig}
	if found.Kind == WindowKindBurnIn {
		routes = [3]string{RouteBurnInKernel, RouteBurnInInitrd, RouteBurnInConfig}
	}
	initrd := initrdFile(found.Kind)
	switch file {
	default:
		return Delivery{}, false
	case WindowKernel:
		installer, route, contentType = image.Kernel, routes[0], "application/octet-stream"
	case initrd:
		installer, route, contentType = image.Initrd, routes[1], "application/octet-stream"
	case WindowConfig:
		route, contentType = routes[2], "application/json"
		// The config goes to one holder: the source the window is pinned to,
		// presenting the capability that only the script served to that source
		// carries. The compare-and-swap that marks it taken has one winner.
		// Until the installer posts its first status the config is served to
		// that holder again, so an answer that was lost on the way, or cut by
		// a process that stopped, does not end the install: the installer asks
		// again and gets it. Its first status shows the config arrived, and
		// from then on the answer is 410 and the plaintext is dropped.
		//
		// Whether it is spent (410) or not there to take (404) is decided from
		// the snapshot the write was made against, or from a read made after
		// the request arrived, never from one made before, which may be
		// stale: the answer is then 410, not 404.
		//
		// Serving it again writes nothing, so no compare-and-swap shows that
		// the snapshot was the newest: another process may have taken the
		// installer's first status since. It is served again only on a read
		// made after the request arrived.
		var open, spent, taken, again bool
		decide := func(w *Window) bool {
			open = w.BootSHA256 == found.BootSHA256 && w.FetchOpen(now)
			again = open && w.ConfigTaken && !begun(*w) && !w.Reported() && len(kept.Config) != 0
			spent = open && w.ConfigTaken && !again
			taken = open && !w.ConfigTaken && len(kept.Config) != 0
			if taken {
				w.ConfigTaken = true
			}
			return taken
		}
		_, err := i.settle(ctx, arrived, found.Key, decide, func() bool { return !taken })
		if err != nil && !errors.Is(err, ErrStoreNotFound) && ctx.Err() == nil {
			// The write that takes the config may have landed with its answer
			// lost. A read made now shows whether it did: a config that is
			// taken and not yet begun with is served, as it is to the holder
			// that asks again.
			_, _, err = i.changeFrom(ctx, found.Key, func(ctx context.Context, key string) (Window, error) { return i.store.Fresh(ctx, key, time.Now()) }, decide)
		}
		switch {
		case errors.Is(err, ErrStoreNotFound) || (err == nil && !open):
			return Delivery{}, false
		case err != nil:
			return bootStoreFailed(w, from)
		case spent:
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusGone)
			return Delivery{Route: route, Source: from.String()}, true
		case !taken && !again:
			// Nobody took the config and none is kept: another request's later
			// clock ended the fetch and dropped it.
			return Delivery{}, false
		}
		config = kept.Config
		if found.Kind == WindowKindErase {
			if config, err = eraseConfigAt(kept.Config, found.ReportExpires, i.server.now()); err != nil {
				return Delivery{}, false
			}
		}
		event := map[string]string{"event": "config-served", "window": found.Key}
		if again {
			event["again"] = "true"
		}
		i.options.Event(event)
	}

	var n int64
	var size int64
	if installer != nil {
		body, readErr := installer.reader()
		if readErr != nil {
			i.options.Event(map[string]string{"event": "installer-changed", "route": route})
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusInternalServerError)
			return Delivery{Route: route, Source: from.String()}, true
		}
		controller := http.NewResponseController(w)
		controller.SetReadDeadline(time.Now().Add(installerWriteTimeout))
		controller.SetWriteDeadline(time.Now().Add(installerWriteTimeout))
		size = installer.Size()
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		n, err = io.Copy(w, body)
	} else {
		size = int64(len(config))
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		var written int
		written, err = w.Write(config)
		n = int64(written)
	}
	complete := err == nil && n == size
	if complete {
		i.delivered(ctx, found, func(served *Served) {
			switch file {
			case WindowKernel:
				served.Vmlinuz = true
			case initrd:
				served.Initrd = true
			case WindowConfig:
				served.Config = true
			}
		})
	}
	return Delivery{Route: route, Source: from.String(), Bytes: n, Complete: complete}, true
}

func terminal(state string) bool { return state == InstallerWritten || state == InstallerFailed }

func (i *installs) startStream(key string) bool {
	i.streamsMu.Lock()
	defer i.streamsMu.Unlock()
	if i.streams[key] {
		return false
	}
	if i.streams == nil {
		i.streams = map[string]bool{}
	}
	i.streams[key] = true
	return true
}

func (i *installs) endStream(key string) {
	i.streamsMu.Lock()
	defer i.streamsMu.Unlock()
	delete(i.streams, key)
}

func imageOpen(w Window, now time.Time) bool {
	return w.Kind == WindowKindInstall && w.OSImage != "" && w.ReportOpen(now) && w.ConfigTaken && !terminal(w.Installer.State) && !w.Reported()
}

func (i *installs) osImage(ctx context.Context, arrived time.Time, w http.ResponseWriter, r *http.Request, from netip.Addr, capability string) (Delivery, bool) {
	now := i.server.now()
	if err := i.sweep(ctx, now); err != nil {
		return bootStoreFailed(w, from)
	}
	found, _, ok, err := i.byCapabilityFrom(ctx, arrived, capability, from)
	if err != nil {
		return bootStoreFailed(w, from)
	}
	if ok && !imageOpen(found, now) {
		fresh, err := i.store.Fresh(ctx, found.Key, arrived)
		switch {
		case errors.Is(err, ErrStoreNotFound):
			return Delivery{}, false
		case err != nil:
			return bootStoreFailed(w, from)
		}
		ok = fresh.BootSHA256 == found.BootSHA256 && fresh.PinnedTo(from)
		found = fresh
	}
	if !ok || !imageOpen(found, now) {
		return Delivery{}, false
	}
	ctx = verifiedReads(ctx)
	if !i.startStream(found.Key) {
		i.options.Event(map[string]string{"event": "image-stream-busy", "window": found.Key})
		w.Header().Set("Connection", "close")
		http.Error(w, "this endpoint process already streams the window's image", http.StatusServiceUnavailable)
		return Delivery{Route: RouteInstallImage, Source: from.String()}, true
	}
	defer i.endStream(found.Key)
	if i.options.Images == nil || !i.options.Images.Holds(found.OSImage) {
		w.Header().Set("Connection", "close")
		http.Error(w, "this endpoint process reads no private image store that holds the window's image", http.StatusServiceUnavailable)
		return Delivery{Route: RouteInstallImage, Source: from.String()}, true
	}
	response, err := i.options.Images.Get(ctx, found.OSImage, r.Header)
	if err != nil {
		i.options.Event(map[string]string{"event": "image-store-failed", "window": found.Key})
		w.Header().Set("Connection", "close")
		http.Error(w, "the private image store did not answer", http.StatusBadGateway)
		return Delivery{Route: RouteInstallImage, Source: from.String()}, true
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
	default:
		i.options.Event(map[string]string{"event": "image-store-failed", "window": found.Key, "status": strconv.Itoa(response.StatusCode)})
		w.Header().Set("Connection", "close")
		http.Error(w, "the private image store refused the image", http.StatusBadGateway)
		return Delivery{Route: RouteInstallImage, Source: from.String()}, true
	}
	for _, name := range []string{"Content-Length", "Content-Range", "ETag", "Last-Modified", "Accept-Ranges"} {
		if value := response.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	controller := http.NewResponseController(w)
	controller.SetReadDeadline(time.Now().Add(imageWriteTimeout))
	controller.SetWriteDeadline(time.Now().Add(imageWriteTimeout))
	w.WriteHeader(response.StatusCode)
	n, err := io.Copy(w, response.Body)
	complete := err == nil && (response.ContentLength < 0 || n == response.ContentLength)
	return Delivery{Route: RouteInstallImage, Source: from.String(), Bytes: n, Complete: complete}, true
}

// statusAnswer is the answer to one posted status: 204 when it was taken,
// or a refusal and its message.
type statusAnswer struct {
	code    int
	message string
	event   map[string]string
}

// installerStatus takes the installer's state while the report window is
// open: writing the image can outlast the fetch window, and the capability
// and the source still authenticate the post. written and failed are
// final: an identical repeat is accepted, any other post is 409, and so is
// every post once the installed OS has reported.
func (i *installs) installerStatus(w http.ResponseWriter, r *http.Request, arrived time.Time, from netip.Addr, capability string) (Delivery, bool) {
	ctx := r.Context()
	body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWipeStatusBytes+1))
	now := i.server.now()
	if err := i.sweep(ctx, now); err != nil {
		return bootStoreFailed(w, from)
	}
	found, _, ok, err := i.byCapabilityFrom(ctx, arrived, capability, from)
	if err != nil {
		return bootStoreFailed(w, from)
	}
	if !ok || !found.ReportOpen(now) {
		return Delivery{}, false
	}
	ctx = verifiedReads(ctx)
	route, decide := RouteInstallStatus, decideInstallerStatus
	if found.Kind == WindowKindBurnIn {
		route, decide = RouteBurnInStatus, decideBurnInStatus
	}
	if found.Kind == WindowKindErase {
		decide = decideEraseStatus
	}
	var open bool
	var answer statusAnswer
	_, err = i.settle(ctx, arrived, found.Key, func(w *Window) bool {
		var write bool
		if open = w.BootSHA256 == found.BootSHA256 && w.ReportOpen(now); open {
			answer, write = decide(w, body, readErr, now)
		}
		return write
	}, func() bool { return !open || answer.code != http.StatusNoContent })
	switch {
	case errors.Is(err, ErrStoreNotFound) || (err == nil && !open):
		return Delivery{}, false
	case err != nil:
		return bootStoreFailed(w, from)
	}
	if answer.event != nil {
		i.options.Event(answer.event)
	}
	if answer.code != http.StatusNoContent && answer.code != http.StatusAccepted {
		http.Error(w, answer.message, answer.code)
		return Delivery{Route: route, Source: from.String()}, true
	}
	// A status is posted with what the config delivered, so the config has
	// arrived: its plaintext, which carries the report token, is dropped now
	// and never served again. A drop that fails is finished by sweep.
	_ = i.store.DropSecrets(ctx, found.Key, found.BootSHA256, SecretConfig)
	w.WriteHeader(answer.code)
	return Delivery{Route: route, Source: from.String(), Complete: true}, true
}

// decideInstallerStatus answers an installer's status against a window and
// records it in the window when it reports true.
func decideInstallerStatus(found *Window, body []byte, readErr error, now time.Time) (statusAnswer, bool) {
	decode := DecodeInstallerStatus
	if found.Kind == WindowKindWipe {
		decode = DecodeWipeStatus
	}
	status, decodeErr := decode(bytes.NewReader(body))
	switch {
	case readErr != nil || decodeErr != nil:
		return statusAnswer{code: http.StatusBadRequest, message: "the status does not validate"}, false
	case found.Kind == WindowKindWipe && status.State == InstallerWritten && len(status.Wiped) == 0:
		return statusAnswer{code: http.StatusBadRequest, message: "a wipe's written status lists the disks it wiped"}, false
	case found.Report != nil:
		return statusAnswer{code: http.StatusConflict, message: "the installed OS has already reported"}, false
	case terminal(found.Installer.State) && status.Equal(found.Installer):
		return statusAnswer{code: http.StatusNoContent}, false
	case terminal(found.Installer.State):
		return statusAnswer{code: http.StatusConflict, message: "the installer's state is final"}, false
	}
	// A repeated started is the installer's heartbeat: it records its time
	// and no event.
	repeated := status.Equal(found.Installer)
	found.Installer, found.InstallerLastStatusAt = status, stamp(now)
	if repeated {
		return statusAnswer{code: http.StatusNoContent}, true
	}
	event := map[string]string{"event": "installer-status", "window": found.Key, "state": status.State}
	if status.Code != "" {
		event["code"] = status.Code
	}
	return statusAnswer{code: http.StatusNoContent, event: event}, true
}

// sameInstall reports whether a report describes the accepted install.
// The boot ID is left out: an installed OS that rebooted before its retry
// reports a new boot ID for the same install.
func sameInstall(report InstallReport, accepted ReceivedReport) bool {
	report.BootID = accepted.BootID
	return report.Repeats(accepted)
}

// report takes the installed OS's first-boot report from the source the
// window is pinned to. An unknown key, a window no boot has pinned and a
// window pinned to another source all return false with nothing written,
// counted or emitted: the key is not a secret, so a caller that is not the
// pinned source learns nothing about the window and leaves no trace in it. A
// report never pins a window. The token is compared by its SHA-256 in
// constant time and never recorded. Refusals of the pinned source's reports
// are counted and emitted up to MaxRejectedReports; later ones get the same
// answer and are not counted.
func (i *installs) report(w http.ResponseWriter, r *http.Request, arrived time.Time, from netip.Addr, key string) (Delivery, bool) {
	ctx := r.Context()
	atStart, err := i.store.Get(ctx, key)
	if errors.Is(err, ErrStoreNotFound) || (err == nil && atStart.ReportPhase == ReportPhasePending) {
		// A report is refused as too early from this snapshot, and another
		// process may have confirmed the disk boot since it was read.
		atStart, err = i.store.Fresh(ctx, key, arrived)
	}
	if err != nil && !errors.Is(err, ErrStoreNotFound) {
		return bootStoreFailed(w, from)
	}
	eligible := err == nil && atStart.ReportPhase != ReportPhasePending
	body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, max(MaxInstallReportBytes, MaxBurnInReportBytes)+1))
	now := i.server.now()
	if err := i.sweep(ctx, now); err != nil {
		return bootStoreFailed(w, from)
	}
	var pinned, counted bool
	var route, name, outcome string
	var code int
	_, err = i.settle(ctx, arrived, key, func(found *Window) bool {
		code = 0
		if pinned = found.PinnedTo(from); !pinned {
			return false
		}
		answersFrom(ctx, *found)
		// token is the report's token, repeats whether it says what the accepted
		// report said, and accept records it as the accepted one.
		var token string
		var repeats bool
		var accept func()
		invalid := readErr
		route, name = RouteReport, "install-report"
		if found.Kind == WindowKindBurnIn {
			route, name = RouteBurnInReport, "burnin-report"
			report, err := DecodeBurnInReport(bytes.NewReader(body))
			invalid = errors.Join(invalid, err)
			token, repeats = report.Token, found.BurnIn.Report != nil && report.Verdict() == *found.BurnIn.Report
			accept = func() {
				verdict := report.Verdict()
				found.BurnIn.Report, found.BurnIn.ReportReceivedAt, found.BurnIn.From = &verdict, stamp(now), from.String()
			}
		} else {
			report, err := DecodeInstallReport(bytes.NewReader(body))
			invalid = errors.Join(invalid, err)
			token, repeats = report.Token, found.Report != nil && sameInstall(report, *found.Report)
			accept = func() {
				received := report.Received(from, now)
				found.Report = &received
			}
		}
		outcome, code, counted = ReportAccepted, http.StatusOK, true
		write := true
		reject := func() {
			if counted = found.Rejected < MaxRejectedReports; counted {
				found.Rejected++
			}
			write = counted
		}
		switch {
		case invalid != nil || found.Kind == WindowKindWipe || found.Kind == WindowKindErase || subtle.ConstantTimeCompare([]byte(SecretSHA256(token)), []byte(found.TokenSHA256)) != 1:
			outcome, code = ReportRejectedToken, http.StatusForbidden
			reject()
		case !found.ReportOpen(now):
			outcome, code = ReportRejectedWindow, http.StatusForbidden
			reject()
		case found.BootSHA256 != atStart.BootSHA256 || !eligible:
			outcome, code, counted, write = ReportPhasePending, http.StatusTooEarly, false, false
		case found.Kind == WindowKindBurnIn && found.BurnIn.State == InstallerFailed:
			outcome, code = ReportDuplicate, http.StatusConflict
			found.Duplicates++
		case repeats:
			outcome, write = ReportRepeated, false
		case found.Reported():
			outcome, code = ReportDuplicate, http.StatusConflict
			found.Duplicates++
		default:
			accept()
		}
		return write
	}, func() bool { return code != http.StatusOK })
	switch {
	case errors.Is(err, ErrStoreNotFound) || (err == nil && !pinned):
		return Delivery{}, false
	case err != nil:
		return bootStoreFailed(w, from)
	}
	if counted {
		i.options.Event(map[string]string{"event": name, "window": key, "outcome": outcome, "source": from.String()})
	}
	reply(w, code, map[string]string{"report": outcome})
	return Delivery{Route: route, Source: from.String(), Complete: code == http.StatusOK}, true
}

// decideBurnInStatus answers a burn-in image's status against a window and
// records it, stamped with the endpoint's clock, when it reports true.
// started and running are accepted in that order and running repeats as the
// heartbeat; failed is final, as an installer's is, and every post after the
// verdict is 409.
func decideBurnInStatus(found *Window, body []byte, readErr error, now time.Time) (statusAnswer, bool) {
	status, decodeErr := DecodeBurnInStatus(bytes.NewReader(body))
	burnIn := found.BurnIn
	last := InstallerStatus{State: burnIn.State, Code: burnIn.Code}
	switch {
	case readErr != nil || decodeErr != nil:
		return statusAnswer{code: http.StatusBadRequest, message: "the status does not validate"}, false
	case burnIn.Report != nil:
		return statusAnswer{code: http.StatusConflict, message: "the burn-in has already reported"}, false
	case last.State == InstallerFailed && status.Equal(last):
		return statusAnswer{code: http.StatusNoContent}, false
	case last.State == InstallerFailed:
		return statusAnswer{code: http.StatusConflict, message: "the burn-in's state is final"}, false
	case last.State == BurnInRunning && status.State == InstallerStarted:
		return statusAnswer{code: http.StatusConflict, message: "the burn-in is already running"}, false
	}
	burnIn.State, burnIn.Code, burnIn.LastStatusAt = status.State, status.Code, stamp(now)
	if status.State == BurnInRunning && burnIn.RunStartedAt == nil {
		burnIn.RunStartedAt = stamp(now)
	}
	answer := statusAnswer{code: http.StatusNoContent}
	if !status.Equal(last) {
		answer.event = map[string]string{"event": "burnin-status", "window": found.Key, "state": status.State}
		if status.Code != "" {
			answer.event["code"] = status.Code
		}
	}
	return answer, true
}
