package httpsboot

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/sealed"
)

const bootstrapMismatch = "the window config's bootstrap data does not match its digest\n"

func TestBootstrapMatchesTheSealedDigest(t *testing.T) {
	data := bootstrapData(t, 512)
	good := BootstrapConfig{Digest: sealed.Digest(bootstrapSalt, data), Salt: bootstrapSalt, Data: data}
	if !good.Matches() {
		t.Fatal("the sealed store's digest of the salt and data does not match")
	}
	flip := func(b []byte, at int) []byte { out := bytes.Clone(b); out[at] ^= 1; return out }
	for name, config := range map[string]BootstrapConfig{
		"a changed data byte":       {Digest: good.Digest, Salt: good.Salt, Data: flip(data, len(data)/2)},
		"a changed last data byte":  {Digest: good.Digest, Salt: good.Salt, Data: flip(data, len(data)-1)},
		"a changed salt byte":       {Digest: good.Digest, Salt: flip(bootstrapSalt, 0), Data: data},
		"a truncated data":          {Digest: good.Digest, Salt: good.Salt, Data: data[:len(data)-1]},
		"the salt after the data":   {Digest: sealed.Digest(data, bootstrapSalt), Salt: good.Salt, Data: data},
		"the data alone":            {Digest: Digest(data), Salt: good.Salt, Data: data},
		"an upper-case digest":      {Digest: "sha256:" + strings.ToUpper(strings.TrimPrefix(good.Digest, "sha256:")), Salt: good.Salt, Data: data},
		"a digest without a prefix": {Digest: strings.TrimPrefix(good.Digest, "sha256:"), Salt: good.Salt, Data: data},
		"no digest":                 {Salt: good.Salt, Data: data},
	} {
		if config.Matches() {
			t.Errorf("%s: matched", name)
		}
	}
}

// bootstrapRequest is the fixture's default request carrying size bytes of
// bootstrap data under a matching digest.
func (f *installFixture) bootstrapRequest(size int) OpenRequest {
	f.t.Helper()
	request := f.defaultRequest()
	request.Config = withBootstrap(f.t, request.Config, size)
	return request
}

// heldPayload reports whether any window still holds the bootstrap data.
func (f *installFixture) heldPayload(data []byte) bool {
	encoded := []byte(base64.StdEncoding.EncodeToString(data))
	for _, w := range f.windows() {
		if config := f.kept(w.Key).Config; bytes.Contains(config, encoded) || bytes.Contains(config, []byte(userDataMarker)) {
			return true
		}
	}
	return false
}

func TestEndpointRefusesABootstrapDigestMismatch(t *testing.T) {
	flip := func(b []byte) []byte { out := bytes.Clone(b); out[len(out)/2] ^= 1; return out }
	for name, change := range map[string]func(*BootstrapConfig){
		"changed data":            func(b *BootstrapConfig) { b.Data = flip(b.Data) },
		"another salt":            func(b *BootstrapConfig) { b.Salt = flip(b.Salt) },
		"another payload's":       func(b *BootstrapConfig) { b.Digest = sealed.Digest(b.Salt, bootstrapData(t, 300)) },
		"an unsalted digest":      func(b *BootstrapConfig) { b.Digest = Digest(b.Data) },
		"the largest data, wrong": func(b *BootstrapConfig) { b.Data = flip(bootstrapData(t, MaxBootstrapDataBytes)) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			request := f.bootstrapRequest(256)
			change(request.Config.Bootstrap)
			key := WindowKey(request.Operation)
			got := f.open(request)
			if got.code != http.StatusBadRequest || got.body != bootstrapMismatch {
				t.Fatalf("open: %d %q, want 400 %q", got.code, got.body, bootstrapMismatch)
			}
			if _, code := f.status(key); code != http.StatusNotFound {
				t.Fatalf("a refused open left a window: %d", code)
			}
			if f.heldPayload(request.Config.Bootstrap.Data) || f.events.String() != "" || len(f.server.Snapshot().Deliveries) != 0 {
				t.Fatalf("a refused open left state: events %q", f.events.String())
			}
			matching := f.bootstrapRequest(256)
			if got := f.open(matching); got.code != http.StatusOK {
				t.Fatalf("the matching open after a refusal: %d %s", got.code, got.body)
			}
		})
	}
}

func TestEndpointRefusesBootstrapDataOverItsBound(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	data := bootstrapData(t, MaxBootstrapDataBytes+1)
	request.Config.Bootstrap = &BootstrapConfig{Digest: sealed.Digest(bootstrapSalt, data), Salt: bootstrapSalt, Data: data}
	if got := f.open(request); got.code != http.StatusBadRequest || got.body != "the window request does not validate\n" {
		t.Fatalf("an open with %d bytes of bootstrap data: %d %q", len(data), got.code, got.body)
	}
	if f.heldPayload(data) {
		t.Fatal("the endpoint kept bootstrap data over its bound")
	}
	if got := f.open(f.bootstrapRequest(MaxBootstrapDataBytes)); got.code != http.StatusOK {
		t.Fatalf("an open with exactly %d bytes of bootstrap data: %d %s", MaxBootstrapDataBytes, got.code, got.body)
	}
}

func TestEndpointServesBootstrapDataOnce(t *testing.T) {
	f := newInstallFixture(t)
	request := f.bootstrapRequest(4096)
	key := WindowKey(request.Operation)
	if got := f.open(request); got.code != http.StatusOK {
		t.Fatalf("open: %d %s", got.code, got.body)
	}
	if got := f.open(request); got.code != http.StatusOK {
		t.Fatalf("an identical open did not answer the window: %d %s", got.code, got.body)
	}
	if !f.heldPayload(request.Config.Bootstrap.Data) {
		t.Fatal("the open window does not hold the bootstrap data")
	}
	f.pin(request, installSource)
	capability := f.capability(installSource, installMACs[0])
	config := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	served, err := DecodeInstallConfig(strings.NewReader(config.body))
	if config.code != http.StatusOK || err != nil || served.Bootstrap == nil || !served.Bootstrap.Matches() || !bytes.Equal(served.Bootstrap.Data, request.Config.Bootstrap.Data) {
		t.Fatalf("the installer did not get the bootstrap data: %d %v", config.code, err)
	}
	// The data is kept until the installer's first status shows the config
	// arrived, and not a moment longer.
	if got := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"started"}`), false); got.code != http.StatusNoContent {
		t.Fatalf("the installer's first status: %d %s", got.code, got.body)
	}
	if f.heldPayload(request.Config.Bootstrap.Data) {
		t.Fatal("the endpoint kept the bootstrap data after the installer's first status")
	}
	if again := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); again.code != http.StatusGone || again.body != "" {
		t.Fatalf("a second config fetch: %d %q", again.code, again.body)
	}
	if status, _ := f.status(key); !status.Served.Config || !status.FetchOpen {
		t.Fatalf("status after the config was served: %+v", status)
	}
}

func TestEndpointDropsBootstrapDataWhenTheWindowEnds(t *testing.T) {
	for name, end := range map[string]func(*installFixture, OpenRequest){
		"close": func(f *installFixture, request OpenRequest) {
			if code := f.close(WindowKey(request.Operation)); code != http.StatusNoContent {
				f.t.Fatalf("close: %d", code)
			}
		},
		"fetch expiry": func(f *installFixture, request OpenRequest) {
			f.clock.Advance(InstallFetchWindow)
			f.status(WindowKey(request.Operation))
		},
		"report expiry": func(f *installFixture, request OpenRequest) {
			f.clock.Advance(time.Hour)
			f.status(WindowKey(request.Operation))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t)
			request := f.bootstrapRequest(4096)
			if got := f.open(request); got.code != http.StatusOK {
				t.Fatalf("open: %d %s", got.code, got.body)
			}
			f.pin(request, installSource)
			capability := f.capability(installSource, installMACs[0])
			end(f, request)
			if f.heldPayload(request.Config.Bootstrap.Data) {
				t.Fatal("the endpoint kept the bootstrap data after the window ended")
			}
			if got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); got.code != http.StatusNotFound || strings.Contains(got.body, userDataMarker) {
				t.Fatalf("the config after the window ended: %d", got.code)
			}
		})
	}
	t.Run("restart", func(t *testing.T) {
		f := newInstallFixture(t)
		request := f.bootstrapRequest(4096)
		if got := f.open(request); got.code != http.StatusOK {
			t.Fatalf("open: %d %s", got.code, got.body)
		}
		restarted := newInstallFixture(t)
		if restarted.heldPayload(request.Config.Bootstrap.Data) {
			t.Fatal("a new endpoint holds another's bootstrap data")
		}
		if _, code := restarted.status(WindowKey(request.Operation)); code != http.StatusNotFound {
			t.Fatalf("a new endpoint knows the window: %d", code)
		}
	})
}

// lockedBuffer collects net/http's error log, written from server goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

func TestEndpointNeverLogsBootstrapData(t *testing.T) {
	f := newInstallFixture(t)
	errorLog := &lockedBuffer{}
	server := httptest.NewUnstartedServer(f.public)
	server.Config.ErrorLog = log.New(errorLog, "", 0)
	server.StartTLS()
	defer server.Close()
	client := server.Client()

	request := f.bootstrapRequest(MaxBootstrapDataBytes)
	key := WindowKey(request.Operation)
	data := request.Config.Bootstrap.Data
	encoded := base64.StdEncoding.EncodeToString(data)
	secrets := []string{userDataMarker, encoded[:64], encoded[len(encoded)/2 : len(encoded)/2+64], base64.StdEncoding.EncodeToString(bootstrapSalt)}

	var answers strings.Builder
	put := func(body []byte) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, server.URL+EvidenceWindowPath(key), bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := client.Do(req)
		if err != nil {
			t.Errorf("the open got no answer: %v", err)
			return 0
		}
		defer func() { _ = res.Body.Close() }()
		got, _ := io.ReadAll(res.Body)
		fmt.Fprintf(&answers, "%d %v %s\n", res.StatusCode, res.Header, got)
		return res.StatusCode
	}

	wrong := request
	wrongBootstrap := *request.Config.Bootstrap
	wrongBootstrap.Data = append(bytes.Clone(data[:len(data)-2]), 'y', '}')
	wrong.Config.Bootstrap = &wrongBootstrap
	wrongBody, _ := json.Marshal(wrong)
	if code := put(wrongBody); code != http.StatusBadRequest {
		t.Errorf("a mismatched open: %d", code)
	}
	if code := put(padded(t, request, MaxBootstrapOpenRequestBytes+1)); code != http.StatusBadRequest {
		t.Errorf("an oversized open: %d", code)
	}
	truncated, _ := json.Marshal(request)
	if code := put(truncated[:len(truncated)/2]); code != http.StatusBadRequest {
		t.Errorf("a truncated open: %d", code)
	}
	body, _ := json.Marshal(request)
	if code := put(body); code != http.StatusOK {
		t.Fatalf("the matching open: %d", code)
	}
	f.secrets[key] = f.secretOf(key)
	f.pin(request, installSource)
	capability := f.capability(installSource, installMACs[0])
	if got := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false); got.code != http.StatusOK || !strings.Contains(got.body, encoded) {
		t.Fatalf("the config was not served with its data: %d", got.code)
	}
	begun := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), installSource, []byte(`{"state":"started"}`), false)
	fmt.Fprintf(&answers, "%d %s\n", begun.code, begun.body)
	again := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	fmt.Fprintf(&answers, "%d %s\n", again.code, again.body)
	status := call(f.evidence, http.MethodGet, EvidenceWindowPath(key), workerSource, nil, true)
	fmt.Fprintf(&answers, "%d %s\n", status.code, status.body)
	snapshot, _ := json.Marshal(f.server.Snapshot())
	f.close(key)
	server.Close()

	var configRecord Delivery
	for _, d := range f.server.Snapshot().Deliveries {
		if d.Route == RouteInstallConfig && d.Complete {
			configRecord = d
		}
	}
	if configRecord.Bytes < int64(len(encoded)) || configRecord.Source != installSource.String() {
		t.Fatalf("the config's delivery record does not count its bytes: %+v", configRecord)
	}
	for sink, text := range map[string]string{"events": f.events.String(), "delivery log": f.logs.String(), "evidence snapshot": string(snapshot),
		"net/http error log": errorLog.String(), "answers to the worker and the installer": answers.String()} {
		if text == "" && sink != "net/http error log" {
			t.Errorf("%s: nothing was recorded, so nothing was checked", sink)
		}
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds bootstrap bytes %q", sink, secret[:16])
			}
		}
	}
	if !strings.Contains(answers.String(), strings.TrimSuffix(bootstrapMismatch, "\n")) {
		t.Fatalf("the mismatch was not refused with its message: %s", answers.String())
	}
}
