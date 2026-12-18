package httpsboot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	installBoot   = netip.MustParseAddr("192.0.2.200")
	installSource = netip.MustParseAddr("192.0.2.22")
	otherSource   = netip.MustParseAddr("192.0.2.23")
	workerSource  = netip.MustParseAddr("198.51.100.9")
	installMACs   = []string{"02:00:00:00:00:01", "02:00:00:00:00:02"}
	kernelBytes   = []byte("synthetic installer kernel")
	initrdBytes   = bytes.Repeat([]byte("synthetic installer initrd "), 64)
	capabilityURL = regexp.MustCompile(`/boot/v1/w/([0-9a-f]{64})/vmlinuz`)
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *clock) Advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

type eventLog struct {
	mu   sync.Mutex
	list []string
}

func (e *eventLog) add(v any) {
	data, _ := json.Marshal(v)
	e.mu.Lock()
	e.list = append(e.list, string(data))
	e.mu.Unlock()
}

func (e *eventLog) String() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.list, "\n")
}

func sha256Hex(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

// writeInstaller writes fixture installer files and returns the directory
// and the SHA256SUMS digest.
func writeInstaller(t *testing.T, kernel, initrd []byte, sums string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, InstallerKernelFile), kernel, 0o600)
	os.WriteFile(filepath.Join(dir, InstallerInitrdFile), initrd, 0o600)
	if sums == "" {
		sums = sha256Hex(kernel) + "  " + InstallerKernelFile + "\n" + sha256Hex(initrd) + "  " + InstallerInitrdFile + "\n"
	}
	os.WriteFile(filepath.Join(dir, InstallerSumsFile), []byte(sums), 0o600)
	return dir, "sha256:" + sha256Hex([]byte(sums))
}

func TestLoadInstaller(t *testing.T) {
	dir, digest := writeInstaller(t, kernelBytes, initrdBytes, "")
	installer, err := LoadInstaller(dir, digest)
	if err != nil || !bytes.Equal(contents(t, installer.Kernel), kernelBytes) || !bytes.Equal(contents(t, installer.Initrd), initrdBytes) || installer.Digest != digest {
		t.Fatalf("a matching installer was refused: %v", err)
	}
	installer.Close()
	big, _ := writeInstaller(t, kernelBytes, initrdBytes, "")
	os.Truncate(filepath.Join(big, InstallerKernelFile), MaxInstallerKernelBytes+1)
	bigSums := sha256Hex(bytes.Repeat([]byte{0}, int(MaxInstallerKernelBytes+1))) + "  " + InstallerKernelFile + "\n" + sha256Hex(initrdBytes) + "  " + InstallerInitrdFile + "\n"
	os.WriteFile(filepath.Join(big, InstallerSumsFile), []byte(bigSums), 0o600)
	if _, err := LoadInstaller(big, "sha256:"+sha256Hex([]byte(bigSums))); err == nil || !strings.Contains(err.Error(), "1 to 67108864 bytes") {
		t.Fatalf("loaded a kernel over its size bound: %v", err)
	}
	if _, err := LoadInstaller(dir, "sha256:"+strings.Repeat("0", 64)); err == nil {
		t.Fatal("loaded an installer whose SHA256SUMS has another digest")
	}
	tampered, tamperedDigest := writeInstaller(t, kernelBytes, initrdBytes, "")
	os.WriteFile(filepath.Join(tampered, InstallerInitrdFile), []byte("other initrd"), 0o600)
	if _, err := LoadInstaller(tampered, tamperedDigest); err == nil {
		t.Fatal("loaded an initrd that does not match SHA256SUMS")
	}
	good := sha256Hex(kernelBytes) + "  " + InstallerKernelFile + "\n" + sha256Hex(initrdBytes) + "  " + InstallerInitrdFile + "\n"
	for name, sums := range map[string]string{
		"extra file":     good + sha256Hex(nil) + "  other\n",
		"missing initrd": sha256Hex(kernelBytes) + "  " + InstallerKernelFile + "\n",
		"duplicate":      good + sha256Hex(kernelBytes) + "  " + InstallerKernelFile + "\n",
		"malformed":      strings.ToUpper(good),
		"path":           sha256Hex(kernelBytes) + "  ../" + InstallerKernelFile + "\n" + sha256Hex(initrdBytes) + "  " + InstallerInitrdFile + "\n",
	} {
		dir, digest := writeInstaller(t, kernelBytes, initrdBytes, sums)
		if _, err := LoadInstaller(dir, digest); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	missing, missingDigest := writeInstaller(t, kernelBytes, initrdBytes, "")
	os.Remove(filepath.Join(missing, InstallerKernelFile))
	if _, err := LoadInstaller(missing, missingDigest); err == nil {
		t.Fatal("loaded without a kernel")
	}
}

type installFixture struct {
	t        *testing.T
	server   *Server
	clock    *clock
	root     string
	digest   string
	boot     http.Handler
	evidence http.Handler
	public   http.Handler
	events   *eventLog
	logs     *eventLog
	dir      string
	secrets  map[string]string
}

func contents(t *testing.T, file *InstallerFile) []byte {
	t.Helper()
	reader, err := file.reader()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(reader)
	return data
}

func newInstallFixture(t *testing.T, options ...func(*InstallOptions)) *installFixture {
	t.Helper()
	dir, digest := writeInstaller(t, kernelBytes, initrdBytes, "")
	installer, err := LoadInstaller(dir, digest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(installer.Close)
	f := &installFixture{t: t, dir: dir, clock: &clock{now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}, root: contractRoot(t), digest: digest, events: &eventLog{}, logs: &eventLog{}, secrets: map[string]string{}}
	install := InstallOptions{BootAddress: installBoot, RootPEM: []byte(f.root), Installer: installer, MaxWindows: DefaultMaxWindows, Event: func(e map[string]string) { f.events.add(e) }}
	for _, option := range options {
		option(&install)
	}
	if install.Store == nil {
		install.Store = NewMemoryWindowStore()
	}
	f.server, err = NewServer(loader, loaderDigest, f.clock.Now, func(d Delivery) { f.logs.add(d) }, WithInstalls(install))
	if err != nil {
		t.Fatal(err)
	}
	f.boot = f.server.BootHandler()
	if f.evidence, err = f.server.EvidenceHandler([]byte(token)); err != nil {
		t.Fatal(err)
	}
	if f.public, err = f.server.PublicHandler(f.evidence); err != nil {
		t.Fatal(err)
	}
	return f
}

// request is a window request for operation for device.
func (f *installFixture) request(operation, device string, macs ...string) OpenRequest {
	f.t.Helper()
	key := WindowKey(operation)
	now := f.clock.Now()
	return OpenRequest{Device: device, Operation: operation, Fence: 7, MACs: macs, LoaderDigest: loaderDigest, InstallerDigest: f.digest,
		FetchExpires: now.Add(InstallFetchWindow), ReportExpires: now.Add(time.Hour),
		Config: InstallConfig{Version: InstallConfigVersion, Operation: key, SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
			TargetDisk: TargetDiskConfig{Serial: "S5XXNA0R123456", MinBytes: DefaultMinDiskBytes},
			Image:      ImageConfig{URL: "https://cloud.debian.org/images/cloud/bookworm/20260101-0000/debian-12-generic-amd64-20260101-0000.raw", Digest: contractDigest},
			Report:     ReportConfig{URL: ReportURL(installBoot, key), Token: reportToken(operation)}, TrustPEM: f.root}}
}

func reportToken(operation string) string { return sha256Hex([]byte("token " + operation)) }

func (f *installFixture) defaultRequest() OpenRequest {
	return f.request(contractOp, "default/server-example", installMACs...)
}

type response struct {
	code   int
	body   string
	header http.Header
}

func call(handler http.Handler, method, target string, from netip.Addr, body []byte, bearer bool) response {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, target, reader)
	request.RemoteAddr = from.String() + ":40000"
	if bearer {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return response{code: recorder.Code, body: recorder.Body.String(), header: recorder.Header()}
}

// open opens the window as the worker does and keeps the boot secret the
// endpoint answered with.
func (f *installFixture) open(request OpenRequest) response {
	data, _ := json.Marshal(request)
	got := call(f.evidence, http.MethodPut, EvidenceWindowPath(WindowKey(request.Operation)), workerSource, data, true)
	if got.code == http.StatusOK {
		opened, err := DecodeOpenedWindow(strings.NewReader(got.body))
		if err != nil {
			f.t.Fatalf("the open's answer does not decode: %v", err)
		}
		f.secrets[WindowKey(request.Operation)] = opened.BootSecret
	}
	return got
}

// secret is the boot secret of a window the fixture opened.
func (f *installFixture) secret(request OpenRequest) string {
	f.t.Helper()
	secret := f.secrets[WindowKey(request.Operation)]
	if !ValidBootSecret(secret) {
		f.t.Fatalf("the fixture holds no boot secret for %s", request.Operation)
	}
	return secret
}

// fetchLoader GETs the window's loader URL, as the server's firmware does.
func (f *installFixture) fetchLoader(request OpenRequest, from netip.Addr) response {
	f.t.Helper()
	return call(f.boot, http.MethodGet, BootSecretPath(f.secret(request)), from, nil, false)
}

// pin boots from: it fetches the window's loader URL and fails unless the
// loader was served.
func (f *installFixture) pin(request OpenRequest, from netip.Addr) {
	f.t.Helper()
	if got := f.fetchLoader(request, from); got.code != http.StatusOK || got.body != string(loader) {
		f.t.Fatalf("the window's loader URL did not serve the loader to %s: %d", from, got.code)
	}
}

func (f *installFixture) status(key string) (WindowStatus, int) {
	got := call(f.evidence, http.MethodGet, EvidenceWindowPath(key), workerSource, nil, true)
	if got.code != http.StatusOK {
		return WindowStatus{}, got.code
	}
	status, err := DecodeWindowStatus(strings.NewReader(got.body))
	if err != nil {
		f.t.Fatal(err)
	}
	return status, got.code
}

// secretOf is the boot secret of a window opened outside the fixture's open,
// read from the endpoint's own state.
func (f *installFixture) secretOf(key string) string {
	return f.kept(key).Boot
}

// windows is every window the endpoint's store keeps.
func (f *installFixture) windows() []Window {
	f.t.Helper()
	windows, err := f.server.installs.store.List(f.t.Context(), WindowSelector{})
	if err != nil {
		f.t.Fatal(err)
	}
	return windows
}

// kept is the plaintext the endpoint's store still keeps for a window: all
// empty for a window that is gone.
func (f *installFixture) kept(key string) WindowSecrets {
	f.t.Helper()
	secrets, err := f.server.installs.store.Secrets(f.t.Context(), key)
	if err != nil && !errors.Is(err, ErrStoreNotFound) {
		f.t.Fatal(err)
	}
	return secrets
}

// keptSecrets counts the capabilities and the boot secrets the store keeps.
func (f *installFixture) keptSecrets() (capabilities, boots int) {
	for _, w := range f.windows() {
		if kept := f.kept(w.Key); kept.Capability != "" {
			capabilities++
		}
		if kept := f.kept(w.Key); kept.Boot != "" {
			boots++
		}
	}
	return capabilities, boots
}

func (f *installFixture) close(key string) int {
	return call(f.evidence, http.MethodPost, EvidenceWindowClosePath(key), workerSource, nil, true).code
}

// capability reads the capability from the next script served to source,
// which the window must already be pinned to.
func (f *installFixture) capability(source netip.Addr, mac string) string {
	f.t.Helper()
	got := call(f.boot, http.MethodGet, NextPath(mac), source, nil, false)
	match := capabilityURL.FindStringSubmatch(got.body)
	if got.code != http.StatusOK || match == nil {
		f.t.Fatalf("no next script: %d %q", got.code, got.body)
	}
	return match[1]
}

func (f *installFixture) report(key string, from netip.Addr, report InstallReport) response {
	data, _ := json.Marshal(report)
	return call(f.boot, http.MethodPost, ReportPath(key), from, data, false)
}

func (f *installFixture) routes() map[string]int {
	routes := map[string]int{}
	for _, d := range f.server.Snapshot().Deliveries {
		routes[d.Route]++
	}
	return routes
}

func installReport(operation string) InstallReport {
	return InstallReport{Token: reportToken(operation), SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021", RootDiskSerial: "S5XXNA0R123456",
		ImageDigest: contractDigest, BootMode: BootModeUEFI, BootID: "0b5a6c1e-2f3d-4e5f-8a9b-0c1d2e3f4a5b"}
}

func TestInstallWindowLifecycle(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	opened := f.open(request)
	if opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	status, _ := f.status(key)
	if status.Operation != request.Operation || status.Fence != 7 || !status.FetchOpen || !status.ReportOpen || status.Closed || status.Source != "" {
		t.Fatalf("status after open %+v", status)
	}
	if !SecretMatches(f.secret(request), status.BootSecretSHA256) || strings.Contains(fmt.Sprintf("%+v", status), f.secret(request)) {
		t.Fatalf("the status does not name the boot secret by its digest alone: %+v", status)
	}
	if got := call(f.boot, http.MethodHead, BootSecretPath(f.secret(request)), installSource, nil, false); got.code != http.StatusOK || got.body != "" {
		t.Fatalf("HEAD of the window's loader URL: %d", got.code)
	}
	f.pin(request, installSource)
	f.pin(request, installSource)

	script := call(f.boot, http.MethodGet, NextPath(installMACs[1]), installSource, nil, false)
	capability := capabilityURL.FindStringSubmatch(script.body)
	if script.code != http.StatusOK || capability == nil || script.body != string(NextScript(installBoot, capability[1], installMACs[1])) {
		t.Fatalf("next: %d %q", script.code, script.body)
	}
	cap := capability[1]
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowKernel), installSource, nil, false); got.code != 200 || got.body != string(kernelBytes) {
		t.Fatalf("kernel: %d", got.code)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowInitrd), installSource, nil, false); got.code != 200 || got.body != string(initrdBytes) {
		t.Fatalf("initrd: %d", got.code)
	}
	config := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false)
	if config.code != http.StatusOK {
		t.Fatalf("config: %d", config.code)
	}
	served, err := DecodeInstallConfig(strings.NewReader(config.body))
	if err != nil {
		t.Fatalf("the served config does not decode: %v", err)
	}
	if served.Status == nil || served.Status.URL != StatusURL(installBoot, cap) || served.Report != request.Config.Report || served.TrustPEM != f.root {
		t.Fatalf("served config %+v", served)
	}
	// An installer that lost the answer asks again and gets its config, and
	// the plaintext stays until its first status shows it has it.
	if again := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false); again.code != http.StatusOK || again.body != config.body {
		t.Fatalf("config asked for again before any status: %d", again.code)
	}
	if kept := f.kept(key); len(kept.Config) == 0 {
		t.Fatal("the config was dropped before the installer's first status")
	}

	for _, state := range []string{`{"state":"started"}`, `{"state":"written"}`} {
		if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(state), false); got.code != http.StatusNoContent {
			t.Fatalf("status %s: %d", state, got.code)
		}
		if again := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false); again.code != http.StatusGone || again.body != "" {
			t.Fatalf("config served after the status %s: %d", state, again.code)
		}
		if kept := f.kept(key); len(kept.Config) != 0 {
			t.Fatalf("the config is still kept after the status %s", state)
		}
	}
	if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(`{"state":"failed"}`), false); got.code != http.StatusBadRequest {
		t.Fatalf("a failed status without a code: %d", got.code)
	}
	if got := f.report(key, installSource, installReport(request.Operation)); got.code != 200 || got.body != `{"report":"accepted"}` {
		t.Fatalf("report: %d %s", got.code, got.body)
	}
	status, _ = f.status(key)
	if status.Served != (Served{Loader: true, LoaderDigest: loaderDigest, Script: true, Vmlinuz: true, Initrd: true, Config: true}) || !status.Installer.Equal(InstallerStatus{State: InstallerWritten}) {
		t.Fatalf("status %+v", status)
	}
	want := ReportExpectation{SystemUUID: "0E1D2C3B-4A59-4687-9A8B-7C6D5E4F3021", RootDiskSerial: "S5XXNA0R123456", ImageDigest: contractDigest}
	if err := status.VerifyReport(want); err != nil || status.Source != installSource.String() {
		t.Fatalf("the worker would refuse the report: %v, pinned to %q", err, status.Source)
	}
	if !status.Report.ReceivedAt.Equal(f.clock.Now()) {
		t.Fatalf("received at %v", status.Report.ReceivedAt)
	}

	if code := f.close(key); code != http.StatusNoContent {
		t.Fatalf("close: %d", code)
	}
	if code := f.close(key); code != http.StatusNoContent {
		t.Fatalf("second close: %d", code)
	}
	if code := f.close(WindowKey("unknown")); code != http.StatusNoContent {
		t.Fatalf("close of an unknown window: %d", code)
	}
	status, _ = f.status(key)
	if !status.Closed || status.FetchOpen || status.ReportOpen || status.Report == nil {
		t.Fatalf("status after close %+v", status)
	}
	for _, path := range []string{BootSecretPath(f.secret(request)), NextPath(installMACs[0]), WindowPath(cap, WindowKernel)} {
		if got := call(f.boot, http.MethodGet, path, installSource, nil, false); got.code != http.StatusNotFound {
			t.Fatalf("a route of the closed window still answered: %d", got.code)
		}
	}
	if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(`{"state":"started"}`), false); got.code != http.StatusNotFound {
		t.Fatalf("status after close: %d", got.code)
	}
	if got := f.report(key, installSource, installReport(request.Operation)); got.code != http.StatusForbidden || got.body != `{"report":"rejected-window"}` {
		t.Fatalf("report after close: %d %s", got.code, got.body)
	}
	if routes := f.routes(); routes[RouteWindowLoaderHead] != 1 || routes[RouteWindowLoader] != 2 || routes[RouteNext] != 1 || routes[RouteInstallKernel] != 1 || routes[RouteInstallInitrd] != 1 || routes[RouteInstallConfig] != 4 || routes[RouteInstallStatus] != 3 || routes[RouteReport] != 2 {
		t.Fatalf("routes %v", routes)
	}
	if reopened := f.open(request); reopened.code != http.StatusConflict {
		t.Fatalf("a closed window reopened: %d", reopened.code)
	}
	assertNoSecrets(t, f, cap, request.Config.Report.Token, f.secret(request))
}

func assertNoSecrets(t *testing.T, f *installFixture, secrets ...string) {
	t.Helper()
	snapshot, _ := json.Marshal(f.server.Snapshot())
	for _, secret := range secrets {
		for name, text := range map[string]string{"events": f.events.String(), "delivery log": f.logs.String(), "deliveries": string(snapshot)} {
			if strings.Contains(text, secret) || strings.Contains(text, SecretSHA256(secret)) {
				t.Fatalf("the %s carry a secret: %s", name, text)
			}
		}
	}
}

func TestNextRoutesOnlyAnOpenWindowsMACFromItsSource(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	if got := call(f.boot, http.MethodGet, NextPath(installMACs[0]), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("next with no window: %d", got.code)
	}
	if got := f.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d", got.code)
	}
	for name, attempt := range map[string]struct {
		path string
		from netip.Addr
	}{
		"other MAC":       {NextPath("02:00:00:00:00:09"), installSource},
		"uppercase MAC":   {NextPrefix + "02-00-00-00-00-0A", installSource},
		"colon form":      {NextPrefix + installMACs[0], installSource},
		"trailing path":   {NextPath(installMACs[0]) + "/x", installSource},
		"query":           {NextPath(installMACs[0]) + "?x=1", installSource},
		"window by key":   {WindowPrefix + WindowKey(request.Operation) + "/" + WindowKernel, installSource},
		"unknown capable": {WindowPath(strings.Repeat("e", 64), WindowKernel), installSource},
	} {
		if got := call(f.boot, http.MethodGet, attempt.path, attempt.from, nil, false); got.code != http.StatusNotFound {
			t.Errorf("%s: %d", name, got.code)
		}
	}
	if got := call(f.boot, http.MethodPost, NextPath(installMACs[0]), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("POST next: %d", got.code)
	}
	f.pin(request, installSource)
	for name, attempt := range map[string]struct {
		path string
		from netip.Addr
	}{
		"other MAC":     {NextPath("02:00:00:00:00:09"), installSource},
		"uppercase MAC": {NextPrefix + "02-00-00-00-00-0A", installSource},
		"trailing path": {NextPath(installMACs[0]) + "/x", installSource},
		"query":         {NextPath(installMACs[0]) + "?x=1", installSource},
	} {
		if got := call(f.boot, http.MethodGet, attempt.path, attempt.from, nil, false); got.code != http.StatusNotFound {
			t.Errorf("%s from the pinned source: %d", name, got.code)
		}
	}
	f.capability(installSource, installMACs[0])
	for _, mac := range installMACs {
		if got := call(f.boot, http.MethodGet, NextPath(mac), otherSource, nil, false); got.code != http.StatusNotFound || strings.Contains(got.body, "/w/") {
			t.Fatalf("a second source after the pin: %d %q", got.code, got.body)
		}
	}
	if routes := f.routes(); routes[RouteWindowLoader] != 1 || routes[RouteNext] != 1 || routes[RouteOther] != 15 {
		t.Fatalf("routes %v", routes)
	}
}

func TestWindowFilesArePinnedToTheSource(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	f.open(request)
	f.pin(request, installSource)
	cap := f.capability(installSource, installMACs[0])
	for _, file := range []string{WindowKernel, WindowInitrd, WindowConfig} {
		if got := call(f.boot, http.MethodGet, WindowPath(cap, file), otherSource, nil, false); got.code != http.StatusNotFound {
			t.Errorf("%s from another source: %d", file, got.code)
		}
		if got := call(f.boot, http.MethodHead, WindowPath(cap, file), installSource, nil, false); got.code != http.StatusNotFound {
			t.Errorf("HEAD %s: %d", file, got.code)
		}
	}
	if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), otherSource, []byte(`{"state":"started"}`), false); got.code != http.StatusNotFound {
		t.Fatalf("status from another source: %d", got.code)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("the source lost its config to another source's attempt: %d", got.code)
	}
	status, _ := f.status(WindowKey(request.Operation))
	if status.Installer.State != "" || status.Served.Vmlinuz {
		t.Fatalf("another source changed the window: %+v", status)
	}
}

func TestCapabilityExpiresWithTheFetchWindow(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	f.open(request)
	f.pin(request, installSource)
	cap := f.capability(installSource, installMACs[0])
	f.clock.Advance(InstallFetchWindow)
	for _, path := range []string{NextPath(installMACs[0]), WindowPath(cap, WindowKernel), WindowPath(cap, WindowInitrd), WindowPath(cap, WindowConfig)} {
		if got := call(f.boot, http.MethodGet, path, installSource, nil, false); got.code != http.StatusNotFound {
			t.Errorf("%s after the fetch window: %d", path, got.code)
		}
	}
	if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's status after the fetch window: %d", got.code)
	}
	status, _ := f.status(WindowKey(request.Operation))
	if status.FetchOpen || !status.ReportOpen || status.Installer.State != InstallerWritten || status.Served.Config {
		t.Fatalf("status %+v", status)
	}
	f.clock.Advance(time.Hour)
	if got := call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(`{"state":"failed","code":"late"}`), false); got.code != http.StatusNotFound {
		t.Fatalf("a status after the report window: %d", got.code)
	}
	if got := f.report(WindowKey(request.Operation), installSource, installReport(request.Operation)); got.code != http.StatusForbidden || got.body != `{"report":"rejected-window"}` {
		t.Fatalf("a report after the report window: %d %s", got.code, got.body)
	}
}

func TestReportRequiresObservedDiskBoot(t *testing.T) {
	ca := newAuthority(t)
	f := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
	f.root = string(ca.pem)
	_, evidence := tlsBootService(t, f.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client := evidenceClient(t, f, evidence.URL, ca.pem, tokenFile(t))
	request := f.defaultRequest()
	request.RequireDiskBoot = true
	key := WindowKey(request.Operation)
	f.open(request)
	f.pin(request, installSource)
	status, _ := f.status(key)
	confirmation := DiskBootConfirmation{Fence: status.Fence, Operation: status.Operation, BootSecretSHA256: status.BootSecretSHA256}
	confirm := func(c DiskBootConfirmation) error { return client.ConfirmDiskBoot(t.Context(), key, c) }
	pending := func() {
		t.Helper()
		if got := f.report(key, installSource, installReport(request.Operation)); got.code != http.StatusTooEarly {
			t.Fatalf("early report: %v", got)
		}
		status, _ := f.status(key)
		if status.ReportPhase != ReportPhasePending || status.Report != nil || status.Duplicates != 0 || status.Rejected != 0 {
			t.Fatalf("pending status: %+v", status)
		}
	}
	pending()
	if err := confirm(confirmation); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("confirmed before installer written: %v", err)
	}
	capability := f.capability(installSource, request.MACs[0])
	if got := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatal(got)
	}
	for _, change := range []func(*DiskBootConfirmation){func(c *DiskBootConfirmation) { c.Fence++ }, func(c *DiskBootConfirmation) { c.BootSecretSHA256 = SecretSHA256("old") }} {
		stale := confirmation
		change(&stale)
		if err := confirm(stale); !errors.Is(err, ErrWindowConflict) {
			t.Fatalf("stale confirmation: %v", err)
		}
	}
	pending()
	for range 2 {
		if err := confirm(confirmation); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.report(key, installSource, installReport(request.Operation)); got.code != http.StatusOK {
		t.Fatal(got)
	}
	staleOwner := confirmation
	staleOwner.BootSecretSHA256 = SecretSHA256("previous window")
	if err := client.CloseOwnedWindow(t.Context(), key, staleOwner); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("stale close: %v", err)
	}
	if err := client.CloseWindow(t.Context(), key); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("unconditional close: %v", err)
	}
	if current, _ := f.status(key); current.Closed {
		t.Fatal("stale owner closed current window")
	}
	if err := client.CloseOwnedWindow(t.Context(), key, confirmation); err != nil {
		t.Fatal(err)
	}
	if err := confirm(confirmation); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("confirmed closed window: %v", err)
	}
	status, _ = f.status(key)
	if !status.Closed || status.ReportPhase != ReportPhaseDiskBoot || status.Report == nil {
		t.Fatalf("closed status: %+v", status)
	}
}

func TestReportOutcomes(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	if got := f.report(key, installSource, installReport(request.Operation)); got.code != http.StatusNotFound {
		t.Fatalf("a report with no window: %d", got.code)
	}
	f.open(request)
	f.pin(request, installSource)
	wrongToken := installReport(request.Operation)
	wrongToken.Token = strings.Repeat("f", 64)
	different := installReport(request.Operation)
	different.RootDiskSerial = "OTHERDISK"
	for _, step := range []struct {
		name   string
		body   any
		code   int
		answer string
	}{
		{"wrong token", wrongToken, 403, ReportRejectedToken},
		{"not a report", map[string]string{"token": reportToken(request.Operation)}, 403, ReportRejectedToken},
		{"accepted", installReport(request.Operation), 200, ReportAccepted},
		{"identical repeat", installReport(request.Operation), 200, ReportRepeated},
		{"different duplicate", different, 409, ReportDuplicate},
	} {
		data, _ := json.Marshal(step.body)
		got := call(f.boot, http.MethodPost, ReportPath(key), installSource, data, false)
		if got.code != step.code || got.body != `{"report":"`+step.answer+`"}` {
			t.Fatalf("%s: %d %s", step.name, got.code, got.body)
		}
	}
	status, _ := f.status(key)
	if status.Duplicates != 1 || status.Rejected != 2 || status.Report == nil || status.Report.RootDiskSerial != "S5XXNA0R123456" || status.Report.From != installSource.String() {
		t.Fatalf("status %+v", status)
	}
	if err := status.VerifyReport(ReportExpectation{SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021", RootDiskSerial: "S5XXNA0R123456", ImageDigest: contractDigest}); err == nil {
		t.Fatal("the worker would accept a window that took a duplicate")
	}
	oversized := bytes.Repeat([]byte(" "), MaxInstallReportBytes+1)
	if got := call(f.boot, http.MethodPost, ReportPath(key), installSource, oversized, false); got.code != http.StatusForbidden {
		t.Fatalf("an oversized report: %d", got.code)
	}
	assertNoSecrets(t, f, request.Config.Report.Token)
}

func TestOpenWindowRefusals(t *testing.T) {
	f := newInstallFixture(t, func(o *InstallOptions) { o.MaxWindows = 2 })
	request := f.defaultRequest()
	first := f.open(request)
	if first.code != http.StatusOK {
		t.Fatalf("open: %d %s", first.code, first.body)
	}
	if again := f.open(request); again.code != http.StatusOK || again.body != first.body {
		t.Fatalf("an identical open did not return the same window: %d", again.code)
	}
	changed := request
	changed.Fence = 8
	if got := f.open(changed); got.code != http.StatusConflict {
		t.Fatalf("a different request for the key: %d", got.code)
	}
	if got := f.open(f.request("op-other-device", "default/other", "02:00:00:00:00:03", installMACs[1])); got.code != http.StatusConflict {
		t.Fatalf("a second live window sharing a MAC: %d", got.code)
	}
	if got := f.open(f.request("op-same-device", "default/server-example", "02:00:00:00:00:03")); got.code != http.StatusConflict {
		t.Fatalf("a second window for the Device: %d", got.code)
	}
	tooMany := f.request("op-third", "default/third", "02:00:00:00:00:04")
	if got := f.open(tooMany); got.code != http.StatusOK {
		t.Fatalf("a second window: %d %s", got.code, got.body)
	}
	if got := f.open(f.request("op-fourth", "default/fourth", "02:00:00:00:00:05")); got.code != http.StatusConflict {
		t.Fatalf("over max windows: %d", got.code)
	}
	f.close(WindowKey(tooMany.Operation))

	for name, scenario := range map[string]struct {
		mutate func(*OpenRequest)
		code   int
	}{
		"installer digest": {func(r *OpenRequest) { r.InstallerDigest = "sha256:" + strings.Repeat("9", 64) }, http.StatusServiceUnavailable},
		"other root":       {func(r *OpenRequest) { r.Config.TrustPEM = contractRoot(t) }, http.StatusBadRequest},
		"other endpoint": {func(r *OpenRequest) {
			r.Config.Report.URL = ReportURL(netip.MustParseAddr("192.0.2.153"), r.Config.Operation)
		}, http.StatusBadRequest},
		"status set by the worker": {func(r *OpenRequest) {
			r.Config.Status = &StatusConfig{URL: StatusURL(installBoot, strings.Repeat("0", 64))}
		}, http.StatusBadRequest},
		"fetch already over": {func(r *OpenRequest) {
			r.FetchExpires = f.clock.Now().Add(-time.Second)
		}, http.StatusBadRequest},
		"no MACs": {func(r *OpenRequest) { r.MACs = nil }, http.StatusBadRequest},
		"fetch longer than the fetch window": {func(r *OpenRequest) {
			r.FetchExpires = f.clock.Now().Add(InstallFetchWindow + WindowClockSkew + time.Second)
		}, http.StatusBadRequest},
		"a year of fetch": {func(r *OpenRequest) {
			r.FetchExpires, r.ReportExpires = f.clock.Now().AddDate(1, 0, 0), f.clock.Now().AddDate(10, 0, 0)
		}, http.StatusBadRequest},
		"report longer than an installation": {func(r *OpenRequest) {
			r.ReportExpires = f.clock.Now().Add(MaxReportWindow + WindowClockSkew + time.Second)
		}, http.StatusBadRequest},
		"report before fetch": {func(r *OpenRequest) {
			r.ReportExpires = r.FetchExpires.Add(-time.Second)
		}, http.StatusBadRequest},
	} {
		candidate := f.request("op-"+strings.ReplaceAll(name, " ", "-"), "default/candidate", "02:00:00:00:00:06")
		scenario.mutate(&candidate)
		if got := f.open(candidate); got.code != scenario.code {
			t.Errorf("%s: %d %s", name, got.code, got.body)
		}
	}
	data, _ := json.Marshal(request)
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(WindowKey("another operation")), workerSource, data, true); got.code != http.StatusBadRequest {
		t.Fatalf("a key that is not the operation's: %d", got.code)
	}
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(WindowKey(request.Operation)), workerSource, append(data[:len(data)-1], []byte(`,"extra":1}`)...), true); got.code != http.StatusBadRequest {
		t.Fatalf("an unknown field: %d", got.code)
	}
	withSource := f.request("op-with-source", "default/with-source", "02:00:00:00:00:07")
	sourced, _ := json.Marshal(withSource)
	sourced = append(sourced[:len(sourced)-1], []byte(`,"source":"`+installSource.String()+`"}`)...)
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(WindowKey(withSource.Operation)), workerSource, sourced, true); got.code != http.StatusBadRequest {
		t.Fatalf("a request that still names a source: %d", got.code)
	}
	if _, code := f.status(WindowKey(withSource.Operation)); code != http.StatusNotFound {
		t.Fatalf("a request that names a source opened a window: %d", code)
	}
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(WindowKey(request.Operation)), workerSource, data, false); got.code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", got.code)
	}
	if got := call(f.evidence, http.MethodDelete, EvidenceWindowPath(WindowKey(request.Operation)), workerSource, nil, true); got.code != http.StatusNotFound {
		t.Fatalf("DELETE: %d", got.code)
	}
	if _, code := f.status(WindowKey("never opened")); code != http.StatusNotFound {
		t.Fatalf("status of an unknown window: %d", code)
	}

	f.clock.Advance(time.Hour)
	if got := f.open(f.request("op-after-expiry", "default/server-example", installMACs...)); got.code != http.StatusOK {
		t.Fatalf("an expired window still held its MACs and Device: %d %s", got.code, got.body)
	}
	if got := f.open(request); got.code != http.StatusConflict {
		t.Fatalf("an expired window reopened: %d", got.code)
	}
}

func TestEndedWindowsAreBounded(t *testing.T) {
	f := newInstallFixture(t)
	for n := range retainedWindows + 5 {
		request := f.request(fmt.Sprintf("op-%d", n), "default/server-example", installMACs...)
		if got := f.open(request); got.code != http.StatusOK {
			t.Fatalf("open %d: %d %s", n, got.code, got.body)
		}
		f.close(WindowKey(request.Operation))
		f.clock.Advance(time.Second)
	}
	kept := len(f.windows())
	capabilities, secrets := f.keptSecrets()
	if kept > retainedWindows+1 || capabilities != 0 || secrets != 0 {
		t.Fatalf("kept %d windows, %d capabilities and %d boot secrets", kept, capabilities, secrets)
	}
	if _, code := f.status(WindowKey(fmt.Sprintf("op-%d", retainedWindows+4))); code != http.StatusOK {
		t.Fatal("the newest closed window was dropped")
	}
}

// A window outlives the process that opened it. A second endpoint process
// over the same store answers for the window as the first did: the worker
// reads the same window, a repeat of the open is answered with the same
// boot secret, the pin holds, and the config either of them served is gone
// from both once the installer's status reached one of them.
func TestAWindowOutlivesTheProcessThatOpenedIt(t *testing.T) {
	store := NewMemoryWindowStore()
	f := newInstallFixture(t, func(o *InstallOptions) { o.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	before, _ := f.status(key)
	f.pin(request, installSource)

	next := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM, o.Store = []byte(f.root), store })
	next.root, next.digest = f.root, f.digest
	after, code := next.status(key)
	if code != http.StatusOK || after.BootSecretSHA256 != before.BootSecretSHA256 || after.Source != installSource.String() || !after.FetchOpen || !after.Served.Loader {
		t.Fatalf("the next process does not hold the window as it was left: %d %+v", code, after)
	}
	if reopened := next.open(request); reopened.code != http.StatusOK || next.secret(request) != f.secret(request) {
		t.Fatalf("a repeat of the open on the next process: %d", reopened.code)
	}
	if got := next.fetchLoader(request, otherSource); got.code != http.StatusNotFound {
		t.Fatalf("the next process served the loader to a source the window is not pinned to: %d", got.code)
	}
	capability := next.capability(installSource, installMACs[0])
	config := call(next.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	served, err := DecodeInstallConfig(strings.NewReader(config.body))
	if err != nil || served.Report.Token != request.Config.Report.Token {
		t.Fatalf("the next process did not serve the config: %d %v", config.code, err)
	}
	if got := call(next.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's status on the next process: %v", got)
	}
	if again := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); again.code != http.StatusGone {
		t.Fatalf("the first process served the config after the installer's status: %d", again.code)
	}
	if got := next.report(key, installSource, installReport(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("the report on the next process: %v", got)
	}
	if status, _ := f.status(key); status.Report == nil || status.Installer.State != InstallerWritten {
		t.Fatalf("the first process does not show what the next one took: %+v", status)
	}
}

// The public port admits the window routes from any source and guards them
// with the bearer token alone. A caller without it gets the same answer
// whether or not the window exists, and changes nothing.
func TestPublicWindowRoutesNeedOnlyTheToken(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	data, _ := json.Marshal(request)
	key, unknown := WindowKey(request.Operation), WindowKey("never opened")
	wrong := func(method, path string, from netip.Addr, body []byte, authorization string) response {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.RemoteAddr = from.String() + ":40000"
		if authorization != "" {
			r.Header.Set("Authorization", authorization)
		}
		recorder := httptest.NewRecorder()
		f.public.ServeHTTP(recorder, r)
		return response{code: recorder.Code, body: recorder.Body.String(), header: recorder.Header()}
	}
	bearers := []string{"", "Bearer " + strings.Repeat("y", len(token)), "Bearer " + token + "x", "Bearer " + token[:len(token)-1], "bearer " + token, token}
	for _, authorization := range bearers {
		if got := wrong(http.MethodPut, EvidenceWindowPath(key), otherSource, data, authorization); got.code != http.StatusUnauthorized || got.body != "" {
			t.Fatalf("an open with %q: %d %q", authorization, got.code, got.body)
		}
	}
	if _, code := f.status(key); code != http.StatusNotFound {
		t.Fatalf("an open without the token opened a window: %d", code)
	}
	if got := call(f.public, http.MethodPut, EvidenceWindowPath(key), otherSource, data, true); got.code != http.StatusOK {
		t.Fatalf("a source nobody configured could not open a window with the token: %d %s", got.code, got.body)
	}
	oversized := bytes.Repeat([]byte("x"), MaxBootstrapOpenRequestBytes+2)
	for _, authorization := range bearers {
		for _, attempt := range []struct {
			method, path string
			body         []byte
		}{{http.MethodGet, EvidenceWindowPath(key), nil}, {http.MethodGet, EvidenceWindowPath(unknown), nil}, {http.MethodPut, EvidenceWindowPath(key), data},
			{http.MethodPut, EvidenceWindowPath(unknown), oversized}, {http.MethodPost, EvidenceWindowClosePath(key), nil}, {http.MethodPost, EvidenceWindowClosePath(unknown), nil},
			{http.MethodGet, EvidencePath, nil}} {
			if got := wrong(attempt.method, attempt.path, installSource, attempt.body, authorization); got.code != http.StatusUnauthorized || got.body != "" {
				t.Fatalf("%s %s with %q: %d %q", attempt.method, attempt.path, authorization, got.code, got.body)
			}
		}
	}
	status, code := f.status(key)
	if code != http.StatusOK || status.Closed || !status.FetchOpen || status.Source != "" || status.Rejected != 0 {
		t.Fatalf("requests without the token changed the window: %d %+v", code, status)
	}
	if got := call(f.public, http.MethodPut, EvidenceWindowPath(unknown), workerSource, oversized, true); got.code != http.StatusBadRequest {
		t.Fatalf("an oversized open with the token: %d", got.code)
	}
	if got := call(f.public, http.MethodGet, BootSecretPath(f.secretOf(key)), installSource, nil, false); got.code != http.StatusOK || got.body != string(loader) {
		t.Fatalf("the public port lost the window's loader URL: %d", got.code)
	}
	if got := call(f.public, http.MethodGet, NextPath(installMACs[0]), installSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("the public port lost the boot routes: %d", got.code)
	}
	if got := call(f.public, http.MethodPost, EvidenceWindowClosePath(key), workerSource, nil, true); got.code != http.StatusNoContent {
		t.Fatalf("close on the public port: %d", got.code)
	}
	if strings.Contains(f.logs.String(), "evidence") {
		t.Fatalf("evidence requests were recorded as deliveries: %s", f.logs.String())
	}
}

// The diagnostic behaves as before with installs on and no window: the
// loader, the marker and its correlation, and 404 for the next route.
func TestDiagnosticUnchangedWithInstalls(t *testing.T) {
	f := newInstallFixture(t)
	baseline := f.server.Snapshot()
	start := f.clock.Now()
	mac := installMACs[0]
	for _, step := range []struct {
		path string
		code int
	}{
		{LoaderPath, 200}, {"/boot/v1/ran/plain-http", 404}, {MarkerPrefix + HexHypMAC(mac), 200}, {NextPath(mac), 404},
	} {
		if got := call(f.boot, http.MethodGet, step.path, installSource, nil, false); got.code != step.code {
			t.Fatalf("%s: %d", step.path, got.code)
		}
	}
	correlation := Correlate(baseline, f.server.Snapshot(), installSource, []string{mac}, start)
	if !correlation.Delivered() || correlation.Lost || correlation.MarkerMAC != mac {
		t.Fatalf("%+v", correlation)
	}
	if routes := f.routes(); routes[RouteLoader] != 1 || routes[RouteMarker] != 1 || routes[RouteOther] != 2 || len(routes) != 3 {
		t.Fatalf("routes %v", routes)
	}
	plain := newServer(t)
	if got := call(plain.BootHandler(), http.MethodGet, NextPath(mac), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("next without installs: %d", got.code)
	}
	evidence, _ := plain.EvidenceHandler([]byte(token))
	if got := call(evidence, http.MethodGet, EvidenceWindowPath(WindowKey(contractOp)), workerSource, nil, true); got.code != http.StatusNotImplemented {
		t.Fatalf("windows without installs: %d", got.code)
	}
}

func TestWithInstallsRefusals(t *testing.T) {
	dir, digest := writeInstaller(t, kernelBytes, initrdBytes, "")
	installer, _ := LoadInstaller(dir, digest)
	t.Cleanup(installer.Close)
	root := []byte(contractRoot(t))
	for name, options := range map[string]InstallOptions{
		"no installer":      {BootAddress: installBoot, RootPEM: root},
		"IPv6 boot address": {BootAddress: netip.MustParseAddr("2001:db8::1"), RootPEM: root, Installer: installer},
		"no root":           {BootAddress: installBoot, Installer: installer},
		"too many windows":  {BootAddress: installBoot, RootPEM: root, Installer: installer, MaxWindows: MaxWindowsLimit + 1},
		"no windows":        {BootAddress: installBoot, RootPEM: root, Installer: installer},
	} {
		if _, err := NewServer(loader, loaderDigest, nil, nil, WithInstalls(options)); err == nil {
			t.Errorf("%s: started", name)
		}
	}
}

func TestConcurrentWindowUse(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	f.pin(request, installSource)
	cap := f.capability(installSource, installMACs[0])
	var wg sync.WaitGroup
	configs := make(chan int, 8)
	for range 8 {
		wg.Add(4)
		go func() { defer wg.Done(); f.report(key, installSource, installReport(request.Operation)) }()
		go func() { defer wg.Done(); f.status(key) }()
		go func() {
			defer wg.Done()
			configs <- call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false).code
		}()
		go func() {
			defer wg.Done()
			call(f.boot, http.MethodGet, WindowPath(cap, WindowInitrd), installSource, nil, false)
		}()
	}
	wg.Wait()
	close(configs)
	served := 0
	for code := range configs {
		if code == http.StatusOK {
			served++
		}
	}
	status, _ := f.status(key)
	if served == 0 || status.Duplicates != 0 || status.Report == nil {
		t.Fatalf("served the config %d times; status %+v", served, status)
	}
}

func evidenceClient(t *testing.T, f *installFixture, url string, root []byte, tokenPath string) *EvidenceClient {
	t.Helper()
	client, err := NewEvidenceClient(url, loopback, root, tokenPath, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestEvidenceClientWindowMethods(t *testing.T) {
	ca := newAuthority(t)
	f := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
	f.root = string(ca.pem)
	_, evidence := tlsBootService(t, f.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client := evidenceClient(t, f, evidence.URL, ca.pem, tokenFile(t))
	ctx := context.Background()
	request := f.defaultRequest()
	key := WindowKey(request.Operation)

	if _, found, err := client.Window(ctx, key); err != nil || found {
		t.Fatalf("an unknown window: %v %v", found, err)
	}
	opened, err := client.OpenWindow(ctx, key, request)
	if err != nil || opened.Operation != request.Operation || opened.Fence != request.Fence || !opened.FetchOpen {
		t.Fatalf("open: %+v %v", opened, err)
	}
	if again, err := client.OpenWindow(ctx, key, request); err != nil || !reflect.DeepEqual(again, opened) {
		t.Fatalf("an identical open: %+v %v", again, err)
	}
	changed := request
	changed.Fence = 8
	if _, err := client.OpenWindow(ctx, key, changed); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("a conflicting open: %v", err)
	}
	otherRoot := request
	otherRoot.Config.TrustPEM = contractRoot(t)
	otherRoot.Operation, otherRoot.Config.Operation = "op-other-root", WindowKey("op-other-root")
	otherRoot.Config.Report.URL = ReportURL(installBoot, otherRoot.Config.Operation)
	otherRoot.Device, otherRoot.MACs = "default/other", []string{"02:00:00:00:00:0b"}
	if _, err := client.OpenWindow(ctx, WindowKey("op-other-root"), otherRoot); !errors.Is(err, ErrWindowInvalid) {
		t.Fatalf("a config the endpoint refuses: %v", err)
	}
	invalid := request
	invalid.MACs = nil
	if _, err := client.OpenWindow(ctx, key, invalid); !errors.Is(err, ErrWindowInvalid) {
		t.Fatalf("an invalid request: %v", err)
	}
	if _, err := client.OpenWindow(ctx, WindowKey("other"), request); !errors.Is(err, ErrWindowInvalid) {
		t.Fatalf("a key that is not the operation's: %v", err)
	}
	status, found, err := client.Window(ctx, key)
	if err != nil || !found || status.Operation != request.Operation {
		t.Fatalf("read: %+v %v %v", status, found, err)
	}
	if err := client.CloseWindow(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWindow(ctx, key); err != nil {
		t.Fatalf("a second close: %v", err)
	}
	if err := client.CloseWindow(ctx, WindowKey("unknown")); err != nil {
		t.Fatalf("closing an unknown window: %v", err)
	}
	if status, found, err := client.Window(ctx, key); err != nil || !found || !status.Closed {
		t.Fatalf("after close: %+v %v %v", status, found, err)
	}

	wrong := filepath.Join(t.TempDir(), "token")
	os.WriteFile(wrong, []byte(strings.Repeat("w", 40)), 0o600)
	denied := evidenceClient(t, f, evidence.URL, ca.pem, wrong)
	if _, err := denied.OpenWindow(ctx, key, request); !errors.Is(err, ErrWindowDenied) {
		t.Fatalf("a wrong token opened: %v", err)
	}
	if _, _, err := denied.Window(ctx, key); !errors.Is(err, ErrWindowDenied) {
		t.Fatalf("a wrong token read: %v", err)
	}
	if err := denied.CloseWindow(ctx, key); !errors.Is(err, ErrWindowDenied) {
		t.Fatalf("a wrong token closed: %v", err)
	}
}

func TestEvidenceClientMapsStatusCodes(t *testing.T) {
	ca := newAuthority(t)
	var mu sync.Mutex
	code, body := http.StatusOK, ""
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.WriteHeader(code)
		w.Write([]byte(body))
	})
	certFile, keyFile := writePair(t, t.TempDir(), ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	reloader, err := NewReloader(certFile, keyFile, nil, func([][]byte, time.Time) error { return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	served := serveTLS(t, handler, EvidenceTLSConfig(reloader))
	f := newInstallFixture(t)
	client := evidenceClient(t, f, served.URL, ca.pem, tokenFile(t))
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	set := func(c int, b string) { mu.Lock(); code, body = c, b; mu.Unlock() }
	for status, want := range map[int]error{409: ErrWindowConflict, 401: ErrWindowDenied, 403: ErrWindowDenied, 400: ErrWindowInvalid} {
		set(status, "")
		if _, err := client.OpenWindow(context.Background(), key, request); !errors.Is(err, want) {
			t.Errorf("%d: %v", status, err)
		}
	}
	set(500, "")
	if _, err := client.OpenWindow(context.Background(), key, request); err == nil || errors.Is(err, ErrWindowConflict) || errors.Is(err, ErrWindowDenied) || errors.Is(err, ErrWindowInvalid) {
		t.Fatalf("500: %v", err)
	}
	secret := strings.Repeat("5", 64)
	answer := func(change func(*OpenedWindow)) string {
		opened := OpenedWindow{WindowStatus: WindowStatus{Operation: request.Operation, Fence: request.Fence, BootSecretSHA256: SecretSHA256(secret)}, BootSecret: secret}
		change(&opened)
		data, _ := json.Marshal(opened)
		return string(data)
	}
	set(200, answer(func(*OpenedWindow) {}))
	if opened, err := client.OpenWindow(context.Background(), key, request); err != nil || opened.BootSecret != secret {
		t.Fatalf("a well-formed answer was refused: %v", err)
	}
	for name, change := range map[string]func(*OpenedWindow){
		"another operation":         func(o *OpenedWindow) { o.Operation = "another" },
		"another fence":             func(o *OpenedWindow) { o.Fence++ },
		"no boot secret":            func(o *OpenedWindow) { o.BootSecret = "" },
		"an uppercase boot secret":  func(o *OpenedWindow) { o.BootSecret = strings.Repeat("A", 64) },
		"another window's secret":   func(o *OpenedWindow) { o.BootSecret = strings.Repeat("6", 64) },
		"no boot secret digest":     func(o *OpenedWindow) { o.BootSecretSHA256 = "" },
		"a malformed secret digest": func(o *OpenedWindow) { o.BootSecretSHA256 = "sha256:" + SecretSHA256(secret) },
	} {
		set(200, answer(change))
		if _, err := client.OpenWindow(context.Background(), key, request); err == nil {
			t.Errorf("accepted an open answered with %s", name)
		}
	}
	// An endpoint from before boot secrets answers an open with the bare
	// status. The worker must refuse it before it arms anything.
	set(200, `{"operation":"`+request.Operation+`","fence":7,"fetchOpen":true,"reportOpen":true,"closed":false,"served":{"script":false,"vmlinuz":false,"initrd":false,"config":false},"installer":{"state":""},"duplicates":0,"rejected":0}`)
	if _, err := client.OpenWindow(context.Background(), key, request); err == nil || !strings.Contains(err.Error(), "boot secret") {
		t.Fatalf("accepted an open from an endpoint without boot secrets: %v", err)
	}
	if _, _, err := client.Window(context.Background(), key); err == nil || !strings.Contains(err.Error(), "boot secret") {
		t.Fatalf("read a window from an endpoint without boot secrets: %v", err)
	}
	set(200, `{"operation":"x","secret":"y"}`)
	if _, _, err := client.Window(context.Background(), key); !errors.Is(err, ErrWindowUnreadable) || errors.Is(err, ErrEndpointUnavailable) {
		t.Fatalf("a status this build cannot read is not ErrWindowUnreadable: %v", err)
	}
	if _, _, err := client.Window(context.Background(), key); err == nil {
		t.Fatal("accepted a status with an unknown field")
	}
	set(500, "")
	if err := client.CloseWindow(context.Background(), key); err == nil {
		t.Fatal("a failed close succeeded")
	}
	if err := client.CloseWindow(context.Background(), "not-a-key"); !errors.Is(err, ErrWindowInvalid) {
		t.Fatalf("an invalid key: %v", err)
	}
}

const conflictStatus = `{"state":"failed","code":"target-disk-member","conflict":{"target":"nvme0n1p2","device":"nvme1n1p2","serial":"S5XXNA0R999999","uuid":"5e2f9a10-1111-4222-8333-944455556666","type":"btrfs"}}`

func TestInstallerStatusIsFinal(t *testing.T) {
	post := func(f *installFixture, cap, body string) int {
		return call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(body), false).code
	}
	for name, scenario := range map[string]struct {
		posts []string
		codes []int
		final InstallerStatus
	}{
		"written then started":   {[]string{`{"state":"started"}`, `{"state":"written"}`, `{"state":"started"}`}, []int{204, 204, 409}, InstallerStatus{State: InstallerWritten}},
		"written then failed":    {[]string{`{"state":"written"}`, `{"state":"failed","code":"late"}`}, []int{204, 409}, InstallerStatus{State: InstallerWritten}},
		"failed then written":    {[]string{`{"state":"failed","code":"uuid-mismatch"}`, `{"state":"written"}`}, []int{204, 409}, InstallerStatus{State: InstallerFailed, Code: "uuid-mismatch"}},
		"failed with other code": {[]string{`{"state":"failed","code":"a"}`, `{"state":"failed","code":"b"}`}, []int{204, 409}, InstallerStatus{State: InstallerFailed, Code: "a"}},
		"identical repeat":       {[]string{`{"state":"written"}`, `{"state":"written"}`}, []int{204, 204}, InstallerStatus{State: InstallerWritten}},
		"started repeated":       {[]string{`{"state":"started"}`, `{"state":"started"}`, `{"state":"written"}`}, []int{204, 204, 204}, InstallerStatus{State: InstallerWritten}},
		"conflict repeated": {[]string{conflictStatus, conflictStatus, `{"state":"failed","code":"target-disk-member"}`}, []int{204, 204, 409},
			InstallerStatus{State: InstallerFailed, Code: "target-disk-member", Conflict: DiskConflict{Target: "nvme0n1p2", Device: "nvme1n1p2", Serial: "S5XXNA0R999999", UUID: "5e2f9a10-1111-4222-8333-944455556666", Type: "btrfs"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			request := f.defaultRequest()
			f.open(request)
			f.pin(request, installSource)
			cap := f.capability(installSource, installMACs[0])
			for n, body := range scenario.posts {
				if code := post(f, cap, body); code != scenario.codes[n] {
					t.Fatalf("post %d %s: %d", n, body, code)
				}
			}
			if status, _ := f.status(WindowKey(request.Operation)); !status.Installer.Equal(scenario.final) {
				t.Fatalf("installer %+v", status.Installer)
			}
		})
	}
	f := newInstallFixture(t)
	request := f.defaultRequest()
	f.open(request)
	f.pin(request, installSource)
	cap := f.capability(installSource, installMACs[0])
	post(f, cap, `{"state":"written"}`)
	f.report(WindowKey(request.Operation), installSource, installReport(request.Operation))
	for _, body := range []string{`{"state":"written"}`, `{"state":"failed","code":"late"}`, `{"state":"started"}`} {
		if code := post(f, cap, body); code != http.StatusConflict {
			t.Fatalf("%s after the report: %d", body, code)
		}
	}
	if status, _ := f.status(WindowKey(request.Operation)); status.Installer.State != InstallerWritten {
		t.Fatalf("installer %+v", status.Installer)
	}
}

// An installed OS that reboots before it retries a lost answer reports a
// new boot ID for the same install; that is a repeat, not a second install.
func TestReportRetryAfterRebootIsARepeat(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	f.pin(request, installSource)
	f.capability(installSource, installMACs[0])
	first := installReport(request.Operation)
	if got := f.report(key, installSource, first); got.code != 200 {
		t.Fatalf("first: %d", got.code)
	}
	rebooted := first
	rebooted.BootID = "1c6b7d2f-3e4a-4b5c-9d0e-1f2a3b4c5d6e"
	if got := f.report(key, installSource, rebooted); got.code != 200 || got.body != `{"report":"repeated"}` {
		t.Fatalf("a retry after a reboot: %d %s", got.code, got.body)
	}
	otherImage := first
	otherImage.ImageDigest = "sha256:" + strings.Repeat("e", 64)
	if got := f.report(key, installSource, otherImage); got.code != http.StatusConflict {
		t.Fatalf("another image: %d", got.code)
	}
	status, _ := f.status(key)
	if status.Report.BootID != first.BootID || status.Duplicates != 1 {
		t.Fatalf("status %+v", status)
	}
}

func TestEndedWindowsDropTheirCapabilityAndConfig(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	held := func() (bool, bool) {
		capabilities, _ := f.keptSecrets()
		return f.kept(key).Capability != "" && capabilities == 1, f.kept(key).Config != nil
	}
	boot := func() bool {
		_, boots := f.keptSecrets()
		return f.kept(key).Boot != "" || boots != 0
	}
	if capability, config := held(); !capability || !config || !boot() {
		t.Fatal("an open window lost its capability, config or boot secret")
	}
	f.clock.Advance(InstallFetchWindow)
	f.status(key)
	if capability, config := held(); !capability || config || boot() {
		t.Fatalf("after the fetch window: capability %v, config %v, boot secret %v", capability, config, boot())
	}
	if status, _ := f.status(key); !SecretMatches(f.secret(request), status.BootSecretSHA256) {
		t.Fatal("the status lost the boot secret's digest with the secret")
	}
	f.clock.Advance(time.Hour)
	f.status(key)
	if capability, config := held(); capability || config {
		t.Fatalf("after the report window: capability %v, config %v", capability, config)
	}
}

func TestInstallerServedFromTheVerifiedFile(t *testing.T) {
	f := newInstallFixture(t)
	f.open(f.defaultRequest())
	f.pin(f.defaultRequest(), installSource)
	cap := f.capability(installSource, installMACs[0])
	swapped := filepath.Join(t.TempDir(), "swap")
	os.WriteFile(swapped, []byte("swapped initrd"), 0o600)
	if err := os.Rename(swapped, filepath.Join(f.dir, InstallerInitrdFile)); err != nil {
		t.Fatal(err)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowInitrd), installSource, nil, false); got.code != 200 || got.body != string(initrdBytes) {
		t.Fatalf("a file swapped in by name was served: %d", got.code)
	}
	kernel, err := os.OpenFile(filepath.Join(f.dir, InstallerKernelFile), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	kernel.Write([]byte("tampered"))
	kernel.Close()
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowKernel), installSource, nil, false); got.code != http.StatusInternalServerError || strings.Contains(got.body, "tampered") {
		t.Fatalf("a kernel changed in place was served: %d", got.code)
	}
	if status, _ := f.status(WindowKey(contractOp)); status.Served.Vmlinuz || !status.Served.Initrd {
		t.Fatalf("served %+v", status.Served)
	}
}

// Events are emitted after the store has answered: a sink that reads the
// windows from inside an event must not deadlock.
func TestEventsAreEmittedOutsideTheLock(t *testing.T) {
	var f *installFixture
	reentered := 0
	f = newInstallFixture(t, func(o *InstallOptions) {
		o.Event = func(map[string]string) {
			if _, err := f.server.installs.store.List(context.Background(), WindowSelector{}); err != nil {
				t.Error(err)
			}
			reentered++
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		request := f.defaultRequest()
		key := WindowKey(request.Operation)
		f.open(request)
		f.pin(request, installSource)
		cap := f.capability(installSource, installMACs[0])
		call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), installSource, nil, false)
		call(f.boot, http.MethodPost, WindowPath(cap, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false)
		f.report(key, installSource, installReport(request.Operation))
		f.close(key)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an event was emitted while the window lock was held")
	}
	if reentered != 6 {
		t.Fatalf("%d events", reentered)
	}
}

func TestEvidenceClientReportsInstallsOff(t *testing.T) {
	ca := newAuthority(t)
	_, evidence := tlsBootService(t, newServer(t), ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	f := newInstallFixture(t)
	client := evidenceClient(t, f, evidence.URL, ca.pem, tokenFile(t))
	key := WindowKey(contractOp)
	if _, found, err := client.Window(context.Background(), key); !errors.Is(err, ErrInstallsOff) || found {
		t.Fatalf("read: %v %v", found, err)
	}
	if _, err := client.OpenWindow(context.Background(), key, f.defaultRequest()); !errors.Is(err, ErrInstallsOff) {
		t.Fatalf("open: %v", err)
	}
	if err := client.CloseWindow(context.Background(), key); !errors.Is(err, ErrInstallsOff) {
		t.Fatalf("close: %v", err)
	}
}

type cutWriter struct{ *httptest.ResponseRecorder }

func (cutWriter) Write([]byte) (int, error) { return 0, errors.New("the connection was cut") }

func TestWindowTellsAWorkerThatAsksWhetherTheConfigWasTaken(t *testing.T) {
	for name, test := range map[string]struct {
		fetch         func(*installFixture, string)
		taken, served bool
	}{
		"never fetched": {fetch: func(*installFixture, string) {}},
		"cut on the way": {taken: true, fetch: func(f *installFixture, path string) {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.RemoteAddr = installSource.String() + ":40000"
			f.boot.ServeHTTP(cutWriter{httptest.NewRecorder()}, r)
		}},
		"served": {taken: true, served: true, fetch: func(f *installFixture, path string) {
			call(f.boot, http.MethodGet, path, installSource, nil, false)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ca := newAuthority(t)
			f := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
			f.root = string(ca.pem)
			_, evidence := tlsBootService(t, f.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
			client := evidenceClient(t, f, evidence.URL, ca.pem, tokenFile(t))
			request := f.defaultRequest()
			key := WindowKey(request.Operation)
			f.open(request)
			f.pin(request, installSource)
			test.fetch(f, WindowPath(f.capability(installSource, installMACs[0]), WindowConfig))
			for _, closed := range []bool{false, true} {
				if closed {
					f.close(key)
				}
				status, found, err := client.Window(t.Context(), key)
				if err != nil || !found || status.Closed != closed || status.ConfigTaken == nil || *status.ConfigTaken != test.taken || status.Served.Config != test.served || status.ConfigHandedOut() != test.taken {
					t.Fatalf("closed %v: %+v %v", closed, status, err)
				}
				unasked := call(f.evidence, http.MethodGet, EvidenceWindowPath(key), workerSource, nil, true)
				if unasked.code != http.StatusOK || strings.Contains(unasked.body, "configTaken") {
					t.Fatalf("a worker that did not ask was answered %d %s", unasked.code, unasked.body)
				}
			}
		})
	}
}
