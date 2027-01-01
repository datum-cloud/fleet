package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
)

const (
	installSerial    = "NVME-TARGET-01"
	installImageURL  = "https://cloud.debian.example/debian-12-generic-amd64.raw"
	installImageHex  = "5555555555555555555555555555555555555555555555555555555555555555"
	installInstaller = "sha256:6666666666666666666666666666666666666666666666666666666666666666"
	// installRelease identifies the image an installation names. It is not
	// the digest of any installer.
	installRelease = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
	installBootID  = "11111111-2222-4333-8444-555555555555"
)

var (
	installSource  = netip.MustParseAddr("192.0.2.22")
	installBootURL = httpsboot.BootURL{URL: diagURL, Addr: netip.MustParseAddr("192.0.2.200")}
)

// fakeEndpoint is the central boot endpoint's evidence port: it keeps
// windows as the real endpoint does and lets the test play the firmware,
// the installer and the installed OS against them.
type fakeEndpoint struct {
	longSecrets bool
	mu          sync.Mutex
	loader      string
	installer   string
	// burnIn is the digest of the burn-in image the endpoint serves; empty,
	// it serves none.
	burnIn   string
	windows  map[string]*httpsboot.WindowStatus
	requests map[string]httpsboot.OpenRequest
	secrets  map[string]string
	// openSecret, when set, replaces the boot secret an open answers with.
	openSecret *string
	opens      int
	closes     int
	// ownedCloses counts the closes that named the window's owner.
	ownedCloses int
	openErr     error
	unreachable bool
	// unavailable is how many more window reads, and unavailableOpens how
	// many more opens, answer httpsboot.ErrEndpointUnavailable, as an
	// endpoint process that is being replaced does, before the endpoint
	// answers again.
	unavailable, unavailableOpens int
	// otherImageOpens is how many more opens, after those, are answered by a
	// process that serves another installer than the request names.
	otherImageOpens int
	// earlierLoaders and earlierInstallers are the digests of the earlier
	// generations the endpoint holds next to loader and installer.
	// otherLoaderReads is how many loader reads are first answered by a
	// process that holds no such loader.
	earlierLoaders, earlierInstallers []string
	otherLoaderReads                  int
	// away is how many more calls of each kind answer
	// httpsboot.ErrEndpointUnavailable before the endpoint looks at them:
	// awayLoader, awayConfirm, awayClose and awayOwnedClose. lostAnswers is
	// how many more of each the endpoint applies and then answers so, as a
	// connection reset after the request arrived does. applied counts the
	// calls of each kind the endpoint applied.
	away, lostAnswers, applied map[string]int
	// onAway runs after each call the endpoint was away for, with how many
	// of that kind it has now been away for. It runs with mu held.
	onAway  func(call string, asked int)
	awayFor map[string]int
	// behindCloses is how many more reads of a closed window answer as a
	// process that has not seen the close yet does.
	behindCloses int
	// olderStatus makes the endpoint a build that does not report
	// configTaken.
	olderStatus bool
	// onConfirm runs once a disk boot confirmation was applied.
	onConfirm func()
	// dropOpen applies the open and then answers with an error, as a lost
	// response would.
	dropOpen bool
	// servedLoader is the loader a process that does not hold the window's
	// served in its place, and servedRoot and servedAddress the scope the
	// window's status reports with it.
	servedLoader, servedRoot, servedAddress string
	// olderBuild makes every loader read reach a process whose build has no
	// loaders route, and olderLoaderReads only that many of the next ones.
	olderBuild       bool
	olderLoaderReads int
	// afterOpen runs after an open the endpoint applied, answered or not.
	afterOpen func()
	// windowErr is what a window read answers instead of the window.
	windowErr error
	// windowReads counts window reads; from the read after failWindowAfter
	// of them, when it is set, every read fails.
	windowReads     int
	failWindowAfter int
	// reads counts window reads, and onRead runs before each is answered.
	reads  int
	onRead func(read int)
	// onAnswer runs with each window status before the caller gets it, under
	// the lock.
	onAnswer func(httpsboot.WindowStatus)
	// closeFailures is how many closes fail before one applies.
	closeFailures     int
	lostDiskBootReply bool
	grants            []httpsboot.EraseAuthorization
	// onClose runs before each close is answered.
	onClose func()
}

// The calls a fakeEndpoint can be away for.
const (
	awayLoader     = "loader"
	awayConfirm    = "confirm"
	awayClose      = "close"
	awayOwnedClose = "close-owned"
)

// isAway reports whether the endpoint is away for this call. The caller
// holds mu.
func (e *fakeEndpoint) isAway(call string) bool {
	if e.away[call] > 0 {
		e.away[call]--
		if e.onAway != nil {
			if e.awayFor == nil {
				e.awayFor = map[string]int{}
			}
			e.awayFor[call]++
			e.onAway(call, e.awayFor[call])
		}
		return true
	}
	return false
}

// answered counts a call the endpoint applied and returns the error it is
// answered with: none, or unavailable when its answer is lost. The caller
// holds mu.
func (e *fakeEndpoint) answered(call string) error {
	e.applied[call]++
	if e.lostAnswers[call] > 0 {
		e.lostAnswers[call]--
		return httpsboot.ErrEndpointUnavailable
	}
	return nil
}

// fakeOtherImage is what the evidence client returns for an open that a
// process with another installer answered.
var fakeOtherImage = fmt.Errorf("%w: %w", httpsboot.ErrEndpointUnavailable, httpsboot.ErrInstallerImage)

// fakeOlderEndpoint is the answer of a process whose build has no loaders
// route.
var fakeOlderEndpoint = fmt.Errorf("%w: %w", httpsboot.ErrEndpointUnavailable, httpsboot.ErrOlderEndpoint)

// fakeOtherLoader is the answer of a process that holds no such loader.
var fakeOtherLoader = fmt.Errorf("%w: %w", httpsboot.ErrEndpointUnavailable, httpsboot.ErrLoaderImage)

func newFakeEndpoint() *fakeEndpoint {
	return &fakeEndpoint{away: map[string]int{}, lostAnswers: map[string]int{}, applied: map[string]int{}, loader: diagLoader, installer: installInstaller, windows: map[string]*httpsboot.WindowStatus{}, requests: map[string]httpsboot.OpenRequest{}, secrets: map[string]string{}}
}

// bootSecret is the boot secret the endpoint minted for a window.
func (e *fakeEndpoint) bootSecret(key string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.secrets[key]
}

// fetchLoader plays the server's firmware fetching uri: the endpoint pins
// the window whose loader URL it is to from, as the real endpoint does, and
// reports whether it served the loader.
func (e *fakeEndpoint) fetchLoader(uri string, from netip.Addr) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, secret := range e.secrets {
		status := e.windows[key]
		if uri != installBootURL.WindowURL(secret) || status == nil || status.Closed || !status.FetchOpen || (status.Source != "" && status.Source != from.String()) {
			continue
		}
		status.Source, status.Served.Loader = from.String(), true
		return true
	}
	return false
}

// BurnInDigest answers with the fake's burn-in image.
func (e *fakeEndpoint) BurnInDigest(context.Context) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unreachable {
		return "", errors.New("unreachable")
	}
	return e.burnIn, nil
}

// HoldsLoader answers for the loaders the fake holds: loader, and
// earlierLoaders for the generations before it. otherLoaderReads tries are
// first answered by a process that holds neither.
func (e *fakeEndpoint) HoldsLoader(_ context.Context, digest string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unreachable {
		return errors.New("unreachable")
	}
	if e.isAway(awayLoader) {
		return httpsboot.ErrEndpointUnavailable
	}
	if e.olderBuild {
		return fakeOlderEndpoint
	}
	if e.olderLoaderReads > 0 {
		e.olderLoaderReads--
		return fakeOlderEndpoint
	}
	if e.otherLoaderReads > 0 {
		e.otherLoaderReads--
		return fakeOtherLoader
	}
	if digest != e.loader && !slices.Contains(e.earlierLoaders, digest) {
		// No process holds it: the answer the worker is left with once it
		// stops asking.
		return httpsboot.ErrLoaderImage
	}
	return e.answered(awayLoader)
}

func (e *fakeEndpoint) OpenWindow(ctx context.Context, key string, request httpsboot.OpenRequest) (httpsboot.OpenedWindow, error) {
	opened, applied, err := e.open(key, request)
	if applied && e.afterOpen != nil {
		e.afterOpen()
	}
	return opened, err
}

func (e *fakeEndpoint) open(key string, request httpsboot.OpenRequest) (httpsboot.OpenedWindow, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.opens++
	if e.unavailableOpens > 0 {
		e.unavailableOpens--
		return httpsboot.OpenedWindow{}, false, httpsboot.ErrEndpointUnavailable
	}
	if e.otherImageOpens > 0 {
		e.otherImageOpens--
		return httpsboot.OpenedWindow{}, false, fakeOtherImage
	}
	if e.openErr != nil {
		return httpsboot.OpenedWindow{}, false, e.openErr
	}
	if err := request.Validate(key); err != nil {
		return httpsboot.OpenedWindow{}, false, httpsboot.ErrWindowInvalid
	}
	burnIn := request.Kind == httpsboot.WindowKindBurnIn
	switch {
	case burnIn && e.burnIn == "":
		return httpsboot.OpenedWindow{}, false, httpsboot.ErrBurnInOff
	case burnIn && request.ImageDigest != e.burnIn:
		return httpsboot.OpenedWindow{}, false, httpsboot.ErrBurnInImage
	case request.LoaderDigest != e.loader && !slices.Contains(e.earlierLoaders, request.LoaderDigest):
		return httpsboot.OpenedWindow{}, false, httpsboot.ErrLoaderImage
	case !burnIn && request.InstallerDigest != e.installer && !slices.Contains(e.earlierInstallers, request.InstallerDigest):
		return httpsboot.OpenedWindow{}, false, httpsboot.ErrInstallerImage
	}
	token := func(r httpsboot.OpenRequest) string {
		if r.BurnIn != nil {
			return r.BurnIn.Report.Token
		}
		return r.Config.Report.Token
	}
	answer := func() httpsboot.OpenedWindow {
		opened := httpsboot.OpenedWindow{WindowStatus: *e.windows[key], BootSecret: e.secrets[key]}
		if e.openSecret != nil {
			opened.BootSecret = *e.openSecret
		}
		return opened
	}
	if existing, ok := e.requests[key]; ok {
		if token(existing) != token(request) || existing.Fence != request.Fence {
			return httpsboot.OpenedWindow{}, false, httpsboot.ErrWindowConflict
		}
		return answer(), true, nil
	}
	// As the real store does, an open window keeps every other one for its
	// Device or one of its MACs out.
	for held, other := range e.requests {
		if !e.windows[held].Closed && (other.Device == request.Device || slices.ContainsFunc(request.MACs, func(mac string) bool { return slices.Contains(other.MACs, mac) })) {
			return httpsboot.OpenedWindow{}, false, httpsboot.ErrWindowConflict
		}
	}
	mint := httpsboot.NewBootSecret
	if e.longSecrets {
		mint = httpsboot.NewSecret
	}
	secret, err := mint()
	if err != nil {
		return httpsboot.OpenedWindow{}, false, err
	}
	e.requests[key], e.secrets[key] = request, secret
	e.windows[key] = &httpsboot.WindowStatus{Operation: request.Operation, Fence: request.Fence, BootSecretSHA256: httpsboot.SecretSHA256(secret), FetchOpen: true, ReportOpen: true}
	if request.RequireDiskBoot {
		e.windows[key].ReportPhase = httpsboot.ReportPhasePending
	}
	if burnIn {
		e.windows[key].Kind, e.windows[key].BurnIn = httpsboot.WindowKindBurnIn, &httpsboot.BurnInStatus{}
	}
	if request.Kind == httpsboot.WindowKindWipe {
		e.windows[key].Kind = httpsboot.WindowKindWipe
	}
	if request.Kind == httpsboot.WindowKindErase {
		e.windows[key].Kind, e.windows[key].Erase = httpsboot.WindowKindErase, &httpsboot.EraseStatus{}
	}
	if e.dropOpen {
		return httpsboot.OpenedWindow{}, true, errors.New("connection reset")
	}
	return answer(), true, nil
}

func (e *fakeEndpoint) Window(_ context.Context, key string) (answer httpsboot.WindowStatus, found bool, _ error) {
	e.mu.Lock()
	e.reads++
	read, onRead := e.reads, e.onRead
	e.mu.Unlock()
	if onRead != nil {
		onRead(read)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.onAnswer != nil {
		defer func() {
			if found {
				e.onAnswer(answer)
			}
		}()
	}
	if e.unreachable {
		return httpsboot.WindowStatus{}, false, errors.New("unreachable")
	}
	if e.unavailable > 0 {
		e.unavailable--
		return httpsboot.WindowStatus{}, false, httpsboot.ErrEndpointUnavailable
	}
	if e.windowErr != nil {
		return httpsboot.WindowStatus{}, false, e.windowErr
	}
	if e.windowReads++; e.failWindowAfter > 0 && e.windowReads > e.failWindowAfter {
		return httpsboot.WindowStatus{}, false, errors.New("unreachable")
	}
	status, ok := e.windows[key]
	if !ok {
		return httpsboot.WindowStatus{}, false, nil
	}
	copied := *status
	if e.olderStatus {
		copied.ConfigTaken = nil
	} else if copied.ConfigTaken == nil {
		// A copy, so a reader never shares the stored window.
		taken := status.Served.Config
		copied.ConfigTaken = &taken
	} else {
		taken := *copied.ConfigTaken
		copied.ConfigTaken = &taken
	}
	if copied.Served.Loader && e.servedLoader != "" {
		copied.Served.LoaderDigest, copied.BootRootSHA256, copied.BootAddress = e.servedLoader, e.servedRoot, e.servedAddress
	}
	if copied.Closed && e.behindCloses > 0 {
		e.behindCloses--
		copied.Closed, copied.ReportOpen = false, true
	}
	if status.Report != nil {
		report := *status.Report
		copied.Report = &report
	}
	if status.BurnIn != nil {
		burnIn := *status.BurnIn
		copied.BurnIn = &burnIn
	}
	if status.Erase != nil {
		erase := status.Erase.Clone()
		copied.Erase = &erase
	}
	return copied, true, nil
}

func (e *fakeEndpoint) AuthorizeErase(_ context.Context, key string, grant httpsboot.EraseAuthorization) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.grants = append(e.grants, grant)
	s := e.windows[key]
	if s == nil || s.Closed || s.Erase == nil || s.Erase.State != httpsboot.EraseReady || s.Erase.Run != grant.Run || s.Operation != grant.Operation || s.Fence != grant.Fence || s.BootSecretSHA256 != grant.BootSecretSHA256 {
		return httpsboot.ErrWindowConflict
	}
	now := time.Now()
	s.Erase.AuthorizedAt = &now
	return nil
}

func (e *fakeEndpoint) ConfirmDiskBoot(_ context.Context, key string, c httpsboot.DiskBootConfirmation) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.isAway(awayConfirm) {
		return httpsboot.ErrEndpointUnavailable
	}
	s := e.windows[key]
	if s == nil || s.Closed || s.Installer.State != httpsboot.InstallerWritten || s.ReportPhase == "" || s.Operation != c.Operation || s.Fence != c.Fence || s.BootSecretSHA256 != c.BootSecretSHA256 {
		return httpsboot.ErrWindowConflict
	}
	s.ReportPhase = httpsboot.ReportPhaseDiskBoot
	if e.onConfirm != nil {
		e.onConfirm()
	}
	if e.lostDiskBootReply {
		return errors.New("confirmation response lost")
	}
	return e.answered(awayConfirm)
}

func (e *fakeEndpoint) CloseWindow(_ context.Context, key string) error {
	return e.closeWindow(key, nil)
}

func (e *fakeEndpoint) CloseOwnedWindow(_ context.Context, key string, owner httpsboot.DiskBootConfirmation) error {
	return e.closeWindow(key, &owner)
}

func (e *fakeEndpoint) closeWindow(key string, owner *httpsboot.DiskBootConfirmation) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	call := awayClose
	if owner != nil {
		call = awayOwnedClose
	}
	if e.isAway(call) {
		return httpsboot.ErrEndpointUnavailable
	}
	e.closes++
	if owner != nil {
		e.ownedCloses++
	}
	if e.onClose != nil {
		e.onClose()
	}
	if status := e.windows[key]; owner != nil && (status == nil || owner.Operation != status.Operation || owner.Fence != status.Fence || owner.BootSecretSHA256 != status.BootSecretSHA256) {
		return httpsboot.ErrWindowConflict
	}
	if e.closeFailures > 0 {
		e.closeFailures--
		return errors.New("connection reset")
	}
	if status, ok := e.windows[key]; ok {
		status.Closed, status.FetchOpen, status.ReportOpen = true, false, false
	}
	return e.answered(call)
}

func (e *fakeEndpoint) change(key string, change func(*httpsboot.WindowStatus)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if status, ok := e.windows[key]; ok && !status.Closed {
		change(status)
	}
}

// forget drops every window, as when the windows are removed from the API
// the endpoint keeps them in. Replacing an endpoint process does not do
// this: the next process holds the same windows.
func (e *fakeEndpoint) forget() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.windows, e.requests, e.secrets = map[string]*httpsboot.WindowStatus{}, map[string]httpsboot.OpenRequest{}, map[string]string{}
}

// replace makes every window another open under the same key, with another
// boot secret, as a tampered or misbehaving endpoint might.
func (e *fakeEndpoint) replace() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, status := range e.windows {
		secret, err := httpsboot.NewBootSecret()
		if err != nil {
			panic(err)
		}
		e.secrets[key], status.BootSecretSHA256 = secret, httpsboot.SecretSHA256(secret)
	}
}

func (e *fakeEndpoint) counts() (opens, closes int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.opens, e.closes
}

func (e *fakeEndpoint) window(key string) (httpsboot.WindowStatus, bool) {
	status, found, _ := e.Window(context.Background(), key)
	return status, found
}

// installLab is the server behind its BMC. Powered on with a one-time HTTPS
// boot armed, its firmware fetches the stored URI from the endpoint; when
// that is this install's loader URL the endpoint pins the window and the lab
// runs installer. Powered on otherwise, it boots its disk and runs disk.
type installLab struct {
	*diagBMC
	endpoint  *fakeEndpoint
	key       string
	installer func(*installLab)
	disk      func(*installLab)
	// onPower runs in the request, before the power-on response.
	onPower func()
	// powerLag has the System report power Off for this long after each
	// power on, as some BMCs do.
	powerLag time.Duration
	offUntil time.Time
	// powerState, when set, replaces the PowerState the System reports.
	powerState *string
	// restoreFault fails the restore once, after it is journaled: "read"
	// times out its read, "patch" times out its PATCH unapplied,
	// "patch-applied" applies the PATCH and loses the response, and "stop"
	// stops the worker from outside at its read.
	restoreFault string
	stop         func()
	restoring    func() bool
	// untrusted runs when the server is powered on with the HTTPS boot
	// armed and no boot root in its firmware. That server would run no
	// installer, and the worker would wait out the fetch window.
	untrusted func()
	// etag moves the System's ETag: "header" serves it only as the ETag
	// header, "weak" serves a weak ETag that, like a strict BMC, never
	// matches an If-Match, and "settling" refuses the first If-Match as a
	// BMC does while its ETag moves after a shutdown.
	etag    string
	settled bool

	unrendered func() bool
	armFault   string

	systemReads atomic.Int64
	// extra, when set, answers a request before anything else and reports
	// whether it did, such as the storage and tasks of a BMC erase.
	extra func(w http.ResponseWriter, r *http.Request) bool
}

const systemPath = "/redfish/v1/Systems/A"

func (l *installLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if l.extra != nil && l.extra(w, r) {
		return
	}
	path := strings.TrimSuffix(r.URL.Path, "/")
	if r.Method == http.MethodGet && path == systemPath {
		l.systemReads.Add(1)
	}
	if r.Method == http.MethodGet && path == systemPath && l.unrendered != nil && l.unrendered() {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodPatch && path == systemPath && l.armFault != "" {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"Once"`)) {
			l.diagBMC.ServeHTTP(httptest.NewRecorder(), r)
			if l.armFault == "drop" {
				conn, _, _ := w.(http.Hijacker).Hijack()
				_ = conn.Close()
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	if fault := l.restoreFault; fault != "" && path == systemPath && l.restoring() {
		switch {
		case r.Method == http.MethodGet && (fault == "read" || fault == "stop"):
			l.restoreFault = ""
			if fault == "stop" {
				l.stop()
				l.diagBMC.ServeHTTP(w, r)
				return
			}
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		case r.Method == http.MethodPatch && fault == "patch":
			l.restoreFault = ""
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		case r.Method == http.MethodPatch && fault == "patch-applied":
			l.restoreFault = ""
			l.diagBMC.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
	}
	switch {
	case r.Method == http.MethodGet && path == systemPath && (l.powerLag > 0 || l.etag != "" || l.powerState != nil):
		l.serveSystem(w, r)
		return
	case r.Method == http.MethodPatch && path == systemPath && l.etag == "settling" && !l.settled:
		l.settled = true
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	case r.Method == http.MethodPatch && path == systemPath && l.etag == "weak":
		var body struct{ Boot map[string]json.RawMessage }
		json.NewDecoder(r.Body).Decode(&body)
		l.diagBMC.mu.Lock()
		l.patches = append(l.patches, body.Boot)
		l.diagBMC.mu.Unlock()
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	case r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/Actions/ComputerSystem.Reset"):
		l.diagBMC.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var reset struct{ ResetType string }
	json.Unmarshal(body, &reset)
	l.diagBMC.mu.Lock()
	var stored string
	json.Unmarshal(l.uri, &stored)
	armed := l.enabled == "Once" && l.target == "UefiHttp" && stored != ""
	trusted := l.certificate
	l.diagBMC.mu.Unlock()
	// A restart of a server that is on boots it as a power on does, unless
	// the BMC refuses it.
	l.diagBMC.mu.Lock()
	refused := l.resetStatus[reset.ResetType] != 0 && !l.resetApplied[reset.ResetType]
	l.diagBMC.mu.Unlock()
	boots := reset.ResetType == "On" || (isRestart(reset.ResetType) && !refused && l.power() == "On")
	if l.onPower != nil && boots {
		l.onPower()
	}
	if l.untrusted != nil && boots && armed && !trusted {
		l.untrusted()
	}
	l.diagBMC.ServeHTTP(w, r)
	if !boots || l.power() != "On" {
		return
	}
	if l.powerLag > 0 {
		l.diagBMC.mu.Lock()
		l.offUntil = time.Now().Add(l.powerLag)
		l.diagBMC.mu.Unlock()
	}
	switch {
	case armed && trusted && l.installer != nil && l.fw.httpBoots():
		if l.endpoint.fetchLoader(stored, installSource) {
			go l.installer(l)
		}
	case !armed && l.disk != nil:
		go l.disk(l)
	}
}

func (l *installLab) serveSystem(w http.ResponseWriter, r *http.Request) {
	recorder := httptest.NewRecorder()
	l.diagBMC.ServeHTTP(recorder, r)
	var doc map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &doc); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	l.diagBMC.mu.Lock()
	if time.Now().Before(l.offUntil) {
		doc["PowerState"] = "Off"
	}
	if l.powerState != nil {
		doc["PowerState"] = *l.powerState
	}
	l.diagBMC.mu.Unlock()
	if tag, ok := doc["@odata.etag"].(string); ok {
		switch l.etag {
		case "header":
			delete(doc, "@odata.etag")
			w.Header().Set("ETag", tag)
		case "weak":
			doc["@odata.etag"] = "W/" + tag
		}
	}
	json.NewEncoder(w).Encode(doc)
}

func (l *installLab) powerOff() {
	l.lab.mu.Lock()
	l.lab.power = "Off"
	l.lab.mu.Unlock()
}

func (l *installLab) power() string {
	l.lab.mu.Lock()
	defer l.lab.mu.Unlock()
	return l.lab.power
}

// installs runs the installer to the end: every file served, the disk
// written, the server off.
func installs(l *installLab) {
	time.Sleep(10 * time.Millisecond)
	l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
		s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
		s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
	})
	time.Sleep(10 * time.Millisecond)
	l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
		s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten}
	})
	l.powerOff()
}

func goodReport() httpsboot.ReceivedReport {
	return httpsboot.ReceivedReport{SystemUUID: uuid, RootDiskSerial: installSerial, ImageDigest: "sha256:" + installImageHex, BootMode: httpsboot.BootModeUEFI,
		BootID: installBootID, ReceivedAt: time.Now().UTC(), From: installSource.String()}
}

// firstBootReport has the installed OS post report at its first boot.
func firstBootReport(change func(*httpsboot.ReceivedReport)) func(*installLab) {
	return func(l *installLab) {
		time.Sleep(10 * time.Millisecond)
		report := goodReport()
		if change != nil {
			change(&report)
		}
		l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Report = &report })
	}
}

type installRun struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	runner   *site.Runner
	worker   HTTPSInstall
	spec     ops.DeviceInstallationSpec
	work     site.Assignment
	// clock, when set, is the site store's clock, kept across a restart.
	clock    func() time.Time
	rootLeft bool
}

const rootStays = "the boot root was in the server's Boot.Certificates before the install and is still there"

func (r *installRun) again(t *testing.T, name string, fence int64) custody.SiteResult {
	t.Helper()
	now := time.Now
	if r.worker.Now != nil {
		now = r.worker.Now
	}
	snapshot := r.work.Snapshot
	r.work = assignment(r.bmc.lab, "DeviceInstallation", name, fence, r.spec)
	r.work.Snapshot, r.work.Deadline = snapshot, now().Add(custody.ServiceInstallationDeadline)
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
	result, _ := r.run(t)
	return result
}

func staffInstallSpec() ops.DeviceInstallationSpec {
	spec := ops.DeviceInstallationSpec{
		Image: ops.ImageInput{Name: "example-os", Digest: installRelease, FirmwareModes: []string{"UEFI"},
			Downloads: []ops.DownloadInput{{Name: httpsboot.OSDownloadName, Reference: installImageURL + "@sha256:" + installImageHex}}},
		BootInterface: "primary", TargetDisks: []string{httpsboot.TargetDisk(installSerial)}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
	}
	spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "install the OS"}
	return spec
}

func newInstallRun(t *testing.T) *installRun {
	t.Helper()
	diag := newDiagBMC(t)
	diag.lab.power = "Off"
	endpoint := newFakeEndpoint()
	bmc := &installLab{diagBMC: diag, endpoint: endpoint, installer: installs, disk: firstBootReport(nil)}
	diag.lab.server.Config.Handler = bmc
	r := runner(t, diag.lab)
	worker := HTTPSInstall{BootURL: installBootURL, LoaderDigest: diagLoader, InstallerDigest: installInstaller,
		RootPEM: diag.rootPEM, RootSHA256: rootFingerprint(t, diag.rootPEM), Endpoint: endpoint,
		Poll: 5 * time.Millisecond, Settle: 20 * time.Millisecond, OffGrace: 200 * time.Millisecond}
	spec := staffInstallSpec()
	work := assignment(diag.lab, "DeviceInstallation", "staff", 1, spec)
	work.Snapshot.Extra = map[string]string{custody.ExtraDeliveryMethod: string(ops.DeliveryNetworkBoot)}
	// A staff installation's deadline, which holds the prepare steps and
	// the fetch window.
	work.Deadline = time.Now().Add(custody.ServiceInstallationDeadline)
	bmc.key = httpsboot.WindowKey(work.Key())
	run := &installRun{bmc: bmc, endpoint: endpoint, runner: r, worker: worker, spec: spec, work: work}
	bmc.restoring = func() bool {
		entries, _ := run.runner.Store.Journal(device)
		for _, entry := range entries {
			if entry.Step == stepInstallRestore && entry.State == site.StepIntended {
				return true
			}
		}
		return false
	}
	return run
}

func (r *installRun) reassign(t *testing.T, spec ops.DeviceInstallationSpec) {
	t.Helper()
	snapshot := r.work.Snapshot
	r.spec = spec
	r.work = assignment(r.bmc.lab, "DeviceInstallation", "staff", 1, spec)
	r.work.Snapshot = snapshot
}

// runBound is far longer than any install against the fakes takes.
const runBound = time.Minute

var (
	errUntrustedBoot = errors.New("the worker powered on a server armed for HTTPS boot whose firmware does not hold the boot root")
	errRunUnbounded  = errors.New("the install was still running against the fakes after " + runBound.String())
)

// runWith runs the install. It stops a run that could only wait out the
// real fetch window, and reports why, so a worker that goes on when it
// should have stopped fails its test at once.
func (r *installRun) runWith(ctx context.Context) (custody.SiteResult, error) {
	r.runner.Kinds["DeviceInstallation"] = r.worker
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	ctx, cancel := context.WithTimeoutCause(ctx, runBound, errRunUnbounded)
	defer cancel()
	r.bmc.untrusted = func() { stop(errUntrustedBoot) }
	result, err := r.runner.Run(ctx, r.work)
	r.rootLeft = strings.Contains(result.Message, rootStays)
	result.Message = strings.ReplaceAll(strings.ReplaceAll(result.Message, "; "+rootStays, ""), ", and "+rootStays, "")
	if cause := context.Cause(ctx); errors.Is(cause, errUntrustedBoot) || errors.Is(cause, errRunUnbounded) {
		return result, cause
	}
	return result, err
}

func (r *installRun) run(t *testing.T) (custody.SiteResult, ops.InstallationEvidence) {
	t.Helper()
	result, err := r.runWith(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var evidence ops.InstallationEvidence
	if result.Phase == ops.PhaseSucceeded {
		if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
			t.Fatal(err)
		}
		admitted, finished := metav1.NewTime(r.work.AdmittedAt.Truncate(time.Second)), metav1.Now()
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: r.work.Operation.Name}, Spec: r.spec, Status: ops.OperationStatus{Snapshot: &r.work.Snapshot, AdmittedAt: &admitted, FinishedAt: &finished}}
		kind := custody.DeviceInstallationKind()
		canonical, err := kind.Evidence(operation, result.Evidence)
		if err != nil {
			t.Fatalf("custody rejects the install's evidence: %v\n%s", err, result.Evidence)
		}
		if err := kind.ProvesSuccess(operation, canonical); err != nil {
			t.Fatalf("custody does not take the evidence as proof: %v\n%s", err, result.Evidence)
		}
	}
	return result, evidence
}

func (r *installRun) journal(t *testing.T) []string {
	t.Helper()
	entries, err := r.runner.Store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Step)
	}
	return names
}

// enrollments are the certificate POSTs the BMC took.
func (r *installRun) enrollments() []map[string]any {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return append([]map[string]any(nil), r.bmc.enrollments...)
}

func stepNames(evidence ops.InstallationEvidence) []string {
	var names []string
	for _, step := range evidence.Steps {
		names = append(names, step.Name)
	}
	return names
}

// bootRequests are the Boot PATCHes and resets the BMC took.
func (r *installRun) bootRequests() (patches []map[string]json.RawMessage, resets []string) {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return append([]map[string]json.RawMessage(nil), r.bmc.patches...), append([]string(nil), r.bmc.resets...)
}

func (r *installRun) restored() bool {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return r.bmc.enabled == "Disabled" && (r.bmc.target == "None" || r.bmc.target == "") && (string(r.bmc.uri) == `""` || string(r.bmc.uri) == "null")
}

func TestAllocationHTTPSInstall(t *testing.T) {
	for _, scenario := range []string{"authorized", "no-hostname", "lost-confirmation", "delayed-close", "unknown-at-close", "replaced-at-close", "legacy-closed-journal", "missing-pin", "uncorrelated", "other-allocation", "other-device", "changed-mac", "mixed-authority", "bootstrap-secret", "sealed-input", "snapshot-seed"} {
		t.Run(scenario, func(t *testing.T) {
			run := newInstallRun(t)
			spec := run.spec
			const allocation = "alloc-example"
			const requestUID = "00000000-0000-4000-8000-000000000001"
			spec.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation}}
			spec.DeviceRef.Name = strings.TrimPrefix(device, "default/")
			spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: mac}
			spec.Hostname = "worker-1"
			switch scenario {
			case "no-hostname":
				spec.Hostname = ""
			case "bootstrap-secret":
				spec.BootstrapSecretRef = &ops.BootstrapSecretReference{Name: "example-seed"}
			case "sealed-input":
				spec.Bootstrap = &ops.SealedInput{Ref: "example-seed", Digest: "sha256:" + installImageHex}
			case "snapshot-seed":
				run.work.Snapshot.Extra[sealed.SnapshotDigest] = "sha256:" + installImageHex
			case "missing-pin":
				spec.HTTPSInstall = nil
			case "other-allocation":
				spec.Authority.AllocationRef.Name = "other"
			case "other-device":
				spec.DeviceRef.Name = "other"
			case "changed-mac":
				spec.HTTPSInstall.BootMACAddress = "02:00:00:00:ee:ee"
			case "mixed-authority":
				spec.Authority.ServiceRequest = &ops.ServiceRequest{Reason: "staff"}
			}
			run.reassign(t, spec)
			run.work.Operation.Name = custody.InstallationName(allocation, requestUID)
			run.work.Deadline = run.work.AdmittedAt.Add(custody.ServiceInstallationDeadline)
			if scenario != "uncorrelated" {
				run.work.Snapshot.Extra[custody.SnapshotInstallationUID] = requestUID
			}
			run.bmc.lab.operation = run.work.Key()
			run.bmc.key = httpsboot.WindowKey(run.work.Key())
			run.endpoint.lostDiskBootReply = scenario == "lost-confirmation"
			if scenario == "delayed-close" {
				run.endpoint.closeFailures = closeAttempts + 1
			}
			if scenario == "unknown-at-close" {
				run.endpoint.onClose = func() { delete(run.endpoint.windows, run.bmc.key) }
			}
			if scenario == "replaced-at-close" {
				run.endpoint.onClose = func() { run.endpoint.windows[run.bmc.key].BootSecretSHA256 = httpsboot.SecretSHA256("replacement") }
			}
			if scenario == "bootstrap-secret" || scenario == "sealed-input" || scenario == "snapshot-seed" {
				payloads := &countedPayloads{}
				run.runner.Payloads = payloads
				var requests atomic.Int64
				run.bmc.lab.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					requests.Add(1)
					run.bmc.ServeHTTP(w, req)
				})
				result, _ := run.run(t)
				opens, _ := run.endpoint.counts()
				if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBootstrapUnsupported || payloads.reads() != 0 || requests.Load() != 0 || opens != 0 {
					t.Fatalf("bootstrap refusal: %+v, payload reads=%d, BMC requests=%d, window opens=%d", result, payloads.reads(), requests.Load(), opens)
				}
				return
			}
			result, evidence := run.run(t)
			if scenario == "authorized" || scenario == "no-hostname" {
				run.endpoint.mu.Lock()
				sent := run.endpoint.requests[run.bmc.key].Config.Hostname
				run.endpoint.mu.Unlock()
				if sent != spec.Hostname {
					t.Fatalf("config hostname %q; want %q, and never the Device's name", sent, spec.Hostname)
				}
			}
			if scenario == "replaced-at-close" || scenario == "unknown-at-close" {
				if scenario == "replaced-at-close" && run.endpoint.windows[run.bmc.key].Closed {
					t.Fatal("replacement window closed")
				}
				records, err := run.runner.Store.Records(installWindowRecord)
				if err != nil || len(records) != 1 || result.Phase == ops.PhaseSucceeded {
					t.Fatalf("unknown closure: result=%+v records=%d err=%v", result, len(records), err)
				}
				return
			}
			if scenario == "legacy-closed-journal" {
				if result.Phase != ops.PhaseSucceeded {
					t.Fatalf("setup: %+v", result)
				}
				entries, err := run.runner.Store.Journal(device)
				if err != nil {
					t.Fatal(err)
				}
				run.restartSite()
				if err := run.runner.Store.Raise(device, run.work.Fence); err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if entry.Step == stepConfirmDiskBoot {
						continue
					}
					if _, _, err := run.runner.Store.IntendWithPayload(device, entry.Fence, entry.Operation, entry.Step, entry.Payload); err != nil {
						t.Fatal(err)
					}
					if err := run.runner.Store.Done(device, entry.Fence, entry.Operation, entry.Step); err != nil {
						t.Fatal(err)
					}
				}
				run.endpoint.change(run.bmc.key, func(status *httpsboot.WindowStatus) { status.ReportPhase = "" })
				result, _ = run.run(t)
				if result.Phase == ops.PhaseSucceeded || !strings.Contains(result.Message, "no journaled disk boot confirmation") {
					t.Fatalf("recovered ungated installation: %+v", result)
				}
				return
			}
			if scenario == "authorized" || scenario == "no-hostname" || scenario == "delayed-close" || scenario == "lost-confirmation" {
				if !slices.ContainsFunc(evidence.Steps, func(step ops.StepEvidence) bool { return step.Name == stepInstallClose }) {
					t.Fatalf("no verified close in evidence: %+v", evidence.Steps)
				}
				if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil || evidence.FirstBoot.RootDiskSerial != installSerial || evidence.FirstBoot.ImageDigest != "sha256:"+installImageHex {
					t.Fatalf("result: %+v, evidence: %+v", result, evidence)
				}
				run.endpoint.mu.Lock()
				defer run.endpoint.mu.Unlock()
				request := run.endpoint.requests[run.bmc.key]
				if !slices.Equal(request.MACs, []string{mac}) || request.Operation != run.work.Key() || request.Fence != run.work.Fence {
					t.Fatalf("wrong window correlation or MACs: %v %v", request.Operation, request.MACs)
				}
				return
			}
			patches, resets := run.bootRequests()
			opens, _ := run.endpoint.counts()
			if result.Phase != ops.PhaseFailed || len(patches)+len(resets)+len(run.enrollments())+opens != 0 {
				t.Fatalf("result: %+v; %d patches, %d resets, %d opens", result, len(patches), len(resets), opens)
			}
		})
	}
}

func TestHTTPSInstallRecordsTheOverwrittenMembersOnlyWhenAccepted(t *testing.T) {
	var members []httpsboot.OverwrittenMember
	for i := range httpsboot.MaxOverwrittenMembers {
		members = append(members, httpsboot.OverwrittenMember{Device: strings.Repeat(string(rune('a'+i)), 63), Type: strings.Repeat("T", 32), UUID: strings.Repeat("u", 64), Volume: strings.Repeat("v", 128), PartnerAbsent: true})
	}
	for name, manager := range map[string]struct{ accepted, marks bool }{
		"a manager that takes both":         {true, true},
		"a manager without partnerAbsent":   {true, false},
		"a manager without the list at all": {false, false},
	} {
		accepted := manager.accepted
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			if accepted {
				r.work.Snapshot.Extra[custody.SnapshotInstallOverwritten] = custody.InstallOverwrittenAccepted
			}
			if manager.marks {
				r.work.Snapshot.Extra[custody.SnapshotInstallPartnerAbsent] = custody.InstallPartnerAbsentAccepted
			}
			r.bmc.installer = func(l *installLab) {
				time.Sleep(10 * time.Millisecond)
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
					s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
					s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
				})
				time.Sleep(10 * time.Millisecond)
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
					s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Overwritten: members}
				})
				l.powerOff()
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			want := []ops.OverwrittenMemberEvidence(nil)
			if accepted {
				for _, member := range members {
					want = append(want, ops.OverwrittenMemberEvidence{Device: member.Device, Type: member.Type, UUID: member.UUID, Volume: member.Volume, PartnerAbsent: manager.marks})
				}
			}
			if !manager.marks && strings.Contains(string(result.Evidence), "partnerAbsent") {
				t.Fatalf("evidence for a manager that does not know it carries partnerAbsent: %s", result.Evidence)
			}
			if !slices.Equal(evidence.OverwrittenMembers, want) {
				t.Fatalf("overwritten members %+v; want %+v", evidence.OverwrittenMembers, want)
			}
			if !accepted && strings.Contains(string(result.Evidence), "overwritten") {
				t.Fatalf("evidence for a manager that does not accept it carries the field: %s", result.Evidence)
			}
		})
	}
}

func TestHTTPSInstallSendsAndRecordsTheAbsentPartnersOptIn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		optIn    bool
		customer bool
		phase    ops.Phase
	}{
		{"a staff installation without the opt-in", false, false, ops.PhaseSucceeded},
		{"a staff installation with the opt-in", true, false, ops.PhaseSucceeded},
		{"an allocation's installation with the opt-in", true, true, ops.PhaseFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallRun(t)
			if tc.customer {
				r.customer(t)
			}
			spec := r.spec
			spec.OverwriteMembersWithAbsentPartners = tc.optIn
			snapshot, operation, deadline := r.work.Snapshot, r.work.Operation, r.work.Deadline
			r.reassign(t, spec)
			r.work.Snapshot, r.work.Operation, r.work.Deadline = snapshot, operation, deadline
			result, evidence := r.run(t)
			if result.Phase != tc.phase {
				t.Fatalf("%+v", result)
			}
			if tc.customer {
				opens, _ := r.endpoint.counts()
				if result.Reason != custody.ReasonServiceInstallInputs || opens != 0 {
					t.Fatalf("an allocation's opt-in: %+v, %d window opens", result, opens)
				}
				return
			}
			r.endpoint.mu.Lock()
			request := r.endpoint.requests[r.bmc.key]
			r.endpoint.mu.Unlock()
			if request.Config.TargetDisk.OverwriteMembersWithAbsentPartners != tc.optIn {
				t.Fatalf("the installer config's target disk %+v; want the opt-in %v", request.Config.TargetDisk, tc.optIn)
			}
			if evidence.OverwriteMembersWithAbsentPartners != tc.optIn {
				t.Fatalf("the evidence records the opt-in as %v; want %v", evidence.OverwriteMembersWithAbsentPartners, tc.optIn)
			}
		})
	}
}

func TestHTTPSInstallSucceedsOnTheInstalledOSReport(t *testing.T) {
	r := newInstallRun(t)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	first := evidence.FirstBoot
	if first == nil || first.RootDiskSerial != installSerial || first.SystemUUID != uuid || first.From != installSource.String() || first.BootMode != "UEFI" {
		t.Fatalf("%+v", evidence)
	}
	if len(evidence.Steps) > 8 || strings.Contains(string(result.Evidence), "token") || slices.Contains(stepNames(evidence), stepInstallRemoveRoot) {
		t.Fatalf("evidence %s", result.Evidence)
	}
	if journal := r.journal(t); !slices.Equal(journal, HTTPSInstallSteps) || len(journal) > 9 {
		t.Fatalf("journal %v", journal)
	}
	r.bmc.diagBMC.mu.Lock()
	enrolled, removedWith := r.bmc.certificate, slices.Clone(r.bmc.removedWith)
	r.bmc.diagBMC.mu.Unlock()
	if enrolled || !slices.Equal(removedWith, []string{`Disabled "" Off`}) || result.Message != "" {
		t.Fatalf("root enrolled %v, removed while %v, message %q", enrolled, removedWith, result.Message)
	}
	patches, resets := r.bootRequests()
	if len(patches) != 2 || !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("%d patches, resets %v", len(patches), resets)
	}
	secret := r.endpoint.bootSecret(r.bmc.key)
	if arm := patches[0]; string(arm["BootSourceOverrideTarget"]) != `"UefiHttp"` || string(arm["HttpBootUri"]) != `"https://192.0.2.200/b/`+secret+`.efi"` || string(arm["BootSourceOverrideEnabled"]) != `"Once"` {
		t.Fatalf("the BMC was not armed with the window's loader URL: %v", arm)
	}
	if status, _ := r.endpoint.window(r.bmc.key); status.Source != installSource.String() || !status.Served.Loader {
		t.Fatalf("the endpoint did not pin the window through the armed URL: %+v", status)
	}
	entries, _ := r.runner.Store.Journal(device)
	journaled, _ := json.Marshal(entries)
	var arm armPayload
	for _, entry := range entries {
		if entry.Step == stepInstallArm {
			json.Unmarshal(entry.Payload, &arm)
		}
	}
	if arm.URI != "https://192.0.2.200/b/[redacted].efi" || arm.BootSecretSHA256 != httpsboot.SecretSHA256(secret) {
		t.Fatalf("the journaled arm %+v", arm)
	}
	if !httpsboot.ValidBootSecret(secret) || strings.Contains(string(journaled), secret) || strings.Contains(string(result.Evidence), secret) || strings.Contains(result.Message, secret) {
		t.Fatalf("the journal or the result carries the boot secret: %s %s", journaled, result.Evidence)
	}
	if !r.restored() || r.bmc.power() != "On" {
		t.Fatal("the server is not left on with its boot settings restored")
	}
	status, _ := r.endpoint.window(r.bmc.key)
	if !status.Closed {
		t.Fatal("the window is still open")
	}
	r.endpoint.mu.Lock()
	request := r.endpoint.requests[r.bmc.key]
	r.endpoint.mu.Unlock()
	config := request.Config
	if request.Device != device || request.Operation != r.work.Key() || request.InstallerDigest != installInstaller ||
		config.Status != nil || config.SystemUUID != uuid || config.TargetDisk.Serial != installSerial || config.Image.URL != installImageURL ||
		config.Report.URL != "https://192.0.2.200/boot/v1/report/"+r.bmc.key || !slices.Contains(request.MACs, mac) {
		t.Fatalf("open request %+v", request)
	}
	if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
		t.Fatal("the report token outlived the window")
	}
	if again, _ := r.run(t); again.Phase != result.Phase {
		t.Fatal("a rerun changed the result")
	}
	if patches, resets := r.bootRequests(); len(patches) != 2 || len(resets) != 2 {
		t.Fatal("a rerun sent another effect")
	}
}

// The installer's config names the host after the Device when every label
// of the Device's name is a hostname label, and otherwise names none; the
// install succeeds either way.
func TestHTTPSInstallSendsTheDeviceNameAsHostname(t *testing.T) {
	long := strings.Repeat("a", 64)
	cases := []struct {
		name   string
		device string
		want   string
	}{
		{"a Device name that is a hostname", "server-example-001", "server-example-001"},
		{"a dotted Device name", "server-example-001.rack-4", "server-example-001.rack-4"},
		{"labels of 63 characters", strings.Repeat("a", 63) + "." + strings.Repeat("b", 63), strings.Repeat("a", 63) + "." + strings.Repeat("b", 63)},
		{"a single label over 63 characters", long, ""},
		{"a later label over 63 characters", "server-example-001." + long, ""},
		{"a generated Device name", "netbox-00000000000000000000702d", "netbox-00000000000000000000702d"},
		{"uppercase", "Server-Example-001", ""},
		{"an underscore", "server_example_001", ""},
		{"a leading hyphen", "-server-example-001", ""},
		{"a trailing hyphen", "server-example-001-", ""},
		{"an empty label", "server-example-001..rack-4", ""},
		{"a trailing dot", "server-example-001.", ""},
		{"over 253 characters in all", strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("b", 63), ""},
		{"no Device name", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newInstallRun(t)
			deadline := r.work.Deadline
			spec := staffInstallSpec()
			spec.DeviceRef.Name = c.device
			r.reassign(t, spec)
			r.work.Deadline = deadline
			result, _ := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			r.endpoint.mu.Lock()
			request := r.endpoint.requests[r.bmc.key]
			r.endpoint.mu.Unlock()
			if request.Config.Hostname != c.want {
				t.Fatalf("config hostname %q; want %q", request.Config.Hostname, c.want)
			}
			if request.Config.Report.Expires != "" {
				t.Fatalf("config report expires %q; no worker sends it yet", request.Config.Report.Expires)
			}
		})
	}
}

// A BMC that reports no override mode at rest, and allows UEFI, passes the
// check and the prepare, is armed in UEFI mode, and is restored with the
// empty string its BMC accepts, even when it reports its full manufacturer
// name and the consumed override without a mode.
func TestHTTPSInstallWithModeUnreported(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.likeCX171()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	patches, _ := r.bootRequests()
	if len(patches) != 2 || string(patches[0]["BootSourceOverrideMode"]) != `"UEFI"` || string(patches[1]["HttpBootUri"]) != `""` || !r.restored() {
		t.Fatalf("%d patches %v", len(patches), patches)
	}
}

func TestHTTPSInstallTakesADisabledOverrideAsNone(t *testing.T) {
	for _, target := range []string{"Cd", "Pxe", "Hdd"} {
		t.Run(target, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.set("Disabled", target, nil)
			result, _ := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			patches, _ := r.bootRequests()
			if len(patches) != 2 || string(patches[0]["BootSourceOverrideTarget"]) != `"UefiHttp"` || string(patches[1]["BootSourceOverrideTarget"]) != `"None"` || !r.restored() {
				t.Fatalf("%d patches %v", len(patches), patches)
			}
		})
	}
}

func TestHTTPSInstallRestoresAfterManufacturerRename(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.likeCX171()
	r.bmc.manufacturer = "Micro-Star Intl."
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	patches, _ := r.bootRequests()
	if len(patches) != 3 || string(patches[1]["HttpBootUri"]) != "null" || string(patches[2]["HttpBootUri"]) != `""` || !r.restored() {
		t.Fatalf("%d patches %v", len(patches), patches)
	}
}

// An arm that reads back no mode is unproven. The undo clears the override,
// which its URI shows is the install's own, and the server stays off.
func TestHTTPSInstallArmWithoutModeIsCleared(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.likeCX171NoModeWhenArmed()
	result, _ := r.run(t)
	patches, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || len(patches) != 2 || len(resets) != 0 || !r.restored() || r.bmc.power() != "Off" {
		t.Fatalf("%+v after %d patches, resets %v", result, len(patches), resets)
	}
	if strings.Contains(result.Message, "may still be armed") {
		t.Fatalf("the undo did not clear the override: %s", result.Message)
	}
}

func TestHTTPSInstallRefusesBeforeAnyEffect(t *testing.T) {
	for _, scenario := range []string{"power-on-no-off", "no-power-state", "pending-override", "consumed-setup-boot", "disabled-usb", "disabled-uefi-http", "pending-uri", "secure-boot-on", "enroll-refused", "enroll-unoffered", "wrong-loader", "endpoint-unreachable",
		"provider-installation", "no-uefi", "no-mode-unoffered", "two-disks", "root-not-a-certificate", "no-fetch-window",
		"window-conflict", "window-denied", "window-invalid", "installs-off", "endpoint-installer-digest", "no-etag", "changed-before-arm", "arm-rejected", "bootstrap-secret"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			windowed, enrollments := false, 0
			switch scenario {
			case "power-on-no-off":
				// The server is on and the BMC offers no way to power it
				// off: nothing is sent, not even the root's enrollment.
				r.bmc.lab.power, r.bmc.resetTypes, r.bmc.certificate = "On", []string{"On"}, false
			case "no-power-state":
				unknown := ""
				r.bmc.powerState = &unknown
			case "pending-override":
				r.bmc.enabled, r.bmc.target = "Once", "Pxe"
			case "consumed-setup-boot":
				r.bmc.enabled, r.bmc.target = "Disabled", "BiosSetup"
			case "disabled-usb":
				r.bmc.enabled, r.bmc.target = "Disabled", "Usb"
			case "disabled-uefi-http":
				r.bmc.enabled, r.bmc.target = "Disabled", "UefiHttp"
			case "pending-uri":
				r.bmc.uri = json.RawMessage(`"https://198.51.100.1/other.efi"`)
			case "secure-boot-on":
				on := true
				r.bmc.secureBoot = &on
			case "enroll-refused":
				// The enrollment is sent inside the open window. A BMC
				// that refuses it enrolled nothing, and the window closes.
				r.bmc.certificate, r.bmc.rejectEnroll, enrollments, windowed = false, http.StatusForbidden, 1, true
			case "enroll-unoffered":
				// PropertyMissing for anything but the owner GUID is not
				// retried.
				r.bmc.certificate, r.bmc.rejectEnroll, enrollments, windowed = false, http.StatusBadRequest, 1, true
			case "root-not-a-certificate":
				// A boot root that could never be enrolled is refused from
				// the site's configuration, with nothing read or journaled.
				r.bmc.certificate, r.worker.RootPEM = false, "not a certificate"
			case "no-fetch-window":
				// The deadline ends before a graceful shutdown could: the
				// window would close before the server was ready.
				r.bmc.lab.power, r.bmc.certificate = "On", false
				r.work.Deadline = time.Now().Add(time.Minute)
			case "wrong-loader":
				r.endpoint.loader = "sha256:" + strings.Repeat("3", 64)
			case "endpoint-unreachable":
				r.endpoint.unreachable = true
			case "provider-installation":
				spec := staffInstallSpec()
				spec.Authority.ServiceRequest = nil
				r.reassign(t, spec)
			case "no-uefi":
				r.bmc.mode = "Legacy"
			case "no-mode-unoffered":
				r.bmc.likeCX171()
				r.bmc.allowedModes = nil
			case "two-disks":
				spec := staffInstallSpec()
				spec.TargetDisks = append(spec.TargetDisks, "serial:OTHER")
				r.reassign(t, spec)
			// A window the endpoint refuses is refused before the first
			// write: the server is running and holds no root, and it is
			// sent no enrollment and no reset.
			case "window-conflict":
				r.endpoint.openErr, windowed = httpsboot.ErrWindowConflict, true
				r.bmc.lab.power, r.bmc.certificate = "On", false
			case "window-denied":
				r.endpoint.openErr, windowed = httpsboot.ErrWindowDenied, true
				r.bmc.lab.power, r.bmc.certificate = "On", false
			case "window-invalid":
				r.endpoint.openErr, windowed = httpsboot.ErrWindowInvalid, true
				r.bmc.lab.power, r.bmc.certificate = "On", false
			case "installs-off":
				r.endpoint.openErr, windowed = installsOffError(t), true
				r.bmc.lab.power, r.bmc.certificate = "On", false
			case "endpoint-installer-digest":
				r.endpoint.installer, windowed = "sha256:"+strings.Repeat("8", 64), true
				r.bmc.lab.power, r.bmc.certificate = "On", false
			case "no-etag":
				r.bmc.noETag, windowed = true, true
			case "changed-before-arm":
				windowed = true
				r.bmc.beforePatch = func(d *diagBMC, enabled string) {
					if enabled == "Once" {
						d.set("Once", "Pxe", nil)
					}
				}
			case "arm-rejected":
				r.bmc.rejectArm, windowed = true, true
			case "bootstrap-secret":
				spec := staffInstallSpec()
				spec.BootstrapSecretRef = &ops.BootstrapSecretReference{Name: "edge-worker-cloud-init"}
				r.reassign(t, spec)
			}
			result, _ := r.run(t)
			if scenario == "bootstrap-secret" && (result.Reason != custody.ReasonInputMismatch || result.Message != "the bootstrap payload was not delivered") {
				t.Fatalf("result = %+v", result)
			}
			patches, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || len(resets) != 0 {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if result.Reason == custody.ReasonStepFailed {
				t.Fatalf("a refusal is reported unproven: %+v", result)
			}
			// A refused or rejected arm reaches the BMC as one PATCH that
			// applied nothing; every other refusal sends none.
			wantPatches := 0
			if scenario == "changed-before-arm" || scenario == "arm-rejected" {
				wantPatches = 1
			}
			if len(patches) != wantPatches {
				t.Fatalf("%d boot PATCHes", len(patches))
			}
			if posts := r.enrollments(); len(posts) != enrollments {
				t.Fatalf("%d certificate POSTs", len(posts))
			}
			if opens, _ := r.endpoint.counts(); windowed != (opens == 1) {
				t.Fatalf("%d window opens", opens)
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("a refused install left its window open")
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("a refused install kept its report token")
			}
			// Nothing was done to the server, so the message names nothing
			// done to it.
			if strings.Contains(result.Message, "before failing") {
				t.Fatalf("a refusal that changed nothing says the worker changed the server: %s", result.Message)
			}
			if scenario == "root-not-a-certificate" && len(r.journal(t)) != 0 {
				t.Fatalf("journal %v", r.journal(t))
			}
		})
	}
}

// TestHTTPSInstallRerunAfterSiteRestartIsUnproven is a site process that
// restarted mid-install: its in-memory journal is gone, but the endpoint
// still holds the operation's window. The rerun is unproven: it never changes
// power or opens a window, and it undoes, closing the window and clearing
// the consumed override that is still the install's.
func TestHTTPSInstallRerunAfterSiteRestartIsUnproven(t *testing.T) {
	r := newInstallRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.bmc.installer = func(l *installLab) {
		cancel()
		installs(l)
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.runner.Store = site.NewStore(nil)
	r.runner.Results = site.NewResults(r.runner.Store)
	r.bmc.lab.store = r.runner.Store
	r.bmc.installer = nil
	patchesBefore, resetsBefore := r.bootRequests()
	opensBefore, _ := r.endpoint.counts()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "already holds this operation's install window") {
		t.Fatalf("%+v", result)
	}
	patches, resets := r.bootRequests()
	opens, _ := r.endpoint.counts()
	if len(resets) != len(resetsBefore) || opens != opensBefore {
		t.Fatal("the rerun changed power or opened a window")
	}
	if len(patches) != len(patchesBefore)+1 || string(patches[len(patches)-1]["BootSourceOverrideEnabled"]) != `"Disabled"` || !r.restored() {
		t.Fatalf("the rerun did not clear the consumed override: %d patches, restored %v", len(patches), r.restored())
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the rerun left the earlier window open")
	}
	if journal := r.journal(t); !slices.Equal(journal, []string{stepInstallRestore, stepInstallClose}) {
		t.Fatalf("the rerun journaled %v", journal)
	}
}

// TestHTTPSInstallObservesALostPowerOn is a worker stopped while its
// power on was in flight: the resumed worker observes it and never sends a
// second power on or arm.
func TestHTTPSInstallObservesALostPowerOn(t *testing.T) {
	r := newInstallRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	once := sync.Once{}
	r.bmc.onPower = func() { once.Do(cancel) }
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if status, _ := r.endpoint.window(r.bmc.key); r.bmc.power() == "Off" && status.Installer.State == httpsboot.InstallerWritten {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the installer never ran")
		}
	}
	r.bmc.onPower = nil
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil {
		t.Fatalf("%+v", result)
	}
	patches, resets := r.bootRequests()
	if len(patches) != 2 || !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("%d patches, resets %v", len(patches), resets)
	}
	if opens, _ := r.endpoint.counts(); opens != 1 {
		t.Fatalf("%d window opens", opens)
	}
}

func TestHTTPSInstallLostWindowOpenIsObserved(t *testing.T) {
	r := newInstallRun(t)
	r.endpoint.dropOpen = true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); len(resets) != 0 {
		t.Fatal("the BMC was touched after an unknown window open")
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the undo did not close the window")
	}
}

func TestHTTPSInstallFailuresUndoWithoutPower(t *testing.T) {
	for _, scenario := range []string{"installer-failed", "window-lost", "config-consumed", "off-before-written", "restore-taken-over", "restore-rejected",
		"no-report", "wrong-uuid", "wrong-disk", "wrong-image", "bios", "other-source", "duplicate", "deadline"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			wantResets, wantRestored, wantReason := []string{"On", "On"}, true, custody.ReasonStepFailed
			wantMessage := ""
			switch scenario {
			case "installer-failed":
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
						s.Served.Config = true
						s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: "uuid-mismatch"}
					})
				}
				wantResets, wantMessage = []string{"On"}, "the installer failed before writing the disk: uuid-mismatch"
			case "window-lost":
				r.bmc.installer = func(l *installLab) { l.endpoint.forget() }
				wantResets, wantMessage = []string{"On"}, lostInstallWindow
			case "config-consumed":
				r.worker.Now = fastClock()
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Served.Script, s.Served.Config = true, true })
				}
				wantResets, wantMessage = []string{"On"}, "the fetch window ended with no installer running: its config was consumed, and a failed transfer or a dead installer never used it"
			case "off-before-written":
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Served.Config = true })
					l.powerOff()
				}
				wantResets, wantMessage = []string{"On"}, "the server powered off before the installer reported the disk written"
			case "restore-taken-over":
				r.bmc.installer = func(l *installLab) {
					l.diagBMC.mu.Lock()
					l.set("Once", "Pxe", json.RawMessage(`"https://198.51.100.9/someone-else.efi"`))
					l.diagBMC.mu.Unlock()
					installs(l)
				}
				wantResets, wantRestored = []string{"On"}, false
				wantMessage = "the boot settings restore is unverified: someone else changed the boot settings after the arm; they were left in place and not restored"
			case "restore-rejected":
				r.bmc.rejectRestore = true
				wantResets, wantRestored = []string{"On"}, false
				wantMessage = "the boot settings restore is unverified: the BMC rejected the restore; the boot override could not be shown cleared and may still be armed"
			case "no-report":
				r.bmc.disk = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.ReportOpen = false })
				}
				wantMessage = "the report window closed with no first-boot report"
			case "wrong-uuid":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.SystemUUID = "00000000-0000-4000-8000-000000000099" })
				wantMessage = "the first-boot report does not prove the install: the reported system UUID is not the admitted one"
			case "wrong-disk":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.RootDiskSerial = "NVME-DECOY-02" })
				wantMessage = "the first-boot report does not prove the install: the reported root disk is not the target disk"
			case "wrong-image":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.ImageDigest = "sha256:" + strings.Repeat("9", 64) })
				wantMessage = "the first-boot report does not prove the install: the reported image is not the admitted one"
			case "bios":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.BootMode = "BIOS" })
				wantMessage = "the first-boot report does not prove the install: the installed OS did not boot in UEFI mode"
			case "other-source":
				r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.From = "192.0.2.99" })
				wantMessage = "the first-boot report does not prove the install: the report did not come from the window's pinned source"
			case "duplicate":
				r.bmc.disk = func(l *installLab) {
					firstBootReport(nil)(l)
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Duplicates = 1 })
				}
				wantMessage = "the first-boot report does not prove the install: the window took a different second report, so two installs reported"
			case "deadline":
				r.work.Deadline, r.worker.MinFetch = time.Now().Add(400*time.Millisecond), time.Millisecond
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Served.Config = true })
				}
				r.bmc.lateConsume = true
				wantResets, wantReason = []string{"On"}, custody.ReasonDeadlineExceeded
			}
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || result.Reason != wantReason || !slices.Equal(resets, wantResets) {
				t.Fatalf("%+v after resets %v", result, resets)
			}
			if wantMessage != "" && result.Message != wantMessage {
				t.Fatalf("status message %q, want %q", result.Message, wantMessage)
			}
			// The site names only the causes it observed, and every failure
			// carries what the disk proofs read: the window was opened, and
			// what the endpoint shows of it and of the installer.
			wantCause := map[string]ops.CauseReason{"config-consumed": ops.CauseInstallerNotStarted, "off-before-written": ops.CauseServerPoweredOff}[scenario]
			if result.Cause != wantCause || result.Unsent {
				t.Fatalf("cause %q, unsent %v, want %q", result.Cause, result.Unsent, wantCause)
			}
			var proofs ops.InstallationEvidence
			if err := json.Unmarshal(result.Evidence, &proofs); err != nil || proofs.Window == nil || !proofs.Window.Opened {
				t.Fatalf("evidence %s", result.Evidence)
			}
			if scenario == "installer-failed" && (proofs.Installer == nil || proofs.Installer.State != httpsboot.InstallerFailed || proofs.Installer.Code != "uuid-mismatch" || !proofs.Window.ConfigHandedOut) {
				t.Fatalf("installer evidence %s", result.Evidence)
			}
			if r.restored() != wantRestored {
				t.Fatalf("boot settings restored %v", r.restored())
			}
			if scenario == "deadline" && r.bmc.power() != "On" {
				t.Fatal("the undo changed power")
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("a failed install left its window open")
			}
			if journal := r.journal(t); len(journal) > 8 {
				t.Fatalf("journal %v", journal)
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("a failed install kept its report token")
			}
			if again, _ := r.run(t); again.Phase != result.Phase || again.Message != result.Message {
				t.Fatal("a rerun changed the result")
			}
			if _, rs := r.bootRequests(); len(rs) != len(resets) {
				t.Fatal("a rerun sent another power effect")
			}
		})
	}
}

// A boot that fetched no installer config ran no installer, so a server the
// install found off is powered off again rather than left running whatever
// firmware booted instead. The message says how far the boot got.
func TestHTTPSInstallNothingFetchedReturnsPower(t *testing.T) {
	const prefix = "the fetch window ended before an installer reported: "
	for name, test := range map[string]struct {
		change      func(*installRun)
		resets      []string
		power       string
		message     string
		journalLast string
	}{
		"override never taken": {
			change: func(r *installRun) { r.bmc.lateConsume = true },
			resets: []string{"On", "GracefulShutdown"}, power: "Off", journalLast: stepInstallPowerReturn,
			message: prefix + "no request for the loader reached the boot endpoint, and the BMC still shows the one-time HTTP boot override, which some BMCs show after firmware takes it. " +
				"Firmware either skipped the override and booted from its boot order, or tried a network boot that never reached the endpoint. " +
				"Check HTTP boot and the boot order in the BIOS, DHCP on the boot NIC, and the route and TLS to the endpoint; the server was shown powered off, as it was before the install",
		},
		"override taken, nothing fetched": {
			resets: []string{"On", "GracefulShutdown"}, power: "Off", journalLast: stepInstallPowerReturn,
			message: prefix + "firmware took the one-time HTTP boot override, and no request for the loader reached the boot endpoint: firmware may have refused the endpoint's certificate or could not reach it; " +
				"the server was shown powered off, as it was before the install",
		},
		"loader fetched": {
			change: func(r *installRun) {
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Served.Loader = true })
				}
			},
			resets: []string{"On", "GracefulShutdown"}, power: "Off", journalLast: stepInstallPowerReturn,
			message: prefix + "firmware fetched the loader over HTTPS, and the boot endpoint had recorded no fetch of the installer's config; the server was shown powered off, as it was before the install",
		},
		"a graceful shutdown the firmware ignores": {
			change: func(r *installRun) {
				r.bmc.resetTypes = []string{"On", "GracefulShutdown", "ForceOff"}
				r.bmc.noOff = true
				r.worker.ShutdownWait = 20 * time.Millisecond
			},
			resets: []string{"On", "GracefulShutdown", "ForceOff"}, power: "Off", journalLast: stepInstallPowerReturn,
			message: prefix + "firmware took the one-time HTTP boot override, and no request for the loader reached the boot endpoint: firmware may have refused the endpoint's certificate or could not reach it; " +
				"the server was shown powered off, as it was before the install",
		},
		"found on": {
			change: func(r *installRun) { r.bmc.lab.power = "On" },
			resets: []string{"GracefulShutdown", "On"}, power: "On", journalLast: stepInstallClose,
			message: prefix + "firmware took the one-time HTTP boot override, and no request for the loader reached the boot endpoint: firmware may have refused the endpoint's certificate or could not reach it; " +
				"the server was on before the install, so its power was left as firmware left it; the worker powered the server off before failing, and that is not undone",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.installer = nil
			if test.change != nil {
				test.change(r)
			}
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !slices.Equal(resets, test.resets) || r.bmc.power() != test.power {
				t.Fatalf("%+v after resets %v, power %s", result, resets, r.bmc.power())
			}
			if result.Message != test.message {
				t.Fatalf("status message %q, want %q", result.Message, test.message)
			}
			if journal := r.journal(t); journal[len(journal)-1] != test.journalLast {
				t.Fatalf("journal %v", journal)
			}
			if !r.restored() {
				t.Fatal("the override was not cleared")
			}
			if again, _ := r.run(t); again.Message != result.Message {
				t.Fatal("a rerun changed the result")
			}
			if _, again := r.bootRequests(); len(again) != len(resets) {
				t.Fatal("a rerun sent another power effect")
			}
		})
	}
}

func TestHTTPSInstallReturnsTheBootOrderAnArmChanged(t *testing.T) {
	const left = "so the boot order was left as it is"
	recorded := []string{"Boot0000", "Boot0001", "Boot0002"}
	inserted := append([]string{"Boot0004"}, recorded...)
	for name, test := range map[string]struct {
		change  func(*installRun)
		order   []string
		message string
	}{
		"nothing fetched": {
			order:   []string{"Boot0000", "Boot0001", "Boot0002", "Boot0004"},
			message: "the boot order was restored to the one read before the install, with the entries added since moved after it",
		},
		"the BMC refuses the order": {
			change:  func(r *installRun) { r.bmc.refuseOrder = orderUnknown },
			order:   inserted,
			message: orderRefusedMessage,
		},
		"the order refused for another reason": {
			change: func(r *installRun) {
				r.bmc.refuseOrder = `{"error":{"code":"Base.1.10.GeneralError","message":"busy"}}`
			},
			order:   inserted,
			message: "the boot order could not be shown restored to the one read before the install, so it may still put the HTTP boot entry first",
		},
		"the added entry is already last": {
			change: func(r *installRun) {
				r.bmc.afterPatch, r.bmc.refuseOrder = armedOrder(append(slices.Clone(recorded), "Boot0004")...), orderUnknown
			},
			order:   []string{"Boot0000", "Boot0001", "Boot0002", "Boot0004"},
			message: "the server was shown powered off, as it was before the install",
		},
		"config fetched": {
			change: func(r *installRun) {
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Served.Config = true })
				}
			},
			order:   inserted,
			message: "the installer's config was handed out or the installer reported, so the boot order was left as the installer may have set it",
		},
		"a recorded entry removed": {
			change:  func(r *installRun) { r.bmc.afterPatch = armedOrder("Boot0004", "Boot0000", "Boot0001") },
			order:   []string{"Boot0004", "Boot0000", "Boot0001"},
			message: "the boot order differs from the one read before the install by more than added entries, so it was left as it is",
		},
		"a person's reorder": {
			change:  func(r *installRun) { r.bmc.afterPatch = armedOrder("Boot0002", "Boot0000", "Boot0001") },
			order:   []string{"Boot0002", "Boot0000", "Boot0001"},
			message: "the boot order differs from the one read before the install by more than added entries, so it was left as it is",
		},
		"superseded": {
			change:  func(r *installRun) { r.endpoint.onClose = func() { r.runner.Store.Raise(device, 2) } },
			order:   inserted,
			message: "a newer operation holds the Device, " + left,
		},
		"window not found": {
			change:  func(r *installRun) { r.endpoint.onClose = func() { delete(r.endpoint.windows, r.bmc.key) } },
			order:   inserted,
			message: "the install window could not be read again as this install's and closed, " + left + " and may still put the HTTP boot entry first",
		},
		"window still open": {
			change: func(r *installRun) {
				r.endpoint.onRead = func(int) {
					r.endpoint.mu.Lock()
					defer r.endpoint.mu.Unlock()
					if status, ok := r.endpoint.windows[r.bmc.key]; ok && r.endpoint.closes > 0 {
						status.Closed, status.FetchOpen = false, true
					}
				}
			},
			order:   inserted,
			message: "the install window could not be read again as this install's and closed, " + left + " and may still put the HTTP boot entry first",
		},
		"close unproven": {
			change:  func(r *installRun) { r.endpoint.closeFailures = 100 },
			order:   inserted,
			message: "the install window was not shown closed, " + left + " and may still put the HTTP boot entry first",
		},
		"override not cleared": {
			change:  func(r *installRun) { r.bmc.rejectRestore = true },
			order:   inserted,
			message: "the boot override was not shown cleared, " + left + " and may still put the HTTP boot entry first",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.installer = nil
			r.bmc.afterPatch = armedOrder(inserted...)
			powerAtOrder := ""
			r.bmc.beforePatch = func(d *diagBMC, enabled string) {
				if enabled == "" {
					d.lab.mu.Lock()
					powerAtOrder = d.lab.power
					d.lab.mu.Unlock()
				}
			}
			if test.change != nil {
				test.change(r)
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed {
				t.Fatalf("%+v", result)
			}
			r.bmc.diagBMC.mu.Lock()
			order := slices.Clone(r.bmc.bootOrder)
			r.bmc.diagBMC.mu.Unlock()
			if !slices.Equal(order, test.order) {
				t.Fatalf("boot order %v, want %v (recorded %v)", order, test.order, recorded)
			}
			if !strings.HasSuffix(result.Message, test.message) || len(result.Message) > 1024 {
				t.Fatalf("message %q", result.Message)
			}
			if name == "nothing fetched" && powerAtOrder != "Off" {
				t.Fatalf("the boot order was sent with the server %q, not after the power return", powerAtOrder)
			}
			patches, _ := r.bootRequests()
			if again, _ := r.run(t); again.Message != result.Message {
				t.Fatal("a rerun changed the result")
			}
			if again, _ := r.bootRequests(); len(again) != len(patches) {
				t.Fatal("a rerun sent another PATCH")
			}
		})
	}
}

const (
	orderUnknown        = `{"error":{"code":"Base.1.10.GeneralError","@Message.ExtendedInfo":[{"MessageId":"Base.1.10.PropertyUnknown","MessageArgs":["BootOrder"],"RelatedProperties":["BootOrder"]}]}}`
	orderRefusedMessage = "this BMC refused to let Fleet change the boot order, so the HTTP boot entry may stay first. " +
		"Boots are slower while it does, but an OS on the disk should still start, and a later boot or a successful install may put the OS first again"
)

func TestHTTPSInstallSendsARefusedBootOrderOnce(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Now = fastClock()
	r.bmc.installer, r.bmc.refuseOrder = nil, orderUnknown
	r.bmc.afterPatch = armedOrder("Boot0004", "Boot0000", "Boot0001", "Boot0002")
	ctx, cancel := context.WithCancel(context.Background())
	sent := 0
	r.bmc.beforePatch = func(_ *diagBMC, enabled string) {
		if enabled == "" {
			sent++
			cancel()
		}
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.HasSuffix(result.Message, orderRefusedMessage) {
		t.Fatalf("%+v", result)
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if sent != 1 {
		t.Fatalf("the refused boot order was sent %d times", sent)
	}
}

func TestHTTPSInstallAdoptedWindowLeavesTheBootOrder(t *testing.T) {
	r := newInstallRun(t)
	r.stopAfterPatch(t, "Once")
	inserted := []string{"Boot0004", "Boot0000", "Boot0001", "Boot0002"}
	r.bmc.diagBMC.mu.Lock()
	r.bmc.bootOrder = slices.Clone(inserted)
	r.bmc.diagBMC.etag++
	r.bmc.diagBMC.mu.Unlock()
	r.restartSite()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !r.restored() || strings.Contains(result.Message, "boot order") {
		t.Fatalf("%+v", result)
	}
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	if !slices.Equal(r.bmc.bootOrder, inserted) {
		t.Fatalf("boot order %v", r.bmc.bootOrder)
	}
}

func armedOrder(order ...string) func(*diagBMC, string) {
	return func(d *diagBMC, enabled string) {
		if enabled == "Once" {
			d.bootOrder = slices.Clone(order)
		}
	}
}

// The power and the boot order are returned only on a read that shows the
// window closed and its config never handed out.
func TestHTTPSInstallReturnsPowerOnlyWhenTheConfigWasNeverTaken(t *testing.T) {
	const (
		reported  = "the installer's config was handed out or the installer reported as the window ended, so the server's power was left as it is"
		unproven  = "the install window could not be read again as this install's and closed to show whether the installer's config was handed out, so the server's power was left as it is"
		older     = "the boot endpoint runs an older build that does not say whether the installer's config was handed out, so the server's power was left as it is"
		returned  = "the server was shown powered off, as it was before the install"
		handedOut = "its config was handed out, and the boot endpoint has no record that all of it arrived, so an installer may be running"
	)
	taken := func(s *httpsboot.WindowStatus) { yes := true; s.ConfigTaken = &yes }
	atClose := func(change func(*httpsboot.WindowStatus)) func(*installRun) {
		return func(r *installRun) {
			r.endpoint.onClose = func() {
				if status, ok := r.endpoint.windows[r.bmc.key]; ok {
					change(status)
				}
			}
		}
	}
	for name, test := range map[string]struct {
		change  func(*installRun)
		message string
		off     bool
	}{
		"never taken": {change: func(*installRun) {}, message: returned, off: true},
		"never taken, the close seen on a later read": {
			change: func(r *installRun) { r.endpoint.behindCloses = closeAttempts - 1 }, message: returned, off: true,
		},
		"taken and not marked served at the fetch deadline": {
			change: func(r *installRun) {
				r.bmc.installer = func(l *installLab) { l.endpoint.change(l.key, taken) }
			},
			message: handedOut,
		},
		"taken as the window ends":  {change: atClose(taken), message: reported},
		"served as the window ends": {change: atClose(func(s *httpsboot.WindowStatus) { s.Served.Config = true }), message: reported},
		"the installer reported as the window ends": {
			change: atClose(func(s *httpsboot.WindowStatus) { s.Installer.State = httpsboot.InstallerStarted }), message: reported,
		},
		"the close never seen": {change: func(r *installRun) { r.endpoint.behindCloses = 1 << 30 }, message: unproven},
		"the close failed":     {change: func(r *installRun) { r.endpoint.closeFailures = 1 << 30 }, message: unproven},
		"the read failed": {
			change:  func(r *installRun) { r.endpoint.onClose = func() { r.endpoint.windowErr = errors.New("unreachable") } },
			message: unproven,
		},
		"an older endpoint": {change: func(r *installRun) { r.endpoint.olderStatus = true }, message: older},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.installer = nil
			recorded, armed := []string{"Boot0000", "Boot0001"}, []string{"Boot0004", "Boot0000", "Boot0001"}
			r.bmc.mu.Lock()
			r.bmc.bootOrder = slices.Clone(recorded)
			r.bmc.mu.Unlock()
			r.bmc.afterPatch = armedOrder(armed...)
			test.change(r)
			result, _ := r.run(t)
			_, resets := r.bootRequests()
			want, power, order := []string{"On"}, "On", armed
			if test.off {
				want, power, order = []string{"On", "GracefulShutdown"}, "Off", []string{"Boot0000", "Boot0001", "Boot0004"}
			}
			if result.Phase != ops.PhaseFailed || !slices.Equal(resets, want) || r.bmc.power() != power {
				t.Fatalf("%+v after resets %v, power %s", result, resets, r.bmc.power())
			}
			if !strings.Contains(result.Message, test.message) || strings.Contains(result.Message, "nothing fetched") || strings.Contains(result.Message, "no installer running") {
				t.Fatalf("message %q", result.Message)
			}
			r.bmc.mu.Lock()
			defer r.bmc.mu.Unlock()
			if !slices.Equal(r.bmc.bootOrder, order) {
				t.Fatalf("boot order %v, want %v", r.bmc.bootOrder, order)
			}
		})
	}
}

// A newer admission stops the power return: the superseded worker sends
// the server nothing more.
func TestHTTPSInstallNothingFetchedSupersededSendsNoPower(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Now = fastClock()
	r.bmc.installer = nil
	r.endpoint.onClose = func() {
		r.runner.Store.Raise(device, 2)
	}
	result, _ := r.run(t)
	_, resets := r.bootRequests()
	if result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"On"}) || r.bmc.power() != "On" {
		t.Fatalf("%+v after resets %v", result, resets)
	}
	if !strings.HasSuffix(result.Message, "a newer operation holds the Device, so the server's power was left as it is") {
		t.Fatalf("message %q", result.Message)
	}
}

func TestHTTPSInstallChecksTheSystem(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Endpoint = nil
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); len(resets) != 0 {
		t.Fatal("an unconfigured site touched the BMC")
	}
}

// restartSite drops the site's store, as a site process restart does. The
// runner keeps its begun records, as the cluster does.
func (r *installRun) restartSite() {
	r.runner.Store = site.NewStore(r.clock)
	r.runner.Results = site.NewResults(r.runner.Store)
	r.bmc.lab.store = r.runner.Store
}

// stopAfterPatch stops the worker from outside right after the BMC applied a
// Boot PATCH that set BootSourceOverrideEnabled to enabled.
func (r *installRun) stopAfterPatch(t *testing.T, enabled string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	r.bmc.afterPatch = func(_ *diagBMC, patched string) {
		if patched == enabled {
			once.Do(cancel)
		}
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.bmc.afterPatch = nil
}

func (r *installRun) armed() bool {
	r.bmc.diagBMC.mu.Lock()
	defer r.bmc.diagBMC.mu.Unlock()
	return r.bmc.enabled == "Once" && r.bmc.target == "UefiHttp"
}

// TestHTTPSInstallStoppedAfterTheRestoreIsUnknown is a worker stopped from
// outside after the restore, as a drain that reached its limit stops one,
// with the server off and its boot settings cleared. The next site process
// has no journal and finds the begun record. It ends unknown in every case,
// also when the endpoint restarted and holds no window, the settings are
// cleared and the server is off: neither the journal nor the window
// survived, and only the record shows that the install may have written the
// disk.
func TestHTTPSInstallStoppedAfterTheRestoreIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		// endpointRestarts loses the window; poweredOn is a server found
		// running, as one the installer or the installed OS booted.
		endpointRestarts, poweredOn bool
		now                         func(*installRun) time.Time
		reason, message             string
	}{
		{name: "window still held", now: rightAfterAdmission, reason: custody.ReasonStepFailed, message: "already holds this operation's install window"},
		{name: "window lost and server on", endpointRestarts: true, poweredOn: true, now: rightAfterAdmission, reason: custody.ReasonStepFailed, message: "the server is not powered off"},
		{name: "window lost and server off", endpointRestarts: true, now: rightAfterAdmission, reason: custody.ReasonStepFailed, message: "That does not show that nothing ran"},
		{name: "window lost and server off, past the deadline", endpointRestarts: true, now: afterTheDeadline, reason: custody.ReasonDeadlineExceeded, message: "the operation's deadline passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallRun(t)
			r.work.Deadline = time.Now().Add(time.Hour)
			r.stopAfterPatch(t, "Disabled")
			if !r.restored() || r.bmc.power() != "Off" {
				t.Fatal("the first run did not stop after the restore with the server off")
			}
			if tc.endpointRestarts {
				r.endpoint.forget()
			}
			if tc.poweredOn {
				r.bmc.lab.mu.Lock()
				r.bmc.lab.power = "On"
				r.bmc.lab.mu.Unlock()
			}
			patchesBefore, resetsBefore := r.bootRequests()
			opensBefore, _ := r.endpoint.counts()
			r.restartSite()
			r.runner.Now = func() time.Time { return tc.now(r) }
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != tc.reason || !strings.Contains(result.Message, tc.message) {
				t.Fatalf("%+v", result)
			}
			if !custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, AdmittedAt: &metav1.Time{Time: r.work.AdmittedAt}}) {
				t.Fatalf("custody takes %q as proof that nothing ran", result.Reason)
			}
			patches, resets := r.bootRequests()
			if opens, _ := r.endpoint.counts(); len(resets) != len(resetsBefore) || opens != opensBefore || (tc.endpointRestarts && len(patches) != len(patchesBefore)) {
				t.Fatal("the recovery sent an effect")
			}
		})
	}
}

// lateRestart stops the worker right after the BMC applied a Boot PATCH that
// set the override to enabled, then starts a new site process with an empty
// store at the time now gives.
func (r *installRun) lateRestart(t *testing.T, enabled string, now func(*installRun) time.Time) {
	t.Helper()
	r.work.Deadline = time.Now().Add(time.Hour)
	r.stopAfterPatch(t, enabled)
	r.restartSite()
	r.runner.Now = func() time.Time { return now(r) }
}

// rightAfterAdmission is a restart seconds into the operation. The begun
// record, not the operation's age, is what sends the new process to recover.
func rightAfterAdmission(r *installRun) time.Time { return r.work.AdmittedAt.Add(time.Second) }

func afterTheDeadline(r *installRun) time.Time { return r.work.Deadline.Add(time.Second) }

// TestHTTPSInstallLateRestartUndoesAnArmedInstall is a site process that
// restarts with the one-time boot armed and the window open, seconds after
// the admission or after the operation's deadline. The new process has no
// journal and finds the begun record. It must not run the install again, or
// call it stale or expired and walk away: it
// finds the window, clears the override, closes the window and reports the
// outcome unknown, so nothing frees the server's claims while it is armed.
func TestHTTPSInstallLateRestartUndoesAnArmedInstall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		now    func(*installRun) time.Time
		reason string
		// customer is an allocation's install, whose window closes only for
		// its owner. The new process holds no record of the window.
		customer bool
	}{
		{name: "right after admission", now: rightAfterAdmission, reason: custody.ReasonStepFailed},
		{name: "after the deadline", now: afterTheDeadline, reason: custody.ReasonDeadlineExceeded},
		{name: "a customer install", now: rightAfterAdmission, reason: custody.ReasonStepFailed, customer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallRun(t)
			if tc.customer {
				const allocation, requestUID = "alloc-example", "00000000-0000-4000-8000-000000000001"
				spec := r.spec
				spec.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation}}
				spec.DeviceRef.Name = strings.TrimPrefix(device, "default/")
				spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: mac}
				r.reassign(t, spec)
				r.work.Operation.Name = custody.InstallationName(allocation, requestUID)
				r.work.Snapshot.Extra[custody.SnapshotInstallationUID] = requestUID
				r.bmc.lab.operation = r.work.Key()
				r.bmc.key = httpsboot.WindowKey(r.work.Key())
			}
			r.lateRestart(t, "Once", tc.now)
			if !r.armed() {
				t.Fatal("the first run did not stop with the override armed")
			}
			opensBefore, _ := r.endpoint.counts()
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != tc.reason || !strings.Contains(result.Message, "already holds this operation's install window") ||
				!strings.Contains(result.Message, "the outcome is unknown") {
				t.Fatalf("%+v", result)
			}
			if !custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, AdmittedAt: &metav1.Time{Time: r.work.AdmittedAt}}) {
				t.Fatalf("custody takes %q as proof that nothing ran", result.Reason)
			}
			if r.armed() || !r.restored() {
				t.Fatal("the late restart left the override armed")
			}
			if status, _ := r.endpoint.window(r.bmc.key); !status.Closed || status.FetchOpen {
				t.Fatal("the late restart left the window open")
			}
			if opens, _ := r.endpoint.counts(); opens != opensBefore {
				t.Fatal("the late restart opened a window")
			}
			r.endpoint.mu.Lock()
			owned := r.endpoint.ownedCloses
			r.endpoint.mu.Unlock()
			if tc.customer != (owned == 1) {
				t.Fatalf("%d closes named the window's owner", owned)
			}
			if _, resets := r.bootRequests(); len(resets) != 0 || r.bmc.power() != "Off" {
				t.Fatalf("the late restart changed power: %v", resets)
			}
		})
	}
}

// TestHTTPSInstallNoProcessBegan is a worker whose first start is long
// after the admission, as when the site was down or draining while the
// install was admitted. No begun record exists, so no site process sent the
// server or the endpoint anything. Inside the deadline the install runs and
// succeeds. Past it the install ends as nothing ran, with nothing read from
// the server's boot settings and nothing sent.
func TestHTTPSInstallNoProcessBegan(t *testing.T) {
	t.Run("within the deadline it runs", func(t *testing.T) {
		r := newInstallRun(t)
		r.work.AdmittedAt = time.Now().Add(-3 * time.Hour)
		result, _ := r.run(t)
		if result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
		if began, _ := r.runner.Begun.Began(context.Background(), r.work); !began {
			t.Fatal("the install ran with no begun record")
		}
	})
	for _, power := range []string{"Off", "On"} {
		t.Run("past the deadline nothing ran, server "+power, func(t *testing.T) {
			r := newInstallRun(t)
			r.work.Deadline = time.Now().Add(time.Hour)
			r.bmc.lab.mu.Lock()
			r.bmc.lab.power = power
			r.bmc.lab.mu.Unlock()
			r.runner.Now = func() time.Time { return afterTheDeadline(r) }
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStale || !strings.Contains(result.Message, "before any site process began it") {
				t.Fatalf("%+v", result)
			}
			if custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, AdmittedAt: &metav1.Time{Time: r.work.AdmittedAt}}) {
				t.Fatalf("custody takes %q as unproven", result.Reason)
			}
			patches, resets := r.bootRequests()
			if opens, closes := r.endpoint.counts(); len(patches) != 0 || len(resets) != 0 || opens != 0 || closes != 0 {
				t.Fatalf("an install no process began sent an effect: %d patches, resets %v, %d opens, %d closes", len(patches), resets, opens, closes)
			}
			if began, _ := r.runner.Begun.Began(context.Background(), r.work); began {
				t.Fatal("an install that never ran was recorded as begun")
			}
		})
	}
}

// TestHTTPSInstallBegunWithNoWindowIsUnknown is a site process that finds
// the begun record, no journal and no window at the endpoint, with no boot
// override pending: the site and the endpoint both restarted. Whatever the
// server's power shows, the outcome is unknown and nothing is sent. A server
// that is off is not proof that nothing ran.
func TestHTTPSInstallBegunWithNoWindowIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name            string
		power           string
		unreadable      bool
		now             func(*installRun) time.Time
		reason, message string
	}{
		{name: "off within the deadline", power: "Off", now: rightAfterAdmission, reason: custody.ReasonStepFailed, message: "That does not show that nothing ran"},
		{name: "off past the deadline", power: "Off", now: afterTheDeadline, reason: custody.ReasonDeadlineExceeded, message: "the operation's deadline passed"},
		{name: "on within the deadline", power: "On", now: rightAfterAdmission, reason: custody.ReasonStepFailed, message: "the server is not powered off"},
		{name: "on past the deadline", power: "On", now: afterTheDeadline, reason: custody.ReasonDeadlineExceeded, message: "the server is not powered off"},
		{name: "power state unreadable", power: "Off", unreadable: true, now: rightAfterAdmission, reason: custody.ReasonStepFailed, message: "power state could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallRun(t)
			r.work.Deadline = time.Now().Add(time.Hour)
			r.bmc.lab.mu.Lock()
			r.bmc.lab.power = tc.power
			r.bmc.lab.mu.Unlock()
			if tc.unreadable {
				r.bmc.diagBMC.mu.Lock()
				r.bmc.powerState = new(string)
				r.bmc.diagBMC.mu.Unlock()
			}
			// An earlier site process recorded that it began the install.
			if err := r.runner.Begun.Begin(context.Background(), r.work); err != nil {
				t.Fatal(err)
			}
			r.runner.Now = func() time.Time { return tc.now(r) }
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != tc.reason || !strings.Contains(result.Message, tc.message) {
				t.Fatalf("%+v", result)
			}
			if !strings.Contains(result.Message, "outcome is unknown") || !strings.Contains(result.Message, "sent nothing") {
				t.Fatalf("%+v", result)
			}
			if !custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, AdmittedAt: &metav1.Time{Time: r.work.AdmittedAt}}) {
				t.Fatalf("custody takes %q as proof that nothing ran", result.Reason)
			}
			patches, resets := r.bootRequests()
			if opens, closes := r.endpoint.counts(); len(patches) != 0 || len(resets) != 0 || opens != 0 || closes != 0 {
				t.Fatalf("a recovery that found nothing sent an effect: %d patches, resets %v, %d opens, %d closes", len(patches), resets, opens, closes)
			}
		})
	}
}

// TestHTTPSInstallLateRestartThatCannotTellIsUnknown is a restart that
// cannot tell what the earlier process left: the endpoint lost the window while the server
// is still armed, or the endpoint does not answer. The worker sends nothing
// and reports the outcome unknown, never stale.
func TestHTTPSInstallLateRestartThatCannotTellIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fault   func(*installRun)
		message string
	}{
		{name: "window lost and override armed", fault: func(r *installRun) { r.endpoint.forget() }, message: "has a boot override or HTTP boot URI pending"},
		{name: "endpoint unreachable", fault: func(r *installRun) {
			r.endpoint.mu.Lock()
			r.endpoint.unreachable = true
			r.endpoint.mu.Unlock()
		}, message: "could not reach the boot endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.RecoverLookup = 50 * time.Millisecond
			r.lateRestart(t, "Once", rightAfterAdmission)
			tc.fault(r)
			patchesBefore, _ := r.bootRequests()
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, tc.message) ||
				!strings.Contains(result.Message, "outcome is unknown") || (!strings.Contains(result.Message, "sent nothing") && !strings.Contains(result.Message, "sent the server nothing")) {
				t.Fatalf("%+v", result)
			}
			patches, resets := r.bootRequests()
			if len(patches) != len(patchesBefore) || len(resets) != 0 || !r.armed() {
				t.Fatalf("a worker that could not tell changed the server: %d patches after %d, resets %v", len(patches), len(patchesBefore), resets)
			}
		})
	}
}

// TestHTTPSInstallResumeAfterTheWindowIsLostIsUnproven is a worker stopped
// after its window opened, then resumed in the same site process after the
// boot endpoint lost the window. The journal pins the window's boot secret,
// so the resumed worker never re-opens, arms or powers on against another
// window.
func TestHTTPSInstallResumeAfterTheWindowIsLostIsUnproven(t *testing.T) {
	for _, stop := range []string{"after-window", "after-arm"} {
		t.Run(stop, func(t *testing.T) {
			r := newInstallRun(t)
			ctx, cancel := context.WithCancel(context.Background())
			var once sync.Once
			if stop == "after-window" {
				r.endpoint.afterOpen = func() { once.Do(cancel) }
			} else {
				r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
					if enabled == "Once" {
						once.Do(cancel)
					}
				}
			}
			if _, err := r.runWith(ctx); err == nil {
				t.Fatal("a stopped worker stored a result")
			}
			r.endpoint.afterOpen, r.bmc.afterPatch = nil, nil
			r.endpoint.forget()
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || result.Message != lostInstallWindow {
				t.Fatalf("%+v", result)
			}
			patches, resets := r.bootRequests()
			opens, _ := r.endpoint.counts()
			if len(resets) != 0 || opens != 1 {
				t.Fatalf("resets %v, %d window opens", resets, opens)
			}
			wantPatches := map[string]int{"after-window": 0, "after-arm": 2}[stop]
			if len(patches) != wantPatches || !r.restored() {
				t.Fatalf("%d patches, restored %v", len(patches), r.restored())
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("the report token outlived the run")
			}
		})
	}
}

// TestHTTPSInstallRerunUndoesAnEarlierProcessWindow is a site stopped right
// after its arm applied and restarted while the endpoint kept the window: the
// rerun closes the window and clears the armed override, and never powers on.
func TestHTTPSInstallRerunUndoesAnEarlierProcessWindow(t *testing.T) {
	r := newInstallRun(t)
	r.stopAfterPatch(t, "Once")
	if !r.armed() {
		t.Fatal("the first run did not stop with the override armed")
	}
	r.restartSite()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "already holds this operation's install window") {
		t.Fatalf("%+v", result)
	}
	if r.armed() || !r.restored() {
		t.Fatal("the rerun left the override armed")
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed || status.FetchOpen {
		t.Fatal("the rerun left the window open")
	}
	if _, resets := r.bootRequests(); len(resets) != 0 || r.bmc.power() != "Off" {
		t.Fatalf("the rerun changed power: %v", resets)
	}
}

// TestHTTPSInstallRefusesAReportBeforeTheDiskBoot is a holder of the
// installer's config posting the first-boot report before the installed OS
// could have booted: no report then proves the install.
func TestHTTPSInstallRefusesAReportBeforeTheDiskBoot(t *testing.T) {
	for _, when := range []string{"before-written", "never-written", "with-written", "during-restore"} {
		t.Run(when, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.installer = func(l *installLab) {
				switch when {
				case "before-written":
					firstBootReport(nil)(l)
					installs(l)
					return
				case "never-written":
					firstBootReport(nil)(l)
					return
				case "during-restore":
					installs(l)
					return
				}
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
					s.Served = httpsboot.Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true}
					s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerWritten}
					report := goodReport()
					s.Report = &report
				})
				l.powerOff()
			}
			if when == "never-written" {
				r.work.Deadline, r.worker.MinFetch = time.Now().Add(3*time.Second), time.Millisecond
			}
			if when == "during-restore" {
				r.worker.Settle = 200 * time.Millisecond
				r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
					if enabled == "Disabled" {
						go firstBootReport(nil)(r.bmc)
					}
				}
			}
			r.bmc.disk = nil
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed ||
				result.Message != "the boot endpoint took a first-boot report before the installed OS booted, so no report can prove the install" {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) {
				t.Fatalf("resets %v", resets)
			}
			if !r.restored() {
				t.Fatal("the override was left armed")
			}
			if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
				t.Fatal("the window was left open")
			}
		})
	}
}

// TestHTTPSInstallClearsANormalisedBootURI is a BMC that stores the loader
// URL with its default port spelled out. The arm cannot be read back as sent,
// so the install is unproven, but the undo still clears the override.
func TestHTTPSInstallClearsANormalisedBootURI(t *testing.T) {
	for _, scenario := range []string{"cleared", "clear-rejected"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.afterPatch = func(d *diagBMC, enabled string) {
				if enabled == "Once" {
					d.uri = json.RawMessage(strings.Replace(string(d.uri), "https://192.0.2.200/", "HTTPS://192.0.2.200:443/", 1))
				}
			}
			r.bmc.rejectRestore = scenario == "clear-rejected"
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.HasPrefix(result.Message, "the HTTP boot arm was sent and its outcome is unknown") {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); len(resets) != 0 {
				t.Fatalf("resets %v", resets)
			}
			cleared := strings.HasSuffix(result.Message, "; the boot override could not be shown cleared and may still be armed")
			if scenario == "cleared" && (!r.restored() || cleared) {
				t.Fatalf("restored %v: %q", r.restored(), result.Message)
			}
			if scenario == "clear-rejected" && (!r.armed() || !cleared) {
				t.Fatalf("armed %v: %q", r.armed(), result.Message)
			}
		})
	}
}

// TestHTTPSInstallRefusesAServerPoweredOnBeforeTheArm is a server someone
// powered on after the worker recorded it off: the arm is never applied.
func TestHTTPSInstallRefusesAServerPoweredOnBeforeTheArm(t *testing.T) {
	r := newInstallRun(t)
	// The second window read is the one that confirms the window just
	// before the arm, after the worker found the server off.
	r.endpoint.onRead = func(read int) {
		if read == 2 {
			r.bmc.lab.mu.Lock()
			r.bmc.lab.power = "On"
			r.bmc.lab.mu.Unlock()
		}
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || result.Message != "the server powered on after the boot settings were recorded; the arm was not sent" {
		t.Fatalf("%+v", result)
	}
	if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
		t.Fatalf("%d patches, resets %v", len(patches), resets)
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the window was left open")
	}
}

// TestHTTPSInstallWaitsForALatePowerState is a BMC that reports the new power
// state a moment after it accepted the power on.
func TestHTTPSInstallWaitsForALatePowerState(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.powerLag = 40 * time.Millisecond
	r.bmc.lateConsume = true
	r.bmc.installer = func(l *installLab) {
		time.Sleep(60 * time.Millisecond)
		installs(l)
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On"}) {
		t.Fatalf("resets %v", resets)
	}
}

func TestHTTPSInstallETags(t *testing.T) {
	t.Run("header-only", func(t *testing.T) {
		r := newInstallRun(t)
		r.bmc.etag = "header"
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
	})
	t.Run("settling", func(t *testing.T) {
		r := newInstallRun(t)
		r.bmc.etag = "settling"
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("an arm refused once while the boot settings stayed unchanged must be sent again: %+v", result)
		}
	})
	t.Run("weak", func(t *testing.T) {
		r := newInstallRun(t)
		r.bmc.etag = "weak"
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget ||
			result.Message != "the BMC refused the conditional arm although the boot settings had not changed, as with a weak ETag; it applied nothing" {
			t.Fatalf("%+v", result)
		}
		if patches, resets := r.bootRequests(); len(patches) != armPreconditionAttempts || len(resets) != 0 || !r.restored() {
			t.Fatalf("%d patches, resets %v", len(patches), resets)
		}
		if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
			t.Fatal("the window was left open")
		}
	})
}

// TestHTTPSInstallRecordsTheRestoredBootOrder is an installer that adds a
// boot option and clears BootNext, as an OS installer does. The restore
// leaves them, and the evidence names what it left.
func TestHTTPSInstallRecordsTheRestoredBootOrder(t *testing.T) {
	for _, scenario := range []string{"unchanged", "installer-reordered", "long-order"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			order := map[string][]string{"installer-reordered": {"Boot0004", "Boot0000", "Boot0001"},
				"long-order": {"Boot0004", "Boot0000", "Boot0001", "Boot0002", "Boot0003", "Boot0005", "Boot0006"}}[scenario]
			if order != nil {
				r.bmc.installer = func(l *installLab) {
					l.diagBMC.mu.Lock()
					l.bootOrder, l.bootNext = order, ""
					l.diagBMC.etag++
					l.diagBMC.mu.Unlock()
					installs(l)
				}
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || len(evidence.Steps) != 8 {
				t.Fatalf("%+v %+v", result, evidence.Steps)
			}
			want := map[string]string{
				"unchanged":           "boot-restored next=Boot0001 order=Boot0000,Boot0001,Boot0002",
				"installer-reordered": "boot-restored next=none order=Boot0004,Boot0000,Boot0001",
				"long-order":          "boot-restored next=none order=sha256:",
			}[scenario]
			if name := evidence.Steps[7].Name; !strings.HasPrefix(name, want) || len(name) > 63 {
				t.Fatalf("restored boot step %q", name)
			}
		})
	}
	if name := restoredBootStep(strings.Repeat("x", 80), []string{"Boot0001", "../../etc"}); strings.Contains(name, "xxxx") || strings.Contains(name, "etc") {
		t.Fatalf("a BMC value reached the evidence: %q", name)
	}
}

// TestHTTPSInstallWindowBounds is an operation whose deadline is later than
// the endpoint takes a report window: the request stays within its bounds.
func TestHTTPSInstallWindowBounds(t *testing.T) {
	r := newInstallRun(t)
	r.work.Deadline = time.Now().Add(3 * time.Hour)
	start := time.Now()
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
	r.endpoint.mu.Lock()
	request := r.endpoint.requests[r.bmc.key]
	r.endpoint.mu.Unlock()
	if request.FetchExpires.After(start.Add(httpsboot.InstallFetchWindow+time.Minute)) || request.ReportExpires.After(start.Add(custody.ServiceInstallationDeadline+time.Minute)) ||
		request.ReportExpires.Before(request.FetchExpires) {
		t.Fatalf("fetch %v, report %v", request.FetchExpires.Sub(start), request.ReportExpires.Sub(start))
	}
}

// TestHTTPSInstallEndpointWithInstallsOff is an endpoint that serves no
// install windows: the open is refused before any effect.
func TestHTTPSInstallEndpointWithInstallsOff(t *testing.T) {
	r := newInstallRun(t)
	r.endpoint.openErr = installsOffError(t)
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonMediaWindowRefused || result.Message != "the boot endpoint serves no install windows" {
		t.Fatalf("%+v", result)
	}
	if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
		t.Fatal("an effect was sent")
	}
}

// TestHTTPSInstallIgnoresRejectedReports is an endpoint that counted refused
// report posts. Anyone who reaches the endpoint can move that count, so it
// neither fails nor proves an install.
func TestHTTPSInstallIgnoresRejectedReports(t *testing.T) {
	for _, scenario := range []string{"valid", "mismatched"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			report := firstBootReport(nil)
			if scenario == "mismatched" {
				report = firstBootReport(func(report *httpsboot.ReceivedReport) { report.RootDiskSerial = "NVME-DECOY-02" })
			}
			r.bmc.disk = func(l *installLab) {
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Rejected = 7 })
				report(l)
			}
			result, _ := r.run(t)
			if scenario == "valid" && result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			if scenario == "mismatched" && (result.Phase != ops.PhaseFailed || result.Message != "the first-boot report does not prove the install: the reported root disk is not the target disk") {
				t.Fatalf("%+v", result)
			}
		})
	}
}

// TestHTTPSInstallResumedDiskPowerOnNeedsThePowerOn is a worker stopped while
// its disk power on was in flight, with a report already at the endpoint and
// the server not reported On. Only a reported On proves the disk boot; an
// empty or Unknown state proves nothing.
func TestHTTPSInstallResumedDiskPowerOnNeedsThePowerOn(t *testing.T) {
	for _, state := range []string{"Off", "", "Unknown"} {
		t.Run("state="+state, func(t *testing.T) {
			r := newInstallRun(t)
			ctx, cancel := context.WithCancel(context.Background())
			powerOns := 0
			r.bmc.onPower = func() {
				if powerOns++; powerOns == 2 {
					cancel()
				}
			}
			r.bmc.disk = nil
			if _, err := r.runWith(ctx); err == nil {
				t.Fatal("a stopped worker stored a result")
			}
			r.bmc.onPower = nil
			r.bmc.powerOff()
			firstBootReport(nil)(r.bmc)
			reported := state
			r.bmc.diagBMC.mu.Lock()
			r.bmc.powerState = &reported
			r.bmc.diagBMC.mu.Unlock()
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.HasPrefix(result.Message, "the power on was sent and was not observed") {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On", "On"}) {
				t.Fatalf("resets %v", resets)
			}
			if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
				t.Fatal("the window was left open")
			}
		})
	}
}

// TestHTTPSInstallReportClockChecks compares the endpoint's report time only
// with the report deadline, allowing custody's clock skew: an endpoint clock
// behind the site's passes, and a report stamped past the deadline fails.
func TestHTTPSInstallReportClockChecks(t *testing.T) {
	t.Run("endpoint-clock-behind", func(t *testing.T) {
		r := newInstallRun(t)
		r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) { report.ReceivedAt = r.work.AdmittedAt.Truncate(time.Second) })
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
	})
	t.Run("past-the-deadline", func(t *testing.T) {
		r := newInstallRun(t)
		r.bmc.disk = firstBootReport(func(report *httpsboot.ReceivedReport) {
			report.ReceivedAt = time.Now().Add(custody.ServiceInstallationDeadline + custody.FirstBootClockSkew + time.Minute)
		})
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || result.Message != "the first-boot report was received after the report window's deadline" {
			t.Fatalf("%+v", result)
		}
	})
}

// TestHTTPSInstallRetriesAFailedRestore is a restore whose read or PATCH
// timed out, or whose PATCH applied with its response lost: the undo sends
// the guarded clear again, so the override never stays armed.
func TestHTTPSInstallRetriesAFailedRestore(t *testing.T) {
	for _, fault := range []string{"read", "patch", "patch-applied"} {
		t.Run(fault, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.restoreFault = fault
			result, _ := r.run(t)
			if r.bmc.restoreFault != "" {
				t.Fatal("the restore never met its fault")
			}
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed ||
				result.Message != "the boot settings restore is unverified: the restore was sent and its outcome is unknown" {
				t.Fatalf("%+v", result)
			}
			if !r.restored() {
				t.Fatal("the override was left armed")
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) {
				t.Fatalf("resets %v", resets)
			}
		})
	}
}

// TestHTTPSInstallResumesAJournaledRestore is a worker stopped after its
// restore was journaled and before it was sent: the resumed worker sends the
// guarded clear and finishes the install.
func TestHTTPSInstallResumesAJournaledRestore(t *testing.T) {
	r := newInstallRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.bmc.restoreFault, r.bmc.stop = "stop", cancel
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if r.restored() {
		t.Fatal("the restore applied before the stop")
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded || !r.restored() {
		t.Fatalf("%+v, restored %v", result, r.restored())
	}
}

// TestHTTPSInstallVerifiedSurvivesAFailedClose is a verified install whose
// window will not close: it retries the close and still succeeds, naming the
// failed close in its evidence when every attempt fails.
func TestHTTPSInstallVerifiedSurvivesAFailedClose(t *testing.T) {
	for failures, want := range map[int]string{1: stepInstallClose, closeAttempts: closeFailedStep} {
		t.Run(want, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.disk = func(l *installLab) {
				firstBootReport(nil)(l)
				l.endpoint.mu.Lock()
				l.endpoint.closeFailures = failures
				l.endpoint.mu.Unlock()
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			if !slices.ContainsFunc(evidence.Steps, func(step ops.StepEvidence) bool { return step.Name == want }) {
				t.Fatalf("steps %+v", evidence.Steps)
			}
			if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
				t.Fatal("the report token outlived the install")
			}
		})
	}
}

// TestHTTPSInstallResumedWindowReadErrorUndoes is a worker stopped while its
// window open was in flight. On resume the endpoint answers the window read
// with a refusal, which says nothing about the open, so the run is unproven
// and closes the window that may be open.
func TestHTTPSInstallResumedWindowReadErrorUndoes(t *testing.T) {
	for name, readErr := range map[string]error{
		"denied":       httpsboot.ErrWindowDenied,
		"installs-off": installsOffError(t),
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			ctx, cancel := context.WithCancel(context.Background())
			r.endpoint.dropOpen, r.endpoint.afterOpen = true, cancel
			if _, err := r.runWith(ctx); err == nil {
				t.Fatal("a stopped worker stored a result")
			}
			r.endpoint.dropOpen, r.endpoint.afterOpen, r.endpoint.windowErr = false, nil, readErr
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed {
				t.Fatalf("%+v", result)
			}
			r.endpoint.windowErr = nil
			if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
				t.Fatal("the window that may be open was left open")
			}
			if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 {
				t.Fatal("an effect was sent")
			}
		})
	}
}

// TestHTTPSInstallChecksTheWindowBeforeTheDiskPowerOn tampers with the
// window after the installer finished: a closed report window, or an
// endpoint that answers with another open under the window's key, stops the
// disk power on.
func TestHTTPSInstallChecksTheWindowBeforeTheDiskPowerOn(t *testing.T) {
	for scenario, want := range map[string]string{
		"report-window-ended": "the install window's report window ended before disk-power-on; it was not sent",
		"window-replaced":     lostInstallWindow,
	} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Settle = 100 * time.Millisecond
			r.bmc.afterPatch = func(_ *diagBMC, enabled string) {
				if enabled != "Disabled" {
					return
				}
				if scenario == "window-replaced" {
					go r.endpoint.replace()
					return
				}
				go r.endpoint.change(r.bmc.key, func(s *httpsboot.WindowStatus) { s.ReportOpen = false })
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Message != want {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"On"}) {
				t.Fatalf("resets %v", resets)
			}
		})
	}
}

// lostInstallWindow is what an install fails with when the endpoint holds no
// window, or another open, under the install's key.
const lostInstallWindow = "the boot endpoint no longer holds the install window this operation opened; the install's outcome is unknown"

// An endpoint process that is being replaced answers that it is unavailable
// for a moment. The worker asks again: the open, and the read before each
// effect on the server, wait for the endpoint and the install goes on. It
// is never read as a window that is gone.
func TestHTTPSInstallOutlivesAnEndpointThatIsBeingReplaced(t *testing.T) {
	r := newInstallRun(t)
	r.worker.EndpointWait, r.worker.EndpointRetry = 5*time.Second, time.Millisecond
	r.endpoint.unavailable, r.endpoint.unavailableOpens = 2, 3
	// Once the window is open, the read before the arm finds the endpoint
	// unavailable again.
	var once sync.Once
	r.endpoint.afterOpen = func() {
		once.Do(func() {
			r.endpoint.mu.Lock()
			r.endpoint.unavailable = 2
			r.endpoint.mu.Unlock()
		})
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("an install across an endpoint that was unavailable for a moment: %+v", result)
	}
	if opens, _ := r.endpoint.counts(); opens != 4 {
		t.Fatalf("%d opens, want the three the endpoint could not answer and the one it did", opens)
	}
}

// An endpoint that stays unavailable is not a window that is gone. An open
// it never answered is unproven and sends nothing to the server; a read it
// never answered stops the effect it guards without calling the window lost.
func TestHTTPSInstallAnUnavailableEndpointIsNotAMissingWindow(t *testing.T) {
	for scenario, want := range map[string]string{
		"before-anything": "the boot endpoint is unreachable or failed TLS verification",
		"at-the-open":     "the install window was requested and its outcome is unknown",
		"before-the-arm":  "the boot endpoint could not be read before " + stepInstallArm + "; it was not sent",
	} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.EndpointWait, r.worker.EndpointRetry = 30*time.Millisecond, time.Millisecond
			unavailable := func() {
				r.endpoint.mu.Lock()
				r.endpoint.unavailable = 1 << 30
				r.endpoint.mu.Unlock()
			}
			switch scenario {
			case "before-anything":
				unavailable()
			case "at-the-open":
				r.endpoint.unavailableOpens = 1 << 30
			default:
				r.endpoint.afterOpen = unavailable
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, want) || strings.Contains(result.Message, "no longer holds") {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); len(resets) != 0 {
				t.Fatalf("the server was powered against an endpoint that could not answer: %v", resets)
			}
		})
	}
}

// installsOffError is what the boot endpoint's evidence client returns when
// the endpoint answers 501 because installs are off.
func installsOffError(t *testing.T) error {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotImplemented) }))
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(strings.Repeat("t", httpsboot.MinTokenLength)), 0o600); err != nil {
		t.Fatal(err)
	}
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := httpsboot.NewEvidenceClient(server.URL, netip.MustParseAddr("127.0.0.1"), root, token, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = client.Window(context.Background(), "0123456789abcdef")
	if !errors.Is(err, httpsboot.ErrInstallsOff) {
		t.Fatalf("the client answered %v", err)
	}
	return err
}

// TestHTTPSInstallPreparesTheServerItself is an install of a server nobody
// prepared: the worker enrolls the boot root when Boot.Certificates does not
// hold it, with the owner GUID an AMI BMC demands, and powers a running
// server off, gracefully when that works and by force when it does not. The
// journal and the evidence record each change the worker made, in order, and
// custody takes the evidence.
func TestHTTPSInstallPreparesTheServerItself(t *testing.T) {
	for name, test := range map[string]struct {
		arrange  func(*installRun)
		prepared []string
		posts    int
		resets   []string
		enrolled string
	}{
		"root-not-enrolled": {func(r *installRun) { r.bmc.certificate = false }, []string{stepInstallEnrollRoot}, 1, []string{"On", "On"}, stepInstallEnrollRoot},
		"ami-owner-guid":    {func(r *installRun) { r.bmc.certificate, r.bmc.requireOwner = false, true }, []string{stepInstallEnrollRoot}, 2, []string{"On", "On"}, enrolledWithOwner},
		"powered-on":        {func(r *installRun) { r.bmc.lab.power = "On" }, []string{stepInstallPowerOff}, 0, []string{"GracefulShutdown", "On", "On"}, ""},
		"shutdown-ignored": {func(r *installRun) {
			r.bmc.lab.power, r.bmc.noOff, r.bmc.resetTypes = "On", true, []string{"On", "GracefulShutdown", "ForceOff"}
		}, []string{stepInstallPowerOff}, 0, []string{"GracefulShutdown", "ForceOff", "On", "On"}, ""},
		"force-off-only": {func(r *installRun) { r.bmc.lab.power, r.bmc.resetTypes = "On", []string{"On", "ForceOff"} }, []string{stepInstallPowerOff}, 0, []string{"ForceOff", "On", "On"}, ""},
		"unprepared": {func(r *installRun) { r.bmc.certificate, r.bmc.requireOwner, r.bmc.lab.power = false, true, "On" },
			[]string{stepInstallEnrollRoot, stepInstallPowerOff}, 2, []string{"GracefulShutdown", "On", "On"}, enrolledWithOwner},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.ShutdownWait = 50 * time.Millisecond
			test.arrange(r)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			// The window opens before the first write to the server, and
			// the journal and the evidence both say so.
			journal := append([]string{stepInstallRecord, stepInstallWindow}, append(slices.Clone(test.prepared), HTTPSInstallSteps[2:]...)...)
			if got := r.journal(t); !slices.Equal(got, journal) {
				t.Fatalf("journal %v, want %v", got, journal)
			}
			// The evidence names the enrollment by the POST the BMC took.
			named := slices.Clone(test.prepared)
			if test.enrolled != "" {
				named[0] = test.enrolled
			}
			steps := stepNames(evidence)
			if len(steps) != len(named)+8 || len(steps) > 10 || steps[0] != stepInstallWindow || !slices.Equal(steps[1:1+len(named)], named) || steps[1+len(named)] != stepInstallArm {
				t.Fatalf("evidence steps %v", steps)
			}
			if records, _ := r.runner.Store.Records(installEnrollRecord); len(records) != 0 {
				t.Fatalf("the finished install kept %d enrollment records", len(records))
			}
			posts := r.enrollments()
			if len(posts) != test.posts {
				t.Fatalf("%d certificate POSTs", len(posts))
			}
			for index, post := range posts {
				_, oem := post["Oem"]
				if oem != (index == 1) || post["CertificateType"] != "PEM" {
					t.Fatalf("certificate POST %d = %v", index, post)
				}
			}
			if len(posts) == 2 {
				if ami := posts[1]["Oem"].(map[string]any)["Ami"].(map[string]any); ami["OwnerGuid"] != redfish.BootCertificateOwner {
					t.Fatalf("the retry names owner %v", ami["OwnerGuid"])
				}
			}
			if patches, resets := r.bootRequests(); len(patches) != 2 || !slices.Equal(resets, test.resets) {
				t.Fatalf("%d boot PATCHes, resets %v, want %v", len(patches), resets, test.resets)
			}
			if again, _ := r.run(t); again.Phase != ops.PhaseSucceeded || len(r.enrollments()) != test.posts {
				t.Fatal("a rerun changed the result or enrolled again")
			}
			r.bmc.diagBMC.mu.Lock()
			enrolled, removals := r.bmc.certificate, r.bmc.removals
			r.bmc.diagBMC.mu.Unlock()
			if enrolled || removals != 1 {
				t.Fatalf("root enrolled %v after %d DELETEs", enrolled, removals)
			}
		})
	}
}

// TestHTTPSInstallFailureLeavesThePreparedServerAlone is an install of a
// running server with no boot root that fails. A window the endpoint refuses
// fails it before the first write: the BMC takes no enrollment and no reset,
// and the server keeps running. A failure after the worker enrolled the root
// and powered the server off closes the window and sends no reset.
func TestHTTPSInstallFailureLeavesThePreparedServerAlone(t *testing.T) {
	const did = "the worker powered the server off before failing, and that is not undone"
	const kept = "the worker powered the server off and enrolled the boot root before failing, and that is not undone"
	for _, scenario := range []string{"window-refused", "arm-rejected", "installer-failed"} {
		t.Run(scenario, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.ShutdownWait = 50 * time.Millisecond
			r.bmc.certificate, r.bmc.lab.power = false, "On"
			want, posts, power, removals := []string{"GracefulShutdown"}, 1, "Off", 0
			switch scenario {
			case "window-refused":
				r.endpoint.openErr = httpsboot.ErrWindowConflict
				want, posts, power, removals = nil, 0, "On", 0
			case "arm-rejected":
				r.bmc.rejectArm = true
			case "installer-failed":
				want, power, removals = append(want, "On"), "On", 0
				r.bmc.installer = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
						s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: "image-fetch"}
					})
				}
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, want) {
				t.Fatalf("resets %v, want %v", resets, want)
			}
			if r.bmc.power() != power {
				t.Fatalf("the server is %s, want %s", r.bmc.power(), power)
			}
			r.bmc.diagBMC.mu.Lock()
			enrolled := r.bmc.certificate
			r.bmc.diagBMC.mu.Unlock()
			if enrolled != (posts > removals) || len(r.enrollments()) != posts || r.bmc.removals != removals {
				t.Fatalf("root enrolled %v after %d POSTs and %d DELETEs, want %d and %d", enrolled, len(r.enrollments()), r.bmc.removals, posts, removals)
			}
			if strings.Contains(result.Message, "enrolled the boot root") != (posts > removals) {
				t.Fatalf("the message misnames the enrollment: %q", result.Message)
			}
			if status, found := r.endpoint.window(r.bmc.key); found && !status.Closed {
				t.Fatal("the failed install left its window open")
			}
			// Only a failure after the writes names them, and never as
			// nothing sent.
			if said := strings.Contains(result.Message, did) || strings.Contains(result.Message, kept); said != (posts == 1) {
				t.Fatalf("message %q", result.Message)
			}
			if posts == 1 && (strings.Contains(result.Message, "nothing was sent") || strings.Contains(result.Message, "nothing changed")) {
				t.Fatalf("a failure after two writes says nothing was sent: %q", result.Message)
			}
			if scenario == "window-refused" {
				if patches, _ := r.bootRequests(); len(patches) != 0 || !slices.Equal(r.journal(t), []string{stepInstallRecord, stepInstallWindow}) {
					t.Fatalf("%d boot PATCHes, journal %v", len(patches), r.journal(t))
				}
			}
		})
	}
}

// TestHTTPSInstallCannotPowerOff is a running server that ignores the
// shutdown on a BMC that offers no ForceOff: the install fails with its
// cause and with what the worker sent, the window closes and no power on is
// sent.
func TestHTTPSInstallCannotPowerOff(t *testing.T) {
	r := newInstallRun(t)
	r.worker.ShutdownWait = 30 * time.Millisecond
	r.bmc.lab.power, r.bmc.noOff = "On", true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "could not show it powered off") || !strings.Contains(result.Message, "the worker may have powered the server off before failing") {
		t.Fatalf("%+v", result)
	}
	if patches, resets := r.bootRequests(); len(patches) != 0 || !slices.Equal(resets, []string{"GracefulShutdown"}) {
		t.Fatalf("%d boot PATCHes, resets %v", len(patches), resets)
	}
	if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
		t.Fatal("the failed install left its window open")
	}
}

// stopAtEnroll stops the worker from outside after the BMC enrolled the
// root and before it answers, so the worker never learns the POST's outcome
// and the step is journaled but not done.
func (r *installRun) stopAtEnroll(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.bmc.onEnroll = func() {
		cancel()
		// The BMC answers only after the worker has given the request up.
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if journal := r.journal(t); !slices.Equal(journal, []string{stepInstallRecord, stepInstallWindow, stepInstallEnrollRoot}) {
		t.Fatalf("journal at the stop %v", journal)
	}
	if records, _ := r.runner.Store.Records(installEnrollRecord); len(records) != 0 {
		t.Fatal("the stopped worker recorded the POST's answer")
	}
	r.bmc.diagBMC.mu.Lock()
	r.bmc.onEnroll = nil
	r.bmc.diagBMC.mu.Unlock()
}

// TestHTTPSInstallObservesAJournaledEnrollment stops the worker after the
// BMC enrolled the root and before the step was recorded done. The resumed
// worker reads the collection, finds the root and posts nothing more.
func TestHTTPSInstallObservesAJournaledEnrollment(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.certificate = false
	r.stopAtEnroll(t)
	// The answer to the POST was lost with the worker, so the evidence
	// does not say which body the BMC took.
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 1 || stepNames(evidence)[1] != enrolledOwnerUnknown {
		t.Fatalf("%+v after %d certificate POSTs, steps %v", result, len(r.enrollments()), stepNames(evidence))
	}
}

// TestHTTPSInstallRequiresTheEnrolledRootReadBack is a BMC that answers the
// enrollment with success and never lists the root: the install stops
// before the server is powered or armed, closes its window and says the
// enrollment may have happened.
func TestHTTPSInstallRequiresTheEnrolledRootReadBack(t *testing.T) {
	r := newInstallRun(t)
	r.worker.EnrollObserve = 50 * time.Millisecond
	r.bmc.certificate = false
	r.bmc.onEnroll = func() {
		r.bmc.diagBMC.mu.Lock()
		r.bmc.certificate = false
		r.bmc.diagBMC.mu.Unlock()
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "does not show it") || !strings.Contains(result.Message, "the worker enrolled the boot root before failing") {
		t.Fatalf("%+v", result)
	}
	if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed || len(r.enrollments()) != 1 {
		t.Fatalf("window %+v, %d certificate POSTs", status, len(r.enrollments()))
	}
	if _, resets := r.bootRequests(); len(resets) != 0 {
		t.Fatalf("resets %v", resets)
	}
}

// stopAtOpen stops the worker from outside as its window opens: the record
// is journaled and the server has been sent nothing.
func (r *installRun) stopAtOpen(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.endpoint.afterOpen = cancel
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	r.endpoint.afterOpen = nil
	if journal := r.journal(t); !slices.Equal(journal, []string{stepInstallRecord, stepInstallWindow}) {
		t.Fatalf("journal at the stop %v", journal)
	}
	if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 || len(r.enrollments()) != 0 {
		t.Fatalf("the stopped worker sent %d PATCHes, resets %v, %d certificate POSTs", len(patches), resets, len(r.enrollments()))
	}
}

// TestHTTPSInstallResumeReadsTheServerAgain is a worker that resumes with its
// record journaled and nothing yet sent to a running server with no root.
// The server changed while no worker ran. The resumed worker reads it again
// before it writes, and refuses what a fresh start would refuse: no
// enrollment, no reset, no arm, and the window closed.
func TestHTTPSInstallResumeReadsTheServerAgain(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*installRun)
		message string
	}{
		"secure-boot-on": {func(r *installRun) {
			on := true
			r.bmc.secureBoot = &on
		}, "Secure Boot is on"},
		"pending-override": {func(r *installRun) { r.bmc.set("Once", "Pxe", nil) }, "another boot override or HTTP boot URI is pending"},
		"boot-order":       {func(r *installRun) { r.bmc.bootOrder = []string{"Boot0002", "Boot0000", "Boot0001"} }, "the boot settings changed after they were recorded"},
		"no-power-off":     {func(r *installRun) { r.bmc.resetTypes = []string{"On"} }, "offers neither GracefulShutdown nor ForceOff"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.ShutdownWait = 50 * time.Millisecond
			r.bmc.certificate, r.bmc.lab.power = false, "On"
			r.stopAtOpen(t)
			r.bmc.diagBMC.mu.Lock()
			test.change(r)
			r.bmc.diagBMC.mu.Unlock()
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, test.message) || strings.Contains(result.Message, "before failing") {
				t.Fatalf("%+v", result)
			}
			if patches, resets := r.bootRequests(); len(patches) != 0 || len(resets) != 0 || len(r.enrollments()) != 0 {
				t.Fatalf("the resumed worker sent %d PATCHes, resets %v, %d certificate POSTs", len(patches), resets, len(r.enrollments()))
			}
			if r.bmc.power() != "On" {
				t.Fatalf("the server is %s", r.bmc.power())
			}
			if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
				t.Fatal("the refused resume left its window open")
			}
		})
	}
	// With nothing changed, the resumed worker prepares the server and
	// finishes the install.
	r := newInstallRun(t)
	r.worker.ShutdownWait = 50 * time.Millisecond
	r.bmc.certificate, r.bmc.lab.power = false, "On"
	r.stopAtOpen(t)
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 1 {
		t.Fatalf("%+v after %d certificate POSTs", result, len(r.enrollments()))
	}
}

// TestHTTPSInstallResumedPowerOff stops the worker in its power off, after
// the step is journaled. A resumed worker that finds the server off sends no
// reset at all before the install's own power on. One that finds it still on
// sends the shutdown again.
func TestHTTPSInstallResumedPowerOff(t *testing.T) {
	for name, test := range map[string]struct {
		applied bool
		resets  []string
	}{
		"server-off":      {true, []string{"GracefulShutdown", "On", "On"}},
		"server-still-on": {false, []string{"GracefulShutdown", "GracefulShutdown", "On", "On"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.ShutdownWait = 50 * time.Millisecond
			r.bmc.lab.power, r.bmc.noOff = "On", !test.applied
			ctx, cancel := context.WithCancel(context.Background())
			r.bmc.onReset = func(string) { cancel() }
			if _, err := r.runWith(ctx); err == nil {
				t.Fatal("a stopped worker stored a result")
			}
			if journal := r.journal(t); !slices.Equal(journal, []string{stepInstallRecord, stepInstallWindow, stepInstallPowerOff}) {
				t.Fatalf("journal at the stop %v", journal)
			}
			want := "On"
			if test.applied {
				want = "Off"
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, []string{"GracefulShutdown"}) || r.bmc.power() != want {
				t.Fatalf("at the stop: resets %v, power %s", resets, r.bmc.power())
			}
			r.bmc.diagBMC.mu.Lock()
			r.bmc.onReset, r.bmc.noOff = nil, false
			r.bmc.diagBMC.mu.Unlock()
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || stepNames(evidence)[1] != stepInstallPowerOff {
				t.Fatalf("%+v, steps %v", result, stepNames(evidence))
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, test.resets) {
				t.Fatalf("resets %v, want %v", resets, test.resets)
			}
		})
	}
}

// TestHTTPSInstallWaitsForALateCertificateListing is a BMC that accepts the
// enrollment and lists the new certificate a moment later, as it lists a new
// power state late. The worker reads the collection until it shows the root.
func TestHTTPSInstallWaitsForALateCertificateListing(t *testing.T) {
	r := newInstallRun(t)
	r.worker.EnrollObserve = 5 * time.Second
	r.bmc.certificate, r.bmc.listLag = false, 150*time.Millisecond
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 1 || stepNames(evidence)[1] != stepInstallEnrollRoot {
		t.Fatalf("%+v after %d certificate POSTs, steps %v", result, len(r.enrollments()), stepNames(evidence))
	}
	// A listing later than the bound fails the install, with the window
	// closed and the enrollment named.
	r = newInstallRun(t)
	r.worker.EnrollObserve = 30 * time.Millisecond
	r.bmc.certificate, r.bmc.listLag = false, time.Minute
	result, _ = r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "does not show it") || !strings.Contains(result.Message, "the worker enrolled the boot root before failing") {
		t.Fatalf("%+v", result)
	}
	if _, resets := r.bootRequests(); len(resets) != 0 || len(r.enrollments()) != 1 {
		t.Fatalf("resets %v, %d certificate POSTs", resets, len(r.enrollments()))
	}
}

// TestHTTPSInstallGracefulShutdownFailures is a BMC that fails the graceful
// shutdown. A 5xx may hide a shutdown the BMC took, so the worker still
// waits the graceful period: a server that goes off is never forced, and one
// that stays on is forced only after the wait. A 4xx shows the BMC took
// nothing, and the worker forces the server off at once.
func TestHTTPSInstallGracefulShutdownFailures(t *testing.T) {
	const wait = 400 * time.Millisecond
	for name, test := range map[string]struct {
		status  int
		applied bool
		resets  []string
		waits   bool
	}{
		"5xx-accepted":     {http.StatusInternalServerError, true, []string{"GracefulShutdown", "On", "On"}, false},
		"5xx-not-accepted": {http.StatusBadGateway, false, []string{"GracefulShutdown", "ForceOff", "On", "On"}, true},
		"4xx-refused":      {http.StatusBadRequest, false, []string{"GracefulShutdown", "ForceOff", "On", "On"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.ShutdownWait = wait
			r.bmc.lab.power, r.bmc.resetTypes = "On", []string{"On", "GracefulShutdown", "ForceOff"}
			r.bmc.resetStatus, r.bmc.resetApplied = map[string]int{"GracefulShutdown": test.status}, map[string]bool{"GracefulShutdown": test.applied}
			var mu sync.Mutex
			times := map[string]time.Time{}
			r.bmc.onReset = func(kind string) {
				mu.Lock()
				defer mu.Unlock()
				if _, seen := times[kind]; !seen {
					times[kind] = time.Now()
				}
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			if _, resets := r.bootRequests(); !slices.Equal(resets, test.resets) {
				t.Fatalf("resets %v, want %v", resets, test.resets)
			}
			mu.Lock()
			defer mu.Unlock()
			if forced, sent := times["ForceOff"]; sent {
				if waited := forced.Sub(times["GracefulShutdown"]); test.waits != (waited >= wait) {
					t.Fatalf("ForceOff came %s after the shutdown; the graceful wait is %s", waited, wait)
				}
			}
		})
	}
	// With no ForceOff to fall back on, a refused shutdown fails the
	// install after one reset.
	r := newInstallRun(t)
	r.worker.ShutdownWait = wait
	r.bmc.lab.power = "On"
	r.bmc.resetStatus = map[string]int{"GracefulShutdown": http.StatusBadRequest}
	result, _ := r.run(t)
	if _, resets := r.bootRequests(); result.Phase != ops.PhaseFailed || !slices.Equal(resets, []string{"GracefulShutdown"}) {
		t.Fatalf("%+v after resets %v", result, resets)
	}
}

// TestHTTPSInstallEnrollmentNotSent is a BMC that stops offering
// Boot.Certificates between the worker's read and its POST. The enrollment
// is not sent, and the install says so: it does not report an enrollment
// sent with an unknown outcome, or one the worker may have made.
func TestHTTPSInstallEnrollmentNotSent(t *testing.T) {
	r := newInstallRun(t)
	// The record reads the collection once, and the enrollment once more
	// before it posts.
	r.bmc.certificate, r.bmc.dropCertificatesAfter = false, 2
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason == custody.ReasonStepFailed || !strings.Contains(result.Message, "nothing was enrolled") {
		t.Fatalf("%+v", result)
	}
	for _, wrong := range []string{"outcome is unknown", "may have enrolled", "enrolled the boot root before failing"} {
		if strings.Contains(result.Message, wrong) {
			t.Fatalf("an enrollment that was not sent is reported as %q: %s", wrong, result.Message)
		}
	}
	if patches, resets := r.bootRequests(); len(r.enrollments()) != 0 || len(patches) != 0 || len(resets) != 0 {
		t.Fatalf("%d certificate POSTs, %d PATCHes, resets %v", len(r.enrollments()), len(patches), resets)
	}
	if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
		t.Fatal("the failed install left its window open")
	}
}

// TestHTTPSInstallResumedEnrollmentReadFailureIsUnknown stops the worker
// after the BMC enrolled the root and before the step was recorded done.
// The resumed worker's read of the collection is then refused. That answer
// is the read's, not the POST's: the install fails without saying nothing
// was enrolled, and says the worker may have enrolled the root.
func TestHTTPSInstallResumedEnrollmentReadFailureIsUnknown(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.certificate = false
			r.stopAtEnroll(t)
			// The resumed worker reads the server again, which succeeds,
			// and then observes the journaled enrollment, which is refused.
			r.bmc.diagBMC.mu.Lock()
			r.bmc.failListsFrom, r.bmc.failListStatus = r.bmc.lists+2, status
			r.bmc.diagBMC.mu.Unlock()
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed {
				t.Fatalf("%+v", result)
			}
			if !strings.Contains(result.Message, "its outcome is unknown") || !strings.Contains(result.Message, "the worker may have enrolled the boot root before failing") {
				t.Fatalf("message %q", result.Message)
			}
			if strings.Contains(result.Message, "nothing was enrolled") || strings.Contains(result.Message, "refused to enroll") {
				t.Fatalf("a refused read is reported as a refused enrollment: %q", result.Message)
			}
			r.bmc.diagBMC.mu.Lock()
			enrolled := r.bmc.certificate
			r.bmc.diagBMC.mu.Unlock()
			if _, resets := r.bootRequests(); !enrolled || len(r.enrollments()) != 1 || len(resets) != 0 {
				t.Fatalf("root enrolled %v after %d certificate POSTs, resets %v", enrolled, len(r.enrollments()), resets)
			}
			if status, found := r.endpoint.window(r.bmc.key); !found || !status.Closed {
				t.Fatal("the failed install left its window open")
			}
		})
	}
}

// TestHTTPSInstallFetchMargin is the fetch window an install must have left
// after the worst-case prepare. One nanosecond short of minInstallFetch is
// refused, and exactly minInstallFetch is taken.
func TestHTTPSInstallFetchMargin(t *testing.T) {
	now, prepare := time.Unix(1_700_000_000, 0), 7*time.Minute
	for name, test := range map[string]struct {
		deadline time.Duration
		expires  time.Duration
		enough   bool
	}{
		"one-nanosecond-short": {prepare + minInstallFetch - 1, prepare + minInstallFetch - 1, false},
		"exact":                {prepare + minInstallFetch, prepare + minInstallFetch, true},
		"no-fetch-time":        {prepare + 1, prepare + 1, false},
		"late-deadline":        {time.Hour, httpsboot.InstallFetchWindow, true},
	} {
		if expires, enough := fetchWindow(now, now.Add(test.deadline), prepare, minInstallFetch); !expires.Equal(now.Add(test.expires)) || enough != test.enough {
			t.Errorf("%s: fetch window %s, enough %v", name, expires.Sub(now), enough)
		}
	}
	// The whole endpoint window cannot hold a prepare that leaves less.
	if _, enough := fetchWindow(now, now.Add(time.Hour), httpsboot.InstallFetchWindow-minInstallFetch+1, minInstallFetch); enough {
		t.Error("a prepare that leaves less than the minimum of the endpoint's window was taken")
	}
	if least := (HTTPSInstall{}).minFetch(); least != minInstallFetch || least < 10*time.Minute {
		t.Errorf("the minimum fetch window is %s", least)
	}

	// The prepare bound holds every wait the steps allow and every BMC
	// call they make.
	k := HTTPSInstall{Poll: time.Second, EnrollObserve: 10 * time.Second, ShutdownWait: 2 * time.Minute}
	const request = site.BMCRequestTimeout
	overshoot := time.Second + request
	enroll := 3*request + 10*time.Second + overshoot
	graceful := request + 2*time.Minute + overshoot
	force := request + powerOffObserve + overshoot
	for name, test := range map[string]struct {
		record installRecord
		resets []string
		want   time.Duration
	}{
		"ready":          {installRecord{}, []string{"On", "GracefulShutdown", "ForceOff"}, 0},
		"enroll":         {installRecord{enroll: true}, []string{"On"}, enroll},
		"graceful":       {installRecord{powered: true}, []string{"On", "GracefulShutdown"}, 2*request + graceful},
		"force":          {installRecord{powered: true}, []string{"On", "ForceOff"}, 2*request + force},
		"graceful-force": {installRecord{powered: true}, []string{"On", "GracefulShutdown", "ForceOff"}, 2*request + graceful + force},
		"unprepared":     {installRecord{enroll: true, powered: true}, []string{"On", "GracefulShutdown", "ForceOff"}, enroll + 2*request + graceful + force},
	} {
		if got := k.prepareWait(test.resets, test.record); got != test.want {
			t.Errorf("%s: prepare bound %s, want %s", name, got, test.want)
		}
	}

	// A running server with no root, and a deadline on either side of what
	// its prepare and the minimum fetch window need.
	for name, short := range map[string]bool{"short": true, "enough": false} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.ShutdownWait = 50 * time.Millisecond
			r.bmc.certificate, r.bmc.lab.power = false, "On"
			need := r.worker.prepareWait([]string{"On", "GracefulShutdown"}, installRecord{enroll: true, powered: true}) + minInstallFetch
			if short {
				r.work.Deadline = time.Now().Add(need - 30*time.Second)
			} else {
				r.work.Deadline = time.Now().Add(need + 30*time.Second)
			}
			result, _ := r.run(t)
			patches, resets := r.bootRequests()
			if !short {
				if result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 1 {
					t.Fatalf("%+v after %d certificate POSTs", result, len(r.enrollments()))
				}
				return
			}
			if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonDeadline || !strings.Contains(result.Message, "too short a fetch window") {
				t.Fatalf("%+v", result)
			}
			if opens, _ := r.endpoint.counts(); opens != 0 || len(r.enrollments()) != 0 || len(patches) != 0 || len(resets) != 0 || r.bmc.power() != "On" {
				t.Fatalf("%d window opens, %d certificate POSTs, %d PATCHes, resets %v, power %s", opens, len(r.enrollments()), len(patches), resets, r.bmc.power())
			}
		})
	}
}

// TestHTTPSInstallCertificateReadBounds is a Boot.Certificates collection at
// and past the bounds of one read, with the boot root its last member. At
// 64 members, or 8 pages, the read reaches the root and the install enrolls
// nothing. One more member, or one more page, is a read that cannot finish:
// the install is refused, and no root is enrolled beside the one the read
// did not reach.
func TestHTTPSInstallCertificateReadBounds(t *testing.T) {
	for name, test := range map[string]struct {
		extra, pageSize int
		read            bool
	}{
		"64-members": {62, 0, true},
		"65-members": {63, 0, false},
		"8-pages":    {6, 1, true},
		"9-pages":    {7, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.bmc.extraCertificates, r.bmc.certificatePageSize = test.extra, test.pageSize
			result, _ := r.run(t)
			patches, resets := r.bootRequests()
			if len(r.enrollments()) != 0 {
				t.Fatalf("%d certificate POSTs to a BMC that holds the root", len(r.enrollments()))
			}
			if test.read {
				if result.Phase != ops.PhaseSucceeded {
					t.Fatalf("%+v", result)
				}
				return
			}
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the firmware boot certificates could not be read") {
				t.Fatalf("%+v", result)
			}
			if opens, _ := r.endpoint.counts(); opens != 0 || len(patches) != 0 || len(resets) != 0 {
				t.Fatalf("%d window opens, %d PATCHes, resets %v", opens, len(patches), resets)
			}
		})
	}
}

func amiRefusal(messageID string) []byte {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": messageID, "message": "The request could not be completed.",
		"@Message.ExtendedInfo": []any{map[string]any{"MessageId": messageID, "Severity": "Critical", "Resolution": "None."}}}})
	return body
}

func TestHTTPSInstallNamesTheDiskSharingAFilesystemWithTheTarget(t *testing.T) {
	valid := httpsboot.DiskConflict{Target: "nvme0n1p2", Device: "nvme1n1p2", Serial: "S5XXNA0R999999", UUID: "5e2f9a10-1111-4222-8333-944455556666", Type: "btrfs"}
	invalid := valid
	invalid.Device = "/dev/nvme1n1p2"
	for name, test := range map[string]struct {
		conflict httpsboot.DiskConflict
		want     string
	}{
		"named": {valid, "the installer failed before writing the disk: target-disk-member; the disk with serial \"S5XXNA0R999999\", as nvme1n1p2, carries btrfs filesystem UUID " +
			"5e2f9a10-1111-4222-8333-944455556666, as the target's nvme0n1p2 does, so erasing the target would break a filesystem that spans both disks"},
		"no serial or type": {httpsboot.DiskConflict{Target: "nvme0n1", Device: "mapper/old-root", UUID: "ABCD-1234"},
			"target-disk-member; another device, mapper/old-root, carries filesystem UUID ABCD-1234, as the target's nvme0n1 does"},
		"none":    {httpsboot.DiskConflict{}, ""},
		"invalid": {invalid, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.installer = func(l *installLab) {
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
					s.Installer = httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: "target-disk-member", Conflict: test.conflict}
				})
			}
			result, _ := r.run(t)
			named := strings.Contains(result.Message, " carries ")
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the installer failed before writing the disk: target-disk-member") ||
				!strings.Contains(result.Message, test.want) || named != (test.want != "") || len(result.Message) > 1024 {
				t.Fatalf("%+v", result)
			}
		})
	}
}

func TestAFailedInstallNamesTheDiskAndTheReason(t *testing.T) {
	wide := httpsboot.DiskConflict{Target: strings.Repeat("t", 63), Device: strings.Repeat("d", 63), Serial: strings.Repeat("s", 64), UUID: strings.Repeat("f", 64), Type: strings.Repeat("y", 32)}
	for reason, want := range map[string]string{
		httpsboot.ConflictPartnerVisible:   "another member of the volume or array",
		httpsboot.ConflictPartnerAbsent:    "on no disk the installer can see",
		httpsboot.ConflictNotNewest:        "newest generation",
		httpsboot.ConflictMayHidePartner:   "cannot trace through",
		httpsboot.ConflictNoCapacity:       "reports no capacity",
		httpsboot.ConflictPartitionsHidden: "no partition the kernel shows",
		httpsboot.ConflictUnreadable:       "could not read",
		httpsboot.ConflictUntraceable:      "cannot tell whether",
		httpsboot.ConflictTooManyMembers:   "than the installer can record",
		"from-a-newer-build":               "from-a-newer-build",
	} {
		conflict := wide
		conflict.Reason = reason
		got := blockedBy("TARGET-1", httpsboot.InstallerStatus{Code: "target-disk-member", Conflict: conflict})
		if !strings.HasPrefix(got, "; ") || !strings.Contains(got, want) || !strings.Contains(got, conflict.Device) || !strings.Contains(got, conflict.Serial) || len(got) > 900 {
			t.Errorf("%s: %s", reason, got)
		}
	}
	for name, test := range map[string]struct {
		status httpsboot.InstallerStatus
		want   string
	}{
		"a disk with no capacity": {httpsboot.InstallerStatus{Code: "target-disk-member", Conflict: httpsboot.DiskConflict{Target: "nvme0n1p3", Device: "vda", Reason: httpsboot.ConflictNoCapacity}},
			"; vda reports no capacity and cannot be read, so a missing member of the target's volume or array may be on it"},
		"a disk that cannot be read": {httpsboot.InstallerStatus{Code: "disk-probe-failed", Conflict: httpsboot.DiskConflict{Target: "nvme0n1", Device: "nvme1n1", Serial: "S-2", Reason: httpsboot.ConflictUnreadable}},
			`; the installer could not read nvme1n1, on the disk with serial "S-2"`},
		"the target itself":    {httpsboot.InstallerStatus{Code: "target-disk-read-only"}, `; the target is the disk with serial "TARGET-1"`},
		"no disk was at fault": {httpsboot.InstallerStatus{Code: "image-digest-mismatch"}, ""},
	} {
		if got := blockedBy("TARGET-1", test.status); got != test.want {
			t.Errorf("%s: %q; want %q", name, got, test.want)
		}
	}
}

func TestHTTPSInstallNamesTheRootOutcomeInTheRestoreStep(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*installRun)
		step   string
		note   bool
	}{
		"removed": {func(*installRun) {}, stepInstallRestore + " boot-root-removed", false},
		"removed at the next boot": {func(r *installRun) {
			r.bmc.stageRemovals, r.bmc.dropBodies, r.bmc.booted = true, true, true
		}, stepInstallRestore + " boot-root-removed", false},
		"absent": {func(r *installRun) {
			installs := r.bmc.installer
			r.bmc.installer = func(l *installLab) {
				l.diagBMC.mu.Lock()
				l.certificate, l.olderCopies = false, nil
				l.diagBMC.mu.Unlock()
				installs(l)
			}
		}, stepInstallRestore + " boot-root-absent", false},
		"kept": {func(r *installRun) { r.bmc.rejectRemove = http.StatusMethodNotAllowed }, stepInstallRestore + " boot-root-kept", true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			test.change(r)
			result, evidence := r.run(t)
			steps := stepNames(evidence)
			if result.Phase != ops.PhaseSucceeded || !slices.Contains(steps, test.step) || slices.Contains(steps, stepInstallRestore) || len(steps) > 10 {
				t.Fatalf("%+v: evidence steps %v", result, steps)
			}
			if strings.Contains(result.Message, "could not be shown removed") != test.note {
				t.Fatalf("message %q", result.Message)
			}
		})
	}
}

func TestHTTPSInstallCountsAnUnreadJournalAsKept(t *testing.T) {
	var k HTTPSInstall
	work := &site.Work{}
	if _, _, err := journalEntry(work, stepInstallRemoveRoot); err == nil {
		t.Fatal("the journal of a Work with no Device was read")
	}
	if outcome := k.rootOutcome(work); outcome != rootKept || !strings.Contains(k.rootNote(work, outcome), "could not be shown removed") {
		t.Fatalf("outcome %q", outcome)
	}
}

func TestHTTPSInstallNotesARootItCouldNotRemove(t *testing.T) {
	for name, refusal := range map[string]struct {
		status int
		body   []byte
	}{
		"405":          {http.StatusMethodNotAllowed, nil},
		"ami-400-body": {http.StatusBadRequest, amiRefusal("Base.1.12.PropertyMissing")},
		"ami-405-body": {http.StatusMethodNotAllowed, amiRefusal("Base.1.12.OperationNotAllowed")},
		"ami-500-body": {http.StatusInternalServerError, amiRefusal("Base.1.12.InternalError")},
	} {
		t.Run(name, func(t *testing.T) { notesARootItCouldNotRemove(t, refusal.status, refusal.body) })
	}
}

func notesARootItCouldNotRemove(t *testing.T, status int, body []byte) {
	r := newInstallRun(t)
	r.bmc.rejectRemove, r.bmc.rejectRemoveBody = status, body
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.FirstBoot == nil {
		t.Fatalf("%+v", result)
	}
	if !strings.Contains(result.Message, "boot root could not be shown removed") || !strings.Contains(result.Message, "the BMC refused to delete the boot root") {
		t.Fatalf("message %q", result.Message)
	}
	if steps := stepNames(evidence); !slices.Contains(steps, rootKeptStep) || slices.Contains(steps, stepInstallRestore) || len(steps) > 10 {
		t.Fatalf("evidence steps %v", steps)
	}
	r.bmc.diagBMC.mu.Lock()
	enrolled, removals := r.bmc.certificate, r.bmc.removals
	r.bmc.diagBMC.mu.Unlock()
	if !enrolled || removals != 1 {
		t.Fatalf("root enrolled %v after %d DELETEs", enrolled, removals)
	}
	entries, err := r.runner.Store.Journal(device)
	if err != nil {
		t.Fatal(err)
	}
	journaled := slices.Clone(HTTPSInstallSteps)
	at := slices.Index(journaled, stepInstallRemoveRoot) + 1
	journaled = slices.Insert(journaled, at, stepInstallRemoveRoot+removeRefused)
	if journal := r.journal(t); !slices.Equal(journal, journaled) || slices.ContainsFunc(entries, func(e site.Entry) bool { return e.Step == stepInstallRemoveRoot && e.State == site.StepDone }) {
		t.Fatalf("journal %v", journal)
	}
}

func TestHTTPSInstallOnABMCThatDropsCertificateBodies(t *testing.T) {
	for name, test := range map[string]struct {
		change          func(*diagBMC)
		posts, removals int
		kept            string
	}{
		"enrolled by this install":   {func(d *diagBMC) { d.certificate = false }, 1, 1, ""},
		"left by an earlier install": {func(d *diagBMC) { d.booted = true }, 0, 1, ""},
		"two copies without a body":  {func(d *diagBMC) { d.booted, d.olderCopies = true, []string{"copy-1"} }, 0, 2, ""},
		"one copy with a body":       {func(d *diagBMC) { d.olderCopies = []string{"copy-1"} }, 0, 2, ""},
		"unidentified":               {func(d *diagBMC) { d.certificate, d.unidentified = false, true }, 1, 1, "a boot certificate Fleet cannot identify, which may be or contain the boot root"},
		"only an unidentified entry at the removal": {func(d *diagBMC) {
			d.unidentified = true
			d.afterPatch = func(d *diagBMC, enabled string) {
				if enabled == "Disabled" {
					d.certificate = false
				}
			}
		}, 0, 0, "a boot certificate Fleet cannot identify, which may be or contain the boot root"},
		"unidentified beside the root": {func(d *diagBMC) { d.booted, d.unidentified = true, true }, 0, 1, "a boot certificate Fleet cannot identify, which may be or contain the boot root"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.dropBodies = true
			test.change(r.bmc.diagBMC)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			r.bmc.diagBMC.mu.Lock()
			defer r.bmc.diagBMC.mu.Unlock()
			if len(r.bmc.diagBMC.enrollments) != test.posts || r.bmc.removals != test.removals || r.bmc.certificate || len(r.bmc.olderCopies) != 0 || len(r.bmc.strayDeletes) != 0 {
				t.Fatalf("%d POSTs, %d DELETEs, enrolled %v beside %v, other DELETEs %v", len(r.bmc.diagBMC.enrollments), r.bmc.removals, r.bmc.certificate, r.bmc.olderCopies, r.bmc.strayDeletes)
			}
			kept := slices.Contains(stepNames(evidence), rootKeptStep)
			if kept != (test.kept != "") || strings.Contains(result.Message, "could not be shown removed") != kept || !strings.Contains(result.Message, test.kept) {
				t.Fatalf("message %q, evidence %v", result.Message, stepNames(evidence))
			}
		})
	}
}

func TestHTTPSInstallRemovalTheBMCStagesUntilTheNextBoot(t *testing.T) {
	const kept = "could not be shown removed"
	for name, test := range map[string]struct {
		change func(*diagBMC)
		copies int
		why    string
	}{
		"applied by the disk boot": {func(*diagBMC) {}, 0, ""},
		"still listed after it":    {func(d *diagBMC) { d.keepStaged = true }, 2, "accepted the removal of the boot root and still lists it after the next boot"},
		"cannot be read after it": {func(d *diagBMC) {
			d.onReset = func(string) {
				d.mu.Lock()
				defer d.mu.Unlock()
				if len(d.staged) > 0 {
					d.failListsFrom, d.failListStatus = 1, http.StatusServiceUnavailable
				}
			}
		}, 0, "accepted by the BMC, applied at the next boot, not confirmed"},
		"an unidentified entry beside it": {func(d *diagBMC) { d.unidentified = true }, 0, "a boot certificate Fleet cannot identify"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.dropBodies, r.bmc.booted, r.bmc.stageRemovals, r.bmc.olderCopies = true, true, true, []string{"copy-1"}
			test.change(r.bmc.diagBMC)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			r.bmc.diagBMC.mu.Lock()
			defer r.bmc.diagBMC.mu.Unlock()
			copies := len(r.bmc.olderCopies)
			if r.bmc.certificate {
				copies++
			}
			if !slices.Equal(r.bmc.staged, []string{"copy-1", "2"}) || copies != test.copies {
				t.Fatalf("DELETEs %v left %d copies", r.bmc.staged, copies)
			}
			if strings.Contains(result.Message, kept) != (test.why != "") || !strings.Contains(result.Message, test.why) || strings.Contains(result.Message, "refused") ||
				slices.Contains(stepNames(evidence), rootKeptStep) != (test.why != "") {
				t.Fatalf("message %q, evidence %v", result.Message, stepNames(evidence))
			}
		})
	}
}

func TestHTTPSInstallWaitsOutARemovalTheBMCHasNotApplied(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.stageRemovals, r.bmc.dropBodies, r.bmc.booted = true, true, true
	r.bmc.onReset = func(kind string) {
		r.bmc.diagBMC.mu.Lock()
		defer r.bmc.diagBMC.mu.Unlock()
		r.bmc.resetStatus = map[string]int{"On": http.StatusForbidden}
	}
	again := func(name string, fence int64) custody.SiteResult { t.Helper(); return r.again(t, name, fence) }
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the removal of the boot root was accepted by the BMC, applied at the next boot, not confirmed") || len(r.bmc.staged) != 1 {
		t.Fatalf("%+v after DELETEs %v", result, r.bmc.staged)
	}
	r.bmc.onReset, r.bmc.resetStatus = nil, nil
	patches, resets := r.bootRequests()
	result = again("second", 2)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonTargetUnsupported || !strings.Contains(result.Message, "Boot the server once") {
		t.Fatalf("%+v", result)
	}
	if patched, reset := r.bootRequests(); len(patched) != len(patches) || len(reset) != len(resets) || len(r.enrollments()) != 0 || len(r.bmc.staged) != 1 {
		t.Fatal("a refused install changed the server")
	}
	r.bmc.diagBMC.mu.Lock()
	r.bmc.certificate, r.bmc.dropAtBoot = false, false
	r.bmc.diagBMC.mu.Unlock()
	r.bmc.rejectArm = true
	if result = again("third", 3); result.Phase != ops.PhaseFailed || len(r.enrollments()) != 1 || !strings.Contains(result.Message, "rejected the HTTP boot override") {
		t.Fatalf("%+v after %d POSTs", result, len(r.enrollments()))
	}
	r.bmc.rejectArm = false
	if result = again("fourth", 4); result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 1 || strings.Contains(result.Message, "could not be shown removed") {
		t.Fatalf("%+v after %d POSTs", result, len(r.enrollments()))
	}
	r.bmc.diagBMC.mu.Lock()
	r.bmc.certificate = true
	r.bmc.diagBMC.mu.Unlock()
	if result = again("fifth", 5); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
}

func TestHTTPSInstallForgetsARemovalOnceTheServerBooted(t *testing.T) {
	const minute = time.Minute
	type attempt struct {
		at    time.Duration
		power string
		runs  bool
	}
	for name, test := range map[string]struct {
		diskBoot bool
		attempts []attempt
	}{
		"seen on for a quarter hour":   {false, []attempt{{0, "Off", false}, {20 * minute, "On", false}, {21 * minute, "On", false}, {36 * minute, "On", true}}},
		"off in between":               {false, []attempt{{0, "On", false}, {10 * minute, "Off", false}, {20 * minute, "On", false}, {36 * minute, "On", true}}},
		"on since its own disk boot":   {true, []attempt{{20 * minute, "On", true}}},
		"soon after its own disk boot": {true, []attempt{{minute, "On", false}}},
		"off after its own disk boot":  {true, []attempt{{20 * minute, "Off", false}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			var offset time.Duration
			r.worker.Now = func() time.Time { return time.Now().Add(offset) }
			r.bmc.stageRemovals, r.bmc.keepStaged = true, true
			if test.diskBoot {
				disk := r.bmc.disk
				r.bmc.disk = func(l *installLab) {
					l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) { s.Closed = true })
				}
				defer func() { r.bmc.disk = disk }()
			} else {
				r.bmc.onReset = func(string) {
					r.bmc.diagBMC.mu.Lock()
					defer r.bmc.diagBMC.mu.Unlock()
					r.bmc.resetStatus = map[string]int{"On": http.StatusForbidden}
				}
			}
			if result, _ := r.run(t); result.Phase != ops.PhaseFailed || len(r.bmc.staged) != 1 {
				t.Fatalf("%+v after DELETEs %v", result, r.bmc.staged)
			}
			r.bmc.onReset, r.bmc.resetStatus, r.bmc.disk = nil, nil, firstBootReport(nil)
			for i, next := range test.attempts {
				offset = next.at
				r.bmc.lab.mu.Lock()
				r.bmc.lab.power = next.power
				r.bmc.lab.mu.Unlock()
				result := r.again(t, "attempt-"+strconv.Itoa(i), int64(i+2))
				if refused := strings.Contains(result.Message, "Boot the server once"); refused == next.runs || (result.Phase == ops.PhaseSucceeded) != next.runs {
					t.Fatalf("attempt at %v: %+v", next.at, result)
				}
			}
		})
	}
}

func TestHTTPSInstallIgnoresAWaitingRemovalOfAnotherRoot(t *testing.T) {
	r := newInstallRun(t)
	if err := r.runner.Store.PutRecord(device, 0, rootRemovalRecord, rootRemovalWaiting, rootRemoval{RootSHA256: strings.Repeat("0", 64)}); err != nil {
		t.Fatal(err)
	}
	if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("%+v", result)
	}
}

func TestHTTPSInstallResumedAfterAStagedRemovalSendsNoSecond(t *testing.T) {
	r := newInstallRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.bmc.stageRemovals, r.bmc.onListStaged = true, cancel
	if _, err := r.runWith(ctx); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if len(r.bmc.staged) != 1 || slices.Contains(r.journal(t), stepDiskPowerOn) {
		t.Fatalf("stopped after DELETEs %v, journal %v", r.bmc.staged, r.journal(t))
	}
	result, _ := r.run(t)
	if result.Phase != ops.PhaseSucceeded || len(r.bmc.staged) != 1 {
		t.Fatalf("%+v after DELETEs %v", result, r.bmc.staged)
	}
}

func TestHTTPSInstallNamesARootDroppedAtItsBoot(t *testing.T) {
	for dropped, name := range map[bool]string{true: "dropped", false: "kept"} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.installer, r.bmc.dropAtBoot = nil, dropped
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || strings.Contains(result.Message, "the BMC dropped the boot root at this boot; create the install again") != dropped || r.rootLeft == dropped {
				t.Fatalf("%+v, root named %v", result, r.rootLeft)
			}
		})
	}
}

func TestHTTPSInstallBoundsTheRemoval(t *testing.T) {
	for name, test := range map[string]struct {
		within time.Duration
		most   int
	}{
		"before the first DELETE": {time.Nanosecond, 0},
		"during a DELETE":         {2 * time.Second, 2},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.RemoveWithin = test.within
			r.bmc.stageRemovals = true
			r.bmc.onRemove = func() { time.Sleep(test.within + 500*time.Millisecond) }
			for i := range 20 {
				r.bmc.olderCopies = append(r.bmc.olderCopies, "copy-"+strconv.Itoa(i))
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, "could not be shown removed") || !strings.Contains(result.Message, "reached its time limit") || !slices.Contains(stepNames(evidence), rootKeptStep) {
				t.Fatalf("%+v", result)
			}
			if n := len(r.bmc.staged); n > test.most {
				t.Fatalf("%d DELETEs past the limit", n)
			}
		})
	}
}

func TestHTTPSInstallNamesARefusalBesideAStagedRemoval(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*diagBMC)
		why    string
	}{
		"not confirmed": {func(d *diagBMC) {
			d.onReset = func(string) {
				d.mu.Lock()
				defer d.mu.Unlock()
				if len(d.staged) > 0 {
					d.failListsFrom, d.failListStatus = 1, http.StatusServiceUnavailable
				}
			}
		}, "accepted by the BMC, applied at the next boot, not confirmed, and the BMC refused to delete another copy"},
		"still listed": {func(d *diagBMC) { d.keepStaged = true }, "still lists it after the next boot, and the BMC refused to delete another copy"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.stageRemovals, r.bmc.stageOnly, r.bmc.olderCopies = true, "copy-1", []string{"copy-1"}
			test.change(r.bmc.diagBMC)
			if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, test.why) {
				t.Fatalf("%+v", result)
			}
		})
	}
}

func TestHTTPSInstallAfterOneThatFailedBesideItsRoot(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.certificate, r.bmc.rejectArm, r.bmc.stageRemovals = false, true, true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "enrolled the boot root before failing, and that is not undone") || len(r.bmc.staged) != 0 {
		t.Fatalf("%+v after DELETEs %v", result, r.bmc.staged)
	}
	if r.rootLeft {
		t.Fatal("the message says the root this install enrolled was there before it")
	}
	if result = r.again(t, "again", 2); result.Phase != ops.PhaseFailed || !r.rootLeft || strings.Contains(result.Message, "enrolled the boot root") || len(r.enrollments()) != 1 {
		t.Fatalf("%+v, root named %v", result, r.rootLeft)
	}
	r.bmc.rejectArm = false
	if result = r.again(t, "third", 3); r.rootLeft || result.Phase != ops.PhaseSucceeded || len(r.enrollments()) != 1 || r.bmc.certificate {
		t.Fatalf("%+v after %d POSTs", result, len(r.enrollments()))
	}
}

func TestHTTPSInstallDoesNotWaitOnAnUnidentifiedCertificate(t *testing.T) {
	r := newInstallRun(t)
	r.worker.EnrollObserve = time.Hour
	r.bmc.unidentified = true
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := r.runWith(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := r.runner.Store.Journal(device)
	if err != nil || !slices.ContainsFunc(entries, func(e site.Entry) bool { return e.Step == stepReportVerified && e.State == site.StepDone }) {
		t.Fatalf("journal %v, %v", r.journal(t), err)
	}
}

func TestHTTPSInstallFailureKeepsARootItFoundEnrolled(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.rejectArm = true
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed {
		t.Fatalf("%+v", result)
	}
	r.bmc.diagBMC.mu.Lock()
	enrolled, removals := r.bmc.certificate, r.bmc.removals
	r.bmc.diagBMC.mu.Unlock()
	if !enrolled || removals != 0 || slices.Contains(r.journal(t), stepInstallRemoveRoot) {
		t.Fatalf("root enrolled %v after %d DELETEs, journal %v", enrolled, removals, r.journal(t))
	}
}

func TestHTTPSInstallRemovesNoRootFromAServerThatIsOn(t *testing.T) {
	r := newInstallRun(t)
	r.bmc.afterPatch = func(d *diagBMC, enabled string) {
		if enabled == "Disabled" {
			d.lab.mu.Lock()
			d.lab.power = "On"
			d.lab.mu.Unlock()
		}
	}
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, "boot root could not be shown removed") {
		t.Fatalf("%+v", result)
	}
	if steps := stepNames(evidence); !slices.Contains(steps, rootKeptStep) {
		t.Fatalf("evidence steps %v", steps)
	}
	r.bmc.diagBMC.mu.Lock()
	enrolled, removals := r.bmc.certificate, r.bmc.removals
	r.bmc.diagBMC.mu.Unlock()
	if !enrolled || removals != 0 {
		t.Fatalf("root enrolled %v after %d DELETEs", enrolled, removals)
	}
}

func TestHTTPSInstallRemovesAnEarlierBuildsBootRoot(t *testing.T) {
	for name, configured := range map[string]bool{"configured": true, "not configured": false} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			earlier := testRootPEM(t)
			r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
			if configured {
				r.worker.EarlierRootsPEM = []string{earlier}
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || !slices.Contains(stepNames(evidence), stepInstallRestore+rootRemoved) {
				t.Fatalf("%+v: evidence steps %v", result, stepNames(evidence))
			}
			r.bmc.diagBMC.mu.Lock()
			defer r.bmc.diagBMC.mu.Unlock()
			if r.bmc.certificate || len(r.bmc.strayDeletes) != 0 || (len(r.bmc.olderCopies) == 0) != configured {
				t.Fatalf("enrolled %v, left %v, other DELETEs %v", r.bmc.certificate, r.bmc.olderCopies, r.bmc.strayDeletes)
			}
		})
	}
}

func TestHTTPSInstallReadsAStagedEarlierRootAgainAfterTheDiskBoot(t *testing.T) {
	for name, test := range map[string]struct {
		listed  bool
		outcome string
	}{
		"applied by the disk boot": {false, rootRemoved},
		"still listed after it":    {true, rootKept},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			earlier := testRootPEM(t)
			r.bmc.stageRemovals, r.bmc.dropBodies, r.bmc.booted = true, true, true
			r.bmc.earlierPEM, r.bmc.olderCopies = earlier, []string{"earlier-1"}
			r.worker.EarlierRootsPEM = []string{earlier}
			r.bmc.onReset = func(kind string) {
				r.bmc.mu.Lock()
				defer r.bmc.mu.Unlock()
				if kind == "On" && slices.Contains(r.bmc.staged, "earlier-1") && test.listed {
					r.bmc.olderCopies = []string{"earlier-1"}
				}
			}
			result, evidence := r.run(t)
			r.bmc.mu.Lock()
			defer r.bmc.mu.Unlock()
			if result.Phase != ops.PhaseSucceeded || !slices.Contains(stepNames(evidence), stepInstallRestore+test.outcome) || !slices.Contains(r.bmc.staged, "earlier-1") {
				t.Fatalf("%+v after DELETEs %v, evidence %v", result, r.bmc.staged, stepNames(evidence))
			}
			if r.bmc.certificate || (len(r.bmc.olderCopies) != 0) != test.listed {
				t.Fatalf("enrolled %v beside %v", r.bmc.certificate, r.bmc.olderCopies)
			}
		})
	}
}

func TestHTTPSInstallCarriesTheInstallersRefusalDetailToTheMessage(t *testing.T) {
	posted, err := os.ReadFile(filepath.Join("..", "..", "httpsboot", "testdata", "target-disk-member-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		body string
		want []string
	}{
		"a member of a mirrored old OS, as the installer posts it": {string(posted), []string{"target-disk-member; the target's nvme0n1p1, on the disk with serial \"S5XXNA0R123456\", " +
			"is a linux_raid_member with UUID 0a1b2c3d-1111-4222-8333-944455556666, and the installer cannot tell whether every member"}},
		"a member of a mirrored old OS, as an earlier installer posts it": {`{"state":"failed","code":"target-disk-member","conflict":{"target":"nvme0n1p1","device":"nvme0n1p1","serial":"S5XXNA0R123456","uuid":"0a1b2c3d-1111-4222-8333-944455556666","type":"linux_raid_member"}}`, []string{"target-disk-member; the target's nvme0n1p1, on the disk with serial \"S5XXNA0R123456\", " +
			"is a linux_raid_member with UUID 0a1b2c3d-1111-4222-8333-944455556666, so erasing the target would damage the volume, array or pool it belongs to"}},
		"an LVM physical volume on the target": {`{"state":"failed","code":"target-disk-member","conflict":{"target":"nvme0n1p1","device":"nvme0n1p1","serial":"S5XXNA0R123456","uuid":"Zx9yW8-vU76-tS54-rQ32-pO10-nM98-lK76ji","type":"LVM2_member"}}`,
			[]string{"target-disk-member; the target's nvme0n1p1, on the disk with serial \"S5XXNA0R123456\", is a LVM2_member with UUID Zx9yW8-vU76-tS54-rQ32-pO10-nM98-lK76ji"}},
		"a root filesystem UUID on another device": {`{"state":"failed","code":"fs-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1p1","uuid":"0f0e0d0c-1111-4222-8333-944455556666","type":"ext4"}}`,
			[]string{"fs-uuid-collision; another device, nvme1n1p1, already carries ext4 filesystem UUID 0f0e0d0c-1111-4222-8333-944455556666", "on the target nvme0n1"}},
		"a partition GUID on another device": {`{"state":"failed","code":"part-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1p15","uuid":"0f0e0d0c-1111-4222-8333-944455556666"}}`,
			[]string{"part-uuid-collision; another device, nvme1n1p15, already carries GUID 0f0e0d0c-1111-4222-8333-944455556666"}},
	} {
		t.Run(name, func(t *testing.T) {
			installer, err := httpsboot.DecodeInstallerStatus(strings.NewReader(test.body))
			if err != nil {
				t.Fatalf("the endpoint refuses the installer's status: %v", err)
			}
			r := newInstallRun(t)
			r.worker.Now = fastClock()
			r.bmc.installer = func(l *installLab) {
				l.endpoint.change(l.key, func(s *httpsboot.WindowStatus) {
					s.Installer = installer
					served, err := json.Marshal(s)
					if err != nil {
						t.Error(err)
						return
					}
					read, err := httpsboot.DecodeWindowStatus(bytes.NewReader(served))
					if err != nil {
						t.Errorf("the site refuses the window status the endpoint serves: %v", err)
						return
					}
					*s = read
				})
			}
			result, _ := r.run(t)
			if result.Phase != ops.PhaseFailed || len(result.Message) > 1024 {
				t.Fatalf("%+v", result)
			}
			for _, want := range test.want {
				if !strings.Contains(result.Message, custody.InstallerFailedPrefix) || !strings.Contains(result.Message, want) {
					t.Fatalf("message %q lacks %q", result.Message, want)
				}
			}
		})
	}
}

func TestHTTPSInstallFailsOnAWindowStatusThisSiteCannotRead(t *testing.T) {
	r := newInstallRun(t)
	r.worker.Now = fastClock()
	r.bmc.installer = func(l *installLab) {
		l.endpoint.mu.Lock()
		l.endpoint.windowErr = fmt.Errorf("%w: unknown field %q", httpsboot.ErrWindowUnreadable, "conflict")
		l.endpoint.mu.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var result custody.SiteResult
	var runErr error
	go func() {
		defer close(done)
		result, runErr = r.runWith(ctx)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		cancel()
		<-done
		t.Fatal("the install kept reading a window status it cannot decode")
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	r.endpoint.mu.Lock()
	r.endpoint.windowErr = nil
	r.endpoint.mu.Unlock()
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "roll the sites before or with the endpoint") {
		t.Fatalf("%+v", result)
	}
	if !r.restored() {
		t.Fatalf("the boot override was left armed: %s", result.Message)
	}
}
