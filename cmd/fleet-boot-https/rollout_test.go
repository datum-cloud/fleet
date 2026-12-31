package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/apistore"
)

const (
	// The username the packaged policy lets write a window.
	endpointUsername = "system:serviceaccount:fleet-boot-https:fleet-boot-https"
	rolloutAddress   = "192.0.2.200"
	rolloutMAC       = "02:00:00:00:00:01"
)

var (
	windowsComponent = filepath.Join("..", "..", "config", "components", "boot-windows")
	scriptCapability = regexp.MustCompile(`/boot/v1/w/([0-9a-f]{64})/vmlinuz`)
)

// gate is the endpoint's route to the API server. Shut, every request the
// endpoint makes fails as it does when the API server is away.
type gate struct{ shut atomic.Bool }

type gated struct {
	gate *gate
	next http.RoundTripper
}

func (g gated) RoundTrip(request *http.Request) (*http.Response, error) {
	if g.gate.shut.Load() {
		return nil, errors.New("the API server is away")
	}
	return g.next.RoundTrip(request)
}

// site is what the replicas of one test share: an API server with the
// packaged window kind and writer policy, the serving pair and the images.
type site struct {
	admin              client.Client
	access             *rest.Config
	dir, root          string
	cert, key          string
	loader, token      string
	installer, another string
	installerDigest    string
	loaderDigest       string
	next               atomic.Int32
}

func startSite(t *testing.T) *site {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	environment := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{Paths: []string{filepath.Join(windowsComponent, "crd.yaml")}, ErrorIfPathMissing: true}}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme, err := apistore.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	if err := admissionregistrationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	admin, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	s := &site{admin: admin, access: rest.CopyConfig(config), dir: t.TempDir()}
	s.access.Impersonate = rest.ImpersonationConfig{UserName: endpointUsername, Groups: []string{"system:masters"}}
	data, err := os.ReadFile(filepath.Join(windowsComponent, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, document := range bytes.Split(data, []byte("\n---\n")) {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal(document, &meta); err != nil {
			t.Fatal(err)
		}
		var object client.Object = &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if meta.Kind == "ValidatingAdmissionPolicyBinding" {
			object = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		}
		if err := yaml.UnmarshalStrict(document, object); err != nil {
			t.Fatal(err)
		}
		if err := admin.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
	}
	// The replicas write as the one username the packaged policy admits, so
	// the test holds whether or not the policy has engaged yet.
	p := issue(t, s.dir)
	s.root, s.cert, s.key = p.root, p.cert, p.key
	s.loader, s.token = filepath.Join(s.dir, "ipxe.efi"), filepath.Join(s.dir, "token")
	for file, content := range map[string]string{s.loader: "synthetic loader", s.token: strings.Repeat("t", 40)} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.loaderDigest = "sha256:" + hexSum("synthetic loader")
	s.installer, s.installerDigest = s.image(t, "installer")
	s.another, _ = s.image(t, "another")
	return s
}

// image writes a synthetic installer image and returns its directory and
// its digest.
func (s *site) image(t *testing.T, name string) (string, string) {
	t.Helper()
	dir := filepath.Join(s.dir, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sums := hexSum("kernel "+name) + "  " + httpsboot.InstallerKernelFile + "\n" + hexSum("initrd "+name) + "  " + httpsboot.InstallerInitrdFile + "\n"
	for file, content := range map[string]string{httpsboot.InstallerKernelFile: "kernel " + name, httpsboot.InstallerInitrdFile: "initrd " + name, httpsboot.InstallerSumsFile: sums} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, "sha256:" + hexSum(sums)
}

// namespace creates an empty namespace for one test's windows.
func (s *site) namespace(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("boot-windows-%d", s.next.Add(1))
	if err := s.admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"boot.fleet.datumapis.com/window-store": "true"}}}); err != nil {
		t.Fatal(err)
	}
	return name
}

func wait(t *testing.T, what string, done func() bool, replicas ...*replica) {
	t.Helper()
	if err := waitFor(30*time.Second, what, done, replicas...); err != nil {
		t.Fatal(err)
	}
}

func waitFor(limit time.Duration, what string, done func() bool, replicas ...*replica) error {
	deadline := time.Now().Add(limit)
	for !done() {
		for _, r := range replicas {
			if !r.stopped && r.exited() {
				return fmt.Errorf("a replica exited while the test waited for %s\n%s", what, states(replicas))
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s\n%s", what, states(replicas))
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func states(replicas []*replica) string {
	var report strings.Builder
	for _, r := range replicas {
		state := "still runs"
		if r.exited() {
			state = fmt.Sprintf("exited with %v", r.err)
		}
		fmt.Fprintf(&report, "the replica %s %s and reads as ready: %t\n%s\n", r.name, state, r.ready(), r.out.String())
	}
	return report.String()
}

func holdPort(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// replica is one endpoint process: the binary's own serve, with its own
// listeners, its own health file and its own cache of the windows.
type replica struct {
	t              *testing.T
	name           string
	boot, evidence string
	listener       net.Listener
	health         string
	gate           *gate
	out            *lockedBuffer
	cancel         context.CancelFunc
	done           chan struct{}
	err            error
	stopped        bool
	worker         *httpsboot.EvidenceClient
	server         *http.Client
}

// start runs a replica over namespace that serves image. It does not wait
// for the replica to be ready.
func (s *site) start(t *testing.T, name, namespace, image string, g *gate, settings ...string) *replica {
	t.Helper()
	boot, evidence := holdPort(t), holdPort(t)
	r := &replica{t: t, name: name, boot: boot.Addr().String(), evidence: evidence.Addr().String(), listener: boot, health: filepath.Join(s.dir, name+"-"+namespace+".health"), gate: g, out: &lockedBuffer{}, done: make(chan struct{})}
	c, err := parseFlags(append([]string{"-loader=" + s.loader, "-root=" + s.root, "-boot-address=" + rolloutAddress, "-tls-cert=" + s.cert, "-tls-key=" + s.key,
		"-listen=" + r.boot, "-evidence-listen=" + r.evidence, "-evidence-token-file=" + s.token, "-health-file=" + r.health, "-health-interval=200ms",
		"-installer-dir=" + image, "-burnin-dir=", "-windows-namespace=" + namespace, "-shutdown-delay=100ms", "-shutdown-timeout=10s",
		// A test asks more often than a server, so only the test of the
		// budgets keeps them.
		"-fresh-reads-per-second=1000", "-fresh-reads-burst=1000", "-probe-reads-per-second=1000", "-probe-reads-burst=1000"}, settings...), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	c.bind = func(_, address string) (net.Listener, error) {
		return map[string]net.Listener{r.boot: boot, r.evidence: evidence}[address], nil
	}
	access := rest.CopyConfig(s.access)
	if g != nil {
		access.Wrap(func(next http.RoundTripper) http.RoundTripper { return gated{gate: g, next: next} })
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() {
		defer close(r.done)
		r.err = serve(ctx, c, func() (*rest.Config, error) { return access, nil }, newEncoder(r.out))
	}()
	t.Cleanup(func() {
		if !r.stopped {
			r.stop()
		}
	})
	root, err := os.ReadFile(s.root)
	if err != nil {
		t.Fatal(err)
	}
	if r.worker, err = httpsboot.NewEvidenceClient("https://"+r.evidence, netip.MustParseAddr(rolloutAddress), root, s.token, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	roots, err := httpsboot.RootPool(root)
	if err != nil {
		t.Fatal(err)
	}
	// The server's requests: no connection is kept, as a rebooting server
	// keeps none.
	r.server = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: rolloutAddress}}}
	wait(t, "the replica to listen", func() bool { return strings.Contains(r.out.String(), `"event":"serving"`) }, r)
	return r
}

func (r *replica) exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *replica) listens() bool {
	return r.listener.(*net.TCPListener).SetDeadline(time.Time{}) == nil
}

func (r *replica) ready() bool {
	return probe([]string{"-health-file", r.health}, time.Now()) == nil
}

func (r *replica) live() bool {
	return probe([]string{"-live", "-health-file", r.health}, time.Now()) == nil
}

// stop tells the replica to stop, as the kubelet does, and waits for it.
func (r *replica) stop() {
	r.t.Helper()
	r.stopped = true
	r.cancel()
	select {
	case <-r.done:
		if r.err != nil {
			r.t.Errorf("the replica stopped with %v\n%s", r.err, r.out.String())
		}
	case <-time.After(30 * time.Second):
		r.t.Fatalf("the replica did not stop\n%s", r.out.String())
	}
}

// ask makes one request of the server's to the replica's boot listener.
func (r *replica) ask(method, path string, body []byte) (int, []byte) {
	r.t.Helper()
	request, err := http.NewRequest(method, "https://"+r.boot+path, bytes.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	response, err := r.server.Do(request)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return response.StatusCode, data
}

// settled makes the server's request until the replica answers it with
// something other than 503, as the loader, the installer and the installed
// system do, and fails unless that answer is want. A replica that has not
// seen what another one wrote may answer 503. It may answer nothing else in
// place of want.
func (r *replica) settled(what, method, path string, body []byte, want int) []byte {
	r.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, data := r.ask(method, path, body)
		switch {
		case code == want:
			return data
		case code != http.StatusServiceUnavailable:
			r.t.Fatalf("%s was answered %d %s, want %d or a 503\n%s", what, code, data, want, r.out.String())
		case time.Now().After(deadline):
			r.t.Fatalf("%s was answered 503 for 30 seconds\n%s", what, r.out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// retried makes a call of the worker's until the endpoint is available, as
// the worker does.
func retried[T any](t *testing.T, what string, call func() (T, error)) T {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		value, err := call()
		switch {
		case err == nil:
			return value
		case !errors.Is(err, httpsboot.ErrEndpointUnavailable):
			t.Fatalf("%s: %v", what, err)
		case time.Now().After(deadline):
			t.Fatalf("%s: unavailable for 30 seconds: %v", what, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *site) request(operation, mac string) httpsboot.OpenRequest {
	now := time.Now()
	key := httpsboot.WindowKey(operation)
	root, _ := os.ReadFile(s.root)
	return httpsboot.OpenRequest{Device: "default/server-example", Operation: operation, Fence: 7, MACs: []string{mac}, LoaderDigest: s.loaderDigest, InstallerDigest: s.installerDigest, RequireDiskBoot: true,
		FetchExpires: now.Add(httpsboot.InstallFetchWindow), ReportExpires: now.Add(time.Hour),
		Config: httpsboot.InstallConfig{Version: httpsboot.InstallConfigVersion, Operation: key, SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
			TargetDisk: httpsboot.TargetDiskConfig{Serial: "S5XXNA0R123456", MinBytes: httpsboot.DefaultMinDiskBytes},
			Image:      httpsboot.ImageConfig{URL: "https://images.example.com/os/example.raw", Digest: "sha256:" + strings.Repeat("d", 64)},
			Report:     httpsboot.ReportConfig{URL: httpsboot.ReportURL(netip.MustParseAddr(rolloutAddress), key), Token: hexSum("token")}, TrustPEM: string(root)}}
}

func (s *site) window(t *testing.T, namespace, key string) *bootv1.BootWindow {
	t.Helper()
	var object bootv1.BootWindow
	if err := s.admin.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: key}, &object); err != nil {
		t.Fatal(err)
	}
	return &object
}

// rolledInstall runs one install over two replicas. The first opens the
// window and is told to stop, before the server fetched the loader or after
// it. The second, which never saw the open, serves everything else.
func rolledInstall(t *testing.T, s *site, loaderFromFirst bool) {
	ctx := context.Background()
	namespace := s.namespace(t)
	first, second := s.start(t, "first", namespace, s.installer, nil), s.start(t, "second", namespace, s.installer, nil)
	wait(t, "both replicas to be ready", func() bool { return first.ready() && second.ready() }, first, second)

	const operation = "deviceinstallation.server-example-install-abcde.7"
	key := httpsboot.WindowKey(operation)
	request := s.request(operation, rolloutMAC)
	opened, err := first.worker.OpenWindow(ctx, key, request)
	if err != nil {
		t.Fatal(err)
	}
	if loaderFromFirst {
		if got := first.settled("the loader", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != "synthetic loader" {
			t.Fatalf("the loader's bytes: %q", got)
		}
	}

	// The rollout replaces the replica that opened the window.
	first.stop()
	if !strings.Contains(first.out.String(), `"event":"stopping"`) || strings.Contains(first.out.String(), `"event":"requests-cut"`) {
		t.Fatalf("the first replica did not stop in order:\n%s", first.out.String())
	}
	if first.listens() {
		t.Fatal("the stopped replica still listens")
	}
	if first.ready() {
		t.Fatal("the stopped replica still reads as ready")
	}

	if !loaderFromFirst {
		if got := second.settled("the loader", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != "synthetic loader" {
			t.Fatalf("the loader's bytes: %q", got)
		}
	}
	script := second.settled("the next script", http.MethodGet, httpsboot.NextPath(rolloutMAC), nil, http.StatusOK)
	match := scriptCapability.FindSubmatch(script)
	if match == nil {
		t.Fatalf("the next script names no capability: %q", script)
	}
	capability := string(match[1])
	if got := second.settled("the kernel", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowKernel), nil, http.StatusOK); string(got) != "kernel installer" {
		t.Fatalf("the kernel's bytes: %q", got)
	}
	if got := second.settled("the initrd", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowInitrd), nil, http.StatusOK); string(got) != "initrd installer" {
		t.Fatalf("the initrd's bytes: %q", got)
	}
	config := second.settled("the config", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), nil, http.StatusOK)
	if !bytes.Contains(config, []byte(request.Config.Report.Token)) {
		t.Fatal("the served config does not carry the report token")
	}
	// An installer that lost the answer asks again and is served the same
	// config, until its first status says it began.
	if again := second.settled("the config asked for again", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), nil, http.StatusOK); !bytes.Equal(again, config) {
		t.Fatal("the config asked for again is another config")
	}
	for _, state := range []string{`{"state":"started"}`, `{"state":"written"}`} {
		second.settled("the installer status "+state, http.MethodPost, httpsboot.WindowPath(capability, httpsboot.WindowStatusFile), []byte(state), http.StatusNoContent)
	}
	second.settled("the config after the installer began", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), nil, http.StatusGone)
	report, err := json.Marshal(httpsboot.InstallReport{Token: request.Config.Report.Token, SystemUUID: request.Config.SystemUUID, RootDiskSerial: request.Config.TargetDisk.Serial,
		ImageDigest: request.Config.Image.Digest, BootMode: httpsboot.BootModeUEFI, BootID: "0b5a6c1e-2f3d-4e5f-8a9b-0c1d2e3f4a5b"})
	if err != nil {
		t.Fatal(err)
	}
	second.settled("a report before the disk boot", http.MethodPost, httpsboot.ReportPath(key), report, http.StatusTooEarly)

	// The worker, which opened the window at the first replica, reads it at
	// the second and finds the window it opened.
	status := retried(t, "the worker's read", func() (httpsboot.WindowStatus, error) {
		status, found, err := second.worker.Window(ctx, key)
		if err == nil && !found {
			err = errors.New("the second replica answered that there is no window")
		}
		return status, err
	})
	if status.BootSecretSHA256 != opened.BootSecretSHA256 || status.Operation != operation || status.Fence != request.Fence || !status.Served.Loader || !status.Served.Config || status.Installer.State != httpsboot.InstallerWritten {
		t.Fatalf("the window the second replica reads: %+v", status)
	}
	owner := httpsboot.DiskBootConfirmation{Operation: operation, Fence: request.Fence, BootSecretSHA256: opened.BootSecretSHA256}
	retried(t, "the disk boot confirmation", func() (struct{}, error) { return struct{}{}, second.worker.ConfirmDiskBoot(ctx, key, owner) })
	second.settled("the report", http.MethodPost, httpsboot.ReportPath(key), report, http.StatusOK)
	retried(t, "the close", func() (struct{}, error) { return struct{}{}, second.worker.CloseOwnedWindow(ctx, key, owner) })

	object := s.window(t, namespace, key)
	if status := object.Status; status.Served != (bootv1.Served{Loader: true, LoaderDigest: s.loaderDigest, Script: true, Vmlinuz: true, Initrd: true, Config: true}) || !status.ConfigTaken ||
		status.Report == nil || status.Report.RootDiskSerial != request.Config.TargetDisk.Serial || !status.Closed || status.Rejected != 0 {
		t.Fatalf("the window after the install: %+v", status)
	}
}

func TestRollout(t *testing.T) {
	s := startSite(t)

	// An install outlives the replica that opened its window.
	t.Run("the opening replica stops after the loader fetch", func(t *testing.T) { rolledInstall(t, s, true) })
	t.Run("the opening replica stops before the loader fetch", func(t *testing.T) { rolledInstall(t, s, false) })
	t.Run("an open during a rollout to another image", func(t *testing.T) { openAcrossImages(t, s) })
	t.Run("a rollout to the next generation of boot files", func(t *testing.T) { rolledAcrossGenerations(t, s) })
	t.Run("a site worker ahead of a replica not yet replaced", func(t *testing.T) { workerAheadOfAReplica(t, s) })
	t.Run("a stopping replica serves while it is unready", func(t *testing.T) { stoppingServes(t, s) })
	t.Run("a download cut by a stopping replica is fetched again", func(t *testing.T) { cutDownload(t, s) })

	// A replica that cannot reach the API server listens, is live and is not
	// ready, and answers 503. It answers 404 to nothing: it does not know
	// what windows are open. When the API server is back it loads the
	// windows, turns ready and serves a window another replica opened.
	t.Run("a replica started while the API server is away", func(t *testing.T) {
		ctx := context.Background()
		namespace := s.namespace(t)
		opener := s.start(t, "opener", namespace, s.installer, nil)
		wait(t, "the opener to be ready", opener.ready, opener)
		const operation = "deviceinstallation.server-example-install-fghij.7"
		key := httpsboot.WindowKey(operation)
		another := s.request("deviceinstallation.other.1", "02:00:00:00:00:02")
		another.Device = "default/server-other"
		opened, err := opener.worker.OpenWindow(ctx, key, s.request(operation, rolloutMAC))
		if err != nil {
			t.Fatal(err)
		}

		away := &gate{}
		away.shut.Store(true)
		late := s.start(t, "late", namespace, s.installer, away)
		wait(t, "the late replica to be live", late.live, late)
		for range 5 {
			if late.ready() {
				t.Fatal("a replica that never loaded its windows reads as ready")
			}
			for what, path := range map[string]string{"the loader": httpsboot.BootSecretPath(opened.BootSecret), "the next script": httpsboot.NextPath(rolloutMAC),
				"the script of an unknown server": httpsboot.NextPath("02:00:00:00:00:99"), "a file of an unknown window": httpsboot.WindowPath(strings.Repeat("0", 64), httpsboot.WindowKernel)} {
				if code, body := late.ask(http.MethodGet, path, nil); code != http.StatusServiceUnavailable {
					t.Fatalf("%s was answered %d %s by a replica that has loaded nothing", what, code, body)
				}
			}
			if _, _, err := late.worker.Window(ctx, key); !errors.Is(err, httpsboot.ErrEndpointUnavailable) {
				t.Fatalf("the worker's read at a replica that has loaded nothing: %v", err)
			}
			if _, err := late.worker.OpenWindow(ctx, httpsboot.WindowKey("deviceinstallation.other.1"), another); !errors.Is(err, httpsboot.ErrEndpointUnavailable) {
				t.Fatalf("an open at a replica that has loaded nothing: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !late.live() {
			t.Fatal("a replica that cannot reach the API server is not live")
		}

		// A load must fail before the gate opens, or none ever does.
		wait(t, "the failed load to be logged", func() bool {
			return strings.Contains(late.out.String(), "the windows could not be loaded from the API server")
		}, late)
		away.shut.Store(false)
		wait(t, "the late replica to be ready", late.ready, late)
		// The replica turns ready and then writes the event, so the event
		// is waited for, not read the moment the probe passes.
		wait(t, "the event for the loaded windows", func() bool {
			return strings.Contains(late.out.String(), `"event":"windows-loaded"`)
		}, late)
		for _, want := range []string{`"logger":"boot-window-store"`, "the API server is away", "loaded from the API server after failed attempts"} {
			if !strings.Contains(late.out.String(), want) {
				t.Fatalf("the late replica's output lacks %q:\n%s", want, late.out.String())
			}
		}
		if got := late.settled("the loader", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != "synthetic loader" {
			t.Fatalf("the loader's bytes: %q", got)
		}
		late.settled("the script of an unknown server", http.MethodGet, httpsboot.NextPath("02:00:00:00:00:99"), nil, http.StatusNotFound)
	})

	// The API server goes away under a ready replica. What the replica can no
	// longer be sure of it answers 503, it stays live, and it answers again
	// when the API server is back.
	t.Run("the API server goes away and comes back", func(t *testing.T) {
		ctx := context.Background()
		namespace := s.namespace(t)
		outage := &gate{}
		r := s.start(t, "outage", namespace, s.installer, outage)
		wait(t, "the replica to be ready", r.ready, r)
		const operation = "deviceinstallation.server-example-install-klmno.7"
		key := httpsboot.WindowKey(operation)
		another := s.request("deviceinstallation.other.1", "02:00:00:00:00:02")
		another.Device = "default/server-other"
		opened, err := r.worker.OpenWindow(ctx, key, s.request(operation, rolloutMAC))
		if err != nil {
			t.Fatal(err)
		}

		outage.shut.Store(true)
		for what, path := range map[string]string{"the script of an unknown server": httpsboot.NextPath("02:00:00:00:00:99"), "a file of an unknown window": httpsboot.WindowPath(strings.Repeat("0", 64), httpsboot.WindowKernel),
			"an unknown boot secret": httpsboot.BootSecretPath(strings.Repeat("a", len(opened.BootSecret)))} {
			if code, body := r.ask(http.MethodGet, path, nil); code != http.StatusServiceUnavailable {
				t.Fatalf("%s was answered %d %s while the API server was away", what, code, body)
			}
		}
		// A request for the open window is served from what the replica
		// holds or answered 503. It is never refused.
		if code, body := r.ask(http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil); code != http.StatusServiceUnavailable && code != http.StatusOK {
			t.Fatalf("the loader was answered %d %s while the API server was away", code, body)
		}
		if _, found, err := r.worker.Window(ctx, httpsboot.WindowKey("deviceinstallation.other.1")); !errors.Is(err, httpsboot.ErrEndpointUnavailable) {
			t.Fatalf("the worker's read of a window the replica does not hold, while the API server was away: found %v, %v", found, err)
		}
		if _, err := r.worker.OpenWindow(ctx, httpsboot.WindowKey("deviceinstallation.other.1"), another); !errors.Is(err, httpsboot.ErrEndpointUnavailable) {
			t.Fatalf("an open while the API server was away: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
		if !r.live() {
			t.Fatal("a replica that lost the API server is not live")
		}

		outage.shut.Store(false)
		if got := r.settled("the loader", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != "synthetic loader" {
			t.Fatalf("the loader's bytes: %q", got)
		}
		script := r.settled("the next script", http.MethodGet, httpsboot.NextPath(rolloutMAC), nil, http.StatusOK)
		if !scriptCapability.Match(script) {
			t.Fatalf("the next script names no capability: %q", script)
		}
		r.settled("the script of an unknown server", http.MethodGet, httpsboot.NextPath("02:00:00:00:00:99"), nil, http.StatusNotFound)
		other := retried(t, "an open once the API server is back", func() (httpsboot.OpenedWindow, error) {
			return r.worker.OpenWindow(ctx, httpsboot.WindowKey("deviceinstallation.other.1"), another)
		})
		if other.BootSecret == "" || other.BootSecret == opened.BootSecret {
			t.Fatal("the open after the outage returned no window of its own")
		}
	})

	// During a rollout to another image, the new replica does not serve the
	// script, the kernel, the initrd or the config of a window that names
	// the old image: the server would boot an installer the window does not
	// name. It answers 503, and the old replica serves them.
	t.Run("a replica with another image", func(t *testing.T) {
		ctx := context.Background()
		namespace := s.namespace(t)
		old, replacement := s.start(t, "old", namespace, s.installer, nil), s.start(t, "new", namespace, s.another, nil)
		wait(t, "both replicas to be ready", func() bool { return old.ready() && replacement.ready() }, old, replacement)
		const operation = "deviceinstallation.server-example-install-pqrst.7"
		key := httpsboot.WindowKey(operation)
		opened, err := old.worker.OpenWindow(ctx, key, s.request(operation, rolloutMAC))
		if err != nil {
			t.Fatal(err)
		}
		if got := replacement.settled("the loader", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != "synthetic loader" {
			t.Fatalf("the loader's bytes: %q", got)
		}
		wait(t, "the new replica to see the window", func() bool {
			_, found, err := replacement.worker.Window(ctx, key)
			return err == nil && found
		}, old, replacement)
		for range 3 {
			if code, body := replacement.ask(http.MethodGet, httpsboot.NextPath(rolloutMAC), nil); code != http.StatusServiceUnavailable {
				t.Fatalf("a replica with another image answered the script %d %s", code, body)
			}
		}
		script := old.settled("the next script", http.MethodGet, httpsboot.NextPath(rolloutMAC), nil, http.StatusOK)
		match := scriptCapability.FindSubmatch(script)
		if match == nil {
			t.Fatalf("the next script names no capability: %q", script)
		}
		for _, file := range []string{httpsboot.WindowKernel, httpsboot.WindowInitrd, httpsboot.WindowConfig} {
			for range 3 {
				if code, body := replacement.ask(http.MethodGet, httpsboot.WindowPath(string(match[1]), file), nil); code != http.StatusServiceUnavailable {
					t.Fatalf("a replica with another image answered %s %d %s", file, code, body)
				}
			}
		}
		if got := old.settled("the kernel", http.MethodGet, httpsboot.WindowPath(string(match[1]), httpsboot.WindowKernel), nil, http.StatusOK); string(got) != "kernel installer" {
			t.Fatalf("the kernel's bytes: %q", got)
		}
		// The config was not spent by the replica that refused it.
		if config := old.settled("the config", http.MethodGet, httpsboot.WindowPath(string(match[1]), httpsboot.WindowConfig), nil, http.StatusOK); len(config) == 0 {
			t.Fatal("an empty config")
		}
	})
}
