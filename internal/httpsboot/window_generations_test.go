package httpsboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// bootFiles is one generation of boot files, each with bytes that name the
// generation: a loader, an installer and a burn-in image.
type bootFiles struct {
	name                                   string
	loader                                 []byte
	loaderDigest                           string
	kernel, initrd, burnKernel, burnInitrd string
	installer, burnIn                      *Installer
}

func generationOf(t *testing.T, name string) bootFiles {
	t.Helper()
	g := bootFiles{name: name, loader: []byte("loader " + name), kernel: "installer kernel " + name, initrd: "installer initrd " + name,
		burnKernel: "burn-in kernel " + name, burnInitrd: "burn-in initrd " + name}
	g.loaderDigest = Digest(g.loader)
	dir, digest := writeInstaller(t, []byte(g.kernel), []byte(g.initrd), "")
	var err error
	if g.installer, err = LoadInstaller(dir, digest); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.installer.Close)
	dir = t.TempDir()
	sums := sha256Hex([]byte(g.burnInitrd)) + "  " + BurnInInitrdFile + "\n" + sha256Hex([]byte(g.burnKernel)) + "  " + BurnInKernelFile + "\n"
	for file, content := range map[string]string{BurnInKernelFile: g.burnKernel, BurnInInitrdFile: g.burnInitrd, BurnInSumsFile: sums} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if g.burnIn, err = LoadBurnIn(dir, Digest([]byte(sums))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.burnIn.Close)
	return g
}

// held is what a process holds of an earlier generation. An image carries
// whole generations; the parts are separate here so a test can show that
// each file is served by its own digest and none stands in for another.
type held struct {
	loader    []byte
	installer *Installer
	burnIn    *Installer
}

func (g bootFiles) all() held { return held{g.loader, g.installer, g.burnIn} }

// site is what the endpoint processes of one test share: the windows, the
// root and the boot secrets the worker was answered with.
type generationSite struct {
	store   WindowStore
	root    string
	address netip.Addr
	secrets map[string]string
	clock   *clock
}

func newGenerationSite(t *testing.T) *generationSite {
	return &generationSite{store: NewMemoryWindowStore(), root: contractRoot(t), address: installBoot, secrets: map[string]string{}, clock: &clock{now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}}
}

// process is an endpoint process whose own generation is own and whose
// image carries earlier.
func (s *generationSite) process(t *testing.T, own bootFiles, earlier ...held) *installFixture {
	t.Helper()
	f := &installFixture{t: t, clock: s.clock, root: s.root, digest: own.installer.Digest, events: &eventLog{}, logs: &eventLog{}, secrets: s.secrets}
	options := InstallOptions{BootAddress: s.address, RootPEM: []byte(s.root), Installer: own.installer, BurnIn: own.burnIn, MaxWindows: DefaultMaxWindows, Store: s.store,
		Event: func(e map[string]string) { f.events.add(e) }}
	var loaders [][]byte
	for _, e := range earlier {
		if e.loader != nil {
			loaders = append(loaders, e.loader)
		}
		if e.installer != nil {
			options.EarlierInstallers = append(options.EarlierInstallers, e.installer)
		}
		if e.burnIn != nil {
			options.EarlierBurnIns = append(options.EarlierBurnIns, e.burnIn)
		}
	}
	var err error
	if f.server, err = NewServer(own.loader, own.loaderDigest, f.clock.Now, func(d Delivery) { f.logs.add(d) }, WithEarlierLoaders(loaders...), WithInstalls(options)); err != nil {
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

// install is the open a site built with the generation sends.
func (g bootFiles) install(f *installFixture, operation, device, mac string) OpenRequest {
	request := f.request(operation, device, mac)
	request.LoaderDigest, request.InstallerDigest = g.loaderDigest, g.installer.Digest
	return request
}

// burnInWindow is a burn-in open for the generation's burn-in image, which
// a plan pins.
func (g bootFiles) burnInWindow(f *installFixture, operation, device, mac string) OpenRequest {
	request := (&burnInFixture{installFixture: f, image: g.burnIn.Digest}).burnInRequest(operation, device, mac)
	request.LoaderDigest = g.loaderDigest
	return request
}

func mustAddr(value string) netip.Addr { return netip.MustParseAddr(value) }

// callRaw is the worker's request with a JSON body, and returns the whole
// answer, headers included.
func callRaw(handler http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	request := httptest.NewRequest(method, target, bytes.NewReader(data))
	request.RemoteAddr = workerSource.String() + ":40000"
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// fetched takes an open window through every file on one process and fails
// unless each is, byte for byte, the file of the generation want.
func fetched(t *testing.T, f *installFixture, request OpenRequest, from string, want bootFiles) string {
	t.Helper()
	source := mustAddr(from)
	if got := f.fetchLoader(request, source); got.code != http.StatusOK || got.body != string(want.loader) {
		t.Fatalf("the loader of a window of the %s generation: %d %q", want.name, got.code, got.body)
	}
	capability := f.capability(source, request.MACs[0])
	kernel, initrd, initrdFile := want.kernel, want.initrd, WindowInitrd
	if request.Kind == WindowKindBurnIn {
		kernel, initrd, initrdFile = want.burnKernel, want.burnInitrd, WindowBurnInInitrd
	}
	if got := call(f.boot, http.MethodGet, WindowPath(capability, WindowKernel), source, nil, false); got.code != http.StatusOK || got.body != kernel {
		t.Fatalf("the kernel of a window of the %s generation: %d %q", want.name, got.code, got.body)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(capability, initrdFile), source, nil, false); got.code != http.StatusOK || got.body != initrd {
		t.Fatalf("the initrd of a window of the %s generation: %d %q", want.name, got.code, got.body)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), source, nil, false); got.code != http.StatusOK || !strings.Contains(got.body, reportToken(request.Operation)) {
		t.Fatalf("the config of a window of the %s generation: %d", want.name, got.code)
	}
	return capability
}

// Two endpoint processes run different generations of boot files, as they do
// during a rollout. The newer one's image carries the older generation, so
// it alone serves a window the older one opened: the loader, the script, the
// kernel, the initrd, the config, the status, the report and the close, each
// file byte for byte the one whose digest the window recorded. It opens a
// window for a site that still names the older generation, and serves its
// own generation to a window that names that.
func TestAProcessServesAWindowOfAnEarlierGenerationItsImageCarries(t *testing.T) {
	s := newGenerationSite(t)
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	old, next := s.process(t, older), s.process(t, newer, older.all())

	request := older.install(old, contractOp, "default/server-example", installMACs[0])
	key := WindowKey(request.Operation)
	if got := old.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d %s", got.code, got.body)
	}
	window, err := s.store.Get(t.Context(), key)
	if err != nil || window.LoaderDigest != older.loaderDigest || window.ImageDigest != older.installer.Digest {
		t.Fatalf("the window records the loader %q and the image %q: %v", window.LoaderDigest, window.ImageDigest, err)
	}

	// The old process is gone from here on: every request is the newer one's.
	capability := fetched(t, next, request, installSource.String(), older)
	if got := call(next.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's status: %d", got.code)
	}
	if got := next.report(key, installSource, installReport(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("the report: %d %s", got.code, got.body)
	}
	if code := next.close(key); code != http.StatusNoContent {
		t.Fatalf("the close: %d", code)
	}
	status, _ := next.status(key)
	if !status.Closed || status.Report == nil || status.Served != (Served{Loader: true, LoaderDigest: older.loaderDigest, Script: true, Vmlinuz: true, Initrd: true, Config: true}) {
		t.Fatalf("the window after the newer process served it alone: %+v", status)
	}

	// A site that has not rolled opens at the newer process and is served
	// the older generation; one that has is served the newer.
	behind := older.install(next, "op-behind", "default/server-behind", "02:00:00:00:00:0b")
	if got := next.open(behind); got.code != http.StatusOK {
		t.Fatalf("an open for the generation the image carries: %d %s", got.code, got.body)
	}
	fetched(t, next, behind, "192.0.2.31", older)
	ahead := newer.install(next, "op-ahead", "default/server-ahead", "02:00:00:00:00:0c")
	if got := next.open(ahead); got.code != http.StatusOK {
		t.Fatalf("an open for the process's own generation: %d %s", got.code, got.body)
	}
	fetched(t, next, ahead, "192.0.2.32", newer)

	// Firmware armed with the constant URL, which no window pins, and the
	// worker's read of the loader are answered with the process's own.
	if got := call(next.boot, http.MethodGet, LoaderPath, otherSource, nil, false); got.code != http.StatusOK || got.body != string(newer.loader) {
		t.Fatalf("the constant loader URL: %d %q", got.code, got.body)
	}
	if got := call(next.evidence, http.MethodGet, EvidenceLoaderPath, workerSource, nil, true); got.code != http.StatusOK || got.body != string(newer.loader) {
		t.Fatalf("the evidence loader: %d %q", got.code, got.body)
	}
}

// Burn-in follows the same rule: a plan pins a burn-in image, and a process
// whose image carries that one serves it after the endpoint moved on.
func TestAProcessServesABurnInWindowOfAnEarlierGeneration(t *testing.T) {
	s := newGenerationSite(t)
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	old, next := s.process(t, older), s.process(t, newer, older.all())

	request := older.burnInWindow(old, burnInOp, "default/server-burnin", "02:00:00:00:00:0a")
	if got := old.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d %s", got.code, got.body)
	}
	capability := fetched(t, next, request, installSource.String(), older)
	if got := call(next.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"running"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the burn-in image's status: %d %s", got.code, got.body)
	}
	// A plan that pins the older image still commissions at the newer
	// endpoint, and one that pins an image no generation holds does not.
	pinned := older.burnInWindow(next, "burnin-behind", "default/server-behind", "02:00:00:00:00:0b")
	if got := next.open(pinned); got.code != http.StatusOK {
		t.Fatalf("a burn-in open for the image the endpoint carries: %d %s", got.code, got.body)
	}
	fetched(t, next, pinned, "192.0.2.31", older)
	unknown := generationOf(t, "unknown")
	lost := unknown.burnInWindow(next, "burnin-lost", "default/server-lost", "02:00:00:00:00:0c")
	lost.LoaderDigest = newer.loaderDigest
	if got := next.open(lost); got.code != http.StatusServiceUnavailable || !strings.Contains(got.body, "holds no burn-in image") {
		t.Fatalf("a burn-in open for an image no generation holds: %d %s", got.code, got.body)
	}
}

// The loader URL of a window always answers with a loader that can boot it.
// Firmware fetches the loader once and does not try again after a refusal,
// and the worker has already powered the server off and armed it, so a
// process that does not hold the loader the window names serves its own:
// one built for the same boot root and boot address, which is all a loader
// depends on. The window records the digest of the loader that was served,
// and keeps the one the worker named. Only a process with another root or
// another address refuses, and it pins nothing.
func TestTheLoaderURLAlwaysAnswersWithALoaderOfTheWindowsScope(t *testing.T) {
	s := newGenerationSite(t)
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	// The window is opened by a process on the newer build, as a site
	// worker that is ahead of a replica not yet replaced has it opened.
	opener := s.process(t, newer, older.all())
	request := newer.install(opener, contractOp, "default/server-example", installMACs[0])
	key := WindowKey(request.Operation)
	if got := opener.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d %s", got.code, got.body)
	}
	stored := func() Window {
		t.Helper()
		w, err := s.store.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	if w := stored(); w.LoaderDigest != newer.loaderDigest || w.RootSHA256 != opener.server.installs.root || w.BootAddress != installBoot {
		t.Fatalf("the open recorded the loader %s under root %s and address %s", w.LoaderDigest, w.RootSHA256, w.BootAddress)
	}

	// A process of another scope refuses, closes the connection and pins
	// nothing: its loader would trust another root, or chain elsewhere.
	elsewhere, otherRoot := *s, *s
	elsewhere.address, otherRoot.root = mustAddr("192.0.2.153"), contractRoot(t)
	for name, foreign := range map[string]*installFixture{"another boot address": elsewhere.process(t, newer), "another boot root": otherRoot.process(t, newer)} {
		for _, method := range []string{http.MethodHead, http.MethodGet} {
			got := call(foreign.boot, method, BootSecretPath(opener.secret(request)), installSource, nil, false)
			if got.code != http.StatusServiceUnavailable || got.header.Get("Connection") != "close" || strings.Contains(got.body, "loader ") {
				t.Fatalf("%s of the loader at a process with %s: %d %q", method, name, got.code, got.body)
			}
		}
		if w := stored(); w.Source.IsValid() || w.Served != (Served{}) {
			t.Fatalf("a process with %s changed the window: %+v", name, w)
		}
	}

	// The replica not yet replaced holds only the older generation. It
	// answers the size and the loader with its own, pins the window, and
	// the window records which loader the boot was served.
	behind := s.process(t, older)
	secret := BootSecretPath(opener.secret(request))
	if got := call(behind.boot, http.MethodHead, secret, installSource, nil, false); got.code != http.StatusOK || got.header.Get("Content-Length") != strconv.Itoa(len(older.loader)) {
		t.Fatalf("HEAD of the loader at a process without the window's loader: %d, length %s", got.code, got.header.Get("Content-Length"))
	}
	if w := stored(); w.Source.IsValid() || w.Served != (Served{}) {
		t.Fatalf("a HEAD changed the window: %+v", w)
	}
	if got := call(behind.boot, http.MethodGet, secret, installSource, nil, false); got.code != http.StatusOK || got.body != string(older.loader) {
		t.Fatalf("the loader at a process without the window's loader: %d %q", got.code, got.body)
	}
	if w := stored(); w.Source != installSource || w.Served != (Served{Loader: true, LoaderDigest: older.loaderDigest}) || w.LoaderDigest != newer.loaderDigest {
		t.Fatalf("the window after a process served its own loader: %+v", w)
	}
	// The worker reads both digests and the scope from any process.
	status, code := opener.status(key)
	if code != http.StatusOK || status.LoaderDigest != newer.loaderDigest || status.Served.LoaderDigest != older.loaderDigest ||
		status.BootRootSHA256 != opener.server.installs.root || status.BootAddress != installBoot.String() {
		t.Fatalf("the status after a process served its own loader: %d %+v", code, status)
	}
	// Firmware that fetches again and reaches a process that holds the
	// window's loader is served that one, and the record follows.
	if got := opener.fetchLoader(request, installSource); got.code != http.StatusOK || got.body != string(newer.loader) {
		t.Fatalf("the loader at a process that holds it: %d %q", got.code, got.body)
	}
	if w := stored(); w.Served.LoaderDigest != newer.loaderDigest {
		t.Fatalf("the window after the loader it names was served: %+v", w.Served)
	}
}

// A window is served the boot image whose digest it recorded or nothing. A
// process that does not hold it answers 503 for the script, the kernel, the
// initrd and the config and closes the connection: it never serves its own
// kernel or initrd in their place, so a server never boots a mix of
// installer generations.
func TestAWindowIsNeverServedAnotherGenerationsFiles(t *testing.T) {
	s := newGenerationSite(t)
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	old := s.process(t, older)
	request := older.install(old, contractOp, "default/server-example", installMACs[0])
	old.open(request)
	neither := s.process(t, newer)

	// A process that holds the loader and not the installer serves the
	// loader, and answers 503 for the script, the kernel, the initrd and
	// the config. None of them is the newer generation's.
	loaderOnly := s.process(t, newer, held{loader: older.loader})
	if got := loaderOnly.fetchLoader(request, installSource); got.code != http.StatusOK || got.body != string(older.loader) {
		t.Fatalf("the loader at a process that holds it: %d %q", got.code, got.body)
	}
	if got := call(loaderOnly.boot, http.MethodGet, NextPath(installMACs[0]), installSource, nil, false); got.code != http.StatusServiceUnavailable || got.header.Get("Connection") != "close" {
		t.Fatalf("the script at a process without the window's installer: %d %q", got.code, got.body)
	}
	capability := old.capability(installSource, installMACs[0])
	for _, file := range []string{WindowKernel, WindowInitrd, WindowConfig} {
		got := call(loaderOnly.boot, http.MethodGet, WindowPath(capability, file), installSource, nil, false)
		if got.code != http.StatusServiceUnavailable || got.header.Get("Connection") != "close" || strings.Contains(got.body, "newer") {
			t.Fatalf("%s at a process without the window's installer: %d %q", file, got.code, got.body)
		}
	}
	// Each file comes from the image its digest names, whatever else the
	// process holds: the older kernel and the older initrd, never one of
	// each generation.
	both := s.process(t, newer, older.all())
	for file, want := range map[string]string{WindowKernel: older.kernel, WindowInitrd: older.initrd} {
		if got := call(both.boot, http.MethodGet, WindowPath(capability, file), installSource, nil, false); got.code != http.StatusOK || got.body != want {
			t.Fatalf("%s at a process that holds both generations: %d %q, want %q", file, got.code, got.body, want)
		}
	}

	// An open that names a file no process holds is answered 503 with what
	// is missing, and writes nothing.
	for name, scenario := range map[string]struct {
		change  func(*OpenRequest)
		refusal string
	}{
		"a loader the process does not hold":     {func(r *OpenRequest) { r.LoaderDigest = Digest([]byte("loader unknown")) }, RefusalOtherLoader},
		"an installer the process does not hold": {func(r *OpenRequest) { r.InstallerDigest = contractDigest }, RefusalOtherInstaller},
		"the burn-in image as the installer":     {func(r *OpenRequest) { r.InstallerDigest = older.burnIn.Digest }, RefusalOtherInstaller},
		"the loader of a generation not carried": {func(r *OpenRequest) { r.LoaderDigest, r.InstallerDigest = older.loaderDigest, newer.installer.Digest }, RefusalOtherLoader},
	} {
		other := newer.install(neither, "op-refused", "default/server-refused", "02:00:00:00:00:0d")
		scenario.change(&other)
		recorder := callRaw(neither.evidence, http.MethodPut, EvidenceWindowPath(WindowKey(other.Operation)), other)
		if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get(RefusalHeader) != scenario.refusal {
			t.Errorf("an open with %s: %d %q", name, recorder.Code, recorder.Header().Get(RefusalHeader))
		}
		if _, err := s.store.Get(t.Context(), WindowKey(other.Operation)); !errors.Is(err, ErrStoreNotFound) {
			t.Errorf("an open with %s left a window: %v", name, err)
		}
	}
}

// The worker asks whether the endpoint holds its loader before it sends
// anything to a server. A process answers for its own loader and for each
// one its image carries, with the bytes, and 503 to send again for one it
// does not hold.
func TestTheEndpointAnswersForEveryLoaderItHolds(t *testing.T) {
	ca := newAuthority(t)
	s := newGenerationSite(t)
	s.root = string(ca.pem)
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	next := s.process(t, newer, older.all())
	if got := next.server.LoaderDigests(); len(got) != 2 || got[0] != newer.loaderDigest || got[1] != older.loaderDigest {
		t.Fatalf("the loaders held: %v", got)
	}
	if got := next.server.installs.options.ImageDigests(WindowKindInstall); len(got) != 2 || got[0] != newer.installer.Digest || got[1] != older.installer.Digest {
		t.Fatalf("the installers held: %v", got)
	}
	for name, want := range map[string]bootFiles{"its own": newer, "the one it carries": older} {
		if got := call(next.evidence, http.MethodGet, EvidenceLoadersPrefix+want.loaderDigest, workerSource, nil, true); got.code != http.StatusOK || got.body != string(want.loader) {
			t.Errorf("%s loader: %d %q", name, got.code, got.body)
		}
	}
	unknown := Digest([]byte("loader unknown"))
	if recorder := callRaw(next.evidence, http.MethodGet, EvidenceLoadersPrefix+unknown, nil); recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get(RefusalHeader) != RefusalOtherLoader {
		t.Errorf("a loader it does not hold: %d %q", recorder.Code, recorder.Header().Get(RefusalHeader))
	}
	for _, malformed := range []string{"", "sha256:short", strings.TrimPrefix(older.loaderDigest, "sha256:"), older.loaderDigest + "/x"} {
		if got := call(next.evidence, http.MethodGet, EvidenceLoadersPrefix+malformed, workerSource, nil, true); got.code != http.StatusNotFound {
			t.Errorf("the loader %q: %d", malformed, got.code)
		}
	}
	if got := call(next.evidence, http.MethodGet, EvidenceLoadersPrefix+older.loaderDigest, workerSource, nil, false); got.code != http.StatusUnauthorized {
		t.Errorf("a loader read without the token: %d", got.code)
	}

	_, evidence := tlsBootService(t, next.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client := evidenceClient(t, next, evidence.URL, ca.pem, tokenFile(t))
	ctx := context.Background()
	for name, digest := range map[string]string{"its own": newer.loaderDigest, "the one it carries": older.loaderDigest} {
		if err := client.HoldsLoader(ctx, digest); err != nil {
			t.Errorf("the client on %s loader: %v", name, err)
		}
	}
	if err := client.HoldsLoader(ctx, unknown); !errors.Is(err, ErrLoaderImage) || !errors.Is(err, ErrEndpointUnavailable) {
		t.Errorf("the client on a loader the endpoint does not hold: %v", err)
	}
	if err := client.HoldsLoader(ctx, "sha256:short"); err == nil || errors.Is(err, ErrEndpointUnavailable) {
		t.Errorf("the client on a malformed digest: %v", err)
	}
	// The worker checks the bytes it was answered with: an endpoint that
	// answers a digest with another loader does not hold it.
	next.server.loaders[unknown] = []byte("another loader")
	if err := client.HoldsLoader(ctx, unknown); err == nil || errors.Is(err, ErrEndpointUnavailable) {
		t.Errorf("the client on bytes that do not have the digest: %v", err)
	}
	delete(next.server.loaders, unknown)
	// A process on a build from before the route answers 404, as it does
	// for any path it does not know. The client reads that as a build skew
	// another process may not have, never as an endpoint it cannot reach.
	certFile, keyFile := writePair(t, t.TempDir(), ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	reloader, err := NewReloader(certFile, keyFile, nil, func([][]byte, time.Time) error { return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := serveTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, EvidenceLoadersPrefix) {
			http.NotFound(w, r)
			return
		}
		next.evidence.ServeHTTP(w, r)
	}), EvidenceTLSConfig(reloader))
	if err := evidenceClient(t, next, before.URL, ca.pem, tokenFile(t)).HoldsLoader(ctx, newer.loaderDigest); !errors.Is(err, ErrOlderEndpoint) || !errors.Is(err, ErrEndpointUnavailable) || errors.Is(err, ErrLoaderImage) {
		t.Errorf("the client on an endpoint without the loaders route: %v", err)
	}
	// An open that names a loader the endpoint does not hold maps the same way.
	request := newer.install(next, contractOp, "default/server-example", installMACs[0])
	request.LoaderDigest = unknown
	if _, err := client.OpenWindow(ctx, WindowKey(request.Operation), request); !errors.Is(err, ErrLoaderImage) || !errors.Is(err, ErrEndpointUnavailable) || errors.Is(err, ErrWindowInvalid) {
		t.Errorf("an open for a loader the endpoint does not hold: %v", err)
	}
}

// An earlier generation's image must be loaded, and an endpoint that serves
// no burn-in image holds no earlier one.
func TestWithInstallsRefusesEarlierGenerationsItCannotServe(t *testing.T) {
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	base := func() InstallOptions {
		return InstallOptions{BootAddress: installBoot, RootPEM: []byte(contractRoot(t)), Installer: newer.installer, BurnIn: newer.burnIn, MaxWindows: 1, Store: NewMemoryWindowStore()}
	}
	for name, change := range map[string]func(*InstallOptions){
		"an earlier installer that is not loaded": func(o *InstallOptions) { o.EarlierInstallers = []*Installer{{}} },
		"no earlier installer":                    func(o *InstallOptions) { o.EarlierInstallers = []*Installer{nil} },
		"an earlier burn-in image without a digest": func(o *InstallOptions) {
			o.EarlierBurnIns = []*Installer{{Kernel: older.burnIn.Kernel, Initrd: older.burnIn.Initrd}}
		},
		"earlier burn-in images without a current one": func(o *InstallOptions) { o.BurnIn, o.EarlierBurnIns = nil, []*Installer{older.burnIn} },
	} {
		options := base()
		change(&options)
		if _, err := NewServer(newer.loader, newer.loaderDigest, nil, nil, WithInstalls(options)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewServer(newer.loader, newer.loaderDigest, nil, nil, WithEarlierLoaders(nil)); err == nil {
		t.Error("an empty earlier loader: accepted")
	}
}

// A process that is asked for a boot file of a generation it does not hold
// says so in its log: once for a loader it answered with its own, and once
// for every request it refused for an installer or a burn-in image. A
// process that holds what the window names logs nothing of the kind.
func TestAProcessLogsEveryRequestForAGenerationItDoesNotHold(t *testing.T) {
	s := newGenerationSite(t)
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	opener := s.process(t, newer, older.all())
	behind := s.process(t, older)
	notHeld := func(f *installFixture) []map[string]string {
		t.Helper()
		var events []map[string]string
		f.events.mu.Lock()
		defer f.events.mu.Unlock()
		for _, line := range f.events.list {
			var event map[string]string
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			if event["event"] == EventGenerationNotHeld {
				events = append(events, event)
			}
		}
		return events
	}
	for _, window := range []struct {
		name    string
		request OpenRequest
		kind    string
		named   string
		initrd  string
	}{
		{"an install window", newer.install(opener, contractOp, "default/server-example", installMACs[0]), GenerationInstaller, newer.installer.Digest, WindowInitrd},
		{"a burn-in window", newer.burnInWindow(opener, burnInOp, "default/server-burnin", "02:00:00:00:00:0a"), GenerationBurnInImage, newer.burnIn.Digest, WindowBurnInInitrd},
	} {
		key, mac := WindowKey(window.request.Operation), window.request.MACs[0]
		if got := opener.open(window.request); got.code != http.StatusOK {
			t.Fatalf("%s: open: %d %s", window.name, got.code, got.body)
		}
		before := len(notHeld(behind))
		// A HEAD is answered with the process's own loader's size and logs
		// nothing: nothing was served yet.
		secret := BootSecretPath(opener.secret(window.request))
		if got := call(behind.boot, http.MethodHead, secret, installSource, nil, false); got.code != http.StatusOK || len(notHeld(behind)) != before {
			t.Fatalf("%s: a HEAD of the loader: %d, %d events", window.name, got.code, len(notHeld(behind))-before)
		}
		if got := call(behind.boot, http.MethodGet, secret, installSource, nil, false); got.code != http.StatusOK || got.body != string(older.loader) {
			t.Fatalf("%s: the loader at a process without the window's loader: %d", window.name, got.code)
		}
		want := []map[string]string{{"event": EventGenerationNotHeld, "window": key, "device": window.request.Device, "source": installSource.String(),
			"kind": GenerationLoader, "named": newer.loaderDigest, "outcome": GenerationOwnLoaderServed, "served": older.loaderDigest}}
		capability := opener.capability(installSource, mac)
		for _, path := range []string{NextPath(mac), WindowPath(capability, WindowKernel), WindowPath(capability, window.initrd), WindowPath(capability, WindowConfig)} {
			if got := call(behind.boot, http.MethodGet, path, installSource, nil, false); got.code != http.StatusServiceUnavailable {
				t.Fatalf("%s: a process without the window's image answered %d", window.name, got.code)
			}
			want = append(want, map[string]string{"event": EventGenerationNotHeld, "window": key, "device": window.request.Device, "source": installSource.String(),
				"kind": window.kind, "named": window.named, "outcome": GenerationRefused})
		}
		if got := notHeld(behind)[before:]; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: the process without the window's generation logged\n%v\nand not\n%v", window.name, got, want)
		}
		// The process that holds the generation serves all of it.
		for _, path := range []string{secret, NextPath(mac), WindowPath(capability, WindowKernel), WindowPath(capability, window.initrd), WindowPath(capability, WindowConfig)} {
			if got := call(opener.boot, http.MethodGet, path, installSource, nil, false); got.code != http.StatusOK {
				t.Fatalf("%s: the process that holds the window's generation answered %d for a boot file", window.name, got.code)
			}
		}
	}
	if got := notHeld(opener); len(got) != 0 {
		t.Fatalf("a process that holds every generation its windows name logged %v", got)
	}
}
