package httpsboot

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	eraseOp  = "default/server-erase/devicewipe.release-1/5"
	eraseRun = "0011223344556677"
)

func (f *installFixture) eraseRequest() OpenRequest {
	now := f.clock.Now()
	return OpenRequest{Device: "default/server-erase", Operation: eraseOp, Fence: 5, MACs: []string{"02:00:00:00:00:0c"}, Kind: WindowKindErase, LoaderDigest: loaderDigest,
		InstallerDigest: f.digest, FetchExpires: now.Add(InstallFetchWindow), ReportExpires: now.Add(96 * time.Hour),
		Erase: &EraseConfig{Version: EraseConfigVersion, Operation: WindowKey(eraseOp), SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021", LimitSeconds: 3600,
			Disks: []EraseDisk{{Serial: "S5XXNA0R111111", SizeBytes: 1 << 42}, {Serial: "S5XXNA0R222222", SizeBytes: 1 << 42}}, TrustPEM: f.root}}
}

func erasePost(state string, done ...int64) ErasePost {
	post := ErasePost{Run: eraseRun, State: state, Disks: []ErasedDisk{{Serial: "S5XXNA0R111111", SizeBytes: 1 << 42}, {Serial: "S5XXNA0R222222", SizeBytes: 1 << 42}}}
	for index, bytes := range done {
		post.Disks[index].WrittenBytes = bytes
		if bytes == 1<<42 {
			post.Disks[index].VerifiedBytes = bytes
		}
	}
	return post
}

type eraseWindow struct {
	*installFixture
	t          *testing.T
	capability string
}

func openErase(t *testing.T) eraseWindow {
	t.Helper()
	f := newInstallFixture(t)
	request := f.eraseRequest()
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	f.pin(request, installSource)
	capability := f.capability(installSource, request.MACs[0])
	got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	if config, err := DecodeEraseConfig(strings.NewReader(got.body)); got.code != http.StatusOK || err != nil || len(config.Disks) != 2 {
		t.Fatalf("config: %d %+v %v", got.code, config, err)
	}
	return eraseWindow{f, t, capability}
}

func (w eraseWindow) post(post ErasePost) int {
	w.t.Helper()
	data, _ := json.Marshal(post)
	return call(w.boot, http.MethodPost, WindowPath(w.capability, WindowStatusFile), installSource, data, false).code
}

func (w eraseWindow) grant(change func(*EraseAuthorization)) int {
	w.t.Helper()
	status, _ := w.status(WindowKey(eraseOp))
	grant := EraseAuthorization{Operation: eraseOp, Fence: 5, BootSecretSHA256: status.BootSecretSHA256, Run: eraseRun}
	if change != nil {
		change(&grant)
	}
	data, _ := json.Marshal(grant)
	return call(w.evidence, http.MethodPost, EvidenceWindowPath(WindowKey(eraseOp))+EvidenceAuthorizeEraseSuffix, installSource, data, true).code
}

// TestAnEraseStopsBeforeTheDeadlineHoweverLongTheServerBoots serves the config
// to servers that booted at different speeds. Each is told to stop at the same
// moment, and a config that would leave no time is not served.
func TestAnEraseStopsBeforeTheDeadlineHoweverLongTheServerBoots(t *testing.T) {
	const stopsBefore = 10 * time.Minute
	for name, test := range map[string]struct {
		openedLate, boot, again time.Duration
		window                  time.Duration
		refused                 bool
	}{
		"a server that boots at once":                 {window: 40 * time.Minute},
		"a server that boots for 20 minutes":          {boot: 20 * time.Minute, window: 40 * time.Minute},
		"a long erase on a slow server":               {boot: 20 * time.Minute, window: 96*time.Hour + 40*time.Minute},
		"a config asked for again":                    {boot: 5 * time.Minute, again: 15 * time.Minute, window: 40 * time.Minute},
		"an open that landed late":                    {openedLate: 15 * time.Minute, boot: 4 * time.Minute, window: 40 * time.Minute},
		"a server with a second left":                 {boot: 20*time.Minute - time.Second, window: 30 * time.Minute},
		"a server that is ready when the time is up":  {boot: 20 * time.Minute, window: 30 * time.Minute, refused: true},
		"a server that is ready after the time is up": {boot: 20 * time.Minute, window: 25 * time.Minute, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			request := f.eraseRequest()
			deadline := f.clock.Now().Add(test.window)
			request.FetchExpires = f.clock.Now().Add(InstallFetchWindow + time.Minute)
			request.ReportExpires, request.Erase.LimitSeconds = deadline, int64((test.window-stopsBefore)/time.Second)
			f.clock.Advance(test.openedLate)
			if opened := f.open(request); opened.code != http.StatusOK {
				t.Fatalf("open: %d %s", opened.code, opened.body)
			}
			f.pin(request, installSource)
			capability := f.capability(installSource, request.MACs[0])
			for _, wait := range []time.Duration{test.boot, test.again} {
				f.clock.Advance(wait)
				got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
				if test.refused {
					if got.code != http.StatusNotFound || got.body != "" && strings.Contains(got.body, "limitSeconds") {
						t.Fatalf("a config with no time left: %d %s", got.code, got.body)
					}
					continue
				}
				config, err := DecodeEraseConfig(strings.NewReader(got.body))
				if got.code != http.StatusOK || err != nil {
					t.Fatalf("config: %d %s %v", got.code, got.body, err)
				}
				stops := f.clock.Now().Add(time.Duration(config.LimitSeconds) * time.Second)
				if early := deadline.Sub(stops); early < stopsBefore || early >= stopsBefore+time.Second {
					t.Fatalf("the installer stops %s before the deadline, not %s", early, stopsBefore)
				}
			}
		})
	}
}

func TestEraseWindowTakesNoProgressBeforeItIsAuthorized(t *testing.T) {
	w := openErase(t)
	if code := w.grant(nil); code != http.StatusConflict {
		t.Fatalf("an authorization before the installer was ready: %d", code)
	}
	for _, state := range []ErasePost{erasePost(EraseRunning), erasePost(EraseDone, 1<<42, 1<<42)} {
		if code := w.post(state); code != http.StatusConflict {
			t.Fatalf("%s before ready: %d", state.State, code)
		}
	}
	for range 2 {
		if code := w.post(erasePost(EraseReady)); code != http.StatusAccepted {
			t.Fatalf("ready before the authorization: %d", code)
		}
	}
	for _, state := range []ErasePost{erasePost(EraseRunning, 4096), erasePost(EraseDone, 1<<42, 1<<42)} {
		if code := w.post(state); code != http.StatusConflict {
			t.Fatalf("%s before the authorization: %d", state.State, code)
		}
	}
	for name, change := range map[string]func(*EraseAuthorization){
		"another fence":       func(g *EraseAuthorization) { g.Fence = 4 },
		"another boot secret": func(g *EraseAuthorization) { g.BootSecretSHA256 = SecretSHA256("other") },
		"another run":         func(g *EraseAuthorization) { g.Run = "8899aabbccddeeff" },
		"no run":              func(g *EraseAuthorization) { g.Run = "" },
		"another operation":   func(g *EraseAuthorization) { g.Operation = "default/server-erase/devicewipe.release-1/4" },
	} {
		if code := w.grant(change); code != http.StatusConflict {
			t.Errorf("an authorization for %s: %d", name, code)
		}
	}
	if code := w.grant(nil); code != http.StatusNoContent {
		t.Fatalf("authorize: %d", code)
	}
	if code := w.grant(nil); code != http.StatusNoContent {
		t.Fatalf("authorize again: %d", code)
	}
	if code := w.post(erasePost(EraseReady)); code != http.StatusNoContent {
		t.Fatalf("ready after the authorization: %d", code)
	}
}

func TestEraseWindowRecordsProgressOfOneRunOnly(t *testing.T) {
	w := openErase(t)
	w.post(erasePost(EraseReady))
	w.grant(nil)
	if code := w.post(erasePost(EraseRunning, 4096)); code != http.StatusNoContent {
		t.Fatalf("erasing: %d", code)
	}
	w.clock.Advance(time.Hour)
	if code := w.post(erasePost(EraseRunning, 1<<42, 4096)); code != http.StatusNoContent {
		t.Fatalf("erasing after an hour: %d", code)
	}
	status, _ := w.status(WindowKey(eraseOp))
	if status.Kind != WindowKindErase || status.Erase.AuthorizedAt == nil || !status.Erase.Disks[0].Complete() || status.Erase.Disks[1].WrittenBytes != 4096 || !status.Erase.LastStatusAt.Equal(w.clock.Now().UTC()) {
		t.Fatalf("status %+v", status.Erase)
	}
	other := erasePost(EraseDone, 1<<42, 1<<42)
	other.Run = "8899aabbccddeeff"
	lost := erasePost(EraseRunning, 4096, 4096)
	swapped := erasePost(EraseRunning, 1<<42, 1<<42)
	swapped.Disks[1].Serial = "S5XXNA0R333333"
	missed := erasePost(EraseDone, 1<<42)
	missed.Disks = missed.Disks[:1]
	for name, post := range map[string]ErasePost{"another start of the installer": other, "lost progress": lost, "another disk": swapped, "a missing disk": missed, "ready again": erasePost(EraseReady)} {
		if code := w.post(post); code != http.StatusConflict {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code := w.post(erasePost(EraseDone, 1<<42, 4096)); code != http.StatusBadRequest {
		t.Fatalf("a finished erase that did not finish: %d", code)
	}
	for range 2 {
		if code := w.post(erasePost(EraseDone, 1<<42, 1<<42)); code != http.StatusNoContent {
			t.Fatalf("erased: %d", code)
		}
	}
	failed := erasePost(InstallerFailed, 1<<42, 1<<42)
	failed.Code = "erase-failed"
	if code := w.post(failed); code != http.StatusConflict {
		t.Fatalf("failed after erased: %d", code)
	}
}

// TestEraseWindowKeepsEachDisksMethod checks that the method a ready post
// names for a disk is the one every later post names.
func TestEraseWindowKeepsEachDisksMethod(t *testing.T) {
	w := openErase(t)
	blockErase := func(state string, done ...int64) ErasePost {
		post := erasePost(state, done...)
		post.Disks[1].Method = EraseBlockErase
		return post
	}
	w.post(blockErase(EraseReady))
	w.grant(nil)
	if code := w.post(blockErase(EraseRunning, 1<<42, 4096)); code != http.StatusNoContent {
		t.Fatalf("erasing: %d", code)
	}
	if status, _ := w.status(WindowKey(eraseOp)); status.Erase.Disks[0].Method != EraseOverwrite || status.Erase.Disks[1].Method != EraseBlockErase {
		t.Fatalf("status %+v", status.Erase.Disks)
	}
	if code := w.post(erasePost(EraseRunning, 1<<42, 1<<42)); code != http.StatusConflict {
		t.Fatalf("a post that drops the method: %d", code)
	}
	unknown := blockErase(EraseRunning, 1<<42, 1<<42)
	unknown.Disks[1].Method = "CryptographicErase"
	if code := w.post(unknown); code != http.StatusBadRequest {
		t.Fatalf("a post that names a method the contract does not have: %d", code)
	}
	if code := w.post(blockErase(EraseDone, 1<<42, 1<<42)); code != http.StatusNoContent {
		t.Fatalf("erased: %d", code)
	}
}

func TestEraseWindowAnswersNobodyOnceItCloses(t *testing.T) {
	w := openErase(t)
	w.post(erasePost(EraseReady))
	if code := call(w.evidence, http.MethodPost, EvidenceWindowClosePath(WindowKey(eraseOp)), installSource, nil, true).code; code != http.StatusNoContent {
		t.Fatalf("close: %d", code)
	}
	if code := w.grant(nil); code != http.StatusConflict {
		t.Fatalf("an authorization of a closed window: %d", code)
	}
	if code := w.post(erasePost(EraseReady)); code != http.StatusNotFound {
		t.Fatalf("a post to a closed window: %d", code)
	}
}

func TestEraseWindowRequests(t *testing.T) {
	f := newInstallFixture(t)
	for name, change := range map[string]func(*OpenRequest){
		"a disk twice":      func(r *OpenRequest) { r.Erase.Disks[1].Serial = r.Erase.Disks[0].Serial },
		"no disk":           func(r *OpenRequest) { r.Erase.Disks = nil },
		"no serial":         func(r *OpenRequest) { r.Erase.Disks[0].Serial = "" },
		"a kernel name":     func(r *OpenRequest) { r.Erase.Disks[0].Serial = "/dev/nvme0n1" },
		"no size":           func(r *OpenRequest) { r.Erase.Disks[0].SizeBytes = 0 },
		"no time limit":     func(r *OpenRequest) { r.Erase.LimitSeconds = 0 },
		"two MACs":          func(r *OpenRequest) { r.MACs = append(r.MACs, "02:00:00:00:00:0d") },
		"an install config": func(r *OpenRequest) { r.Config = f.defaultRequest().Config },
		"a disk boot":       func(r *OpenRequest) { r.RequireDiskBoot = true },
		"another kind":      func(r *OpenRequest) { r.Kind = WindowKindWipe },
		"another operation": func(r *OpenRequest) { r.Erase.Operation = WindowKey("default/other/devicewipe.x/1") },
	} {
		request := f.eraseRequest()
		change(&request)
		if request.Validate(WindowKey(eraseOp)) == nil {
			t.Errorf("%s: the request validates", name)
		}
	}
	long := f.eraseRequest()
	long.ReportExpires = f.clock.Now().Add(MaxEraseWindow + time.Hour)
	if got := f.open(long); got.code != http.StatusBadRequest {
		t.Fatalf("a window past the longest erase: %d", got.code)
	}
	install := f.defaultRequest()
	install.ReportExpires = f.clock.Now().Add(96 * time.Hour)
	if got := f.open(install); got.code != http.StatusBadRequest {
		t.Fatalf("an install window as long as an erase: %d", got.code)
	}
	wide := f.eraseRequest()
	wide.Erase.Disks = nil
	for index := range MaxEraseDisks {
		wide.Erase.Disks = append(wide.Erase.Disks, EraseDisk{Serial: strings.Repeat("S", 54) + string(rune('A'+index)), SizeBytes: 1 << 62})
	}
	if err := wide.Validate(WindowKey(eraseOp)); err != nil {
		t.Fatalf("the widest plan: %v", err)
	}
	post := ErasePost{Run: eraseRun, State: EraseRunning}
	for _, disk := range wide.Erase.Disks {
		post.Disks = append(post.Disks, ErasedDisk{Serial: disk.Serial, SizeBytes: disk.SizeBytes, WrittenBytes: disk.SizeBytes, VerifiedBytes: disk.SizeBytes})
	}
	if data, _ := json.Marshal(post); len(data) > MaxErasePostBytes || !slices.ContainsFunc(post.Disks, ErasedDisk.Complete) {
		t.Fatalf("the widest post is %d bytes", len(data))
	}
}

func TestARunningEraseLeavesItsSlotToInstalls(t *testing.T) {
	w := openErase(t)
	window := Window{Kind: WindowKindErase, ReportExpires: w.clock.Now().Add(time.Hour), Erase: &EraseStatus{}}
	if !window.HoldsSlot(w.clock.Now()) {
		t.Fatal("an erase that is still booting holds no slot")
	}
	window.Erase.State = EraseRunning
	if window.HoldsSlot(w.clock.Now()) || !window.Live(w.clock.Now()) {
		t.Fatal("a running erase holds a slot or no longer holds its server")
	}
}

// TestEvidenceClientDrivesTheLargestErase authorizes and reads an erase
// of sixteen drives with the longest serial numbers over TLS.
func TestEvidenceClientDrivesTheLargestErase(t *testing.T) {
	ca := newAuthority(t)
	f := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
	f.root = string(ca.pem)
	_, evidence := tlsBootService(t, f.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client := evidenceClient(t, f, evidence.URL, ca.pem, tokenFile(t))
	request := f.eraseRequest()
	request.Erase.Disks = nil
	post := ErasePost{Run: eraseRun, State: EraseReady}
	for index := range MaxEraseDisks {
		serial := strings.Repeat("S", 55) + string(rune('a'+index))
		// The widest disk the contract names: a block erase with the
		// largest Canary check.
		request.Erase.Disks = append(request.Erase.Disks, EraseDisk{Serial: serial, SizeBytes: 1 << 46, Method: EraseBlockErase, Verify: EraseVerifyCanary, Samples: MaxCanarySamples})
		post.Disks = append(post.Disks, ErasedDisk{Serial: serial, SizeBytes: 1 << 46, Method: EraseBlockErase, Verify: EraseVerifyCanary, Samples: MaxCanarySamples})
	}
	key := WindowKey(eraseOp)
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	opened, _, err := client.Window(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	f.pin(request, installSource)
	w := eraseWindow{f, t, f.capability(installSource, request.MACs[0])}
	if code := w.post(post); code != http.StatusAccepted {
		t.Fatalf("ready: %d", code)
	}
	grant := EraseAuthorization{Operation: eraseOp, Fence: 5, BootSecretSHA256: opened.BootSecretSHA256, Run: eraseRun}
	stale := grant
	stale.Run = "ffffffffffffffff"
	if err := client.AuthorizeErase(t.Context(), key, stale); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("authorized another start of the installer: %v", err)
	}
	for range 2 {
		if err := client.AuthorizeErase(t.Context(), key, grant); err != nil {
			t.Fatal(err)
		}
	}
	post.State = EraseDone
	for index := range post.Disks {
		post.Disks[index].WrittenBytes, post.Disks[index].VerifiedBytes = 1<<46, CanarySampleBytes(1<<46, MaxCanarySamples)
	}
	post.BootEntries = cleaned()
	if code := w.post(post); code != http.StatusNoContent {
		t.Fatalf("erased: %d", code)
	}
	status, found, err := client.Window(t.Context(), key)
	if err != nil || !found || status.Erase == nil || status.Erase.State != EraseDone || status.Erase.AuthorizedAt == nil || !slices.Equal(status.Erase.Disks, post.Disks) || status.BootEntries == nil || !status.BootEntries.Equal(*cleaned()) {
		t.Fatalf("status %+v, %v, %v", status, found, err)
	}
}

// TestAClosedEraseWindowFreesTheServer: while an erase window is open the
// endpoint refuses the Device another. Once its owner closed it, the
// installer's next post is refused, which ends the erase, and the next
// operation's window opens.
func TestAClosedEraseWindowFreesTheServer(t *testing.T) {
	w := openErase(t)
	key := WindowKey(eraseOp)
	if code := w.post(erasePost(EraseReady)); code != http.StatusAccepted {
		t.Fatalf("ready: %d", code)
	}
	if code := w.grant(nil); code != http.StatusNoContent {
		t.Fatalf("authorize: %d", code)
	}
	if code := w.post(erasePost(EraseRunning, 4096)); code != http.StatusNoContent {
		t.Fatalf("running: %d", code)
	}
	next := w.eraseRequest()
	next.Operation, next.Fence = "default/server-erase/devicewipe.release-2/6", 6
	next.Erase.Operation = WindowKey(next.Operation)
	if got := w.open(next); got.code != http.StatusConflict {
		t.Fatalf("a second window for the Device: %d %s", got.code, got.body)
	}
	status, _ := w.status(key)
	owner, _ := json.Marshal(DiskBootConfirmation{Operation: eraseOp, Fence: 5, BootSecretSHA256: status.BootSecretSHA256})
	if got := call(w.evidence, http.MethodPost, EvidenceWindowPath(key)+closeOwnedSuffix, installSource, owner, true); got.code != http.StatusNoContent {
		t.Fatalf("close: %d %s", got.code, got.body)
	}
	if code := w.post(erasePost(EraseRunning, 8192)); code < 400 || code >= 500 {
		t.Fatalf("a post after the close: %d", code)
	}
	if got := w.open(next); got.code != http.StatusOK {
		t.Fatalf("the next window: %d %s", got.code, got.body)
	}
}
