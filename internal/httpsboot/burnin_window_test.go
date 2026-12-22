package httpsboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	burnInKernel = []byte("synthetic burn-in kernel")
	burnInInitrd = bytes.Repeat([]byte("synthetic burn-in initrd "), 64)
	burnInOp     = "deviceburnin.server-example-burnin-abcde.3"
	burnInUUID   = "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021"
)

func writeBurnIn(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, BurnInKernelFile), burnInKernel, 0o600)
	os.WriteFile(filepath.Join(dir, BurnInInitrdFile), burnInInitrd, 0o600)
	sums := sha256Hex(burnInInitrd) + "  " + BurnInInitrdFile + "\n" + sha256Hex(burnInKernel) + "  " + BurnInKernelFile + "\n"
	os.WriteFile(filepath.Join(dir, BurnInSumsFile), []byte(sums), 0o600)
	return dir, "sha256:" + sha256Hex([]byte(sums))
}

type burnInFixture struct {
	*installFixture
	image string
}

func newBurnInFixture(t *testing.T, options ...func(*InstallOptions)) *burnInFixture {
	t.Helper()
	dir, digest := writeBurnIn(t)
	image, err := LoadBurnIn(dir, digest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(image.Close)
	options = append([]func(*InstallOptions){func(o *InstallOptions) { o.BurnIn = image }}, options...)
	return &burnInFixture{installFixture: newInstallFixture(t, options...), image: digest}
}

// burnInRequest is a burn-in window request for operation for device.
func (f *burnInFixture) burnInRequest(operation, device string, macs ...string) OpenRequest {
	key := WindowKey(operation)
	now := f.clock.Now()
	return OpenRequest{Device: device, Operation: operation, Fence: 3, MACs: macs, Kind: WindowKindBurnIn, LoaderDigest: loaderDigest, ImageDigest: f.image,
		FetchExpires: now.Add(InstallFetchWindow), ReportExpires: now.Add(time.Hour),
		BurnIn: &BurnInConfig{Version: BurnInConfigVersion, Operation: key, SystemUUID: burnInUUID, DurationSeconds: 600,
			Report: ReportConfig{URL: ReportURL(installBoot, key), Token: reportToken(operation)}, TrustPEM: f.root}}
}

func (f *burnInFixture) defaultBurnIn() OpenRequest {
	return f.burnInRequest(burnInOp, "default/server-burnin", "02:00:00:00:00:0a")
}

// booted opens the default burn-in window, pins it to installSource and
// returns its request and capability.
func (f *burnInFixture) booted() (OpenRequest, string) {
	f.t.Helper()
	request := f.defaultBurnIn()
	if opened := f.open(request); opened.code != http.StatusOK {
		f.t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	f.pin(request, installSource)
	return request, f.capability(installSource, request.MACs[0])
}

func (f *burnInFixture) post(capability string, from netip.Addr, body string) response {
	return call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), from, []byte(body), false)
}

func (f *burnInFixture) verdict(key string, from netip.Addr, report BurnInReport) response {
	data, _ := json.Marshal(report)
	return call(f.boot, http.MethodPost, ReportPath(key), from, data, false)
}

func (f *burnInFixture) burnIn(key string) BurnInStatus {
	f.t.Helper()
	status, code := f.status(key)
	if code != http.StatusOK || status.Kind != WindowKindBurnIn || status.BurnIn == nil {
		f.t.Fatalf("no burn-in status: %d %+v", code, status)
	}
	return *status.BurnIn
}

func passed(operation string) BurnInReport {
	return BurnInReport{Token: reportToken(operation), Result: BurnInPassed, SystemUUID: burnInUUID, CPUs: 64, TestedBytes: 128 << 30, Passes: 41}
}

func TestLoadBurnIn(t *testing.T) {
	dir, digest := writeBurnIn(t)
	image, err := LoadBurnIn(dir, digest)
	if err != nil || !bytes.Equal(contents(t, image.Kernel), burnInKernel) || !bytes.Equal(contents(t, image.Initrd), burnInInitrd) || image.Digest != digest {
		t.Fatalf("a matching burn-in image was refused: %v", err)
	}
	image.Close()
	if _, err := LoadInstaller(dir, digest); err == nil || !strings.Contains(err.Error(), "must list exactly vmlinuz and installer.cpio.gz") {
		t.Fatalf("a burn-in image loaded as the installer: %v", err)
	}
	installer, installerDigest := writeInstaller(t, kernelBytes, initrdBytes, "")
	if _, err := LoadBurnIn(installer, installerDigest); err == nil || !strings.Contains(err.Error(), "the burn-in image SHA256SUMS must list exactly vmlinuz and burnin.cpio.gz") {
		t.Fatalf("the installer loaded as the burn-in image: %v", err)
	}
	if _, err := LoadBurnIn(dir, "sha256:"+strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "the burn-in image SHA256SUMS does not have the pinned digest") {
		t.Fatalf("loaded a burn-in image whose SHA256SUMS has another digest: %v", err)
	}
	os.WriteFile(filepath.Join(dir, BurnInInitrdFile), []byte("other initrd"), 0o600)
	if _, err := LoadBurnIn(dir, digest); err == nil || !strings.Contains(err.Error(), "the burn-in image burnin.cpio.gz does not match SHA256SUMS") {
		t.Fatalf("loaded an initrd that does not match SHA256SUMS: %v", err)
	}
	if _, err := NewServer(loader, loaderDigest, nil, nil, WithInstalls(InstallOptions{BootAddress: installBoot, RootPEM: []byte(contractRoot(t)), Installer: image, BurnIn: &Installer{}, MaxWindows: 1, Store: NewMemoryWindowStore()})); err == nil {
		t.Fatal("served an unloaded burn-in image")
	}
}

func TestBurnInOpenRefusals(t *testing.T) {
	f := newBurnInFixture(t)
	refused := func(name string, want int, refusal string, mutate func(*OpenRequest)) {
		t.Helper()
		request := f.defaultBurnIn()
		mutate(&request)
		data, _ := json.Marshal(request)
		got := authorized(f.evidence, http.MethodPut, EvidenceWindowPath(WindowKey(request.Operation)), data)
		if got.code != want || got.header.Get(RefusalHeader) != refusal {
			t.Errorf("%s: %d with refusal %q: %s", name, got.code, got.header.Get(RefusalHeader), got.body)
		}
		if _, code := f.status(WindowKey(request.Operation)); code != http.StatusNotFound {
			t.Errorf("%s: a refused open left a window", name)
		}
	}
	install := f.defaultRequest()
	refused("another image digest", http.StatusServiceUnavailable, RefusalOtherBurnInImage, func(r *OpenRequest) { r.ImageDigest = contractDigest })
	refused("the installer's digest", http.StatusServiceUnavailable, RefusalOtherBurnInImage, func(r *OpenRequest) { r.ImageDigest = f.digest })
	refused("no image digest", http.StatusBadRequest, "", func(r *OpenRequest) { r.ImageDigest = "" })
	refused("no loader digest", http.StatusBadRequest, "", func(r *OpenRequest) { r.LoaderDigest = "" })
	refused("a loader the endpoint does not hold", http.StatusServiceUnavailable, RefusalOtherLoader, func(r *OpenRequest) { r.LoaderDigest = contractDigest })
	refused("a duration under a minute", http.StatusBadRequest, "", func(r *OpenRequest) { r.BurnIn.DurationSeconds = MinBurnInSeconds - 1 })
	refused("a duration over thirty minutes", http.StatusBadRequest, "", func(r *OpenRequest) { r.BurnIn.DurationSeconds = MaxBurnInSeconds + 1 })
	refused("no duration", http.StatusBadRequest, "", func(r *OpenRequest) { r.BurnIn.DurationSeconds = 0 })
	refused("both configs", http.StatusBadRequest, "", func(r *OpenRequest) {
		r.Config = install.Config
		r.Config.Operation, r.Config.Report.URL = r.BurnIn.Operation, r.BurnIn.Report.URL
	})
	refused("neither config", http.StatusBadRequest, "", func(r *OpenRequest) { r.BurnIn = nil })
	refused("an installer digest too", http.StatusBadRequest, "", func(r *OpenRequest) { r.InstallerDigest = f.digest })
	refused("an install with a burn-in config", http.StatusBadRequest, "", func(r *OpenRequest) {
		config := install.Config
		config.Operation, config.Report.URL = r.BurnIn.Operation, r.BurnIn.Report.URL
		r.Kind, r.ImageDigest, r.InstallerDigest, r.Config = "", "", f.digest, config
	})
	refused("an install with a burn-in image digest", http.StatusBadRequest, "", func(r *OpenRequest) {
		config := install.Config
		config.Operation, config.Report.URL = r.BurnIn.Operation, r.BurnIn.Report.URL
		r.Kind, r.InstallerDigest, r.Config, r.BurnIn = WindowKindInstall, f.digest, config, nil
	})
	refused("an unknown kind", http.StatusBadRequest, "", func(r *OpenRequest) { r.Kind = "wipe" })
	refused("an unknown kind on an install", http.StatusBadRequest, "", func(r *OpenRequest) {
		config := install.Config
		config.Operation, config.Report.URL = r.BurnIn.Operation, r.BurnIn.Report.URL
		r.Kind, r.ImageDigest, r.InstallerDigest, r.Config, r.BurnIn = "wipe", "", f.digest, config, nil
	})
	refused("a config for another window", http.StatusBadRequest, "", func(r *OpenRequest) {
		other := WindowKey(contractOp)
		r.BurnIn.Operation, r.BurnIn.Report.URL = other, ReportURL(installBoot, other)
	})
	refused("another root", http.StatusBadRequest, "", func(r *OpenRequest) { r.BurnIn.TrustPEM = contractRoot(t) })
	refused("a status URL from the worker", http.StatusBadRequest, "", func(r *OpenRequest) {
		r.BurnIn.Status = &StatusConfig{URL: StatusURL(installBoot, contractCap)}
	})
	refused("another window's report URL", http.StatusBadRequest, "", func(r *OpenRequest) { r.BurnIn.Report.URL = ReportURL(installBoot, WindowKey(contractOp)) })
	refused("no token", http.StatusBadRequest, "", func(r *OpenRequest) { r.BurnIn.Report.Token = "" })
	refused("a fetch longer than an install's", http.StatusBadRequest, "", func(r *OpenRequest) { r.FetchExpires = r.FetchExpires.Add(WindowClockSkew + time.Second) })
	refused("a report that ends before the verdict could arrive", http.StatusBadRequest, "", func(r *OpenRequest) {
		r.BurnIn.DurationSeconds = MaxBurnInSeconds
		r.ReportExpires = f.clock.Now().Add(r.BurnIn.Duration() + BurnInWindowMargin - time.Second)
	})
	refused("a report longer than an hour", http.StatusBadRequest, "", func(r *OpenRequest) {
		r.ReportExpires = f.clock.Now().Add(MaxReportWindow + WindowClockSkew + time.Second)
	})

	without := newInstallFixture(t)
	request := (&burnInFixture{installFixture: without, image: f.image}).defaultBurnIn()
	data, _ := json.Marshal(request)
	answer := authorized(without.evidence, http.MethodPut, EvidenceWindowPath(WindowKey(request.Operation)), data)
	if answer.code != http.StatusNotImplemented || answer.header.Get(RefusalHeader) != RefusalNoBurnInImage || !strings.Contains(answer.body, "serves no burn-in image") {
		t.Fatalf("an endpoint without a burn-in image answered %d %q %s", answer.code, answer.header.Get(RefusalHeader), answer.body)
	}
	if _, code := without.status(WindowKey(request.Operation)); code != http.StatusNotFound {
		t.Fatal("an endpoint without a burn-in image opened a burn-in window")
	}
	if opened := without.open(without.defaultRequest()); opened.code != http.StatusOK {
		t.Fatalf("an endpoint without a burn-in image refused an install: %d", opened.code)
	}
}

// authorized is one request to the evidence port as the worker makes it.
func authorized(handler http.Handler, method, target string, body []byte) answer {
	request := httptest.NewRequest(method, target, bytes.NewReader(body))
	request.RemoteAddr = workerSource.String() + ":40000"
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return answer{code: recorder.Code, header: recorder.Header().Clone(), body: recorder.Body.String()}
}

func TestBurnInWindowLifecycle(t *testing.T) {
	f := newBurnInFixture(t)
	request := f.defaultBurnIn()
	key, mac := WindowKey(request.Operation), request.MACs[0]
	opened := f.open(request)
	if opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	if again := f.open(request); again.code != http.StatusOK || again.body != opened.body {
		t.Fatalf("an identical open: %d", again.code)
	}
	status, _ := f.status(key)
	if status.Kind != WindowKindBurnIn || status.BurnIn == nil || !reflect.DeepEqual(*status.BurnIn, BurnInStatus{}) || !status.Installer.IsZero() || status.Report != nil || !status.FetchOpen {
		t.Fatalf("a new burn-in window: %+v", status)
	}
	if got := call(f.boot, http.MethodGet, NextPath(mac), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("an unpinned burn-in window answered its MAC: %d", got.code)
	}
	f.pin(request, installSource)
	capability := f.capability(installSource, mac)
	script := call(f.boot, http.MethodGet, NextPath(mac), installSource, nil, false).body
	if script != string(BurnInNextScript(installBoot, capability, mac)) || strings.Contains(script, WindowInitrd) {
		t.Fatalf("the next script: %s", script)
	}
	for _, want := range []string{"initrd=" + WindowBurnInInitrd, CmdlineMAC + "=" + mac, CmdlineConfig + "=https://" + installBoot.String() + WindowPath(capability, WindowConfig),
		"\ninitrd --timeout 900000 https://" + installBoot.String() + WindowPath(capability, WindowBurnInInitrd) + " && goto initrd_loaded ||\n"} {
		if !strings.Contains(script, want) {
			t.Fatalf("the next script lacks %q: %s", want, script)
		}
	}
	configURL, cmdlineMAC, err := ParseCmdline(strings.SplitN(strings.SplitN(script, "\n", 3)[1], " ", 5)[4])
	if err != nil || cmdlineMAC != mac || !strings.HasSuffix(configURL, WindowPath(capability, WindowConfig)) {
		t.Fatalf("the script's command line: %q %q %v", configURL, cmdlineMAC, err)
	}

	for file, want := range map[string][]byte{WindowKernel: burnInKernel, WindowBurnInInitrd: burnInInitrd} {
		if got := call(f.boot, http.MethodGet, WindowPath(capability, file), installSource, nil, false); got.code != http.StatusOK || got.body != string(want) {
			t.Fatalf("%s: %d", file, got.code)
		}
	}
	if got := call(f.boot, http.MethodGet, WindowPath(capability, WindowInitrd), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("a burn-in window served the installer's initrd: %d", got.code)
	}
	served := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	config, err := DecodeBurnInConfig(strings.NewReader(served.body))
	if err != nil || served.code != http.StatusOK {
		t.Fatalf("the served config: %d %v", served.code, err)
	}
	want := request.BurnIn.WithStatus(installBoot, capability)
	if !reflect.DeepEqual(config, want) {
		t.Fatalf("the served config is %+v, want %+v", config, want)
	}
	// The image that lost the answer asks again and gets its config, until
	// its first status shows it has it.
	if again := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); again.code != http.StatusOK || again.body != served.body {
		t.Fatalf("the config asked for again before any status: %d %s", again.code, again.body)
	}

	for _, body := range []string{`{"state":"started"}`, `{"state":"running"}`, `{"state":"running"}`} {
		if got := f.post(capability, installSource, body); got.code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", body, got.code, got.body)
		}
		if again := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); again.code != http.StatusGone || again.body != "" {
			t.Fatalf("the config was served after the status %s: %d %s", body, again.code, again.body)
		}
	}
	if got := f.verdict(key, installSource, passed(request.Operation)); got.code != http.StatusOK || got.body != `{"report":"accepted"}` {
		t.Fatalf("the verdict: %d %s", got.code, got.body)
	}
	status, _ = f.status(key)
	wantVerdict := BurnInVerdict{Result: BurnInPassed, SystemUUID: burnInUUID, CPUs: 64, TestedBytes: 128 << 30, Passes: 41}
	if status.Served != (Served{Loader: true, LoaderDigest: loaderDigest, Script: true, Vmlinuz: true, Initrd: true, Config: true}) || status.Source != installSource.String() || status.Duplicates != 0 || status.Rejected != 0 ||
		status.BurnIn.State != BurnInRunning || status.BurnIn.Report == nil || *status.BurnIn.Report != wantVerdict || status.BurnIn.From != installSource.String() || status.Report != nil {
		t.Fatalf("the finished window: %+v %+v", status, status.BurnIn)
	}
	for route, count := range map[string]int{RouteBurnInKernel: 1, RouteBurnInInitrd: 1, RouteBurnInConfig: 5, RouteBurnInStatus: 3, RouteBurnInReport: 1, RouteInstallKernel: 0, RouteInstallInitrd: 0, RouteInstallConfig: 0, RouteInstallStatus: 0, RouteReport: 0} {
		if got := f.routes()[route]; got != count {
			t.Errorf("route %s was recorded %d times, want %d", route, got, count)
		}
	}
	events := f.events.String()
	for _, event := range []string{`"event":"window-opened"`, `"kind":"burnin"`, `"event":"burnin-status"`, `"state":"running"`, `"event":"burnin-report"`, `"outcome":"accepted"`} {
		if !strings.Contains(events, event) {
			t.Errorf("no %s event: %s", event, events)
		}
	}
	if strings.Count(events, `"state":"running"`) != 1 {
		t.Errorf("a heartbeat was emitted as an event: %s", events)
	}
	assertNoSecrets(t, f.installFixture, capability, request.BurnIn.Report.Token, f.secret(request))
	if f.close(key) != http.StatusNoContent {
		t.Fatal("close failed")
	}
	if got := f.post(capability, installSource, `{"state":"running"}`); got.code != http.StatusNotFound {
		t.Fatalf("a closed window took a heartbeat: %d", got.code)
	}
}

func TestInstallAndBurnInWindowsShareTheLimit(t *testing.T) {
	f := newBurnInFixture(t, func(o *InstallOptions) { o.MaxWindows = 2 })
	install := f.defaultRequest()
	burnIn := f.defaultBurnIn()
	if got := f.open(install); got.code != http.StatusOK {
		t.Fatalf("install: %d", got.code)
	}
	sameDevice := f.burnInRequest("burnin-same-device", install.Device, "02:00:00:00:00:0c")
	sameMAC := f.burnInRequest("burnin-same-mac", "default/another", install.MACs[1])
	for name, request := range map[string]OpenRequest{"the install's Device": sameDevice, "one of the install's MACs": sameMAC} {
		if got := f.open(request); got.code != http.StatusConflict || !strings.Contains(got.body, "another window holds") {
			t.Fatalf("a burn-in window for %s: %d %s", name, got.code, got.body)
		}
	}
	if got := f.open(burnIn); got.code != http.StatusOK {
		t.Fatalf("burn-in: %d %s", got.code, got.body)
	}
	for name, request := range map[string]OpenRequest{
		"install": f.request("op-third", "default/third", "02:00:00:00:00:0d"),
		"burn-in": f.burnInRequest("burnin-third", "default/third", "02:00:00:00:00:0d"),
	} {
		if got := f.open(request); got.code != http.StatusConflict || !strings.Contains(got.body, "no room") {
			t.Fatalf("a third window, %s: %d %s", name, got.code, got.body)
		}
	}

	f.pin(install, installSource)
	f.pin(burnIn, otherSource)
	installCap, burnInCap := f.capability(installSource, install.MACs[0]), f.capability(otherSource, burnIn.MACs[0])
	if script := call(f.boot, http.MethodGet, NextPath(install.MACs[0]), installSource, nil, false).body; script != string(NextScript(installBoot, installCap, install.MACs[0])) || strings.Contains(script, WindowBurnInInitrd) {
		t.Fatalf("the install's next script changed: %s", script)
	}
	for file, want := range map[string][]byte{WindowKernel: kernelBytes, WindowInitrd: initrdBytes} {
		if got := call(f.boot, http.MethodGet, WindowPath(installCap, file), installSource, nil, false); got.code != http.StatusOK || got.body != string(want) {
			t.Fatalf("the install window's %s: %d", file, got.code)
		}
	}
	if got := call(f.boot, http.MethodGet, WindowPath(installCap, WindowBurnInInitrd), installSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("an install window served the burn-in initrd: %d", got.code)
	}
	if got := call(f.boot, http.MethodGet, WindowPath(burnInCap, WindowKernel), otherSource, nil, false); got.body != string(burnInKernel) {
		t.Fatal("the burn-in window did not serve the burn-in kernel")
	}
	served := call(f.boot, http.MethodGet, WindowPath(installCap, WindowConfig), installSource, nil, false)
	if _, err := DecodeInstallConfig(strings.NewReader(served.body)); err != nil {
		t.Fatalf("the install's config: %v", err)
	}
	if got := f.post(installCap, installSource, `{"state":"running"}`); got.code != http.StatusBadRequest {
		t.Fatalf("an install window took a burn-in status: %d", got.code)
	}
	if got := f.post(burnInCap, otherSource, `{"state":"written"}`); got.code != http.StatusBadRequest {
		t.Fatalf("a burn-in window took an installer status: %d", got.code)
	}
	if got := f.post(installCap, installSource, `{"state":"written"}`); got.code != http.StatusNoContent {
		t.Fatalf("the installer's written: %d", got.code)
	}
	if got := f.verdict(WindowKey(install.Operation), installSource, BurnInReport{Token: install.Config.Report.Token, Result: BurnInPassed, SystemUUID: burnInUUID, CPUs: 1, TestedBytes: 1 << 20, Passes: 1}); got.code != http.StatusForbidden {
		t.Fatalf("an install window took a burn-in verdict: %d %s", got.code, got.body)
	}
	if got := f.report(WindowKey(burnIn.Operation), otherSource, InstallReport{Token: burnIn.BurnIn.Report.Token, SystemUUID: burnInUUID, RootDiskSerial: "S5XXNA0R123456", ImageDigest: contractDigest, BootMode: BootModeUEFI, BootID: burnInUUID}); got.code != http.StatusForbidden {
		t.Fatalf("a burn-in window took an install report: %d %s", got.code, got.body)
	}
	if got := f.report(WindowKey(install.Operation), installSource, installReport(install.Operation)); got.code != http.StatusOK || got.body != `{"report":"accepted"}` {
		t.Fatalf("the install's report: %d %s", got.code, got.body)
	}
	status, _ := f.status(WindowKey(install.Operation))
	data, _ := json.Marshal(status)
	if status.Kind != "" || status.BurnIn != nil || strings.Contains(string(data), `"kind"`) || strings.Contains(string(data), `"burnIn"`) || status.Report == nil || status.Installer.State != InstallerWritten || status.Rejected != 1 {
		t.Fatalf("the install window's status changed: %s", data)
	}
	if status := f.burnIn(WindowKey(burnIn.Operation)); status.Report != nil || status.State != "" {
		t.Fatalf("the install's posts reached the burn-in window: %+v", status)
	}
	f.close(WindowKey(install.Operation))
	if got := f.open(f.burnInRequest("burnin-third", "default/third", "02:00:00:00:00:0d")); got.code != http.StatusOK {
		t.Fatalf("a closed install window still held a slot: %d %s", got.code, got.body)
	}
}

// Every burn-in route answers only the source the window is pinned to, for
// the methods the image uses. Every other source and every other method
// gets exactly the answer of a path the endpoint has never heard of.
func TestBurnInRoutesAnswerOnlyThePinnedSource(t *testing.T) {
	f := newBurnInFixture(t)
	request, capability := f.booted()
	key, mac := WindowKey(request.Operation), request.MACs[0]
	unknown := observe(f.boot, http.MethodGet, "/boot/v1/unknown", otherSource, nil)
	verdict, _ := json.Marshal(passed(request.Operation))
	routes := map[string]string{
		NextPath(mac):                              http.MethodGet,
		WindowPath(capability, WindowKernel):       http.MethodGet,
		WindowPath(capability, WindowBurnInInitrd): http.MethodGet,
		WindowPath(capability, WindowConfig):       http.MethodGet,
		WindowPath(capability, WindowStatusFile):   http.MethodPost,
		ReportPath(key):                            http.MethodPost,
	}
	bodies := map[string][]byte{WindowPath(capability, WindowStatusFile): []byte(`{"state":"running"}`), ReportPath(key): verdict}
	before, _ := f.status(key)
	for path, allowed := range routes {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
			for _, from := range []netip.Addr{otherSource, workerSource, installSource} {
				if from == installSource && method == allowed {
					continue
				}
				got := observe(f.boot, method, path, from, bodies[path])
				want := observe(f.boot, method, "/boot/v1/unknown", from, bodies[path])
				if got.code != want.code || got.body != want.body || !reflect.DeepEqual(got.header, want.header) {
					t.Errorf("%s %s from %s answered %d %q %v, not as an unknown path", method, path, from, got.code, got.body, got.header)
				}
			}
		}
	}
	if after, _ := f.status(key); !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused request changed the window: %+v", after)
	}
	if strings.Contains(f.events.String(), "burnin-status") || strings.Contains(f.events.String(), "burnin-report") {
		t.Fatalf("a refused request left an event: %s", f.events.String())
	}
	// The config is asked for before the first status, as the image does:
	// a status ends the config.
	for _, path := range []string{WindowPath(capability, WindowKernel), WindowPath(capability, WindowBurnInInitrd), WindowPath(capability, WindowConfig), WindowPath(capability, WindowStatusFile), ReportPath(key)} {
		method := routes[path]
		if got := observe(f.boot, method, path, installSource, bodies[path]); got.code == http.StatusNotFound {
			t.Errorf("%s %s from the pinned source: %d", method, path, got.code)
		}
	}
	guessed := strings.Repeat("0", 64)
	for _, path := range []string{WindowPath(guessed, WindowBurnInInitrd), WindowPath(guessed, WindowStatusFile), ReportPath(WindowKey("no-such-operation"))} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if got := observe(f.boot, method, path, installSource, verdict); got.code != unknown.code || got.body != unknown.body || !reflect.DeepEqual(got.header, unknown.header) {
				t.Errorf("%s %s for no window answered %d %q", method, path, got.code, got.body)
			}
		}
	}
}

func TestBurnInStatusesAreStampedByTheEndpointClock(t *testing.T) {
	f := newBurnInFixture(t)
	request, capability := f.booted()
	key := WindowKey(request.Operation)
	opened := f.clock.Now()
	post := func(body string, want int) {
		t.Helper()
		if got := f.post(capability, installSource, body); got.code != want {
			t.Fatalf("%s: %d %s, want %d", body, got.code, got.body, want)
		}
	}
	for _, body := range []string{`{"state":"written"}`, `{"state":"running","code":"fast"}`, `{"state":"started","code":"x"}`, `{"state":"failed"}`, `{"state":"passed"}`, `{}`,
		`{"state":"running","at":"2020-01-01T00:00:00Z"}`, `{"state":"running","runStartedAt":"2020-01-01T00:00:00Z"}`, `not json`, `{"state":"running"}{"state":"running"}`, `{"state":"` + strings.Repeat("r", MaxInstallerStatusBytes) + `"}`} {
		post(body, http.StatusBadRequest)
	}
	if status := f.burnIn(key); !reflect.DeepEqual(status, BurnInStatus{}) {
		t.Fatalf("a refused status was recorded: %+v", status)
	}

	f.clock.Advance(40 * time.Second)
	post(`{"state":"started"}`, http.StatusNoContent)
	started := f.clock.Now()
	if status := f.burnIn(key); status.State != InstallerStarted || status.RunStartedAt != nil || !status.LastStatusAt.Equal(started) {
		t.Fatalf("started: %+v", status)
	}
	f.clock.Advance(5 * time.Second)
	post(`{"state":"running"}`, http.StatusNoContent)
	ran := f.clock.Now()
	for beat := 1; beat <= 3; beat++ {
		f.clock.Advance(BurnInHeartbeatInterval)
		post(`{"state":"running"}`, http.StatusNoContent)
		status := f.burnIn(key)
		if !status.RunStartedAt.Equal(ran) || !status.LastStatusAt.Equal(ran.Add(time.Duration(beat)*BurnInHeartbeatInterval)) || status.State != BurnInRunning {
			t.Fatalf("heartbeat %d: %+v", beat, status)
		}
	}
	if !ran.Equal(opened.Add(45 * time.Second)) {
		t.Fatalf("the test clock: %s", ran)
	}
	last := f.clock.Now()
	f.clock.Advance(time.Second)
	post(`{"state":"started"}`, http.StatusConflict)
	if status := f.burnIn(key); !status.LastStatusAt.Equal(last) || status.State != BurnInRunning {
		t.Fatalf("a refused started moved the window: %+v", status)
	}

	f.clock.Advance(BurnInHeartbeatInterval)
	if got := f.verdict(key, installSource, passed(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("verdict: %d %s", got.code, got.body)
	}
	reported := f.clock.Now()
	status, _ := f.status(key)
	if !status.BurnIn.ReportReceivedAt.Equal(reported) || !status.BurnIn.RunStartedAt.Equal(ran) || !status.BurnIn.LastStatusAt.Equal(last) {
		t.Fatalf("the verdict's stamps: %+v", status.BurnIn)
	}
	if _, err := status.VerifyBurnIn(BurnInExpectation{SystemUUID: burnInUUID, Duration: reported.Sub(ran), MinCPUs: 64, MinTestedBytes: 128 << 30}); err != nil {
		t.Fatal(err)
	}
	if _, err := status.VerifyBurnIn(BurnInExpectation{SystemUUID: burnInUUID, Duration: reported.Sub(ran) + time.Second, MinCPUs: 64, MinTestedBytes: 128 << 30}); err == nil {
		t.Fatal("a run shorter than its duration verified")
	}
	f.clock.Advance(time.Second)
	for _, body := range []string{`{"state":"running"}`, `{"state":"started"}`, `{"state":"failed","code":"late"}`} {
		post(body, http.StatusConflict)
	}
	if after := f.burnIn(key); !reflect.DeepEqual(after, *status.BurnIn) {
		t.Fatalf("a status after the verdict changed the window: %+v", after)
	}
}

func TestAFailedBurnInStatusIsFinal(t *testing.T) {
	f := newBurnInFixture(t)
	request, capability := f.booted()
	key := WindowKey(request.Operation)
	for _, step := range []struct {
		body string
		want int
	}{
		{`{"state":"started"}`, http.StatusNoContent},
		{`{"state":"failed","code":"wrong-server"}`, http.StatusNoContent},
		{`{"state":"failed","code":"wrong-server"}`, http.StatusNoContent},
		{`{"state":"failed","code":"cpu-affinity"}`, http.StatusConflict},
		{`{"state":"started"}`, http.StatusConflict},
		{`{"state":"running"}`, http.StatusConflict},
	} {
		if got := f.post(capability, installSource, step.body); got.code != step.want {
			t.Fatalf("%s: %d, want %d", step.body, got.code, step.want)
		}
	}
	status := f.burnIn(key)
	if status.State != InstallerFailed || status.Code != "wrong-server" || status.RunStartedAt != nil || status.Report != nil {
		t.Fatalf("a refused run: %+v", status)
	}
	if strings.Count(f.events.String(), `"event":"burnin-status"`) != 2 {
		t.Fatalf("events: %s", f.events.String())
	}
}

func TestAVerdictStandsAgainstALaterFailedStatus(t *testing.T) {
	f := newBurnInFixture(t)
	request, capability := f.booted()
	key := WindowKey(request.Operation)
	f.post(capability, installSource, `{"state":"running"}`)
	f.clock.Advance(request.BurnIn.Duration())
	if got := f.verdict(key, installSource, passed(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("verdict: %d %s", got.code, got.body)
	}
	if got := f.post(capability, installSource, `{"state":"failed","code":"cpu-affinity"}`); got.code != http.StatusConflict {
		t.Fatalf("a failed status after the verdict: %d", got.code)
	}
	status, _ := f.status(key)
	want := BurnInExpectation{SystemUUID: burnInUUID, Duration: request.BurnIn.Duration(), MinCPUs: 64, MinTestedBytes: 128 << 30}
	if verdict, err := status.VerifyBurnIn(want); err != nil || verdict != passed(request.Operation).Verdict() || status.BurnIn.State != BurnInRunning || status.BurnIn.Code != "" {
		t.Fatalf("after the refused status: %+v, %v, state %+v", verdict, err, status.BurnIn)
	}
}

func TestVerifyBurnInErrorClasses(t *testing.T) {
	ran := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	received := ran.Add(10 * time.Minute)
	good := func() WindowStatus {
		report, ranAt, receivedAt := passed(burnInOp).Verdict(), ran, received
		return WindowStatus{Source: contractSource, Kind: WindowKindBurnIn, ReportOpen: true,
			BurnIn: &BurnInStatus{State: BurnInRunning, RunStartedAt: &ranAt, LastStatusAt: &ranAt, Report: &report, ReportReceivedAt: &receivedAt, From: contractSource}}
	}
	valid := BurnInExpectation{SystemUUID: burnInUUID, Duration: 10 * time.Minute, MinCPUs: 64, MinTestedBytes: 128 << 30}
	classes := []error{ErrBurnInPending, ErrBurnInUnverifiable, ErrBurnInExpectation, ErrNotBurnInWindow}
	for _, tc := range []struct {
		name   string
		want   error
		status func(*WindowStatus)
		expect func(*BurnInExpectation)
	}{
		{name: "a passed verdict"},
		{name: "a failed verdict", status: func(s *WindowStatus) { s.BurnIn.Report.Result, s.BurnIn.Report.Code = BurnInFailed, "memory-mismatch" }},
		{name: "a failed status", status: func(s *WindowStatus) {
			s.BurnIn.State, s.BurnIn.Code, s.BurnIn.Report = InstallerFailed, "wrong-server", nil
		}},
		{name: "a failed status with duplicates", status: func(s *WindowStatus) {
			s.BurnIn.State, s.BurnIn.Code, s.BurnIn.Report, s.Duplicates = InstallerFailed, "wrong-server", nil, 2
		}},
		{name: "no verdict yet", want: ErrBurnInPending, status: func(s *WindowStatus) { s.BurnIn.Report, s.BurnIn.ReportReceivedAt, s.BurnIn.From = nil, nil, "" }},
		{name: "started only", want: ErrBurnInPending, status: func(s *WindowStatus) {
			s.BurnIn = &BurnInStatus{State: InstallerStarted}
		}},
		{name: "a verdict in a closed window", status: func(s *WindowStatus) { s.Closed, s.ReportOpen = true, false }},
		{name: "a failed status in a closed window", status: func(s *WindowStatus) {
			s.BurnIn.State, s.BurnIn.Code, s.BurnIn.Report, s.Closed, s.ReportOpen = InstallerFailed, "wrong-server", nil, true, false
		}},
		{name: "no verdict and a closed window", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.BurnIn.Report, s.Closed = nil, true }},
		{name: "no verdict and an ended report window", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.BurnIn.Report, s.ReportOpen = nil, false }},
		{name: "started only in an ended report window", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) {
			s.BurnIn, s.ReportOpen = &BurnInStatus{State: InstallerStarted}, false
		}},
		{name: "no receive time", want: ErrBurnInPending, status: func(s *WindowStatus) { s.BurnIn.ReportReceivedAt = nil }},
		{name: "a duplicate", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.Duplicates = 1 }},
		{name: "an unpinned window", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.Source, s.BurnIn.From = "", "" }},
		{name: "another source", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.BurnIn.From = "192.0.2.23" }},
		{name: "another server", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.BurnIn.Report.SystemUUID = "00000000-0000-0000-0000-000000000001" }},
		{name: "never seen running", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.BurnIn.RunStartedAt = nil }},
		{name: "an early verdict", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { at := ran.Add(time.Second); s.BurnIn.RunStartedAt = &at }},
		{name: "a pass on too few CPUs", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.BurnIn.Report.CPUs = 63 }},
		{name: "a pass over too little", want: ErrBurnInUnverifiable, status: func(s *WindowStatus) { s.BurnIn.Report.TestedBytes = BurnInBlockBytes }},
		{name: "an install window", want: ErrNotBurnInWindow, status: func(s *WindowStatus) { s.Kind, s.BurnIn = "", nil }},
		{name: "a state without a kind", want: ErrNotBurnInWindow, status: func(s *WindowStatus) { s.Kind = "" }},
		{name: "a kind without a state", want: ErrNotBurnInWindow, status: func(s *WindowStatus) { s.BurnIn = nil }},
		{name: "no system UUID", want: ErrBurnInExpectation, expect: func(e *BurnInExpectation) { e.SystemUUID = "" }},
		{name: "no duration", want: ErrBurnInExpectation, expect: func(e *BurnInExpectation) { e.Duration = 0 }},
		{name: "no CPU floor", want: ErrBurnInExpectation, expect: func(e *BurnInExpectation) { e.MinCPUs = 0 }},
		{name: "no memory floor", want: ErrBurnInExpectation, expect: func(e *BurnInExpectation) { e.MinTestedBytes = 0 }},
		{name: "a bad expectation of an install window", want: ErrBurnInExpectation,
			status: func(s *WindowStatus) { s.Kind, s.BurnIn = "", nil }, expect: func(e *BurnInExpectation) { e.Duration = 0 }},
		{name: "a bad expectation of a pending window", want: ErrBurnInExpectation,
			status: func(s *WindowStatus) { s.BurnIn.Report = nil }, expect: func(e *BurnInExpectation) { e.MinCPUs = 0 }},
	} {
		status, expectation := good(), valid
		if tc.status != nil {
			tc.status(&status)
		}
		if tc.expect != nil {
			tc.expect(&expectation)
		}
		verdict, err := status.VerifyBurnIn(expectation)
		if tc.want == nil {
			if err != nil || verdict.Result == "" {
				t.Errorf("%s: %+v, %v", tc.name, verdict, err)
			}
			continue
		}
		if verdict != (BurnInVerdict{}) || err == nil || !strings.HasPrefix(err.Error(), "httpsboot: ") {
			t.Errorf("%s: %+v, %v", tc.name, verdict, err)
		}
		for _, class := range classes {
			if errors.Is(err, class) != (class == tc.want) {
				t.Errorf("%s: %v, want only %v", tc.name, err, tc.want)
			}
		}
	}
}

func TestBurnInCodesAreClassified(t *testing.T) {
	for code, want := range map[string]BurnInFailureClass{
		BurnInCodeTrustMismatch:   BurnInRefusal,
		BurnInCodeSysfsUnreadable: BurnInRefusal,
		BurnInCodeDiskVisible:     BurnInRefusal,
		BurnInCodeSystemUUID:      BurnInRefusal,
		BurnInCodeWrongServer:     BurnInRefusal,
		BurnInCodeCPUAffinity:     BurnInRefusal,
		BurnInCodeMeminfo:         BurnInRefusal,
		BurnInCodeUnmappable:      BurnInRefusal,
		BurnInCodeCPUPinFailed:    BurnInHardwareFinding,
		BurnInCodeNoMemory:        BurnInHardwareFinding,
		BurnInCodeMemoryMismatch:  BurnInHardwareFinding,
		"internal":                BurnInUnclassified,
		"":                        BurnInUnclassified,
	} {
		if got := ClassifyBurnInCode(code); got != want {
			t.Errorf("%q is %s, want %s", code, got, want)
		}
		if code != "" && !statusCode.MatchString(code) {
			t.Errorf("%q is not a status code", code)
		}
	}
}

func TestAFailedBurnInTakesNoVerdict(t *testing.T) {
	f := newBurnInFixture(t)
	request, capability := f.booted()
	key := WindowKey(request.Operation)
	for _, body := range []string{`{"state":"started"}`, `{"state":"running"}`, `{"state":"failed","code":"cpu-affinity"}`} {
		if got := f.post(capability, installSource, body); got.code != http.StatusNoContent {
			t.Fatalf("%s: %d", body, got.code)
		}
	}
	f.clock.Advance(request.BurnIn.Duration())
	for attempt := 1; attempt <= 2; attempt++ {
		if got := f.verdict(key, installSource, passed(request.Operation)); got.code != http.StatusConflict || got.body != `{"report":"`+ReportDuplicate+`"}` {
			t.Fatalf("a pass after a failed status, attempt %d: %d %s", attempt, got.code, got.body)
		}
	}
	status, _ := f.status(key)
	if status.BurnIn.Report != nil || status.BurnIn.ReportReceivedAt != nil || status.BurnIn.From != "" || status.Duplicates != 2 || status.BurnIn.State != InstallerFailed {
		t.Fatalf("after the refused pass: %+v %+v", status, status.BurnIn)
	}
	want := BurnInExpectation{SystemUUID: burnInUUID, Duration: request.BurnIn.Duration(), MinCPUs: 64, MinTestedBytes: 128 << 30}
	if verdict, err := status.VerifyBurnIn(want); err != nil || verdict != (BurnInVerdict{Result: BurnInFailed, Code: "cpu-affinity"}) {
		t.Fatalf("a failed window verified as %+v, %v", verdict, err)
	}
}

func TestBurnInReportOutcomes(t *testing.T) {
	f := newBurnInFixture(t)
	request, capability := f.booted()
	key := WindowKey(request.Operation)
	f.post(capability, installSource, `{"state":"running"}`)
	good := passed(request.Operation)
	expect := func(name string, got response, code int, outcome string) {
		t.Helper()
		if got.code != code || got.body != `{"report":"`+outcome+`"}` {
			t.Fatalf("%s: %d %s", name, got.code, got.body)
		}
	}
	wrong := good
	wrong.Token = reportToken("another operation")
	expect("another token", f.verdict(key, installSource, wrong), http.StatusForbidden, ReportRejectedToken)
	malformed := good
	malformed.Result = "unknown"
	expect("no result", f.verdict(key, installSource, malformed), http.StatusForbidden, ReportRejectedToken)
	expect("extra field", call(f.boot, http.MethodPost, ReportPath(key), installSource, []byte(`{"token":"`+good.Token+`","result":"passed","systemUUID":"`+burnInUUID+`","cpus":1,"testedBytes":1048576,"passes":1,"receivedAt":"2020-01-01T00:00:00Z"}`), false), http.StatusForbidden, ReportRejectedToken)
	if got := f.verdict(key, otherSource, good); got.code != http.StatusNotFound {
		t.Fatalf("another source: %d %s", got.code, got.body)
	}
	if status, _ := f.status(key); status.BurnIn.Report != nil || status.Rejected != 3 || status.Duplicates != 0 {
		t.Fatalf("before the verdict: %+v", status)
	}

	expect("the verdict", f.verdict(key, installSource, good), http.StatusOK, ReportAccepted)
	received := f.clock.Now()
	f.clock.Advance(15 * time.Second)
	expect("a replay", f.verdict(key, installSource, good), http.StatusOK, ReportRepeated)
	for name, mutate := range map[string]func(*BurnInReport){
		"another result": func(r *BurnInReport) { r.Result, r.Code = BurnInFailed, "memory-mismatch" },
		"another UUID":   func(r *BurnInReport) { r.SystemUUID = "00000000-0000-0000-0000-000000000001" },
		"other CPUs":     func(r *BurnInReport) { r.CPUs++ },
		"other bytes":    func(r *BurnInReport) { r.TestedBytes += BurnInBlockBytes },
		"other passes":   func(r *BurnInReport) { r.Passes++ },
	} {
		different := good
		mutate(&different)
		expect(name, f.verdict(key, installSource, different), http.StatusConflict, ReportDuplicate)
	}
	if got := f.verdict(key, otherSource, good); got.code != http.StatusNotFound {
		t.Fatalf("a replay from another source: %d", got.code)
	}
	status, _ := f.status(key)
	if status.Duplicates != 5 || status.Rejected != 3 || *status.BurnIn.Report != good.Verdict() || !status.BurnIn.ReportReceivedAt.Equal(received) || status.BurnIn.From != installSource.String() {
		t.Fatalf("after the replays: %+v %+v", status, status.BurnIn)
	}
	if _, err := status.VerifyBurnIn(BurnInExpectation{SystemUUID: burnInUUID, Duration: time.Minute, MinCPUs: 1, MinTestedBytes: BurnInBlockBytes}); err == nil || !strings.Contains(err.Error(), "second verdict") {
		t.Fatalf("a window with duplicates verified: %v", err)
	}
	for _, secret := range []string{good.Token, SecretSHA256(good.Token)} {
		if strings.Contains(f.events.String(), secret) {
			t.Fatal("an event carries the report token")
		}
	}
}

func TestAnExpiredBurnInWindowHoldsNoVerdict(t *testing.T) {
	f := newBurnInFixture(t)
	request, capability := f.booted()
	key := WindowKey(request.Operation)
	f.post(capability, installSource, `{"state":"running"}`)
	f.clock.Advance(InstallFetchWindow + time.Second)
	if got := f.post(capability, installSource, `{"state":"running"}`); got.code != http.StatusNoContent {
		t.Fatalf("a heartbeat after the fetch ended: %d", got.code)
	}
	f.clock.Advance(time.Hour)
	status, _ := f.status(key)
	if status.ReportOpen || status.FetchOpen || status.BurnIn.Report != nil || status.BurnIn.ReportReceivedAt != nil || status.BurnIn.From != "" || status.BurnIn.State != BurnInRunning {
		t.Fatalf("an expired window: %+v %+v", status, status.BurnIn)
	}
	if _, err := status.VerifyBurnIn(BurnInExpectation{SystemUUID: burnInUUID, Duration: time.Minute, MinCPUs: 1, MinTestedBytes: BurnInBlockBytes}); !errors.Is(err, ErrBurnInUnverifiable) {
		t.Fatalf("an expired window without a verdict: %v", err)
	}
	if got := f.post(capability, installSource, `{"state":"running"}`); got.code != http.StatusNotFound {
		t.Fatalf("a heartbeat to an expired window: %d", got.code)
	}
	if got := f.verdict(key, installSource, passed(request.Operation)); got.code != http.StatusForbidden || got.body != `{"report":"rejected-window"}` {
		t.Fatalf("a verdict after the window: %d %s", got.code, got.body)
	}
	if status, _ := f.status(key); status.BurnIn.Report != nil || status.Rejected != 1 {
		t.Fatalf("a late verdict was recorded: %+v", status.BurnIn)
	}
}

func TestBurnInContractValidators(t *testing.T) {
	root := contractRoot(t)
	key := WindowKey(burnInOp)
	valid := BurnInConfig{Version: BurnInConfigVersion, Operation: key, SystemUUID: burnInUUID, DurationSeconds: MaxBurnInSeconds, Report: ReportConfig{URL: ReportURL(contractEndpoint, key), Token: contractToken}, TrustPEM: root}
	if err := valid.ValidateRendered(); err != nil {
		t.Fatal(err)
	}
	served := valid.WithStatus(contractEndpoint, contractCap)
	data, _ := json.Marshal(served)
	if decoded, err := DecodeBurnInConfig(bytes.NewReader(data)); err != nil || !reflect.DeepEqual(decoded, served) || decoded.Duration() != 30*time.Minute {
		t.Fatalf("round trip: %v", err)
	}
	if err := valid.Validate(); err == nil {
		t.Fatal("a config without a status URL validated as served")
	}
	if err := served.ValidateRendered(); err == nil {
		t.Fatal("a config with a status URL validated as rendered")
	}
	for name, mutate := range map[string]func(*BurnInConfig){
		"version":            func(c *BurnInConfig) { c.Version = InstallConfigVersion },
		"operation":          func(c *BurnInConfig) { c.Operation = burnInOp },
		"uppercase UUID":     func(c *BurnInConfig) { c.SystemUUID = strings.ToUpper(burnInUUID) },
		"59 seconds":         func(c *BurnInConfig) { c.DurationSeconds = 59 },
		"1801 seconds":       func(c *BurnInConfig) { c.DurationSeconds = 1801 },
		"negative duration":  func(c *BurnInConfig) { c.DurationSeconds = -60 },
		"token":              func(c *BurnInConfig) { c.Report.Token = "short" },
		"http report":        func(c *BurnInConfig) { c.Report.URL = "http://192.0.2.200" + ReportPath(key) },
		"report with a port": func(c *BurnInConfig) { c.Report.URL = "https://192.0.2.200:8443" + ReportPath(key) },
		"report by name":     func(c *BurnInConfig) { c.Report.URL = "https://boot.example" + ReportPath(key) },
		"two roots":          func(c *BurnInConfig) { c.TrustPEM = root + root },
		"status elsewhere":   func(c *BurnInConfig) { c.Status.URL = StatusURL(netip.MustParseAddr("192.0.2.153"), contractCap) },
		"status as a config": func(c *BurnInConfig) { c.Status.URL = "https://192.0.2.200" + WindowPath(contractCap, WindowConfig) },
	} {
		config := served
		status := *served.Status
		config.Status = &status
		mutate(&config)
		if err := config.Validate(); err == nil {
			t.Errorf("%s: validated", name)
		}
	}
	if _, err := DecodeBurnInConfig(strings.NewReader(strings.Replace(string(data), `"version"`, `"targetDisk":{"serial":"S5XXNA0R123456"},"version"`, 1))); err == nil {
		t.Fatal("a config naming a disk decoded")
	}

	report := passed(burnInOp)
	if err := report.Validate(); err != nil {
		t.Fatal(err)
	}
	failed := report
	failed.Result, failed.Code, failed.Passes = BurnInFailed, "memory-mismatch", 0
	if err := failed.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*BurnInReport){
		"token":              func(r *BurnInReport) { r.Token = "" },
		"result":             func(r *BurnInReport) { r.Result = "unknown" },
		"no result":          func(r *BurnInReport) { r.Result = "" },
		"passed with a code": func(r *BurnInReport) { r.Code = "memory-mismatch" },
		"failed, no code":    func(r *BurnInReport) { r.Result = BurnInFailed },
		"UUID":               func(r *BurnInReport) { r.SystemUUID = "" },
		"no CPUs":            func(r *BurnInReport) { r.CPUs = 0 },
		"too many CPUs":      func(r *BurnInReport) { r.CPUs = MaxBurnInCPUs + 1 },
		"no bytes":           func(r *BurnInReport) { r.TestedBytes = 0 },
		"a partial block":    func(r *BurnInReport) { r.TestedBytes++ },
		"passed, no pass":    func(r *BurnInReport) { r.Passes = 0 },
		"negative passes":    func(r *BurnInReport) { r.Passes = -1 },
	} {
		bad := report
		mutate(&bad)
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: validated", name)
		}
	}
}

func TestVerifyBurnIn(t *testing.T) {
	ran := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	received := ran.Add(10 * time.Minute)
	verdict := passed(burnInOp).Verdict()
	good := func() WindowStatus {
		report, ranAt, receivedAt := verdict, ran, received
		return WindowStatus{Operation: burnInOp, Fence: 3, BootSecretSHA256: strings.Repeat("0", 64), Source: contractSource, Kind: WindowKindBurnIn,
			BurnIn: &BurnInStatus{State: BurnInRunning, RunStartedAt: &ranAt, LastStatusAt: &ranAt, Report: &report, ReportReceivedAt: &receivedAt, From: contractSource}}
	}
	want := BurnInExpectation{SystemUUID: strings.ToUpper(burnInUUID), Duration: 10 * time.Minute, MinCPUs: 64, MinTestedBytes: 128 << 30}
	if got, err := good().VerifyBurnIn(want); err != nil || got != verdict {
		t.Fatalf("a complete window: %+v %v", got, err)
	}
	failed := good()
	failed.BurnIn.Report.Result, failed.BurnIn.Report.Code = BurnInFailed, "memory-mismatch"
	if got, err := failed.VerifyBurnIn(want); err != nil || got.Result != BurnInFailed {
		t.Fatalf("a failed verdict is a known outcome: %+v %v", got, err)
	}
	stopped := good()
	stopped.BurnIn.State, stopped.BurnIn.Code = InstallerFailed, "cpu-affinity"
	if got, err := stopped.VerifyBurnIn(want); err != nil || got != (BurnInVerdict{Result: BurnInFailed, Code: "cpu-affinity"}) {
		t.Fatalf("a failed status beside a passed report verified as %+v, %v", got, err)
	}
	small := good()
	small.BurnIn.Report.Result, small.BurnIn.Report.Code, small.BurnIn.Report.CPUs, small.BurnIn.Report.TestedBytes = BurnInFailed, "memory-mismatch", 1, BurnInBlockBytes
	if got, err := small.VerifyBurnIn(want); err != nil || got.Result != BurnInFailed {
		t.Fatalf("a failed verdict is not held to the floors: %+v %v", got, err)
	}
	for name, mutate := range map[string]func(*BurnInExpectation){
		"no system UUID":            func(e *BurnInExpectation) { e.SystemUUID = "" },
		"no duration":               func(e *BurnInExpectation) { e.Duration = 0 },
		"a duration under a minute": func(e *BurnInExpectation) { e.Duration = MinBurnInSeconds*time.Second - time.Nanosecond },
		"a duration over the limit": func(e *BurnInExpectation) { e.Duration = MaxBurnInSeconds*time.Second + time.Nanosecond },
		"no CPU floor":              func(e *BurnInExpectation) { e.MinCPUs = 0 },
		"an impossible CPU floor":   func(e *BurnInExpectation) { e.MinCPUs = MaxBurnInCPUs + 1 },
		"no memory floor":           func(e *BurnInExpectation) { e.MinTestedBytes = 0 },
		"a floor under one block":   func(e *BurnInExpectation) { e.MinTestedBytes = BurnInBlockBytes - 1 },
	} {
		expectation := BurnInExpectation{SystemUUID: burnInUUID, Duration: time.Minute, MinCPUs: 1, MinTestedBytes: BurnInBlockBytes}
		if _, err := good().VerifyBurnIn(expectation); err != nil {
			t.Fatalf("the smallest expectation: %v", err)
		}
		mutate(&expectation)
		if got, err := good().VerifyBurnIn(expectation); err == nil || got != (BurnInVerdict{}) {
			t.Errorf("%s: verified as %+v", name, got)
		}
		if got, err := stopped.VerifyBurnIn(expectation); err == nil || got != (BurnInVerdict{}) {
			t.Errorf("%s: a failed window verified as %+v", name, got)
		}
	}
	for name, mutate := range map[string]func(*WindowStatus){
		"an install window":       func(s *WindowStatus) { s.Kind, s.BurnIn = "", nil },
		"a pass on too few CPUs":  func(s *WindowStatus) { s.BurnIn.Report.CPUs = 63 },
		"a pass over too little":  func(s *WindowStatus) { s.BurnIn.Report.TestedBytes = 128<<30 - BurnInBlockBytes },
		"a state without a kind":  func(s *WindowStatus) { s.Kind = "" },
		"no verdict":              func(s *WindowStatus) { s.BurnIn.Report = nil },
		"no receive time":         func(s *WindowStatus) { s.BurnIn.ReportReceivedAt = nil },
		"a duplicate":             func(s *WindowStatus) { s.Duplicates = 1 },
		"an unpinned window":      func(s *WindowStatus) { s.Source, s.BurnIn.From = "", "" },
		"another source":          func(s *WindowStatus) { s.BurnIn.From = "192.0.2.23" },
		"another server":          func(s *WindowStatus) { s.BurnIn.Report.SystemUUID = "00000000-0000-0000-0000-000000000001" },
		"never seen running":      func(s *WindowStatus) { s.BurnIn.RunStartedAt = nil },
		"a second short":          func(s *WindowStatus) { at := ran.Add(time.Second); s.BurnIn.RunStartedAt = &at },
		"a verdict before it ran": func(s *WindowStatus) { at := received.Add(time.Second); s.BurnIn.RunStartedAt = &at },
	} {
		status := good()
		mutate(&status)
		if got, err := status.VerifyBurnIn(want); err == nil || got != (BurnInVerdict{}) {
			t.Errorf("%s: verified as %+v", name, got)
		}
	}

	status := good()
	data, _ := json.Marshal(status)
	if decoded, err := DecodeWindowStatus(bytes.NewReader(data)); err != nil || !reflect.DeepEqual(decoded, status) {
		t.Fatalf("status round trip: %v", err)
	}
	for name, mutate := range map[string]func(*WindowStatus){
		"a kind without its state": func(s *WindowStatus) { s.BurnIn = nil },
		"a state without its kind": func(s *WindowStatus) { s.Kind = "" },
		"an unknown kind":          func(s *WindowStatus) { s.Kind = "wipe" },
	} {
		bad := good()
		mutate(&bad)
		data, _ := json.Marshal(bad)
		if _, err := DecodeWindowStatus(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

func TestInstallRequestsEncodeAsBefore(t *testing.T) {
	request := openRequest(t)
	data, _ := json.Marshal(request)
	var fields map[string]json.RawMessage
	json.Unmarshal(data, &fields)
	var names []string
	for name := range fields {
		names = append(names, name)
	}
	if len(fields) != 9 || fields["loaderDigest"] == nil || fields["kind"] != nil || fields["imageDigest"] != nil || fields["burnIn"] != nil || fields["config"] == nil || fields["installerDigest"] == nil {
		t.Fatalf("an install request encodes the fields %v", names)
	}
	explicit := request
	explicit.Kind = WindowKindInstall
	if err := explicit.Validate(WindowKey(request.Operation)); err != nil {
		t.Fatalf("an install request naming its kind: %v", err)
	}
	f := newBurnInFixture(t)
	burnIn := f.defaultBurnIn()
	data, _ = json.Marshal(burnIn)
	if strings.Contains(string(data), `"config"`) || strings.Contains(string(data), `"installerDigest"`) {
		t.Fatalf("a burn-in request encodes install fields: %s", data)
	}
	if decoded, err := DecodeOpenRequest(bytes.NewReader(data), WindowKey(burnIn.Operation)); err != nil || !reflect.DeepEqual(decoded, burnIn) {
		t.Fatalf("burn-in request round trip: %v", err)
	}
}

func TestBurnInTokenNeverPrinted(t *testing.T) {
	f := newBurnInFixture(t)
	request := f.defaultBurnIn()
	secret := request.BurnIn.Report.Token
	report := passed(request.Operation)
	served := request.BurnIn.WithStatus(installBoot, contractCap)
	for name, value := range map[string]any{"request": request, "request pointer": &request, "config": *request.BurnIn, "config pointer": request.BurnIn, "served": served, "report": report, "report pointer": &report} {
		var text, structured bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("window", "value", value)
		slog.New(slog.NewJSONHandler(&structured, nil)).Info("window", "value", value)
		printed := text.String() + structured.String()
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			printed += fmt.Sprintf(verb, value)
		}
		if strings.Contains(printed, secret) {
			t.Errorf("%s prints or logs the token: %s", name, printed)
		}
	}
	if request.BurnIn.Report.Token != secret {
		t.Fatal("redacting the request changed it")
	}
	if out := fmt.Sprintf("%+v", *request.BurnIn); !strings.Contains(out, request.BurnIn.Report.URL) || !strings.Contains(out, "[redacted]") {
		t.Errorf("the redacted config lost its other fields: %s", out)
	}
	for _, value := range []any{request, report} {
		if data, _ := json.Marshal(value); !strings.Contains(string(data), secret) {
			t.Fatalf("JSON marshaling dropped the token from %T", value)
		}
	}
}

func TestEvidenceClientOpensAndReadsABurnInWindow(t *testing.T) {
	ca := newAuthority(t)
	f := newBurnInFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
	f.root = string(ca.pem)
	_, evidence := tlsBootService(t, f.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client := evidenceClient(t, f.installFixture, evidence.URL, ca.pem, tokenFile(t))
	ctx := context.Background()
	request := f.defaultBurnIn()
	key := WindowKey(request.Operation)

	other := request
	other.ImageDigest = contractDigest
	if _, err := client.OpenWindow(ctx, key, other); !errors.Is(err, ErrBurnInImage) || errors.Is(err, ErrWindowConflict) {
		t.Fatalf("another burn-in image: %v", err)
	}
	// An install for the installer of another build is told apart from a
	// window that is taken, so a worker can say the two sides run different
	// builds.
	install := f.request("install-other-build", "default/other-build", "02:00:00:00:00:0d")
	install.InstallerDigest = contractDigest
	if _, err := client.OpenWindow(ctx, WindowKey(install.Operation), install); !errors.Is(err, ErrInstallerImage) || errors.Is(err, ErrWindowConflict) {
		t.Fatalf("another installer: %v", err)
	}
	short := request
	config := *request.BurnIn
	config.DurationSeconds = 30
	short.BurnIn = &config
	if _, err := client.OpenWindow(ctx, key, short); !errors.Is(err, ErrWindowInvalid) {
		t.Fatalf("a 30 second burn-in: %v", err)
	}
	opened, err := client.OpenWindow(ctx, key, request)
	if err != nil || opened.Kind != WindowKindBurnIn || opened.BurnIn == nil || !validShortBootSecret(opened.BootSecret) {
		t.Fatalf("open: %+v %v", opened, err)
	}
	if again, err := client.OpenWindow(ctx, key, request); err != nil || !reflect.DeepEqual(again, opened) {
		t.Fatalf("an identical open: %+v %v", again, err)
	}
	taken := f.burnInRequest("burnin-same-device", request.Device, "02:00:00:00:00:0c")
	if _, err := client.OpenWindow(ctx, WindowKey(taken.Operation), taken); !errors.Is(err, ErrWindowConflict) || errors.Is(err, ErrBurnInImage) {
		t.Fatalf("a burn-in for a Device with a window: %v", err)
	}
	f.secrets[key] = opened.BootSecret
	f.pin(request, installSource)
	capability := f.capability(installSource, request.MACs[0])
	f.post(capability, installSource, `{"state":"running"}`)
	f.clock.Advance(10 * time.Minute)
	f.verdict(key, installSource, passed(request.Operation))
	status, found, err := client.Window(ctx, key)
	if err != nil || !found {
		t.Fatalf("status: %v %v", found, err)
	}
	if verdict, err := status.VerifyBurnIn(BurnInExpectation{SystemUUID: burnInUUID, Duration: request.BurnIn.Duration(), MinCPUs: 64, MinTestedBytes: 128 << 30}); err != nil || verdict.Result != BurnInPassed || status.BootSecretSHA256 != opened.BootSecretSHA256 {
		t.Fatalf("the verdict the worker reads: %+v %v", verdict, err)
	}
	if err := client.CloseWindow(ctx, key); err != nil {
		t.Fatal(err)
	}

	without := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
	_, evidence = tlsBootService(t, without.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client = evidenceClient(t, without, evidence.URL, ca.pem, tokenFile(t))
	if _, err := client.OpenWindow(ctx, key, request); !errors.Is(err, ErrBurnInOff) || errors.Is(err, ErrInstallsOff) {
		t.Fatalf("an endpoint without a burn-in image: %v", err)
	}
	plain, err := NewServer(loader, loaderDigest, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, evidence = tlsBootService(t, plain, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client = evidenceClient(t, without, evidence.URL, ca.pem, tokenFile(t))
	if _, err := client.OpenWindow(ctx, key, request); !errors.Is(err, ErrInstallsOff) || errors.Is(err, ErrBurnInOff) {
		t.Fatalf("an endpoint without windows: %v", err)
	}
}

// TestTheEndpointNamesItsBurnInImage reads the digest a plan pins from the
// evidence listener, and "" from an endpoint with no burn-in image.
func TestTheEndpointNamesItsBurnInImage(t *testing.T) {
	ca := newAuthority(t)
	leaf := ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	with := newBurnInFixture(t)
	without := newInstallFixture(t)
	for name, test := range map[string]struct {
		fixture *installFixture
		want    string
	}{"a burn-in image": {with.installFixture, with.image}, "no burn-in image": {without, ""}} {
		_, evidence := tlsBootService(t, test.fixture.server, leaf)
		client := evidenceClient(t, test.fixture, evidence.URL, ca.pem, tokenFile(t))
		if got, err := client.BurnInDigest(context.Background()); err != nil || got != test.want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, test.want)
		}
	}
}
