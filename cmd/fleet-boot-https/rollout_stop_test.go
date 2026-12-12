package main

import (
	"bufio"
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
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// front stands where a load balancer does: it hands each new connection to
// one replica and copies bytes both ways. It ends no TLS session.
type front struct {
	listener net.Listener
	// pick orders the replicas for the nth connection, counted from zero;
	// the connection goes to the first that accepts it.
	pick        func(n int) []string
	connections atomic.Int32
}

func newFront(t *testing.T, pick func(n int) []string) *front {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &front{listener: listener, pick: pick}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go f.carry(client, pick(int(f.connections.Add(1))-1))
		}
	}()
	return f
}

func (f *front) carry(client net.Conn, replicas []string) {
	defer client.Close()
	for _, address := range replicas {
		replica, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			continue
		}
		defer replica.Close()
		done := make(chan struct{}, 2)
		go func() { io.Copy(replica, client); done <- struct{}{} }()
		go func() { io.Copy(client, replica); done <- struct{}{} }()
		<-done
		return
	}
}

func (f *front) address() string { return f.listener.Addr().String() }

// server is a client that asks as a booting server does: through the front,
// for the endpoint's address, on a new connection each time.
func (f *front) server(t *testing.T, s *site) *http.Client {
	t.Helper()
	root, err := os.ReadFile(s.root)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := httpsboot.RootPool(root)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.address())
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: rolloutAddress}}}
}

// openAcrossImages opens windows while one replica serves the old installer
// and another the new one, as during a rollout that changes the installer.
func openAcrossImages(t *testing.T, s *site) {
	ctx := context.Background()
	namespace := s.namespace(t)
	old, replacement := s.start(t, "old", namespace, s.installer, nil), s.start(t, "new", namespace, s.another, nil)
	wait(t, "both replicas to be ready", func() bool { return old.ready() && replacement.ready() }, old, replacement)

	// The repeat of an open reaches the replica with the other image, and is
	// answered with the window the open made.
	const operation = "deviceinstallation.server-example-install-fghij.7"
	key, request := httpsboot.WindowKey(operation), s.request(operation, rolloutMAC)
	opened, err := old.worker.OpenWindow(ctx, key, request)
	if err != nil {
		t.Fatal(err)
	}
	wait(t, "the new replica to see the window", func() bool {
		_, found, err := replacement.worker.Window(ctx, key)
		return err == nil && found
	}, old, replacement)
	again, err := replacement.worker.OpenWindow(ctx, key, request)
	if err != nil || again.BootSecret != opened.BootSecret || again.BootSecretSHA256 != opened.BootSecretSHA256 {
		t.Fatalf("the repeat of the open at the replica with another image: %v", err)
	}
	// Another request under the same key is still a conflict, wherever it
	// arrives.
	other := request
	other.Fence++
	for name, r := range map[string]*replica{"old": old, "new": replacement} {
		if _, err := r.worker.OpenWindow(ctx, key, other); !errors.Is(err, httpsboot.ErrWindowConflict) || errors.Is(err, httpsboot.ErrEndpointUnavailable) {
			t.Fatalf("another open under a taken key at the %s replica: %v", name, err)
		}
	}

	// A new open reaches the replica with the other image first. It answers
	// that it cannot open the window and that another replica may, and
	// closes the connection, so the worker's next try is balanced again and
	// lands on the replica with the image.
	balancer := newFront(t, func(n int) []string {
		if n%2 == 0 {
			return []string{replacement.evidence}
		}
		return []string{old.evidence}
	})
	root, err := os.ReadFile(s.root)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := httpsboot.NewEvidenceClient("https://"+balancer.address(), netip.MustParseAddr(rolloutAddress), root, s.token, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	const second = "deviceinstallation.server-example-install-klmno.7"
	secondKey, secondRequest := httpsboot.WindowKey(second), s.request(second, "02:00:00:00:00:02")
	secondRequest.Device = "default/server-example-two"
	if _, err := worker.OpenWindow(ctx, secondKey, secondRequest); !errors.Is(err, httpsboot.ErrEndpointUnavailable) || !errors.Is(err, httpsboot.ErrInstallerImage) {
		t.Fatalf("a new open at the replica with another image: %v, want one to send again that names the image", err)
	}
	if _, found, err := old.worker.Window(ctx, secondKey); err != nil || found {
		t.Fatalf("the refused open left a window: %v %v", found, err)
	}
	landed, err := worker.OpenWindow(ctx, secondKey, secondRequest)
	if err != nil || !httpsboot.ValidBootSecret(landed.BootSecret) {
		t.Fatalf("the open sent again: %v", err)
	}
	if object := s.window(t, namespace, secondKey); object.Spec.ImageDigest != s.installerDigest {
		t.Fatalf("the window names the image %q", object.Spec.ImageDigest)
	}
}

// accepting dials address once and says whether a listener took the
// connection. known is false when the dial failed for any reason other than
// a refusal, such as a machine that has run out of ports: that says nothing
// of the listener, so the caller asks again and never takes it for an answer.
func accepting(address string) (accepts, known bool) {
	connection, err := net.DialTimeout("tcp", address, time.Second)
	switch {
	case err == nil:
		connection.Close()
		return true, true
	case errors.Is(err, syscall.ECONNREFUSED):
		return false, true
	}
	return false, false
}

// stoppingServes tells a replica to stop. Until its shutdown delay has
// passed it reads as unready, still accepts connections and still answers
// for a window, as whatever routes to it may still send it requests. A
// download that is in flight when the delay ends is sent to its end.
//
// The test follows the order of what happens: the replica says it is
// stopping, then serves, then stops accepting, then ends the download, then
// exits. No step has to finish inside a measured time, with one exception
// that is the thing under test: the loader, the script and the kernel
// download have to begin inside the delay. They are the first three things
// the test does once the replica is told to stop, and each is one request.
// With 16 of these tests at once under the race detector the download was in
// flight within 100ms, so the delay is a hundred times that. A machine
// that stalls the test for the whole delay before the kernel download begins
// fails it with a request that is refused. Everything else, the worker's
// read among it, may come after the delay.
func stoppingServes(t *testing.T, s *site) {
	ctx := context.Background()
	namespace := s.namespace(t)
	const delay = 10 * time.Second
	image, digest, kernel := s.largeImage(t, fmt.Sprintf("large-%d", s.next.Add(1)))
	r := s.start(t, "stopping", namespace, image, nil, "-shutdown-delay="+delay.String(), "-shutdown-timeout=2m")
	wait(t, "the replica to be ready", r.ready, r)
	const operation = "deviceinstallation.server-example-install-uvwxy.7"
	key, request := httpsboot.WindowKey(operation), s.request(operation, rolloutMAC)
	request.InstallerDigest = digest
	opened, err := r.worker.OpenWindow(ctx, key, request)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := httpsboot.NewEvidenceClient("https://"+r.evidence, netip.MustParseAddr(rolloutAddress), mustRead(t, s.root), s.token, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	told := time.Now()
	r.stopped = true
	r.cancel()
	wait(t, "the stopping replica to read as unready", func() bool { return !r.ready() }, r)
	if !strings.Contains(r.out.String(), `"event":"stopping"`) {
		t.Fatalf("the replica reads as unready and did not say it is stopping:\n%s", r.out.String())
	}
	// Each request is on a new connection, so the listeners still accept. The
	// kernel's address is in the script and the script is served after the
	// loader, so these two come before the download.
	if got := r.settled("the loader from a stopping replica", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != "synthetic loader" {
		t.Fatalf("the loader's bytes: %q", got)
	}
	script := r.settled("the next script from a stopping replica", http.MethodGet, httpsboot.NextPath(rolloutMAC), nil, http.StatusOK)
	match := scriptCapability.FindSubmatch(script)
	if match == nil {
		t.Fatalf("the next script names no capability: %q", script)
	}
	// The kernel's first megabyte arrives and the rest waits, so the download
	// is in flight from here until the test reads on, after the delay.
	download := &http.Client{Timeout: 3 * time.Minute, Transport: r.server.Transport}
	response, err := download.Get("https://" + r.boot + httpsboot.WindowPath(string(match[1]), httpsboot.WindowKernel))
	if err != nil {
		t.Fatalf("the kernel from a stopping replica, asked for %s into its %s delay: %v", time.Since(told), delay, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the kernel from a stopping replica was answered %d", response.StatusCode)
	}
	head := make([]byte, 1<<20)
	if _, err := io.ReadFull(response.Body, head); err != nil {
		t.Fatalf("the kernel's first megabyte: %v", err)
	}
	t.Logf("the download was in flight %s into the %s delay", time.Since(told).Round(time.Millisecond), delay)

	// The replica records a file as served after it has sent the last byte,
	// and the script is too long to wait in the connection's buffer for that,
	// so the server has the script a moment before the window says so. The
	// worker reads the window until it does, as it does at any replica. The
	// kernel is not sent to its end, so the window does not name it.
	var status httpsboot.WindowStatus
	wait(t, "the window to say a stopping replica served the loader and the script", func() bool {
		status = retried(t, "the worker's read at a stopping replica", func() (httpsboot.WindowStatus, error) {
			status, found, err := fresh.Window(ctx, key)
			if err == nil && !found {
				err = errors.New("the stopping replica answered that there is no window")
			}
			return status, err
		})
		return status.Served.Loader && status.Served.Script
	}, r)
	if status.Served.Vmlinuz {
		t.Fatalf("the window says the kernel was served while its download was in flight: %+v", status)
	}
	if r.ready() {
		t.Fatal("the stopping replica turned ready again")
	}
	if !r.live() {
		t.Fatal("the stopping replica reads as not live, which would have it killed")
	}

	// The replica says nothing when its delay ends, so the test asks its boot
	// port: once late in the delay, and then slowly once the delay is over.
	// Only a refused connection counts as a listener that is gone, and one
	// refused before the delay is over is the replica's fault whatever the
	// machine does, as the delay began after told was taken.
	time.Sleep(time.Until(told.Add(delay * 9 / 10)))
	if accepts, known := accepting(r.boot); known && !accepts && time.Since(told) < delay {
		t.Fatalf("the replica refused a connection %s after it was told to stop, before its %s delay was over\n%s", time.Since(told), delay, r.out.String())
	}
	time.Sleep(time.Until(told.Add(delay)))
	for asked, deadline := 0, time.Now().Add(30*time.Second); ; asked++ {
		accepts, known := accepting(r.boot)
		if known && !accepts {
			break
		}
		if time.Now().After(deadline) {
			if accepts {
				t.Fatalf("the replica still accepts connections 30 seconds after its %s delay was over\n%s", delay, r.out.String())
			}
			// Not one dial in thirty seconds said anything of the listener.
			// What follows still shows the download ended and nothing was cut.
			t.Logf("the boot port could not be asked whether it still listens, in %d dials", asked+1)
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	// The replica accepts nothing more, and still runs for the download.
	select {
	case <-r.done:
		t.Fatalf("the replica stopped before the download in flight ended: %v\n%s", r.err, r.out.String())
	default:
	}
	rest, err := io.ReadAll(response.Body)
	if err != nil || !bytes.Equal(append(head, rest...), kernel) {
		t.Fatalf("the download in flight ended with %d of %d bytes: %v\n%s", len(head)+len(rest), len(kernel), err, r.out.String())
	}

	select {
	case <-r.done:
		if r.err != nil {
			t.Fatalf("the replica stopped with %v\n%s", r.err, r.out.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the replica did not stop\n%s", r.out.String())
	}
	if strings.Contains(r.out.String(), `"event":"requests-cut"`) {
		t.Fatalf("the replica cut a request:\n%s", r.out.String())
	}
	// The replica recorded the download it ended on its way out.
	if served := s.window(t, namespace, key).Status.Served; !served.Loader || !served.Script || !served.Vmlinuz {
		t.Fatalf("the window after the replica stopped: %+v", served)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// largeImage writes an installer image whose kernel is too large for the
// connection's buffers to hold, so a download of it can be cut part way.
func (s *site) largeImage(t *testing.T, name string) (dir, digest string, kernel []byte) {
	t.Helper()
	dir = filepath.Join(s.dir, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	kernel = bytes.Repeat([]byte("synthetic kernel "), 2<<20)
	sums := hexSum(string(kernel)) + "  " + httpsboot.InstallerKernelFile + "\n" + hexSum("initrd "+name) + "  " + httpsboot.InstallerInitrdFile + "\n"
	for file, content := range map[string][]byte{httpsboot.InstallerKernelFile: kernel, httpsboot.InstallerInitrdFile: []byte("initrd " + name), httpsboot.InstallerSumsFile: []byte(sums)} {
		if err := os.WriteFile(filepath.Join(dir, file), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, "sha256:" + hexSum(sums), kernel
}

// runScript runs the script the endpoint rendered the way the loader does,
// as far as the script uses it: a fetch that succeeds goes to its label,
// one that fails falls through to the next line, a sleep waits and an exit
// ends the script with an error. A second of the script's is ten
// milliseconds here. fetch downloads one URL; the nth call for a file is
// numbered from one. It returns the files the script loaded, in order.
func runScript(t *testing.T, script []byte, fetch func(file, url string, attempt int) ([]byte, error)) (map[string][]byte, error) {
	t.Helper()
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(script))
	for scanner.Scan() {
		lines = append(lines, strings.TrimSpace(scanner.Text()))
	}
	if len(lines) == 0 || lines[0] != "#!ipxe" {
		t.Fatalf("not a script: %q", script)
	}
	loaded, attempts := map[string][]byte{}, map[string]int{}
	for at := 1; at < len(lines); at++ {
		line := lines[at]
		fields := strings.Fields(line)
		switch {
		case line == "boot":
			return loaded, nil
		case line == "exit 1":
			return loaded, errors.New("the script gave up")
		case strings.HasPrefix(line, ":"):
		case len(fields) == 3 && fields[0] == "sleep" && fields[2] == "||":
			seconds, err := strconv.Atoi(fields[1])
			if err != nil {
				t.Fatalf("line %d: %q", at+1, line)
			}
			time.Sleep(time.Duration(seconds) * 10 * time.Millisecond)
		case len(fields) > 5 && (fields[0] == "kernel" || fields[0] == "initrd") && fields[1] == "--timeout" && fields[len(fields)-1] == "||" && fields[len(fields)-3] == "goto" && fields[len(fields)-4] == "&&":
			url, label := fields[3], ":"+fields[len(fields)-2]
			attempts[fields[0]]++
			data, err := fetch(fields[0], url, attempts[fields[0]])
			if err != nil {
				t.Logf("%s attempt %d: %v", fields[0], attempts[fields[0]], err)
				continue
			}
			loaded[fields[0]] = data
			for at < len(lines) && lines[at] != label {
				at++
			}
			if at == len(lines) {
				t.Fatalf("the script has no label %s", label)
			}
		default:
			t.Fatalf("line %d is not one this test runs: %q", at+1, line)
		}
	}
	return loaded, errors.New("the script ended without booting")
}

// cutDownload stops the replica that is serving the kernel, with a shutdown
// timeout the download outlasts, so the replica cuts it. The script the
// endpoint rendered fetches the kernel again; the load balancer sends that
// fetch to the other replica, and the install finishes there.
func cutDownload(t *testing.T, s *site) {
	ctx := context.Background()
	namespace := s.namespace(t)
	image, digest, kernel := s.largeImage(t, fmt.Sprintf("large-%d", s.next.Add(1)))
	first := s.start(t, "first", namespace, image, nil, "-shutdown-delay=100ms", "-shutdown-timeout=500ms")
	second := s.start(t, "second", namespace, image, nil)
	wait(t, "both replicas to be ready", func() bool { return first.ready() && second.ready() }, first, second)
	// The load balancer prefers the first replica for as long as it accepts.
	balancer := newFront(t, func(int) []string { return []string{first.boot, second.boot} })
	server := balancer.server(t, s)

	const operation = "deviceinstallation.server-example-install-zabcd.7"
	key, request := httpsboot.WindowKey(operation), s.request(operation, rolloutMAC)
	request.InstallerDigest = digest
	opened, err := first.worker.OpenWindow(ctx, key, request)
	if err != nil {
		t.Fatal(err)
	}
	if got := first.settled("the loader", http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), nil, http.StatusOK); string(got) != "synthetic loader" {
		t.Fatalf("the loader's bytes: %q", got)
	}
	script := first.settled("the next script", http.MethodGet, httpsboot.NextPath(rolloutMAC), nil, http.StatusOK)
	match := scriptCapability.FindSubmatch(script)
	if match == nil {
		t.Fatalf("the next script names no capability: %q", script)
	}
	capability := string(match[1])

	kernelAttempts := 0
	loaded, err := runScript(t, script, func(file, url string, attempt int) ([]byte, error) {
		response, err := server.Get(url)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("answered %d", response.StatusCode)
		}
		if file != "kernel" {
			return io.ReadAll(response.Body)
		}
		kernelAttempts = attempt
		if attempt > 1 {
			return io.ReadAll(response.Body)
		}
		// The first megabyte arrives, and the replica is told to stop while
		// the rest is still being sent. Nothing more is read until it has
		// stopped, so the download cannot finish inside its timeout.
		head := make([]byte, 1<<20)
		if _, err := io.ReadFull(response.Body, head); err != nil {
			return nil, fmt.Errorf("the first megabyte: %w", err)
		}
		first.stopped = true
		first.cancel()
		select {
		case <-first.done:
			if first.err != nil {
				t.Errorf("the first replica stopped with %v", first.err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("the first replica did not stop\n%s", first.out.String())
		}
		rest, err := io.ReadAll(response.Body)
		if err == nil && len(head)+len(rest) == len(kernel) {
			t.Fatal("the download finished although its replica stopped: the test did not cut it")
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	})
	if err != nil {
		t.Fatalf("the script did not boot: %v\n%s", err, script)
	}
	if !strings.Contains(first.out.String(), `"event":"requests-cut"`) {
		t.Fatalf("the first replica cut no request:\n%s", first.out.String())
	}
	if kernelAttempts != 2 || !bytes.Equal(loaded["kernel"], kernel) || string(loaded["initrd"]) != "initrd "+filepath.Base(image) {
		t.Fatalf("the script fetched the kernel %d times and loaded %d kernel bytes and the initrd %q", kernelAttempts, len(loaded["kernel"]), loaded["initrd"])
	}

	// The install finishes on the replica that is left.
	config := second.settled("the config", http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), nil, http.StatusOK)
	if !bytes.Contains(config, []byte(request.Config.Report.Token)) {
		t.Fatal("the served config does not carry the report token")
	}
	for _, state := range []string{`{"state":"started"}`, `{"state":"written"}`} {
		second.settled("the installer status "+state, http.MethodPost, httpsboot.WindowPath(capability, httpsboot.WindowStatusFile), []byte(state), http.StatusNoContent)
	}
	owner := httpsboot.DiskBootConfirmation{Operation: operation, Fence: request.Fence, BootSecretSHA256: opened.BootSecretSHA256}
	retried(t, "the disk boot confirmation", func() (struct{}, error) { return struct{}{}, second.worker.ConfirmDiskBoot(ctx, key, owner) })
	report, err := json.Marshal(httpsboot.InstallReport{Token: request.Config.Report.Token, SystemUUID: request.Config.SystemUUID, RootDiskSerial: request.Config.TargetDisk.Serial,
		ImageDigest: request.Config.Image.Digest, BootMode: httpsboot.BootModeUEFI, BootID: "0b5a6c1e-2f3d-4e5f-8a9b-0c1d2e3f4a5b"})
	if err != nil {
		t.Fatal(err)
	}
	second.settled("the report", http.MethodPost, httpsboot.ReportPath(key), report, http.StatusOK)
	retried(t, "the close", func() (struct{}, error) { return struct{}{}, second.worker.CloseOwnedWindow(ctx, key, owner) })
	object := s.window(t, namespace, key)
	if status := object.Status; !status.Served.Vmlinuz || !status.Served.Initrd || !status.Served.Config || status.Report == nil || !status.Closed || status.Rejected != 0 {
		t.Fatalf("the window after the install: %+v", status)
	}
}
