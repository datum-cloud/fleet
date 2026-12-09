package httpsboot

import (
	"bufio"
	"bytes"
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
	// retainedWindows bounds the windows kept after they close or expire,
	// so the worker can still read their status.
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
	// MaxWindows bounds the open windows of both kinds together.
	MaxWindows int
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
		fingerprint, err := RootFingerprint(options.RootPEM)
		if err != nil {
			return err
		}
		if options.MaxWindows < 1 || options.MaxWindows > MaxWindowsLimit {
			return fmt.Errorf("httpsboot: max windows is 1 to %d", MaxWindowsLimit)
		}
		if options.Event == nil {
			options.Event = func(map[string]string) {}
		}
		s.installs = &installs{options: options, root: fingerprint, server: s, windows: map[string]*window{}, byCapability: map[string]*window{}, byBoot: map[string]*window{}}
		return nil
	}
}

type installs struct {
	options InstallOptions
	root    string
	server  *Server

	mu           sync.Mutex
	windows      map[string]*window
	byCapability map[string]*window
	// byBoot holds each window whose boot secret still opens it, under the
	// secret's SHA-256.
	byBoot map[string]*window
	// draining is set once the endpoint is stopping: it opens no new window.
	draining bool
}

type window struct {
	key       string
	device    string
	operation string
	fence     int64
	// source is the one address the window serves and takes reports from.
	// It is unset until the first GET of the window's loader URL, which
	// carries the boot secret, pins it. Nothing else sets it.
	source        netip.Addr
	macs          []string
	fetchExpires  time.Time
	reportExpires time.Time
	request       [sha256.Size]byte
	tokenSHA256   string
	opened        time.Time

	// boot is the boot secret, dropped when the window's fetch ends.
	// bootSHA256 outlives it so the worker can still read it.
	boot       string
	bootSHA256 string

	capability     string
	capabilityHash string
	config         []byte
	configTaken    bool

	closed      bool
	closedAt    time.Time
	reportPhase string
	served      Served
	installer   InstallerStatus
	report      *ReceivedReport
	duplicates  int
	rejected    int

	// kind is WindowKindInstall or WindowKindBurnIn, and image the boot
	// image the window serves. burnIn is set for a burn-in window only.
	kind   string
	image  *Installer
	burnIn *BurnInStatus
}

func (w *window) initrdFile() string {
	if w.kind == WindowKindBurnIn {
		return WindowBurnInInitrd
	}
	return WindowInitrd
}

func (w *window) reported() bool {
	return w.report != nil || (w.burnIn != nil && w.burnIn.Report != nil)
}

func stamp(at time.Time) *time.Time {
	at = at.UTC()
	return &at
}

func (w *window) fetchOpen(now time.Time) bool  { return !w.closed && now.Before(w.fetchExpires) }
func (w *window) reportOpen(now time.Time) bool { return !w.closed && now.Before(w.reportExpires) }

// live windows hold their Device, their MACs and a slot.
func (w *window) live(now time.Time) bool { return w.reportOpen(now) }

// events collects events under the lock and emits them after it.
type pendingEvents []map[string]string

func (e *pendingEvents) add(event map[string]string) { *e = append(*e, event) }

func (i *installs) emit(e *pendingEvents) {
	for _, event := range *e {
		i.options.Event(event)
	}
}

func (i *installs) status(w *window, now time.Time) WindowStatus {
	var report *ReceivedReport
	if w.report != nil {
		copied := *w.report
		report = &copied
	}
	var source string
	if w.source.IsValid() {
		source = w.source.String()
	}
	status := WindowStatus{Instance: i.server.instance, Operation: w.operation, Fence: w.fence, BootSecretSHA256: w.bootSHA256, Source: source, FetchOpen: w.fetchOpen(now), ReportOpen: w.reportOpen(now),
		Closed: w.closed, ReportPhase: w.reportPhase, Served: w.served, Installer: w.installer, Report: report, Duplicates: w.duplicates, Rejected: w.rejected}
	if w.burnIn != nil {
		burnIn := *w.burnIn
		if burnIn.Report != nil {
			verdict := *burnIn.Report
			burnIn.Report = &verdict
		}
		status.Kind, status.BurnIn = WindowKindBurnIn, &burnIn
	}
	return status
}

// opened is the answer to an open: the status and the boot secret.
func (i *installs) opened(w *window, now time.Time) OpenedWindow {
	return OpenedWindow{WindowStatus: i.status(w, now), BootSecret: w.boot}
}

// retireBoot drops a window's boot secret, so it opens nothing again.
func (i *installs) retireBoot(w *window) {
	if w.boot != "" {
		delete(i.byBoot, w.bootSHA256)
		w.boot = ""
	}
}

// retire drops a window's boot secret, capability and config.
func (i *installs) retire(w *window) {
	i.retireBoot(w)
	delete(i.byCapability, w.capabilityHash)
	w.capability, w.capabilityHash, w.config = "", "", nil
}

// sweep drops the config, which carries the report token, and the boot
// secret once a window's fetch has ended, and the capability once it no
// longer holds a slot. The caller holds mu.
func (i *installs) sweep(now time.Time) {
	for _, w := range i.windows {
		if !w.fetchOpen(now) {
			w.config = nil
			i.retireBoot(w)
		}
		if !w.live(now) && w.capabilityHash != "" {
			i.retire(w)
		}
	}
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

// serveEvidence serves the worker's window routes behind the bearer token.
func (i *installs) serveEvidence(w http.ResponseWriter, r *http.Request) {
	if path, closing := strings.CutSuffix(r.URL.Path, closeOwnedSuffix); closing && r.Method == http.MethodPost {
		if key, nested, ok := ParseEvidenceWindowPath(path); ok && !nested {
			var owner DiskBootConfirmation
			if err := decodeStrict(r.Body, 2048, &owner); err != nil {
				http.Error(w, "invalid window owner", http.StatusBadRequest)
				return
			}
			i.close(w, key, &owner)
			return
		}
	}
	if path, confirm := strings.CutSuffix(r.URL.Path, EvidenceDiskBootSuffix); confirm && r.Method == http.MethodPost {
		if key, closing, ok := ParseEvidenceWindowPath(path); ok && !closing {
			i.confirmDiskBoot(w, r, key)
			return
		}
	}
	key, closing, ok := ParseEvidenceWindowPath(r.URL.Path)
	switch {
	case !ok:
		http.NotFound(w, r)
	case closing && r.Method == http.MethodPost:
		i.close(w, key, nil)
	case !closing && r.Method == http.MethodPut:
		i.open(w, r, key)
	case !closing && r.Method == http.MethodGet:
		now := i.server.now()
		i.mu.Lock()
		i.sweep(now)
		found := i.windows[key]
		var status WindowStatus
		if found != nil {
			status = i.status(found, now)
		}
		i.mu.Unlock()
		if found == nil {
			http.NotFound(w, r)
			return
		}
		reply(w, http.StatusOK, status)
	default:
		http.NotFound(w, r)
	}
}

func (i *installs) confirmDiskBoot(w http.ResponseWriter, r *http.Request, key string) {
	var confirm DiskBootConfirmation
	if err := decodeStrict(r.Body, 2048, &confirm); err != nil {
		http.Error(w, "invalid disk boot confirmation", http.StatusBadRequest)
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	found := i.windows[key]
	if found == nil || !found.reportOpen(i.server.now()) || found.reportPhase == "" || found.installer.State != InstallerWritten || confirm.Instance != i.server.instance || confirm.Operation != found.operation || confirm.Fence != found.fence || confirm.BootSecretSHA256 != found.bootSHA256 {
		http.Error(w, "disk boot confirmation does not match a live written window", http.StatusConflict)
		return
	}
	found.reportPhase = ReportPhaseDiskBoot
	w.WriteHeader(http.StatusNoContent)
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
	case request.ReportExpires.After(now.Add(MaxReportWindow + WindowClockSkew)):
		return errors.New("the window's report is longer than a staff installation")
	case request.BurnIn != nil && request.ReportExpires.Before(now.Add(request.BurnIn.Duration()+BurnInWindowMargin)):
		return errors.New("the window's report ends before the burn-in could deliver its verdict")
	}
	return nil
}

func (i *installs) open(w http.ResponseWriter, r *http.Request, key string) {
	request, err := DecodeOpenRequest(http.MaxBytesReader(w, r.Body, MaxBootstrapOpenRequestBytes+1), key)
	if err != nil {
		http.Error(w, "the window request does not validate", http.StatusBadRequest)
		return
	}
	if bootstrap := request.Config.Bootstrap; bootstrap != nil && !bootstrap.Matches() {
		http.Error(w, BootstrapMismatchMessage, http.StatusBadRequest)
		return
	}
	kind, image, trust := request.kind(), i.options.Installer, request.Config.TrustPEM
	if kind == WindowKindBurnIn {
		if image, trust = i.options.BurnIn, request.BurnIn.TrustPEM; image == nil {
			w.Header().Set(RefusalHeader, RefusalNoBurnInImage)
			http.Error(w, "the endpoint serves no burn-in image", http.StatusNotImplemented)
			return
		}
	}
	if fingerprint, err := RootFingerprint([]byte(trust)); err != nil || fingerprint != i.root {
		http.Error(w, "the window config trusts another root", http.StatusBadRequest)
		return
	}
	switch {
	case kind == WindowKindBurnIn && request.ImageDigest != image.Digest:
		w.Header().Set(RefusalHeader, RefusalOtherBurnInImage)
		http.Error(w, "the endpoint serves another burn-in image", http.StatusConflict)
		return
	case kind == WindowKindInstall && request.InstallerDigest != image.Digest:
		w.Header().Set(RefusalHeader, RefusalOtherInstaller)
		http.Error(w, "the endpoint serves another installer", http.StatusConflict)
		return
	}
	capability, err := NewSecret()
	if err != nil {
		http.Error(w, "no capability", http.StatusInternalServerError)
		return
	}
	boot, err := NewSecret()
	if err != nil {
		http.Error(w, "no boot secret", http.StatusInternalServerError)
		return
	}
	var served interface{ Validate() error } = request.Config.WithStatus(i.options.BootAddress, capability)
	if kind == WindowKindBurnIn {
		served = request.BurnIn.WithStatus(i.options.BootAddress, capability)
	}
	if err := served.Validate(); err != nil {
		http.Error(w, "the window config does not name this endpoint", http.StatusBadRequest)
		return
	}
	config, err := json.Marshal(served)
	if err != nil {
		http.Error(w, "the window config does not encode", http.StatusBadRequest)
		return
	}
	canonical, err := json.Marshal(request)
	if err != nil {
		http.Error(w, "the window request does not encode", http.StatusBadRequest)
		return
	}
	digest := sha256.Sum256(canonical)
	now := i.server.now()

	var emitted pendingEvents
	defer i.emit(&emitted)
	i.mu.Lock()
	defer i.mu.Unlock()
	i.sweep(now)
	if existing := i.windows[key]; existing != nil {
		if existing.live(now) && subtle.ConstantTimeCompare(existing.request[:], digest[:]) == 1 {
			reply(w, http.StatusOK, i.opened(existing, now))
			return
		}
		http.Error(w, "the window key is taken", http.StatusConflict)
		return
	}
	// A stopping endpoint opens nothing new: the process that replaces it
	// would not hold the window. The repeat of a live window's open, above,
	// is still answered, because that window is served until it ends.
	if i.draining {
		w.Header().Set(RefusalHeader, RefusalDraining)
		http.Error(w, "the endpoint is stopping and opens no new window", http.StatusServiceUnavailable)
		return
	}
	if err := lifetime(request, now); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	live := 0
	for _, other := range i.windows {
		if !other.live(now) {
			continue
		}
		live++
		if other.device == request.Device || slices.ContainsFunc(request.MACs, func(mac string) bool { return slices.Contains(other.macs, mac) }) {
			http.Error(w, "another window holds the Device or one of the MACs", http.StatusConflict)
			return
		}
	}
	if live >= i.options.MaxWindows {
		http.Error(w, "the endpoint has no room for another window", http.StatusConflict)
		return
	}
	opened := &window{key: key, device: request.Device, operation: request.Operation, fence: request.Fence, macs: slices.Clone(request.MACs),
		fetchExpires: request.FetchExpires, reportExpires: request.ReportExpires, request: digest, tokenSHA256: SecretSHA256(request.reportToken()), opened: now,
		boot: boot, bootSHA256: SecretSHA256(boot), capability: capability, capabilityHash: SecretSHA256(capability), config: config, kind: kind, image: image}
	if kind == WindowKindBurnIn {
		opened.burnIn = &BurnInStatus{}
	}
	i.windows[key] = opened
	if request.RequireDiskBoot {
		opened.reportPhase = ReportPhasePending
	}
	i.byCapability[opened.capabilityHash] = opened
	i.byBoot[opened.bootSHA256] = opened
	i.evict(now)
	event := map[string]string{"event": "window-opened", "window": key, "device": request.Device, "fence": strconv.FormatInt(request.Fence, 10),
		"fetchExpires": request.FetchExpires.UTC().Format(time.RFC3339), "reportExpires": request.ReportExpires.UTC().Format(time.RFC3339)}
	if kind == WindowKindBurnIn {
		event["kind"] = kind
	}
	emitted.add(event)
	reply(w, http.StatusOK, i.opened(opened, now))
}

// evict drops the oldest windows that no longer hold a slot once more than
// retainedWindows of them are kept. The caller holds mu.
func (i *installs) evict(now time.Time) {
	var ended []*window
	for _, w := range i.windows {
		if !w.live(now) {
			ended = append(ended, w)
		}
	}
	if len(ended) <= retainedWindows {
		return
	}
	slices.SortFunc(ended, func(a, b *window) int { return a.opened.Compare(b.opened) })
	for _, w := range ended[:len(ended)-retainedWindows] {
		i.retire(w)
		delete(i.windows, w.key)
	}
}

func (i *installs) close(w http.ResponseWriter, key string, owner *DiskBootConfirmation) {
	var emitted pendingEvents
	i.mu.Lock()
	found := i.windows[key]
	if (owner == nil && found != nil && found.reportPhase != "") || (owner != nil && (found == nil || owner.Instance != i.server.instance || owner.Operation != found.operation || owner.Fence != found.fence || owner.BootSecretSHA256 != found.bootSHA256)) {
		i.mu.Unlock()
		http.Error(w, "window ownership mismatch", http.StatusConflict)
		return
	}
	if found != nil && !found.closed {
		found.closed, found.closedAt = true, i.server.now()
		i.retire(found)
		emitted.add(map[string]string{"event": "window-closed", "window": key, "device": found.device})
	}
	i.mu.Unlock()
	i.emit(&emitted)
	w.WriteHeader(http.StatusNoContent)
}

// serveBoot answers the install routes on the boot port. It writes nothing and returns false when no window
// answers, so the caller answers 404 exactly as it does for an unknown path.
func (i *installs) serveBoot(w http.ResponseWriter, r *http.Request, from netip.Addr) (Delivery, bool) {
	if secret, ok := ParseBootSecretPath(r.URL.Path); ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return i.loader(w, from, secret, r.Method == http.MethodHead)
	}
	if mac, ok := ParseNextPath(r.URL.Path); ok && r.Method == http.MethodGet {
		return i.next(w, from, mac)
	}
	if capability, file, ok := ParseWindowPath(r.URL.Path); ok {
		switch {
		case file == WindowStatusFile && r.Method == http.MethodPost:
			return i.installerStatus(w, r, from, capability)
		case file != WindowStatusFile && r.Method == http.MethodGet:
			return i.file(w, from, capability, file)
		}
		return Delivery{}, false
	}
	if key, ok := ParseReportPath(r.URL.Path); ok && r.Method == http.MethodPost {
		return i.report(w, r, from, key)
	}
	return Delivery{}, false
}

// loader serves the loader from a window's boot secret URL, the URL the
// worker armed the server's BMC with. A GET is the only request that pins a
// window: it binds an unpinned window whose fetch is open to from, under mu,
// so of two sources presenting the same secret at once exactly one is pinned
// and the other is answered as an unknown path. A window already pinned to
// from is served again, for firmware that retries. A HEAD, which firmware
// may send for the size first, is answered for the same sources and pins
// nothing. An unknown secret and a window pinned to another source return
// false with nothing written; so does a window that closed or whose fetch
// ended, because close and sweep retire its secret.
func (i *installs) loader(w http.ResponseWriter, from netip.Addr, secret string, head bool) (Delivery, bool) {
	now := i.server.now()
	var emitted pendingEvents
	i.mu.Lock()
	i.sweep(now)
	found := i.byBoot[SecretSHA256(secret)]
	if found == nil || subtle.ConstantTimeCompare([]byte(found.boot), []byte(secret)) != 1 || (found.source.IsValid() && found.source != from) {
		i.mu.Unlock()
		return Delivery{}, false
	}
	if !head && !found.source.IsValid() {
		found.source = from
		emitted.add(map[string]string{"event": "window-pinned", "window": found.key, "device": found.device, "source": from.String()})
	}
	i.mu.Unlock()
	i.emit(&emitted)
	loader := i.server.loader
	w.Header().Set("Content-Type", "application/efi")
	w.Header().Set("Content-Length", strconv.Itoa(len(loader)))
	if head {
		w.WriteHeader(http.StatusOK)
		return Delivery{Route: RouteWindowLoaderHead, Source: from.String()}, true
	}
	n, err := w.Write(loader)
	complete := err == nil && n == len(loader)
	if complete {
		i.mu.Lock()
		found.served.Loader = true
		i.mu.Unlock()
	}
	return Delivery{Route: RouteWindowLoader, Source: from.String(), Bytes: int64(n), Complete: complete}, true
}

// pinnedTo reports whether a window is pinned to from. An unpinned window is
// pinned to nobody. The caller holds mu.
func (w *window) pinnedTo(from netip.Addr) bool { return w.source.IsValid() && w.source == from }

// next answers the loader's chain request with the window's script. It
// never pins: it matches only a window already pinned to from whose MACs
// hold mac, so a caller that only knows or guesses a MAC learns nothing and
// changes nothing.
func (i *installs) next(w http.ResponseWriter, from netip.Addr, mac string) (Delivery, bool) {
	now := i.server.now()
	i.mu.Lock()
	i.sweep(now)
	var found *window
	for _, candidate := range i.windows {
		if candidate.fetchOpen(now) && candidate.pinnedTo(from) && slices.Contains(candidate.macs, mac) {
			found = candidate
			break
		}
	}
	if found == nil {
		i.mu.Unlock()
		return Delivery{}, false
	}
	script := NextScript(i.options.BootAddress, found.capability, mac)
	if found.kind == WindowKindBurnIn {
		script = BurnInNextScript(i.options.BootAddress, found.capability, mac)
	}
	i.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Length", strconv.Itoa(len(script)))
	n, err := w.Write(script)
	complete := err == nil && n == len(script)
	if complete {
		i.mu.Lock()
		found.served.Script = true
		i.mu.Unlock()
	}
	return Delivery{Route: RouteNext, Source: from.String(), MAC: mac, Bytes: int64(n), Complete: complete}, true
}

// byCapabilityFrom returns the window a capability opens for the source the
// window is pinned to. It never pins. The caller holds mu.
func (i *installs) byCapabilityFrom(capability string, from netip.Addr) *window {
	found := i.byCapability[SecretSHA256(capability)]
	if found == nil || subtle.ConstantTimeCompare([]byte(found.capability), []byte(capability)) != 1 || !found.pinnedTo(from) {
		return nil
	}
	return found
}

// file serves a window file. served.config means the config was written to
// the socket, not that the installer received it: a transfer that fails
// partway still uses the config up, the installer then has no status URL,
// and the worker fails the install when the fetch window ends.
func (i *installs) file(w http.ResponseWriter, from netip.Addr, capability, file string) (Delivery, bool) {
	now := i.server.now()
	var emitted pendingEvents
	i.mu.Lock()
	i.sweep(now)
	found := i.byCapabilityFrom(capability, from)
	if found == nil || !found.fetchOpen(now) {
		i.mu.Unlock()
		return Delivery{}, false
	}
	var config []byte
	var installer *InstallerFile
	var route, contentType string
	routes := [3]string{RouteInstallKernel, RouteInstallInitrd, RouteInstallConfig}
	if found.kind == WindowKindBurnIn {
		routes = [3]string{RouteBurnInKernel, RouteBurnInInitrd, RouteBurnInConfig}
	}
	initrd := found.initrdFile()
	switch file {
	default:
		i.mu.Unlock()
		return Delivery{}, false
	case WindowKernel:
		installer, route, contentType = found.image.Kernel, routes[0], "application/octet-stream"
	case initrd:
		installer, route, contentType = found.image.Initrd, routes[1], "application/octet-stream"
	case WindowConfig:
		route, contentType = routes[2], "application/json"
		if found.configTaken {
			i.mu.Unlock()
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusGone)
			return Delivery{Route: route, Source: from.String()}, true
		}
		config, found.config, found.configTaken = found.config, nil, true
		emitted.add(map[string]string{"event": "config-served", "window": found.key})
	}
	i.mu.Unlock()
	i.emit(&emitted)

	var n int64
	var err error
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
		i.mu.Lock()
		switch file {
		case WindowKernel:
			found.served.Vmlinuz = true
		case initrd:
			found.served.Initrd = true
		case WindowConfig:
			found.served.Config = true
		}
		i.mu.Unlock()
	}
	return Delivery{Route: route, Source: from.String(), Bytes: n, Complete: complete}, true
}

func terminal(state string) bool { return state == InstallerWritten || state == InstallerFailed }

// installerStatus takes the installer's state while the report window is
// open: writing the image can outlast the fetch window, and the capability
// and the source still authenticate the post. written and failed are
// final: an identical repeat is accepted, any other post is 409, and so is
// every post once the installed OS has reported.
func (i *installs) installerStatus(w http.ResponseWriter, r *http.Request, from netip.Addr, capability string) (Delivery, bool) {
	body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxInstallerStatusBytes+1))
	now := i.server.now()
	var emitted pendingEvents
	defer i.emit(&emitted)
	i.mu.Lock()
	defer i.mu.Unlock()
	i.sweep(now)
	found := i.byCapabilityFrom(capability, from)
	if found == nil || !found.reportOpen(now) {
		return Delivery{}, false
	}
	if found.kind == WindowKindBurnIn {
		status, decodeErr := DecodeBurnInStatus(bytes.NewReader(body))
		return i.burnInStatus(w, found, from, status, errors.Join(readErr, decodeErr), now, &emitted), true
	}
	status, decodeErr := DecodeInstallerStatus(bytes.NewReader(body))
	refused := Delivery{Route: RouteInstallStatus, Source: from.String()}
	switch {
	case readErr != nil || decodeErr != nil:
		http.Error(w, "the status does not validate", http.StatusBadRequest)
		return refused, true
	case found.report != nil:
		http.Error(w, "the installed OS has already reported", http.StatusConflict)
		return refused, true
	case terminal(found.installer.State) && status == found.installer:
		w.WriteHeader(http.StatusNoContent)
		return Delivery{Route: RouteInstallStatus, Source: from.String(), Complete: true}, true
	case terminal(found.installer.State):
		http.Error(w, "the installer's state is final", http.StatusConflict)
		return refused, true
	}
	found.installer = status
	event := map[string]string{"event": "installer-status", "window": found.key, "state": status.State}
	if status.Code != "" {
		event["code"] = status.Code
	}
	emitted.add(event)
	w.WriteHeader(http.StatusNoContent)
	return Delivery{Route: RouteInstallStatus, Source: from.String(), Complete: true}, true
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
func (i *installs) report(w http.ResponseWriter, r *http.Request, from netip.Addr, key string) (Delivery, bool) {
	i.mu.Lock()
	atStart := i.windows[key]
	eligible := atStart != nil && atStart.reportPhase != ReportPhasePending
	i.mu.Unlock()
	body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, max(MaxInstallReportBytes, MaxBurnInReportBytes)+1))
	now := i.server.now()
	var emitted pendingEvents
	defer i.emit(&emitted)
	i.mu.Lock()
	defer i.mu.Unlock()
	i.sweep(now)
	found := i.windows[key]
	if found == nil || !found.pinnedTo(from) {
		return Delivery{}, false
	}
	// token is the report's token, repeats whether it says what the accepted
	// report said, and accept records it as the accepted one.
	var token string
	var repeats bool
	var accept func()
	route, name := RouteReport, "install-report"
	if found.kind == WindowKindBurnIn {
		route, name = RouteBurnInReport, "burnin-report"
		report, err := DecodeBurnInReport(bytes.NewReader(body))
		readErr = errors.Join(readErr, err)
		token, repeats = report.Token, found.burnIn.Report != nil && report.Verdict() == *found.burnIn.Report
		accept = func() {
			verdict := report.Verdict()
			found.burnIn.Report, found.burnIn.ReportReceivedAt, found.burnIn.From = &verdict, stamp(now), from.String()
		}
	} else {
		report, err := DecodeInstallReport(bytes.NewReader(body))
		readErr = errors.Join(readErr, err)
		token, repeats = report.Token, found.report != nil && sameInstall(report, *found.report)
		accept = func() {
			received := report.Received(from, now)
			found.report = &received
		}
	}
	outcome, code, counted := ReportAccepted, http.StatusOK, true
	reject := func() {
		if counted = found.rejected < MaxRejectedReports; counted {
			found.rejected++
		}
	}
	switch {
	case readErr != nil || subtle.ConstantTimeCompare([]byte(SecretSHA256(token)), []byte(found.tokenSHA256)) != 1:
		outcome, code = ReportRejectedToken, http.StatusForbidden
		reject()
	case !found.reportOpen(now):
		outcome, code = ReportRejectedWindow, http.StatusForbidden
		reject()
	case found != atStart || !eligible:
		outcome, code, counted = ReportPhasePending, http.StatusTooEarly, false
	case found.kind == WindowKindBurnIn && found.burnIn.State == InstallerFailed:
		outcome, code = ReportDuplicate, http.StatusConflict
		found.duplicates++
	case repeats:
		outcome = ReportRepeated
	case found.reported():
		outcome, code = ReportDuplicate, http.StatusConflict
		found.duplicates++
	default:
		accept()
	}
	if counted {
		emitted.add(map[string]string{"event": name, "window": key, "outcome": outcome, "source": from.String()})
	}
	reply(w, code, map[string]string{"report": outcome})
	return Delivery{Route: route, Source: from.String(), Complete: code == http.StatusOK}, true
}

// burnInStatus takes the burn-in image's state and stamps it with the
// endpoint's clock. started and running are accepted in that order and
// running repeats as the heartbeat; failed is final, as an installer's is,
// and every post after the verdict is 409. The caller holds mu.
func (i *installs) burnInStatus(w http.ResponseWriter, found *window, from netip.Addr, status InstallerStatus, decodeErr error, now time.Time, emitted *pendingEvents) Delivery {
	refused := Delivery{Route: RouteBurnInStatus, Source: from.String()}
	accepted := Delivery{Route: RouteBurnInStatus, Source: from.String(), Complete: true}
	burnIn := found.burnIn
	last := InstallerStatus{State: burnIn.State, Code: burnIn.Code}
	switch {
	case decodeErr != nil:
		http.Error(w, "the status does not validate", http.StatusBadRequest)
		return refused
	case burnIn.Report != nil:
		http.Error(w, "the burn-in has already reported", http.StatusConflict)
		return refused
	case last.State == InstallerFailed && status == last:
		w.WriteHeader(http.StatusNoContent)
		return accepted
	case last.State == InstallerFailed:
		http.Error(w, "the burn-in's state is final", http.StatusConflict)
		return refused
	case last.State == BurnInRunning && status.State == InstallerStarted:
		http.Error(w, "the burn-in is already running", http.StatusConflict)
		return refused
	}
	burnIn.State, burnIn.Code, burnIn.LastStatusAt = status.State, status.Code, stamp(now)
	if status.State == BurnInRunning && burnIn.RunStartedAt == nil {
		burnIn.RunStartedAt = stamp(now)
	}
	if status != last {
		event := map[string]string{"event": "burnin-status", "window": found.key, "state": status.State}
		if status.Code != "" {
			event["code"] = status.Code
		}
		emitted.add(event)
	}
	w.WriteHeader(http.StatusNoContent)
	return accepted
}
