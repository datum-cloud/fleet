package httpsboot

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// waitDrained fails unless a drain that is running returns want. The limit
// is generous: it only bounds a drain that would never return.
func waitDrained(t *testing.T, drained <-chan int, want int) {
	t.Helper()
	select {
	case live := <-drained:
		if live != want {
			t.Fatalf("the drain returned with %d live windows, want %d", live, want)
		}
	case <-time.After(time.Minute):
		t.Fatal("the drain never returned")
	}
}

// A redeploy must not fail the installs in flight. A draining endpoint
// refuses every new window, and serves a window it already holds through
// its boot, its report, the worker's read and its close.
func TestDrainRefusesNewWindowsAndServesTheLiveOne(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	secret := f.secret(request)
	f.server.StartDrain()
	f.server.StartDrain()

	other := f.request("install-during-drain", "default/server-other", "02:00:00:00:00:0e")
	if refused := f.open(other); refused.code != http.StatusServiceUnavailable {
		t.Fatalf("a draining endpoint answered a new window %d %s", refused.code, refused.body)
	}
	if _, code := f.status(WindowKey(other.Operation)); code != http.StatusNotFound {
		t.Fatalf("the refused window exists: %d", code)
	}
	// The worker's retry of the open it already made is still answered,
	// with the same boot secret.
	if again := f.open(request); again.code != http.StatusOK || f.secret(request) != secret {
		t.Fatalf("the repeat of a live window's open: %d %s", again.code, again.body)
	}
	if live, done := f.server.drained(0); live != 1 || done || f.server.LiveWindows() != 1 {
		t.Fatalf("a live window does not hold the drain: %d live, done %v", live, done)
	}

	f.pin(request, installSource)
	capability := f.capability(installSource, installMACs[0])
	for file, want := range map[string][]byte{WindowKernel: kernelBytes, WindowInitrd: initrdBytes} {
		if got := call(f.boot, http.MethodGet, WindowPath(capability, file), installSource, nil, false); got.code != http.StatusOK || got.body != string(want) {
			t.Fatalf("%s while draining: %d", file, got.code)
		}
	}
	if got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); got.code != http.StatusOK {
		t.Fatalf("config while draining: %d", got.code)
	}
	for _, state := range []string{`{"state":"started"}`, `{"state":"written"}`} {
		if got := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(state), false); got.code != http.StatusNoContent {
			t.Fatalf("status %s while draining: %d", state, got.code)
		}
	}
	if got := f.report(key, installSource, installReport(request.Operation)); got.code != http.StatusOK || got.body != `{"report":"accepted"}` {
		t.Fatalf("report while draining: %d %s", got.code, got.body)
	}
	status, _ := f.status(key)
	if err := status.VerifyReport(ReportExpectation{SystemUUID: "F4AE43D8-9887-01DF-D311-DEBF4AD6466B", RootDiskSerial: "S5XXNA0R123456", ImageDigest: contractDigest}); err != nil {
		t.Fatalf("the worker would refuse the report taken while draining: %v", err)
	}

	// The process stops once the last window has ended and the worker has
	// had time to read it.
	const settle = 30 * time.Second
	drained := make(chan int, 1)
	go func() { drained <- f.server.Drain(context.Background(), time.Millisecond, settle) }()
	if code := f.close(key); code != http.StatusNoContent {
		t.Fatalf("close while draining: %d", code)
	}
	if status, code := f.status(key); code != http.StatusOK || !status.Closed || status.Report == nil {
		t.Fatalf("the closed window is not readable while the drain settles: %d %+v", code, status)
	}
	f.clock.Advance(settle - time.Second)
	if live, done := f.server.drained(settle); live != 0 || done {
		t.Fatalf("the drain ended %d live, done %v, before the settle time passed", live, done)
	}
	f.clock.Advance(time.Second)
	waitDrained(t, drained, 0)
	if refused := f.open(other); refused.code != http.StatusServiceUnavailable {
		t.Fatalf("a drained endpoint answered a new window %d", refused.code)
	}
}

// A window nobody closes ends at its report expiry, and so does the drain.
func TestDrainEndsWhenTheLastWindowExpires(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	drained := make(chan int, 1)
	go func() { drained <- f.server.Drain(context.Background(), time.Millisecond, time.Minute) }()
	f.clock.Advance(time.Hour)
	if live, done := f.server.drained(time.Minute); live != 0 || done {
		t.Fatalf("an expired window: %d live, done %v", live, done)
	}
	f.clock.Advance(time.Minute)
	waitDrained(t, drained, 0)
}

// The drain is capped: when its time is up the endpoint stops with the
// window still live, and says how many it left.
func TestDrainGivesUpAtItsCapWithAWindowStillLive(t *testing.T) {
	f := newInstallFixture(t)
	if opened := f.open(f.defaultRequest()); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	ctx, stop := context.WithCancel(context.Background())
	drained := make(chan int, 1)
	go func() { drained <- f.server.Drain(ctx, time.Millisecond, 0) }()
	stop()
	waitDrained(t, drained, 1)
	if status, _ := f.status(WindowKey(contractOp)); !status.ReportOpen {
		t.Fatalf("giving up closed the window: %+v", status)
	}
}

// An endpoint with nothing in flight stops at once, with or without
// installs.
func TestDrainWithNoWindowReturnsAtOnce(t *testing.T) {
	f := newInstallFixture(t)
	if live := f.server.Drain(context.Background(), time.Hour, time.Hour); live != 0 {
		t.Fatalf("%d live windows on an endpoint that opened none", live)
	}
	diagnostic, err := NewServer(loader, loaderDigest, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	diagnostic.StartDrain()
	if live := diagnostic.Drain(context.Background(), time.Hour, time.Hour); live != 0 || diagnostic.LiveWindows() != 0 {
		t.Fatalf("%d live windows on an endpoint without installs", live)
	}
}

// The worker's client tells the draining refusal from every other answer:
// the endpoint opened nothing, so nothing was sent and the open can be made
// again later.
func TestEvidenceClientNamesTheDrainingRefusal(t *testing.T) {
	ca := newAuthority(t)
	f := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
	f.root = string(ca.pem)
	_, evidence := tlsBootService(t, f.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client := evidenceClient(t, f, evidence.URL, ca.pem, tokenFile(t))
	ctx := context.Background()
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	held, err := client.OpenWindow(ctx, key, request)
	if err != nil {
		t.Fatal(err)
	}
	f.server.StartDrain()
	other := f.request("install-during-drain", "default/server-other", "02:00:00:00:00:0e")
	if _, err := client.OpenWindow(ctx, WindowKey(other.Operation), other); !errors.Is(err, ErrDraining) || errors.Is(err, ErrWindowConflict) {
		t.Fatalf("a new window on a draining endpoint: %v", err)
	}
	if _, found, err := client.Window(ctx, WindowKey(other.Operation)); err != nil || found {
		t.Fatalf("the refused window: found %v, %v", found, err)
	}
	if again, err := client.OpenWindow(ctx, key, request); err != nil || again.BootSecret != held.BootSecret {
		t.Fatalf("the repeat of a live window's open: %v", err)
	}
	if err := client.CloseWindow(ctx, key); err != nil {
		t.Fatalf("close on a draining endpoint: %v", err)
	}
	// A 503 that does not name the drain, such as a proxy's, proves nothing.
	if errors.Is(windowError(http.StatusServiceUnavailable, "", nil), ErrDraining) {
		t.Fatal("a bare 503 is read as the draining refusal")
	}
}
