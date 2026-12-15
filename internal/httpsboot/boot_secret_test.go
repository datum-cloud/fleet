package httpsboot

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// answer is everything a caller of the boot port can observe: the status,
// the headers and the body.
type answer struct {
	code   int
	header http.Header
	body   string
}

func observe(handler http.Handler, method, target string, from netip.Addr, body []byte) answer {
	request := httptest.NewRequest(method, target, bytes.NewReader(body))
	request.RemoteAddr = from.String() + ":40000"
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return answer{code: recorder.Code, header: recorder.Header().Clone(), body: recorder.Body.String()}
}

// internalCapability reads a window's capability from the endpoint's state:
// no caller can learn it before the window is pinned.
func (f *installFixture) internalCapability(key string) string {
	return f.kept(key).Capability
}

// Only a GET of the window's loader URL pins it. A caller that knows the
// boot MAC, the capability, the window key or even the report token, but not
// the boot secret, gets the answer of an unknown path and changes nothing.
func TestOnlyTheBootSecretPinsAWindow(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	secret, capability := f.secret(request), f.internalCapability(key)
	unknown := observe(f.boot, http.MethodGet, "/boot/v1/nothing-here", otherSource, nil)
	if unknown.code != http.StatusNotFound {
		t.Fatalf("an unknown path: %d", unknown.code)
	}
	report, _ := json.Marshal(installReport(request.Operation))
	events := f.events.String()
	for name, attempt := range map[string]struct {
		method, path string
		body         []byte
	}{
		"next for a window MAC":         {http.MethodGet, NextPath(installMACs[0]), nil},
		"next for the other window MAC": {http.MethodGet, NextPath(installMACs[1]), nil},
		"kernel by capability":          {http.MethodGet, WindowPath(capability, WindowKernel), nil},
		"initrd by capability":          {http.MethodGet, WindowPath(capability, WindowInitrd), nil},
		"config by capability":          {http.MethodGet, WindowPath(capability, WindowConfig), nil},
		"installer status":              {http.MethodPost, WindowPath(capability, WindowStatusFile), []byte(`{"state":"started"}`)},
		"report with the token":         {http.MethodPost, ReportPath(key), report},
		"unknown boot secret":           {http.MethodGet, BootSecretPath(strings.Repeat("0", 64)), nil},
		"uppercase boot secret":         {http.MethodGet, BootSecretPath(strings.ToUpper(secret)), nil},
		"truncated boot secret":         {http.MethodGet, BootSecretPath(secret[:63]), nil},
		"boot secret and a query":       {http.MethodGet, BootSecretPath(secret) + "?x=1", nil},
		"boot secret in the query":      {http.MethodGet, LoaderPath + "?secret=" + secret, nil},
		"boot secret and another file":  {http.MethodGet, BootSecretPrefix + secret + "/" + WindowKernel, nil},
		"boot secret and a longer path": {http.MethodGet, BootSecretPath(secret) + "/x", nil},
		"POST to the loader URL":        {http.MethodPost, BootSecretPath(secret), nil},
		"the window key as a secret":    {http.MethodGet, BootSecretPrefix + key + "/" + BootSecretLoader, nil},
		"the capability as a secret":    {http.MethodGet, BootSecretPath(capability), nil},
		"the secret as a capability":    {http.MethodGet, WindowPath(secret, WindowConfig), nil},
	} {
		for _, from := range []netip.Addr{installSource, otherSource} {
			if got := observe(f.boot, attempt.method, attempt.path, from, attempt.body); !reflect.DeepEqual(got, unknown) {
				t.Errorf("%s from %s was not answered as an unknown path: %+v", name, from, got)
			}
		}
	}
	status, _ := f.status(key)
	if status.Source != "" || status.Served != (Served{}) || status.Installer.State != "" || status.Report != nil || status.Rejected != 0 || status.Duplicates != 0 || !status.FetchOpen {
		t.Fatalf("a request without the boot secret changed the window: %+v", status)
	}
	if f.events.String() != events {
		t.Fatalf("a request without the boot secret emitted an event: %s", f.events.String())
	}

	// A HEAD, which firmware may send for the size, is answered and pins
	// nothing.
	head := observe(f.boot, http.MethodHead, BootSecretPath(secret), otherSource, nil)
	if head.code != http.StatusOK || head.body != "" || head.header.Get("Content-Length") != observe(f.boot, http.MethodHead, LoaderPath, otherSource, nil).header.Get("Content-Length") {
		t.Fatalf("HEAD of the window's loader URL: %+v", head)
	}
	if status, _ := f.status(key); status.Source != "" || status.Served.Loader {
		t.Fatalf("a HEAD pinned the window or counted as a delivery: %+v", status)
	}

	first := netip.MustParseAddr("203.0.113.77")
	public := observe(f.boot, http.MethodGet, LoaderPath, first, nil)
	got := observe(f.boot, http.MethodGet, BootSecretPath(secret), first, nil)
	if !reflect.DeepEqual(got, public) || got.body != string(loader) {
		t.Fatalf("the window's loader URL did not serve the public loader's bytes and headers: %d", got.code)
	}
	if status, _ := f.status(key); status.Source != first.String() || !status.Served.Loader || status.Served.Script {
		t.Fatalf("status after the loader fetch %+v", status)
	}
	if !strings.Contains(f.events.String(), `"event":"window-pinned"`) || !strings.Contains(f.events.String(), `"source":"203.0.113.77"`) {
		t.Fatalf("no pin event: %s", f.events.String())
	}

	// Firmware that retries is served again; every other source, HEAD
	// included, is answered as an unknown path and cannot take the pin.
	if again := observe(f.boot, http.MethodGet, BootSecretPath(secret), first, nil); !reflect.DeepEqual(again, public) {
		t.Fatalf("the pinned source's retry: %d", again.code)
	}
	if again := observe(f.boot, http.MethodHead, BootSecretPath(secret), first, nil); again.code != http.StatusOK {
		t.Fatalf("the pinned source's HEAD: %d", again.code)
	}
	for _, second := range []netip.Addr{installSource, otherSource} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			want := observe(f.boot, method, "/boot/v1/nothing-here", second, nil)
			if got := observe(f.boot, method, BootSecretPath(secret), second, nil); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s of the loader URL from %s after the pin: %+v", method, second, got)
			}
		}
	}
	cap := f.capability(first, installMACs[1])
	if cap != capability {
		t.Fatal("the pinned source's script names another capability")
	}
	for _, second := range []netip.Addr{installSource, otherSource} {
		for name, attempt := range map[string]struct {
			method, path string
			body         []byte
		}{
			"next":             {http.MethodGet, NextPath(installMACs[0]), nil},
			"kernel":           {http.MethodGet, WindowPath(cap, WindowKernel), nil},
			"initrd":           {http.MethodGet, WindowPath(cap, WindowInitrd), nil},
			"config":           {http.MethodGet, WindowPath(cap, WindowConfig), nil},
			"installer status": {http.MethodPost, WindowPath(cap, WindowStatusFile), []byte(`{"state":"written"}`)},
			"report":           {http.MethodPost, ReportPath(key), report},
		} {
			if got := observe(f.boot, attempt.method, attempt.path, second, attempt.body); !reflect.DeepEqual(got, unknown) {
				t.Fatalf("%s from %s after the pin was not answered as an unknown path: %+v", name, second, got)
			}
		}
	}
	if got := call(f.boot, http.MethodGet, WindowPath(cap, WindowConfig), first, nil, false); got.code != http.StatusOK {
		t.Fatalf("the pinned source lost its config: %d", got.code)
	}
	if got := f.report(key, first, installReport(request.Operation)); got.code != http.StatusOK {
		t.Fatalf("the pinned source's report: %d %s", got.code, got.body)
	}
	status, _ = f.status(key)
	if status.Source != first.String() || status.Report == nil || status.Report.From != first.String() || status.Rejected != 0 || status.Installer.State != "" {
		t.Fatalf("status %+v", status)
	}
	if strings.Count(f.events.String(), `"event":"window-pinned"`) != 1 {
		t.Fatalf("the window was pinned more than once: %s", f.events.String())
	}

	// A new window for the Device has its own secret and starts unpinned.
	f.close(key)
	next := f.request("op-next", "default/server-example", installMACs...)
	f.open(next)
	if f.secret(next) == secret {
		t.Fatal("two windows share a boot secret")
	}
	if got := observe(f.boot, http.MethodGet, BootSecretPath(secret), otherSource, nil); !reflect.DeepEqual(got, unknown) {
		t.Fatalf("the closed window's boot secret opened the Device's next window: %+v", got)
	}
	if status, _ := f.status(WindowKey(next.Operation)); status.Source != "" {
		t.Fatalf("a new window inherited the pin %q", status.Source)
	}
	f.pin(next, otherSource)
	if status, _ := f.status(WindowKey(next.Operation)); status.Source != otherSource.String() {
		t.Fatalf("the new window pinned to %q", status.Source)
	}
	assertNoSecrets(t, f, secret, f.secret(next), capability)
}

func TestAnUnpinnedWindowIsPinnedToNobody(t *testing.T) {
	if (Window{}).PinnedTo(netip.Addr{}) {
		t.Fatal("an unpinned window is pinned to a request with no source")
	}
}

// Sources that present the same boot secret at once: exactly one is pinned
// and served, and every other is answered as an unknown path.
func TestConcurrentLoaderFetchesPinOneSource(t *testing.T) {
	for range 20 {
		f := newInstallFixture(t)
		request := f.defaultRequest()
		key := WindowKey(request.Operation)
		f.open(request)
		path := BootSecretPath(f.secret(request))
		const sources = 16
		codes := make([]int, sources)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for n := range sources {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[n] = call(f.boot, http.MethodGet, path, netip.AddrFrom4([4]byte{203, 0, 113, byte(n + 1)}), nil, false).code
			}()
		}
		close(start)
		wg.Wait()
		winner := -1
		for n, code := range codes {
			switch {
			case code == http.StatusOK && winner < 0:
				winner = n
			case code != http.StatusNotFound:
				t.Fatalf("source %d: %d, after source %d was pinned", n, code, winner)
			}
		}
		status, _ := f.status(key)
		if winner < 0 || status.Source != netip.AddrFrom4([4]byte{203, 0, 113, byte(winner + 1)}).String() {
			t.Fatalf("winner %d, pinned to %q", winner, status.Source)
		}
		if strings.Count(f.events.String(), `"event":"window-pinned"`) != 1 {
			t.Fatalf("pin events: %s", f.events.String())
		}
	}
}

// A boot secret opens nothing once its window closed or its fetch ended,
// for the pinned source too, and the answer is that of an unknown path.
func TestABootSecretEndsWithItsWindow(t *testing.T) {
	for name, end := range map[string]func(*installFixture, string){
		"closed":      func(f *installFixture, key string) { f.close(key) },
		"fetch ended": func(f *installFixture, _ string) { f.clock.Advance(InstallFetchWindow) },
	} {
		for _, pinned := range []bool{false, true} {
			f := newInstallFixture(t)
			request := f.defaultRequest()
			key := WindowKey(request.Operation)
			f.open(request)
			if pinned {
				f.pin(request, installSource)
			}
			end(f, key)
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				for _, from := range []netip.Addr{installSource, otherSource} {
					want := observe(f.boot, method, "/boot/v1/nothing-here", from, nil)
					if got := observe(f.boot, method, BootSecretPath(f.secret(request)), from, nil); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s, pinned %v: %s from %s still answered: %+v", name, pinned, method, from, got)
					}
				}
			}
			status, _ := f.status(key)
			if want := map[bool]string{true: installSource.String()}[pinned]; status.Source != want {
				t.Fatalf("%s, pinned %v: a fetch after the end left the window pinned to %q", name, pinned, status.Source)
			}
			// The same request again is answered without a secret that
			// could open the ended window.
			data, _ := json.Marshal(request)
			again := call(f.evidence, http.MethodPut, EvidenceWindowPath(key), workerSource, data, true)
			if _, err := DecodeOpenedWindow(strings.NewReader(again.body)); err == nil || strings.Contains(again.body, f.secret(request)) {
				t.Fatalf("%s: an ended window's open answered with a boot secret the worker would arm: %d", name, again.code)
			}
		}
	}
}

// The repeat of an open whose window no longer keeps its boot secret is
// refused. It is never answered 200 with an empty secret, which the worker
// would arm a boot with.
func TestARepeatedOpenWithoutItsBootSecretIsRefused(t *testing.T) {
	store := NewMemoryWindowStore()
	f := newInstallFixture(t, func(options *InstallOptions) { options.Store = store })
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	if got := f.open(request); got.code != http.StatusOK {
		t.Fatalf("the open: %d %s", got.code, got.body)
	}
	status, _ := f.status(key)
	if err := store.DropSecrets(context.Background(), key, status.BootSecretSHA256, SecretBoot); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(request)
	again := call(f.evidence, http.MethodPut, EvidenceWindowPath(key), workerSource, data, true)
	if again.code != http.StatusConflict || strings.Contains(again.body, "bootSecret") {
		t.Fatalf("the repeat of an open whose boot secret was dropped: %d %s", again.code, again.body)
	}
}

// The open's answer is the only place the boot secret appears, and an
// identical open answers with the same one.
func TestTheBootSecretIsReturnedOnlyByTheOpen(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	first := f.open(request)
	secret := f.secret(request)
	if !ValidSecret(secret) || secret != strings.ToLower(secret) || !strings.Contains(first.body, `"bootSecret":"`+secret+`"`) {
		t.Fatalf("the open did not answer with a lowercase hex boot secret: %s", first.body)
	}
	if again := f.open(request); again.body != first.body || f.secret(request) != secret {
		t.Fatal("an identical open answered with another window or secret")
	}
	f.pin(request, installSource)
	if again := f.open(request); f.secret(request) != secret || again.code != http.StatusOK {
		t.Fatal("an identical open after the pin lost the secret")
	}
	read := call(f.evidence, http.MethodGet, EvidenceWindowPath(key), workerSource, nil, true)
	if read.code != http.StatusOK || strings.Contains(read.body, secret) || strings.Contains(read.body, "bootSecret\"") || !strings.Contains(read.body, `"bootSecretSHA256":"`+SecretSHA256(secret)+`"`) {
		t.Fatalf("the status read carries the boot secret or lost its digest: %s", read.body)
	}
	deliveries := call(f.evidence, http.MethodGet, EvidencePath, workerSource, nil, true)
	if strings.Contains(deliveries.body, secret) || !strings.Contains(deliveries.body, RouteWindowLoader) {
		t.Fatalf("the deliveries carry the boot secret or lost the loader fetch: %s", deliveries.body)
	}
	other := f.request("op-other", "default/other", "02:00:00:00:00:0c")
	f.open(other)
	if f.secret(other) == secret {
		t.Fatal("two live windows share a boot secret")
	}
	if got := f.fetchLoader(other, installSource); got.code != http.StatusOK {
		t.Fatalf("one source could not boot two windows with their own secrets: %d", got.code)
	}
	assertNoSecrets(t, f, secret, f.secret(other))
}

// The public loader says nothing about windows: it is served identically
// with none, with an unpinned one and with one pinned elsewhere, and it
// pins nothing.
func TestThePublicLoaderSaysNothingAboutWindows(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	fetch := func() [2]answer {
		return [2]answer{observe(f.boot, http.MethodGet, LoaderPath, otherSource, nil), observe(f.boot, http.MethodHead, LoaderPath, otherSource, nil)}
	}
	none := fetch()
	if none[0].code != http.StatusOK || none[0].body != string(loader) || none[1].code != http.StatusOK {
		t.Fatalf("the public loader with no window: %d %d", none[0].code, none[1].code)
	}
	f.open(request)
	if unpinned := fetch(); !reflect.DeepEqual(unpinned, none) {
		t.Fatal("the public loader answers differently while a window is open")
	}
	if status, _ := f.status(key); status.Source != "" || status.Served.Loader {
		t.Fatalf("the public loader pinned or served a window: %+v", status)
	}
	f.pin(request, installSource)
	if pinned := fetch(); !reflect.DeepEqual(pinned, none) {
		t.Fatal("the public loader answers differently while a window is pinned")
	}
	if got := call(f.boot, http.MethodGet, NextPath(installMACs[0]), otherSource, nil, false); got.code != http.StatusNotFound {
		t.Fatalf("a source that fetched only the public loader got the window's script: %d", got.code)
	}
	if status, _ := f.status(key); status.Source != installSource.String() {
		t.Fatalf("the public loader moved the pin to %q", status.Source)
	}
}

// A caller that is not the pinned source cannot grow a window's counters or
// the event log through the report route, whatever it sends; the pinned
// source's refused reports are counted and emitted up to a bound.
func TestReportRefusalsAreBounded(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	key := WindowKey(request.Operation)
	f.open(request)
	valid, _ := json.Marshal(installReport(request.Operation))
	wrong := installReport(request.Operation)
	wrong.Token = strings.Repeat("f", 64)
	wrongToken, _ := json.Marshal(wrong)
	unknown := observe(f.boot, http.MethodPost, ReportPath(WindowKey("never opened")), otherSource, valid)
	if unknown.code != http.StatusNotFound {
		t.Fatalf("a report for an unknown key: %d", unknown.code)
	}
	anonymous := func(stage string) {
		t.Helper()
		before, _ := f.status(key)
		events := f.events.String()
		for range 200 {
			for _, body := range [][]byte{valid, wrongToken, []byte("{"), nil} {
				if got := observe(f.boot, http.MethodPost, ReportPath(key), otherSource, body); !reflect.DeepEqual(got, unknown) {
					t.Fatalf("%s: a report from another source was not answered as an unknown key: %+v", stage, got)
				}
			}
		}
		if after, _ := f.status(key); !reflect.DeepEqual(after, before) || f.events.String() != events {
			t.Fatalf("%s: reports from another source changed the window or emitted events: %+v", stage, after)
		}
	}
	anonymous("unpinned")
	if got := observe(f.boot, http.MethodPost, ReportPath(key), installSource, valid); !reflect.DeepEqual(got, unknown) {
		t.Fatalf("a report to a window no boot has pinned: %+v", got)
	}
	if status, _ := f.status(key); status.Source != "" || status.Report != nil || status.Rejected != 0 {
		t.Fatalf("a report pinned or used an unpinned window: %+v", status)
	}
	f.pin(request, installSource)
	anonymous("pinned")

	for n := range MaxRejectedReports + 25 {
		if got := call(f.boot, http.MethodPost, ReportPath(key), installSource, wrongToken, false); got.code != http.StatusForbidden || got.body != `{"report":"rejected-token"}` {
			t.Fatalf("wrong token %d from the pinned source: %d %s", n, got.code, got.body)
		}
	}
	status, _ := f.status(key)
	if status.Rejected != MaxRejectedReports || strings.Count(f.events.String(), `"outcome":"rejected-token"`) != MaxRejectedReports {
		t.Fatalf("refused reports were not bounded at %d: counted %d, emitted %d", MaxRejectedReports, status.Rejected, strings.Count(f.events.String(), `"outcome":"rejected-token"`))
	}
	if got := call(f.boot, http.MethodPost, ReportPath(key), installSource, valid, false); got.code != http.StatusOK || got.body != `{"report":"accepted"}` {
		t.Fatalf("the pinned source's report after refused ones: %d %s", got.code, got.body)
	}
	if !strings.Contains(f.events.String(), `"outcome":"accepted"`) {
		t.Fatal("the accepted report emitted no event once the refusals reached their bound")
	}
	anonymous("reported")
	f.clock.Advance(2 * time.Hour)
	if got := call(f.boot, http.MethodPost, ReportPath(key), installSource, valid, false); got.code != http.StatusForbidden || got.body != `{"report":"rejected-window"}` {
		t.Fatalf("a report after the report window: %d %s", got.code, got.body)
	}
	if status, _ := f.status(key); status.Rejected != MaxRejectedReports || strings.Contains(f.events.String(), `"outcome":"rejected-window"`) {
		t.Fatalf("a refusal past the bound was counted or emitted: %+v", status)
	}
}

func TestAWindowTakesAShortBootSecretOnlyForAWorkerThatAsks(t *testing.T) {
	for name, test := range map[string]struct {
		header string
		short  bool
	}{"asked for": {ShortBootSecret, true}, "not asked for": {"", false}, "another value": {"long", false}} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			request := f.defaultRequest()
			open := func(header string) OpenedWindow {
				data, _ := json.Marshal(request)
				r := httptest.NewRequest(http.MethodPut, EvidenceWindowPath(WindowKey(request.Operation)), bytes.NewReader(data))
				r.RemoteAddr = workerSource.String() + ":40000"
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set(BootSecretHeader, header)
				recorder := httptest.NewRecorder()
				f.evidence.ServeHTTP(recorder, r)
				opened, err := DecodeOpenedWindow(recorder.Body)
				if err != nil {
					t.Fatalf("open: %d %v", recorder.Code, err)
				}
				return opened
			}
			opened := open(test.header)
			if validShortBootSecret(opened.BootSecret) != test.short || ValidSecret(opened.BootSecret) == test.short {
				t.Fatalf("boot secret %q", opened.BootSecret)
			}
			if again := open(ShortBootSecret); again.BootSecret != opened.BootSecret {
				t.Fatal("a repeated open changed the window's boot secret")
			}
			unknown, err := NewBootSecret()
			if err != nil {
				t.Fatal(err)
			}
			if got := observe(f.boot, http.MethodGet, BootSecretPath(unknown), otherSource, nil); got.code != http.StatusNotFound {
				t.Fatalf("an unknown short secret: %d", got.code)
			}
			if got := observe(f.boot, http.MethodGet, BootSecretPath(opened.BootSecret), installSource, nil); got.code != http.StatusOK || got.body != string(loader) {
				t.Fatalf("the loader: %d", got.code)
			}
			if got := observe(f.boot, http.MethodGet, BootSecretPath(opened.BootSecret), otherSource, nil); got.code != http.StatusNotFound {
				t.Fatalf("the loader from another source: %d", got.code)
			}
			if strings.Contains(f.events.String(), opened.BootSecret) {
				t.Fatal("the boot secret was logged")
			}
		})
	}
}

func TestTheLongestWindowURLFitsItsLimit(t *testing.T) {
	boot, err := ParseBootURL("https://203.0.113.200" + LoaderPath)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := NewBootSecret()
	if err != nil {
		t.Fatal(err)
	}
	longest := len(boot.WindowURL(secret)) - len(boot.Addr.String()) + len("255.255.255.255")
	if longest != 56 || longest > MaxWindowURLLength {
		t.Fatalf("the longest window URL is %d characters", longest)
	}
}
