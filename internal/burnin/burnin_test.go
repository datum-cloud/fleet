package burnin

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/protocoltest"
)

const (
	endpointIP = "192.0.2.10"
	testUUID   = "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021"
	bootMAC    = "02:00:00:00:00:01"
	evidence   = "0123456789abcdef0123456789abcdef"
	operation  = "default/server-example/burn-in/7"
)

func sum(data []byte) string { digest := sha256.Sum256(data); return hex.EncodeToString(digest[:]) }

// clock is the one clock of a test: the endpoint stamps with it and the
// workload sleeps on it. It moves only when a sleeper is let through.
type clock struct {
	mu    sync.Mutex
	now   time.Time
	ticks chan struct{}
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC), ticks: make(chan struct{})}
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *clock) Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ticks:
		c.mu.Lock()
		c.now = c.now.Add(d)
		c.mu.Unlock()
		return nil
	}
}

// step lets one sleeper through, or gives up once done closes.
func (c *clock) step(done <-chan struct{}) {
	select {
	case c.ticks <- struct{}{}:
	case <-done:
	}
}

// run lets a sleeper through every interval until done closes.
func (c *clock) run(done <-chan struct{}, interval time.Duration) {
	for {
		select {
		case <-done:
			return
		case <-time.After(interval):
			c.step(done)
		}
	}
}

type machine struct {
	mu        sync.Mutex
	affinity  []int
	pinErr    error
	allocErr  error
	pinned    []int
	allocated int64
	offs      int
	onOff     func()
}

func (m *machine) Affinity() ([]int, error) { return m.affinity, nil }

func (m *machine) Allocate(size int64) ([]byte, func(), error) {
	if m.allocErr != nil {
		return nil, nil, m.allocErr
	}
	m.mu.Lock()
	m.allocated += size
	m.mu.Unlock()
	return make([]byte, size), func() {}, nil
}

func (m *machine) Pin(cpu int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pinned = append(m.pinned, cpu)
	return m.pinErr
}

func (m *machine) PowerOff() error {
	m.mu.Lock()
	m.offs++
	m.mu.Unlock()
	m.onOff()
	return nil
}

func (m *machine) powerOffs() int { m.mu.Lock(); defer m.mu.Unlock(); return m.offs }

// recordingFS records every name opened through it.
type recordingFS struct {
	fs.FS
	mu     sync.Mutex
	opened []string
}

func (r *recordingFS) Open(name string) (fs.File, error) {
	r.mu.Lock()
	r.opened = append(r.opened, name)
	r.mu.Unlock()
	return r.FS.Open(name)
}

type posted struct {
	path string
	body string
	code int
}

// harness is a real boot endpoint with a burn-in image, one open and pinned
// burn-in window, and a workload wired to both.
type harness struct {
	t        *testing.T
	clock    *clock
	machine  *machine
	sys      *recordingFS
	runner   *Runner
	evidence http.Handler
	key      string
	cmdline  string
	ctx      context.Context
	done     chan struct{}

	mu sync.Mutex
	// answer, when it returns a non-zero code, answers a POST in the
	// endpoint's place.
	answer func(path string, body []byte) int
	posts  []posted
	// cutConfigs is how many more answers to a config fetch are cut part
	// way, after the endpoint served them. configs counts those fetches.
	cutConfigs, configs int
	// refusedConfigs is how many more config fetches are answered 503, as
	// an endpoint process that does not hold the window's image does.
	refusedConfigs int
	// requests is every request the endpoint was sent, as a protocol line.
	requests []string
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) { s.code = code; s.ResponseWriter.WriteHeader(code) }

func writeImage(t *testing.T, initrd string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "vmlinuz"), []byte("kernel "+initrd), 0o600)
	os.WriteFile(filepath.Join(dir, initrd), []byte("initrd "+initrd), 0o600)
	sums := sum([]byte("kernel "+initrd)) + "  vmlinuz\n" + sum([]byte("initrd "+initrd)) + "  " + initrd + "\n"
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o600)
	return dir, "sha256:" + sum([]byte(sums))
}

func newHarness(t *testing.T, durationSeconds int) *harness {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	at := time.Now()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"}, NotBefore: at.Add(-time.Hour), NotAfter: at.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "endpoint"}, NotBefore: at.Add(-time.Hour), NotAfter: at.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP(endpointIP)}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	rootPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	installerDir, installerDigest := writeImage(t, "installer.cpio.gz")
	installer, err := httpsboot.LoadInstaller(installerDir, installerDigest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(installer.Close)
	burnInDir, burnInDigest := writeImage(t, "burnin.cpio.gz")
	image, err := httpsboot.LoadBurnIn(burnInDir, burnInDigest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(image.Close)

	h := &harness{t: t, clock: newClock(), done: make(chan struct{})}
	loader := []byte("loader")
	server, err := httpsboot.NewServer(loader, "sha256:"+sum(loader), h.clock.Now, nil, httpsboot.WithInstalls(httpsboot.InstallOptions{
		BootAddress: netip.MustParseAddr(endpointIP), RootPEM: rootPEM, Installer: installer, BurnIn: image, MaxWindows: httpsboot.DefaultMaxWindows, Store: httpsboot.NewMemoryWindowStore()}))
	if err != nil {
		t.Fatal(err)
	}
	if h.evidence, err = server.EvidenceHandler([]byte(evidence)); err != nil {
		t.Fatal(err)
	}
	boot := server.BootHandler()
	listener := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(sent))
		h.mu.Lock()
		h.requests = append(h.requests, protocoltest.Request(t, r.Method, r.URL.Path, r.Header.Get("Content-Type"), sent))
		h.mu.Unlock()
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+httpsboot.WindowConfig) {
			h.mu.Lock()
			h.configs++
			refused := h.refusedConfigs > 0
			if refused {
				h.refusedConfigs--
			}
			cut := !refused && h.cutConfigs > 0
			if cut {
				h.cutConfigs--
			}
			h.mu.Unlock()
			if refused {
				w.Header().Set("Connection", "close")
				http.Error(w, "this endpoint process does not hold the window's boot image", http.StatusServiceUnavailable)
				return
			}
			if cut {
				// The endpoint serves the config, and the connection ends
				// before the whole answer is out.
				served := httptest.NewRecorder()
				boot.ServeHTTP(served, r)
				if served.Code != http.StatusOK {
					t.Errorf("the config that was to be cut was answered %d", served.Code)
				}
				w.Header().Set("Content-Length", strconv.Itoa(served.Body.Len()))
				w.Write(served.Body.Bytes()[:served.Body.Len()/2])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		if r.Method != http.MethodPost {
			boot.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		answer := h.answer
		h.mu.Unlock()
		code := 0
		if answer != nil {
			code = answer(r.URL.Path, body)
		}
		if code != 0 {
			w.WriteHeader(code)
		} else {
			recorder := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
			r.Body = io.NopCloser(bytes.NewReader(body))
			boot.ServeHTTP(recorder, r)
			code = recorder.code
		}
		h.mu.Lock()
		h.posts = append(h.posts, posted{path: r.URL.Path, body: string(body), code: code})
		h.mu.Unlock()
	}))
	listener.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	listener.StartTLS()
	t.Cleanup(listener.Close)
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, listener.Listener.Addr().String())
	}

	h.key = httpsboot.WindowKey(operation)
	now := h.clock.Now()
	request := httpsboot.OpenRequest{Device: "default/server-example", Operation: operation, Fence: 7, MACs: []string{bootMAC}, Kind: httpsboot.WindowKindBurnIn, LoaderDigest: "sha256:" + sum([]byte("loader")), ImageDigest: burnInDigest,
		FetchExpires: now.Add(httpsboot.InstallFetchWindow), ReportExpires: now.Add(httpsboot.MaxReportWindow),
		BurnIn: &httpsboot.BurnInConfig{Version: httpsboot.BurnInConfigVersion, Operation: h.key, SystemUUID: testUUID, DurationSeconds: durationSeconds,
			Report: httpsboot.ReportConfig{URL: httpsboot.ReportURL(netip.MustParseAddr(endpointIP), h.key), Token: strings.Repeat("7", 64)}, TrustPEM: string(rootPEM)}}
	body, _ := json.Marshal(request)
	opened := h.worker(http.MethodPut, httpsboot.EvidenceWindowPath(h.key), body)
	if opened.Code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.Code, opened.Body)
	}
	var window httpsboot.OpenedWindow
	json.Unmarshal(opened.Body.Bytes(), &window)

	client, err := endpointClient(rootPEM, dial)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		response, err := client.Get("https://" + endpointIP + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d", path, response.StatusCode)
		}
		return string(data)
	}
	get(httpsboot.BootSecretPath(window.BootSecret))
	script := get(httpsboot.NextPath(bootMAC))
	h.cmdline = regexp.MustCompile(`(?m)^kernel --timeout \d+ \S+ (.*) && goto kernel_loaded \|\|$`).FindStringSubmatch(script)[1]

	h.sys = &recordingFS{FS: fstest.MapFS{
		"sys/class/dmi/id/product_uuid": {Data: []byte(strings.ToUpper(testUUID) + "\n")},
		"proc/meminfo":                  {Data: []byte("MemTotal:       16384 kB\nMemAvailable:    8192 kB\n")},
		"sys/devices/system/cpu/online": {Data: []byte("0-1\n")},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.ctx = ctx
	h.machine = &machine{affinity: []int{0, 1}, onOff: cancel}
	h.runner = &Runner{Sys: h.sys, Machine: h.machine, BootRoot: rootPEM, Dial: dial, Now: h.clock.Now, Sleep: h.clock.Sleep}
	return h
}

func (h *harness) worker(method, path string, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+evidence)
	recorder := httptest.NewRecorder()
	h.evidence.ServeHTTP(recorder, request)
	return recorder
}

func (h *harness) status() httpsboot.WindowStatus {
	h.t.Helper()
	answer := h.worker(http.MethodGet, httpsboot.EvidenceWindowPath(h.key), nil)
	status, err := httpsboot.DecodeWindowStatus(answer.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return status
}

// start runs the workload and returns its result once it ends.
func (h *harness) start() <-chan error {
	out := make(chan error, 1)
	go func() {
		out <- h.runner.Run(h.ctx, h.cmdline)
		close(h.done)
	}()
	return out
}

// run runs the workload with the clock moving by itself.
func (h *harness) run() error {
	out := h.start()
	go h.clock.run(h.done, 20*time.Millisecond)
	return h.ended(out)
}

// ended is the workload's result. A workload that has not ended within
// thirty seconds of real time fails the test instead of hanging the package.
func (h *harness) ended(out <-chan error) error {
	h.t.Helper()
	select {
	case err := <-out:
		return err
	case <-time.After(30 * time.Second):
		h.t.Fatal("the workload did not end")
		return nil
	}
}

func (h *harness) posted() []posted {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.posts)
}

func (h *harness) reports() (reports []posted) {
	for _, post := range h.posted() {
		if strings.HasPrefix(post.path, httpsboot.ReportPrefix) {
			reports = append(reports, post)
		}
	}
	return reports
}

// states lists the distinct statuses the endpoint accepted, in order.
func (h *harness) states() (states []string) {
	for _, post := range h.posted() {
		if strings.HasPrefix(post.path, httpsboot.WindowPrefix) && post.code == http.StatusNoContent && (len(states) == 0 || states[len(states)-1] != post.body) {
			states = append(states, post.body)
		}
	}
	return states
}

func (h *harness) waitFor(what string, condition func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !condition(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (h *harness) running() bool {
	return slices.Contains(h.states(), `{"state":"running"}`)
}

func TestPatternsMatchTheReplacedWorkload(t *testing.T) {
	for n, mask := range []int{0x55, 0xaa} {
		chunk := make([]byte, 65536)
		for offset := range chunk {
			chunk[offset] = byte((offset ^ (offset >> 8) ^ mask) & 255)
		}
		block := bytes.Repeat(chunk, 16)
		if sum(block) != patternDigests[n] || !bytes.Equal(block, patterns[n].block) {
			t.Errorf("pattern %#x does not have the digest %s", mask, patternDigests[n])
		}
	}
}

func TestExerciseVerifiesEveryBlock(t *testing.T) {
	never, once := func() bool { return false }, func() bool { return true }
	memory := make([]byte, 3*blockBytes)
	if got := exercise(memory, once, never, nil); got != (result{passes: 1, intact: true, finished: true}) {
		t.Fatalf("a clean pass: %+v", got)
	}
	if !bytes.Equal(memory[2*blockBytes:], patterns[1].block) {
		t.Fatal("the last block does not hold the second pattern")
	}
	for block := 0; block < 3; block++ {
		for _, pass := range []int64{0, 2} {
			fills := int64(0)
			flip := func(_ int64, memory []byte) {
				if fills++; fills == 2*pass+2 {
					memory[block*blockBytes+4097] ^= 1
				}
			}
			calls := int64(0)
			expired := func() bool { calls++; return calls > pass }
			if got := exercise(memory, expired, never, flip); got != (result{passes: pass, finished: true}) {
				t.Errorf("one flipped bit in block %d of pass %d: %+v", block, pass, got)
			}
		}
	}
	if got := exercise(memory, never, once, nil); got.finished || got.intact {
		t.Fatalf("a stopped worker claimed a result: %+v", got)
	}
}

func TestRunPassesAndPowersOff(t *testing.T) {
	h := newHarness(t, 60)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if got := h.states(); !slices.Equal(got, []string{`{"state":"started"}`, `{"state":"running"}`}) {
		t.Fatalf("statuses: %v", got)
	}
	reports := h.reports()
	if len(reports) != 1 || reports[0].code != http.StatusOK {
		t.Fatalf("reports: %+v", reports)
	}
	status := h.status()
	verdict, err := status.VerifyBurnIn(httpsboot.BurnInExpectation{SystemUUID: testUUID, Duration: time.Minute, MinCPUs: 2, MinTestedBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if want := (httpsboot.BurnInVerdict{Result: httpsboot.BurnInPassed, SystemUUID: testUUID, CPUs: 2, TestedBytes: 4 << 20, Passes: verdict.Passes}); verdict != want || verdict.Passes < 1 {
		t.Fatalf("verdict: %+v", verdict)
	}
	if h.machine.powerOffs() != 1 || h.machine.allocated != 4<<20 || !slices.Equal(slices.Sorted(slices.Values(h.machine.pinned)), []int{0, 1}) {
		t.Fatalf("power-offs %d, allocated %d, pinned %v", h.machine.powerOffs(), h.machine.allocated, h.machine.pinned)
	}
	allowed := []string{"proc/meminfo", "sys/block", "sys/class", "sys/class/dmi/id/product_uuid", "sys/devices/system/cpu/online"}
	for _, name := range h.sys.opened {
		if !slices.Contains(allowed, name) {
			t.Errorf("the workload opened %s", name)
		}
	}
}

// A config whose answer is cut on the way was served: the endpoint marked it
// taken. The image fetches it again and is served it, as it has posted no
// status yet, and the run goes on.
func TestAConfigWhoseAnswerWasCutIsFetchedAgain(t *testing.T) {
	h := newHarness(t, 60)
	h.cutConfigs = 1
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	configs := h.configs
	h.mu.Unlock()
	if configs != 2 {
		t.Fatalf("the config was fetched %d times, want the cut answer and one more", configs)
	}
	if reports := h.reports(); len(reports) != 1 || reports[0].code != http.StatusOK {
		t.Fatalf("reports: %+v", reports)
	}
	if _, err := h.status().VerifyBurnIn(httpsboot.BurnInExpectation{SystemUUID: testUUID, Duration: time.Minute, MinCPUs: 2, MinTestedBytes: 4 << 20}); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptedMemoryFails(t *testing.T) {
	h := newHarness(t, 60)
	h.runner.tamper = func(cpu int, pass int64, memory []byte) {
		if cpu == 1 {
			memory[len(memory)-1] ^= 0x80
		}
	}
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	verdict, err := h.status().VerifyBurnIn(httpsboot.BurnInExpectation{SystemUUID: testUUID, Duration: time.Minute, MinCPUs: 2, MinTestedBytes: 4 << 20})
	if err != nil || verdict.Result != httpsboot.BurnInFailed || verdict.Code != CodeMemoryMismatch || verdict.Passes != 0 {
		t.Fatalf("verdict: %+v, %v", verdict, err)
	}
	if h.machine.powerOffs() != 1 {
		t.Fatalf("power-offs: %d", h.machine.powerOffs())
	}
}

func TestRefusalsPostFailedAndNoVerdict(t *testing.T) {
	for code, arrange := range map[string]func(*harness){
		CodeWrongServer: func(h *harness) {
			h.sys.FS.(fstest.MapFS)["sys/class/dmi/id/product_uuid"] = &fstest.MapFile{Data: []byte("00000000-0000-0000-0000-000000000001\n")}
		},
		CodeSystemUUID: func(h *harness) {
			h.sys.FS.(fstest.MapFS)["sys/class/dmi/id/product_uuid"] = &fstest.MapFile{Data: []byte("\n")}
		},
		CodeSysfsUnreadable: func(h *harness) { delete(h.sys.FS.(fstest.MapFS), "sys/class/dmi/id/product_uuid") },
		CodeDiskVisible: func(h *harness) {
			h.sys.FS.(fstest.MapFS)["sys/block/nvme0n1/size"] = &fstest.MapFile{Data: []byte("1\n")}
		},
		CodeCPUAffinity: func(h *harness) {
			h.machine.affinity = []int{0}
		},
		CodeMeminfo: func(h *harness) { delete(h.sys.FS.(fstest.MapFS), "proc/meminfo") },
		CodeMeminfo + " ": func(h *harness) {
			h.sys.FS.(fstest.MapFS)["proc/meminfo"] = &fstest.MapFile{Data: []byte("MemTotal:    4096 kB\n")}
		},
		CodeNoMemory: func(h *harness) {
			h.sys.FS.(fstest.MapFS)["proc/meminfo"] = &fstest.MapFile{Data: []byte("MemAvailable:    4095 kB\n")}
		},
	} {
		t.Run(code, func(t *testing.T) {
			code := strings.TrimSpace(code)
			h := newHarness(t, 60)
			arrange(h)
			err := h.run()
			var refused *refusal
			if !errors.As(err, &refused) || refused.code != code {
				t.Fatalf("refusal: %v", err)
			}
			if got := h.states(); !slices.Equal(got, []string{`{"state":"started"}`, `{"state":"failed","code":"` + code + `"}`}) {
				t.Fatalf("statuses: %v", got)
			}
			status := h.status()
			if len(h.reports()) != 0 || status.BurnIn.Report != nil || status.BurnIn.RunStartedAt != nil || h.machine.powerOffs() != 1 || len(h.machine.pinned) != 0 {
				t.Fatalf("reports %v, status %+v, power-offs %d, pinned %v", h.reports(), status.BurnIn, h.machine.powerOffs(), h.machine.pinned)
			}
		})
	}
}

func TestRefusesWhenAThreadCannotBePinnedOrMemoryMapped(t *testing.T) {
	for code, arrange := range map[string]func(*machine){
		CodeCPUPinFailed: func(m *machine) { m.pinErr = errors.New("EINVAL") },
		CodeUnmappable:   func(m *machine) { m.allocErr = errors.New("ENOMEM") },
	} {
		h := newHarness(t, 60)
		arrange(h.machine)
		err := h.run()
		var refused *refusal
		if !errors.As(err, &refused) || refused.code != code || len(h.reports()) != 0 || h.running() {
			t.Fatalf("%s: %v, reports %v, statuses %v", code, err, h.reports(), h.states())
		}
	}
}

func TestRefusesAConfigThatTrustsAnotherRoot(t *testing.T) {
	h := newHarness(t, 60)
	other := newHarness(t, 60)
	_, _, _, release, err := h.runner.prepare(httpsboot.BurnInConfig{SystemUUID: testUUID, TrustPEM: string(other.runner.BootRoot)})
	release()
	var refused *refusal
	if !errors.As(err, &refused) || refused.code != CodeTrustMismatch || h.machine.allocated != 0 {
		t.Fatalf("refusal: %v", err)
	}
}

func TestAClosedWindowStopsTheRunAtItsNextHeartbeat(t *testing.T) {
	h := newHarness(t, 1800)
	out := h.start()
	h.waitFor("running", h.running)
	if closed := h.worker(http.MethodPost, httpsboot.EvidenceWindowClosePath(h.key), nil); closed.Code != http.StatusNoContent {
		t.Fatalf("close: %d", closed.Code)
	}
	h.clock.step(h.done)
	if err := h.ended(out); !errors.Is(err, ErrWindowGone) {
		t.Fatalf("run: %v", err)
	}
	if len(h.reports()) != 0 || h.machine.powerOffs() != 1 || h.clock.Now().Sub(newClock().Now()) != httpsboot.BurnInHeartbeatInterval {
		t.Fatalf("reports %v, power-offs %d, clock %s", h.reports(), h.machine.powerOffs(), h.clock.Now())
	}
}

func TestAConflictStopsTheRunAtItsNextHeartbeat(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusConflict} {
		h := newHarness(t, 1800)
		out := h.start()
		h.waitFor("running", h.running)
		h.mu.Lock()
		h.answer = func(string, []byte) int { return code }
		h.mu.Unlock()
		h.clock.step(h.done)
		if err := h.ended(out); !errors.Is(err, ErrWindowGone) || len(h.reports()) != 0 || h.machine.powerOffs() != 1 {
			t.Fatalf("%d: %v, reports %v, power-offs %d", code, err, h.reports(), h.machine.powerOffs())
		}
	}
}

func TestAnUnansweredHeartbeatDoesNotStopTheRun(t *testing.T) {
	h := newHarness(t, 120)
	h.mu.Lock()
	h.answer = func(path string, body []byte) int {
		if h.running() && strings.HasPrefix(path, httpsboot.WindowPrefix) {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	h.mu.Unlock()
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if verdict, err := h.status().VerifyBurnIn(httpsboot.BurnInExpectation{SystemUUID: testUUID, Duration: 2 * time.Minute, MinCPUs: 2, MinTestedBytes: 4 << 20}); err != nil || verdict.Result != httpsboot.BurnInPassed {
		t.Fatalf("verdict: %+v, %v", verdict, err)
	}
}

func TestNoWorkloadRunsUntilTheEndpointHasSeenItRunning(t *testing.T) {
	h := newHarness(t, 60)
	var passes atomic.Int64
	h.runner.tamper = func(int, int64, []byte) { passes.Add(1) }
	h.mu.Lock()
	h.answer = func(path string, body []byte) int {
		if strings.Contains(string(body), httpsboot.BurnInRunning) {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	h.mu.Unlock()
	if err := h.run(); err == nil {
		t.Fatal("the run went on without the endpoint seeing it running")
	}
	status := h.status()
	if passes.Load() != 0 || len(h.reports()) != 0 || status.BurnIn.RunStartedAt != nil || h.machine.powerOffs() != 1 {
		t.Fatalf("passes %d, reports %v, status %+v, power-offs %d", passes.Load(), h.reports(), status.BurnIn, h.machine.powerOffs())
	}
}

func TestAWorkerThatDiesLeavesNoVerdict(t *testing.T) {
	h := newHarness(t, 60)
	h.runner.tamper = func(cpu int, pass int64, memory []byte) {
		if cpu == 0 {
			panic("killed")
		}
	}
	err := h.run()
	if !errors.Is(err, ErrWorkerDied) {
		t.Fatalf("run: %v", err)
	}
	status := h.status()
	if len(h.reports()) != 0 || status.BurnIn.Report != nil || status.BurnIn.State != httpsboot.BurnInRunning || h.machine.powerOffs() != 1 {
		t.Fatalf("reports %v, status %+v, power-offs %d", h.reports(), status.BurnIn, h.machine.powerOffs())
	}
	for _, post := range h.posted() {
		if strings.Contains(post.body, httpsboot.InstallerFailed) {
			t.Fatalf("a dead worker was posted as a failure: %+v", post)
		}
	}
}

func TestTheWorkloadRunsForItsDurationOnItsOwnClock(t *testing.T) {
	h := newHarness(t, 180)
	began := h.clock.Now()
	out := h.start()
	h.waitFor("running", h.running)
	for minute := 1; minute <= 2; minute++ {
		h.clock.step(h.done)
		h.waitFor("the heartbeat", func() bool { return len(h.posted()) == 2+minute })
		time.Sleep(50 * time.Millisecond)
		if len(h.reports()) != 0 {
			t.Fatalf("a verdict after %d of 3 minutes", minute)
		}
	}
	h.clock.step(h.done)
	if err := h.ended(out); err != nil {
		t.Fatal(err)
	}
	status := h.status()
	if _, err := status.VerifyBurnIn(httpsboot.BurnInExpectation{SystemUUID: testUUID, Duration: 3 * time.Minute, MinCPUs: 2, MinTestedBytes: 4 << 20}); err != nil {
		t.Fatal(err)
	}
	if elapsed := status.BurnIn.ReportReceivedAt.Sub(*status.BurnIn.RunStartedAt); elapsed != 3*time.Minute || !status.BurnIn.RunStartedAt.Equal(began) {
		t.Fatalf("the endpoint saw the run last %s from %s", elapsed, status.BurnIn.RunStartedAt)
	}
}

func TestAHungRunPowersOffAtItsSelfDeadline(t *testing.T) {
	h := newHarness(t, 60)
	h.runner.tamper = func(int, int64, []byte) { <-h.ctx.Done() }
	out := h.start()
	h.waitFor("running", h.running)
	go h.clock.run(h.done, time.Millisecond)
	if err := h.ended(out); !errors.Is(err, ErrSelfDeadline) {
		t.Fatalf("run: %v", err)
	}
	if elapsed := h.clock.Now().Sub(newClock().Now()); elapsed != time.Minute+httpsboot.BurnInSelfDeadlineMargin || len(h.reports()) != 0 || h.machine.powerOffs() != 1 {
		t.Fatalf("stopped after %s, reports %v, power-offs %d", elapsed, h.reports(), h.machine.powerOffs())
	}
}

func TestTheVerdictIsRetriedThenGivenUp(t *testing.T) {
	h := newHarness(t, 60)
	refusals := 2
	h.mu.Lock()
	h.answer = func(path string, body []byte) int {
		if strings.HasPrefix(path, httpsboot.ReportPrefix) && refusals > 0 {
			refusals--
			return http.StatusServiceUnavailable
		}
		return 0
	}
	h.mu.Unlock()
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	reports := h.reports()
	if len(reports) != 3 || reports[2].code != http.StatusOK || reports[0].body != reports[2].body {
		t.Fatalf("reports: %+v", reports)
	}

	h = newHarness(t, 60)
	h.mu.Lock()
	h.answer = func(path string, body []byte) int {
		if strings.HasPrefix(path, httpsboot.ReportPrefix) {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	h.mu.Unlock()
	finished := h.clock.Now()
	err := h.run()
	if err == nil || !strings.Contains(err.Error(), "gave up") || h.machine.powerOffs() != 1 {
		t.Fatalf("run: %v", err)
	}
	workload := h.clock.Now().Sub(finished) - httpsboot.BurnInReportRetryLimit
	if tries := len(h.reports()); tries != 41 || workload < time.Minute || workload%httpsboot.BurnInHeartbeatInterval != 0 {
		t.Fatalf("%d tries, and %s on the clock beyond the retry limit", tries, workload)
	}
	if h.status().BurnIn.Report != nil {
		t.Fatal("a verdict the endpoint never took is in its status")
	}
}

func TestARefusedVerdictIsFinal(t *testing.T) {
	h := newHarness(t, 60)
	h.mu.Lock()
	h.answer = func(path string, body []byte) int {
		if strings.HasPrefix(path, httpsboot.ReportPrefix) {
			return http.StatusForbidden
		}
		return 0
	}
	h.mu.Unlock()
	if err := h.run(); err == nil || len(h.reports()) != 1 || h.machine.powerOffs() != 1 {
		t.Fatalf("run: %v, reports %v", err, h.reports())
	}
}

func TestAnyBlockDeviceRefusesTheRun(t *testing.T) {
	mounted := func(extra fstest.MapFS) fstest.MapFS {
		sys := fstest.MapFS{"sys/class": {Mode: fs.ModeDir}}
		for name, file := range extra {
			sys[name] = file
		}
		return sys
	}
	for _, name := range []string{"nvme0n1", "sda", "vda", "loop0", "ram0", "zram0", "dm-0", "md0", "nbd0", "sr0"} {
		err := noBlockDevice(mounted(fstest.MapFS{"sys/block/" + name + "/size": {Data: []byte("0\n")}}))
		if !errors.Is(err, errBlockDevice) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, sys := range map[string]fstest.MapFS{
		"no block layer":   mounted(nil),
		"an empty listing": mounted(fstest.MapFS{"sys/block": {Mode: fs.ModeDir}}),
	} {
		if err := noBlockDevice(sys); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, sys := range map[string]fstest.MapFS{
		"sysfs not mounted":          {"proc/meminfo": {}},
		"sysfs not mounted, a disk":  {"sys/block/nvme0n1/size": {}},
		"a file where /sys/class is": {"sys/class": {Data: []byte("x")}},
		"an unreadable listing":      mounted(fstest.MapFS{"sys/block": {Data: []byte("not a directory")}}),
	} {
		if err := noBlockDevice(sys); err == nil || errors.Is(err, errBlockDevice) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestClientErrorsCarryNoURL(t *testing.T) {
	h := newHarness(t, 60)
	h.runner.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("unreachable") }
	var console bytes.Buffer
	h.runner.Log = &console
	err := h.run()
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("run: %v", err)
	}
	if text := console.String() + err.Error(); strings.Contains(text, httpsboot.WindowPrefix) || strings.Contains(text, "https://") {
		t.Fatalf("the console names the config URL: %s", text)
	}
}

// During a rollout an endpoint process that does not hold the window's
// burn-in image answers 503 for the config for as long as it stays in
// service. The image asks for longer than that, 40 times with 185 seconds
// of pauses, and then gives up.
func TestTheConfigIsFetchedForLongerThanARolloutKeepsAnOlderProcess(t *testing.T) {
	for refused, served := range map[int]bool{39: true, 40: false} {
		h := newHarness(t, 60)
		configURL, _, err := httpsboot.ParseCmdline(h.cmdline)
		if err != nil {
			t.Fatal(err)
		}
		var waited time.Duration
		h.runner.Sleep = func(_ context.Context, d time.Duration) error { waited += d; return nil }
		client, err := endpointClient(h.runner.BootRoot, h.runner.Dial)
		if err != nil {
			t.Fatal(err)
		}
		h.mu.Lock()
		h.refusedConfigs = refused
		h.mu.Unlock()
		_, err = (&endpoint{runner: h.runner, client: client}).fetchConfig(h.ctx, configURL)
		h.mu.Lock()
		fetches := h.configs
		h.mu.Unlock()
		if (err == nil) != served || fetches != 40 || waited != 185*time.Second || waited <= httpsboot.RolloutSkew {
			t.Fatalf("a config refused %d times: %v after %d fetches and %s of pauses; the fetches must outlast a rollout's %s", refused, err, fetches, waited, httpsboot.RolloutSkew)
		}
	}
}

func TestRequestErrorsCarryNoURL(t *testing.T) {
	h := newHarness(t, 60)
	secret := "https://192.0.2.1/boot/v1/w/capability\x7f/status"
	client, err := endpointClient(h.runner.BootRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &endpoint{runner: h.runner, client: client}
	if _, err := e.post(h.ctx, secret, nil); err == nil || strings.Contains(err.Error(), "capability") {
		t.Fatalf("post: %v", err)
	}
	if _, err := e.fetchConfig(h.ctx, secret); err == nil || strings.Contains(err.Error(), "capability") {
		t.Fatalf("fetch config: %v", err)
	}
}

func TestOnlineCPUs(t *testing.T) {
	for value, want := range map[string][]int{"0": {0}, "0-3": {0, 1, 2, 3}, "0-1,4,6-7": {0, 1, 4, 6, 7}} {
		got, err := onlineCPUs(fstest.MapFS{"sys/devices/system/cpu/online": {Data: []byte(value + "\n")}})
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %v, %v", value, got, err)
		}
	}
	for _, value := range []string{"", "a", "3-1", "0-", "-1", "0,,1", "0-70000"} {
		if got, err := onlineCPUs(fstest.MapFS{"sys/devices/system/cpu/online": {Data: []byte(value)}}); err == nil {
			t.Errorf("%q parsed as %v", value, got)
		}
	}
}

// The burn-in image of one generation is served by endpoints of later
// builds, for as many generations as an image carries. This pins every
// request a burn-in image sends. The endpoint's own test answers exactly
// these.
func TestTheBurnInImageSendsWhatEarlierGenerationsSend(t *testing.T) {
	sent := func(h *harness) []string { h.mu.Lock(); defer h.mu.Unlock(); return slices.Clone(h.requests) }
	passing := newHarness(t, 60)
	if err := passing.run(); err != nil {
		t.Fatal(err)
	}
	faulty := newHarness(t, 60)
	faulty.runner.tamper = func(cpu int, pass int64, memory []byte) { memory[len(memory)-1] ^= 0x80 }
	if err := faulty.run(); err != nil {
		t.Fatal(err)
	}
	refusing := newHarness(t, 60)
	refusing.machine.affinity = []int{0}
	if err := refusing.run(); err == nil {
		t.Fatal("the run that was to refuse passed")
	}
	// The harness itself boots the window: its loader and script fetches
	// come first and are the loader's requests, not the image's.
	own := func(lines []string) []string {
		for i, line := range lines {
			if strings.HasSuffix(line, "/"+httpsboot.WindowConfig) {
				return lines[i:]
			}
		}
		t.Fatalf("the image fetched no config: %v", lines)
		return nil
	}
	protocoltest.Compare(t, filepath.Join("testdata", "requests.golden"), protocoltest.Format([]protocoltest.Section{
		{Name: "a burn-in that passes", Lines: own(sent(passing))},
		{Name: "a burn-in that finds a fault", Lines: own(sent(faulty))},
		{Name: "a burn-in that refuses to run", Lines: own(sent(refusing))},
	}))
}
