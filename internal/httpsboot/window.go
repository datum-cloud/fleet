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
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Installer file names under the endpoint's installer directory.
const (
	InstallerKernelFile = WindowKernel
	InstallerInitrdFile = WindowInitrd
	InstallerSumsFile   = "SHA256SUMS"
)

// Delivery routes of the install windows on the boot port.
const (
	RouteNext          = "next"
	RouteInstallKernel = "install-kernel"
	RouteInstallInitrd = "install-initrd"
	RouteInstallConfig = "install-config"
	RouteInstallStatus = "install-status"
	RouteReport        = "report"
)

const (
	// MaxWindowsLimit bounds -max-windows.
	MaxWindowsLimit = 64
	// retainedWindows bounds the windows kept after they close or expire,
	// so the worker can still read their status.
	retainedWindows = 64
	// installerWriteTimeout replaces the boot listener's deadlines for the
	// kernel and initrd, so they cover the next script's initrd --timeout.
	installerWriteTimeout = 16 * time.Minute
)

var sumsLine = regexp.MustCompile(`^([0-9a-f]{64}) [ *]([A-Za-z0-9._-]+)$`)

// Installer is the installer kernel and initrd the endpoint serves, and the
// digest of the SHA256SUMS that lists them.
type Installer struct {
	Kernel []byte
	Initrd []byte
	Digest string
}

// LoadInstaller reads dir/SHA256SUMS, refuses it unless its sha256 is
// wantDigest and it lists exactly the kernel and the initrd, and refuses
// either file unless it has its listed sha256.
func LoadInstaller(dir, wantDigest string) (*Installer, error) {
	if !validDigest(wantDigest) {
		return nil, errors.New("httpsboot: the installer digest is not sha256:<hex>")
	}
	sums, err := os.ReadFile(filepath.Join(dir, InstallerSumsFile))
	if err != nil {
		return nil, errors.New("httpsboot: the installer " + InstallerSumsFile + " is unreadable")
	}
	sum := sha256.Sum256(sums)
	if "sha256:"+hex.EncodeToString(sum[:]) != wantDigest {
		return nil, errors.New("httpsboot: the installer " + InstallerSumsFile + " does not have the pinned digest")
	}
	listed := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		match := sumsLine.FindStringSubmatch(scanner.Text())
		if match == nil {
			return nil, errors.New("httpsboot: the installer " + InstallerSumsFile + " has a malformed line")
		}
		if _, dup := listed[match[2]]; dup {
			return nil, errors.New("httpsboot: the installer " + InstallerSumsFile + " lists a file twice")
		}
		listed[match[2]] = match[1]
	}
	if len(listed) != 2 || listed[InstallerKernelFile] == "" || listed[InstallerInitrdFile] == "" {
		return nil, fmt.Errorf("httpsboot: the installer %s must list exactly %s and %s", InstallerSumsFile, InstallerKernelFile, InstallerInitrdFile)
	}
	read := func(name string) ([]byte, error) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(data) == 0 {
			return nil, errors.New("httpsboot: the installer " + name + " is unreadable or empty")
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != listed[name] {
			return nil, errors.New("httpsboot: the installer " + name + " does not match " + InstallerSumsFile)
		}
		return data, nil
	}
	kernel, err := read(InstallerKernelFile)
	if err != nil {
		return nil, err
	}
	initrd, err := read(InstallerInitrdFile)
	if err != nil {
		return nil, err
	}
	return &Installer{Kernel: kernel, Initrd: initrd, Digest: wantDigest}, nil
}

// InstallOptions turn on install windows.
type InstallOptions struct {
	// BootAddress is the address firmware is armed with; the next script,
	// the status URL and the report URL all name it.
	BootAddress netip.Addr
	// RootPEM is the root built into the loader. A window's config must
	// carry the same root.
	RootPEM    []byte
	Installer  *Installer
	MaxWindows int
	// Event receives window lifecycle events. They never carry a
	// capability, a token or a config.
	Event func(map[string]string)
}

// WithInstalls serves install windows next to the diagnostic.
func WithInstalls(options InstallOptions) Option {
	return func(s *Server) error {
		if !options.BootAddress.Is4() || options.BootAddress.IsUnspecified() || options.BootAddress.IsLoopback() {
			return errors.New("httpsboot: installs need an IPv4 boot address")
		}
		if options.Installer == nil || len(options.Installer.Kernel) == 0 || len(options.Installer.Initrd) == 0 || !validDigest(options.Installer.Digest) {
			return errors.New("httpsboot: installs need a loaded installer")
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
		s.installs = &installs{options: options, root: fingerprint, server: s, windows: map[string]*window{}, byCapability: map[string]*window{}}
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
}

type window struct {
	key           string
	device        string
	operation     string
	fence         int64
	source        netip.Addr
	macs          []string
	fetchExpires  time.Time
	reportExpires time.Time
	request       [sha256.Size]byte
	tokenSHA256   string
	opened        time.Time

	capability     string
	capabilityHash string
	config         []byte
	configTaken    bool

	closed     bool
	served     Served
	installer  InstallerStatus
	report     *ReceivedReport
	duplicates int
	rejected   int
}

func (w *window) fetchOpen(now time.Time) bool  { return !w.closed && now.Before(w.fetchExpires) }
func (w *window) reportOpen(now time.Time) bool { return !w.closed && now.Before(w.reportExpires) }

// live windows hold their source, Device and a slot.
func (w *window) live(now time.Time) bool { return w.reportOpen(now) }

func (i *installs) status(w *window, now time.Time) WindowStatus {
	var report *ReceivedReport
	if w.report != nil {
		copied := *w.report
		report = &copied
	}
	return WindowStatus{Instance: i.server.instance, Operation: w.operation, Fence: w.fence, FetchOpen: w.fetchOpen(now), ReportOpen: w.reportOpen(now),
		Closed: w.closed, Served: w.served, Installer: w.installer, Report: report, Duplicates: w.duplicates, Rejected: w.rejected}
}

// retire drops a window's capability and config.
func (i *installs) retire(w *window) {
	delete(i.byCapability, w.capabilityHash)
	w.capability, w.capabilityHash, w.config = "", "", nil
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
	key, closing, ok := ParseEvidenceWindowPath(r.URL.Path)
	switch {
	case !ok:
		http.NotFound(w, r)
	case closing && r.Method == http.MethodPost:
		i.close(w, key)
	case !closing && r.Method == http.MethodPut:
		i.open(w, r, key)
	case !closing && r.Method == http.MethodGet:
		i.mu.Lock()
		found := i.windows[key]
		var status WindowStatus
		if found != nil {
			status = i.status(found, i.server.now())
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

func (i *installs) open(w http.ResponseWriter, r *http.Request, key string) {
	request, err := DecodeOpenRequest(http.MaxBytesReader(w, r.Body, MaxOpenRequestBytes+1), key)
	if err != nil {
		http.Error(w, "the window request does not validate", http.StatusBadRequest)
		return
	}
	if fingerprint, err := RootFingerprint([]byte(request.Config.TrustPEM)); err != nil || fingerprint != i.root {
		http.Error(w, "the window config trusts another root", http.StatusBadRequest)
		return
	}
	if request.InstallerDigest != i.options.Installer.Digest {
		http.Error(w, "the endpoint serves another installer", http.StatusConflict)
		return
	}
	source := netip.MustParseAddr(request.Source)
	if !i.server.allowed[source] {
		http.Error(w, "the endpoint does not serve the window's source", http.StatusConflict)
		return
	}
	capability, err := NewSecret()
	if err != nil {
		http.Error(w, "no capability", http.StatusInternalServerError)
		return
	}
	served := request.Config.WithStatus(i.options.BootAddress, capability)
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

	i.mu.Lock()
	defer i.mu.Unlock()
	if existing := i.windows[key]; existing != nil {
		if existing.live(now) && subtle.ConstantTimeCompare(existing.request[:], digest[:]) == 1 {
			reply(w, http.StatusOK, i.status(existing, now))
			return
		}
		http.Error(w, "the window key is taken", http.StatusConflict)
		return
	}
	if !now.Before(request.FetchExpires) {
		http.Error(w, "the window's fetch has already ended", http.StatusBadRequest)
		return
	}
	live := 0
	for _, other := range i.windows {
		if !other.live(now) {
			continue
		}
		live++
		if other.source == source || other.device == request.Device {
			http.Error(w, "another window holds the source or the Device", http.StatusConflict)
			return
		}
	}
	if live >= i.options.MaxWindows {
		http.Error(w, "the endpoint has no room for another window", http.StatusConflict)
		return
	}
	opened := &window{key: key, device: request.Device, operation: request.Operation, fence: request.Fence, source: source, macs: slices.Clone(request.MACs),
		fetchExpires: request.FetchExpires, reportExpires: request.ReportExpires, request: digest, tokenSHA256: SecretSHA256(request.Config.Report.Token), opened: now,
		capability: capability, capabilityHash: SecretSHA256(capability), config: config}
	i.windows[key] = opened
	i.byCapability[opened.capabilityHash] = opened
	i.evict(now)
	i.options.Event(map[string]string{"event": "window-opened", "window": key, "device": request.Device, "fence": strconv.FormatInt(request.Fence, 10), "source": request.Source,
		"fetchExpires": request.FetchExpires.UTC().Format(time.RFC3339), "reportExpires": request.ReportExpires.UTC().Format(time.RFC3339)})
	reply(w, http.StatusOK, i.status(opened, now))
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

func (i *installs) close(w http.ResponseWriter, key string) {
	i.mu.Lock()
	if found := i.windows[key]; found != nil && !found.closed {
		found.closed = true
		i.retire(found)
		i.options.Event(map[string]string{"event": "window-closed", "window": key, "device": found.device})
	}
	i.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// serveBoot answers the install routes on the boot port for a request from
// an allowed source. It writes nothing and returns false when no window
// answers, so the caller answers 404 exactly as the diagnostic does.
func (i *installs) serveBoot(w http.ResponseWriter, r *http.Request, from netip.Addr) (Delivery, bool) {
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

func (i *installs) next(w http.ResponseWriter, from netip.Addr, mac string) (Delivery, bool) {
	now := i.server.now()
	i.mu.Lock()
	var found *window
	for _, candidate := range i.windows {
		if candidate.source == from && candidate.fetchOpen(now) && slices.Contains(candidate.macs, mac) {
			found = candidate
			break
		}
	}
	if found == nil {
		i.mu.Unlock()
		return Delivery{}, false
	}
	script := NextScript(i.options.BootAddress, found.capability, mac)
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

// byCapabilityFrom returns the window a capability opens for a source. The
// caller holds mu.
func (i *installs) byCapabilityFrom(capability string, from netip.Addr) *window {
	found := i.byCapability[SecretSHA256(capability)]
	if found == nil || found.source != from || subtle.ConstantTimeCompare([]byte(found.capability), []byte(capability)) != 1 {
		return nil
	}
	return found
}

func (i *installs) file(w http.ResponseWriter, from netip.Addr, capability, file string) (Delivery, bool) {
	now := i.server.now()
	i.mu.Lock()
	found := i.byCapabilityFrom(capability, from)
	if found == nil || !found.fetchOpen(now) {
		i.mu.Unlock()
		return Delivery{}, false
	}
	var body []byte
	var route, contentType string
	switch file {
	case WindowKernel:
		body, route, contentType = i.options.Installer.Kernel, RouteInstallKernel, "application/octet-stream"
	case WindowInitrd:
		body, route, contentType = i.options.Installer.Initrd, RouteInstallInitrd, "application/octet-stream"
	case WindowConfig:
		route, contentType = RouteInstallConfig, "application/json"
		if found.configTaken {
			i.mu.Unlock()
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusGone)
			return Delivery{Route: route, Source: from.String()}, true
		}
		body, found.config, found.configTaken = found.config, nil, true
		i.options.Event(map[string]string{"event": "config-served", "window": found.key})
	}
	i.mu.Unlock()
	if file != WindowConfig {
		controller := http.NewResponseController(w)
		controller.SetReadDeadline(time.Now().Add(installerWriteTimeout))
		controller.SetWriteDeadline(time.Now().Add(installerWriteTimeout))
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	n, err := w.Write(body)
	complete := err == nil && n == len(body)
	if complete {
		i.mu.Lock()
		switch file {
		case WindowKernel:
			found.served.Vmlinuz = true
		case WindowInitrd:
			found.served.Initrd = true
		case WindowConfig:
			found.served.Config = true
		}
		i.mu.Unlock()
	}
	return Delivery{Route: route, Source: from.String(), Bytes: int64(n), Complete: complete}, true
}

// installerStatus takes the installer's state while the report window is
// open: writing the image can outlast the fetch window, and the capability
// and the source still authenticate the post.
func (i *installs) installerStatus(w http.ResponseWriter, r *http.Request, from netip.Addr, capability string) (Delivery, bool) {
	status, decodeErr := DecodeInstallerStatus(http.MaxBytesReader(w, r.Body, MaxInstallerStatusBytes+1))
	now := i.server.now()
	i.mu.Lock()
	defer i.mu.Unlock()
	found := i.byCapabilityFrom(capability, from)
	if found == nil || !found.reportOpen(now) {
		return Delivery{}, false
	}
	if decodeErr != nil {
		http.Error(w, "the status does not validate", http.StatusBadRequest)
		return Delivery{Route: RouteInstallStatus, Source: from.String()}, true
	}
	found.installer = status
	event := map[string]string{"event": "installer-status", "window": found.key, "state": status.State}
	if status.Code != "" {
		event["code"] = status.Code
	}
	i.options.Event(event)
	w.WriteHeader(http.StatusNoContent)
	return Delivery{Route: RouteInstallStatus, Source: from.String(), Complete: true}, true
}

// report takes the installed OS's first-boot report. The source is checked
// first, so a report from elsewhere is refused for where it came from,
// whatever token it carries. The token is compared by its SHA-256 in
// constant time and never recorded.
func (i *installs) report(w http.ResponseWriter, r *http.Request, from netip.Addr, key string) (Delivery, bool) {
	report, decodeErr := DecodeInstallReport(http.MaxBytesReader(w, r.Body, MaxInstallReportBytes+1))
	now := i.server.now()
	i.mu.Lock()
	defer i.mu.Unlock()
	found := i.windows[key]
	if found == nil {
		return Delivery{}, false
	}
	outcome, code := ReportAccepted, http.StatusOK
	switch {
	case found.source != from:
		outcome, code = ReportRejectedSource, http.StatusForbidden
		found.rejected++
	case decodeErr != nil || subtle.ConstantTimeCompare([]byte(SecretSHA256(report.Token)), []byte(found.tokenSHA256)) != 1:
		outcome, code = ReportRejectedToken, http.StatusForbidden
		found.rejected++
	case !found.reportOpen(now):
		outcome, code = ReportRejectedWindow, http.StatusForbidden
		found.rejected++
	case found.report != nil && report.Repeats(*found.report):
		outcome = ReportRepeated
	case found.report != nil:
		outcome, code = ReportDuplicate, http.StatusConflict
		found.duplicates++
	default:
		received := report.Received(from, now)
		found.report = &received
	}
	i.options.Event(map[string]string{"event": "install-report", "window": key, "outcome": outcome, "source": from.String()})
	reply(w, code, map[string]string{"report": outcome})
	return Delivery{Route: RouteReport, Source: from.String(), Complete: code == http.StatusOK}, true
}
