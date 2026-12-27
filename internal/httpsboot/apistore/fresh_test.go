package apistore

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/storetest"
)

// pair is two endpoint processes that share one install's window. The first
// answers whatever a test does not say otherwise, and the second is the one
// whose cache the test keeps behind.
type pair struct {
	image     *installer
	t         *testing.T
	c         *cluster
	namespace string
	stores    [2]*Store
	e         [2]endpoint
	// api counts and fails the second process's requests.
	api     *countedAPI
	request httpsboot.OpenRequest
	key     string
	opened  httpsboot.OpenedWindow
}

const pairMAC = "02:00:00:00:00:01"

// newPair starts the two processes, the second with options, and opens the
// window through the first.
func newPair(t *testing.T, c *cluster, options Options) *pair {
	t.Helper()
	p := &pair{t: t, c: c, namespace: c.namespace(t)}
	options.Namespace = p.namespace
	p.stores = [2]*Store{c.process(t, p.namespace), c.processWith(t, c.endpoint, options)}
	p.api = counted(p.stores[1])
	image := newInstaller(t)
	p.image = image
	p.e = [2]endpoint{image.endpoint(t, p.stores[0]), image.endpoint(t, p.stores[1])}
	p.request = image.request("deviceinstallation.server-example-install-abcde.7", "default/server-example", pairMAC)
	p.key = httpsboot.WindowKey(p.request.Operation)
	return p
}

func (p *pair) want(what string, got *httptest.ResponseRecorder, code int) *httptest.ResponseRecorder {
	p.t.Helper()
	if got.Code != code {
		p.t.Fatalf("%s was answered %d %s, want %d", what, got.Code, got.Body, code)
	}
	return got
}

// open opens the window through the first process.
func (p *pair) open() {
	p.t.Helper()
	opened, err := httpsboot.DecodeOpenedWindow(p.want("the open", p.e[0].open(p.request), http.StatusOK).Body)
	if err != nil {
		p.t.Fatal(err)
	}
	p.opened = opened
}

// caughtUp waits until the second process's cache shows the window and its
// Secret as the API server holds them.
func (p *pair) caughtUp() {
	p.t.Helper()
	object, secret := p.c.object(p.t, p.namespace, p.key), p.c.secretOf(p.t, p.namespace, p.key)
	eventually(p.t, "the second process to see the window and its Secret", func() bool {
		window, cached := p.stores[1].windows.inCache(p.key)
		kept, held := p.stores[1].secrets.inCache(SecretNamePrefix + p.key)
		return cached && window.ResourceVersion == object.ResourceVersion && held && kept.ResourceVersion == secret.ResourceVersion
	})
}

// freeze keeps the second process's cache of windows where it is, and its
// cache of Secrets too when secrets is set.
func (p *pair) freeze(secrets bool) {
	holdBack(p.stores[1].windows)
	if secrets {
		holdBack(p.stores[1].secrets)
	}
}

func (p *pair) loader(n int) *httptest.ResponseRecorder {
	return p.e[n].ask(false, http.MethodGet, httpsboot.BootSecretPath(p.opened.BootSecret), serverSource, nil)
}

func (p *pair) script(n int) *httptest.ResponseRecorder {
	return p.e[n].ask(false, http.MethodGet, httpsboot.NextPath(pairMAC), serverSource, nil)
}

// capability pins the window and reads its capability from the script, both
// through the first process.
func (p *pair) capability() string {
	p.t.Helper()
	p.want("the loader", p.loader(0), http.StatusOK)
	match := capabilityURL.FindStringSubmatch(p.want("the script", p.script(0), http.StatusOK).Body.String())
	if match == nil {
		p.t.Fatal("the script names no capability")
	}
	return match[1]
}

func (p *pair) file(n int, capability, file string) *httptest.ResponseRecorder {
	return p.e[n].ask(false, http.MethodGet, httpsboot.WindowPath(capability, file), serverSource, nil)
}

func (p *pair) installerStatus(n int, capability, state string) *httptest.ResponseRecorder {
	return p.e[n].ask(false, http.MethodPost, httpsboot.WindowPath(capability, httpsboot.WindowStatusFile), serverSource, []byte(`{"state":"`+state+`"}`))
}

func (p *pair) confirmDiskBoot(n int) *httptest.ResponseRecorder {
	p.t.Helper()
	status, err := httpsboot.DecodeWindowStatus(p.want("the status", p.e[n].ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(p.key), workerSource, nil), http.StatusOK).Body)
	if err != nil {
		p.t.Fatal(err)
	}
	data, err := json.Marshal(httpsboot.DiskBootConfirmation{Operation: status.Operation, Fence: status.Fence, BootSecretSHA256: status.BootSecretSHA256})
	if err != nil {
		p.t.Fatal(err)
	}
	return p.e[n].ask(true, http.MethodPost, httpsboot.EvidenceWindowPath(p.key)+httpsboot.EvidenceDiskBootSuffix, workerSource, data)
}

func (p *pair) report(n int) *httptest.ResponseRecorder {
	p.t.Helper()
	report, err := json.Marshal(httpsboot.InstallReport{Token: installToken, SystemUUID: p.request.Config.SystemUUID, RootDiskSerial: p.request.Config.TargetDisk.Serial, ImageDigest: osDigest,
		BootMode: httpsboot.BootModeUEFI, BootID: "0b5a6c1e-2f3d-4e5f-8a9b-0c1d2e3f4a5b"})
	if err != nil {
		p.t.Fatal(err)
	}
	return p.e[n].ask(false, http.MethodPost, httpsboot.ReportPath(p.key), serverSource, report)
}

// freshTests check that a process whose cache is behind another process's
// write never refuses a request because of it: each runs a route of the
// endpoint against a process whose cache is frozen.
func freshTests(t *testing.T, c *cluster) {
	ctx := context.Background()

	t.Run("a window opened just after a read that found none is served", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.freeze(true)
		// The second process reads every window, for a key nothing holds.
		if _, err := p.stores[1].Get(ctx, storetest.Key("unknown")); !errors.Is(err, httpsboot.ErrStoreNotFound) {
			t.Fatalf("an unknown key: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
		p.open()
		if _, err := p.stores[1].Get(ctx, p.key); err != nil {
			t.Fatalf("a window another process opened 200ms after this one read every window: %v", err)
		}
		p.want("the window's status", p.e[1].ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(p.key), workerSource, nil), http.StatusOK)
		p.want("the loader", p.loader(1), http.StatusOK)
	})

	t.Run("the script is served after another process pinned the window", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		p.caughtUp()
		p.freeze(true)
		p.want("the loader", p.loader(0), http.StatusOK)
		p.want("the script", p.script(1), http.StatusOK)
		if window, _ := p.stores[1].windows.inCache(p.key); window.Status.Source != "" {
			t.Fatal("the cache that was held back shows the pin")
		}
	})

	for _, file := range []string{httpsboot.WindowKernel, httpsboot.WindowInitrd, httpsboot.WindowConfig} {
		t.Run(file+" is served after another process pinned the window", func(t *testing.T) {
			p := newPair(t, c, Options{})
			p.open()
			p.caughtUp()
			p.freeze(true)
			capability := p.capability()
			p.want(file, p.file(1, capability, file), http.StatusOK)
		})
	}

	t.Run("the installer's status is taken after another process pinned the window", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		p.caughtUp()
		p.freeze(true)
		capability := p.capability()
		p.want("the installer's status", p.installerStatus(1, capability, "started"), http.StatusNoContent)
	})

	t.Run("a config the installer began with at another process is answered 410", func(t *testing.T) {
		// The second process has not heard of the pin either.
		p := newPair(t, c, Options{})
		p.open()
		p.caughtUp()
		p.freeze(true)
		capability := p.capability()
		p.want("the config", p.file(0, capability, httpsboot.WindowConfig), http.StatusOK)
		p.want("the installer's first status", p.installerStatus(0, capability, "started"), http.StatusNoContent)
		p.want("the config asked of the other process", p.file(1, capability, httpsboot.WindowConfig), http.StatusGone)

		// The second process holds the pinned window and the Secret without
		// its config, and has not heard that the config was taken.
		p = newPair(t, c, Options{})
		p.open()
		capability = p.capability()
		p.caughtUp()
		p.freeze(false)
		p.want("the config", p.file(0, capability, httpsboot.WindowConfig), http.StatusOK)
		p.want("the installer's first status", p.installerStatus(0, capability, "started"), http.StatusNoContent)
		eventually(t, "the second process to see the config dropped", func() bool {
			kept, held := p.stores[1].secrets.inCache(SecretNamePrefix + p.key)
			return held && kept.Data[secretConfig] == nil
		})
		p.want("the config asked of the other process", p.file(1, capability, httpsboot.WindowConfig), http.StatusGone)
		if window, _ := p.stores[1].windows.inCache(p.key); window.Status.ConfigTaken {
			t.Fatal("the cache that was held back shows the config taken")
		}

		// The second process holds the window with its config taken and the
		// Secret with its config, and has not heard of the first status. Its
		// cache says the config may be served again, and it is not served
		// on the cache's word.
		p = newPair(t, c, Options{})
		p.open()
		capability = p.capability()
		p.want("the config", p.file(0, capability, httpsboot.WindowConfig), http.StatusOK)
		p.caughtUp()
		p.freeze(true)
		p.want("the installer's first status", p.installerStatus(0, capability, "started"), http.StatusNoContent)
		p.want("the config asked of the other process", p.file(1, capability, httpsboot.WindowConfig), http.StatusGone)
		window, _ := p.stores[1].windows.inCache(p.key)
		kept, _ := p.stores[1].secrets.inCache(SecretNamePrefix + p.key)
		if !window.Status.ConfigTaken || window.Status.Installer != nil || kept.Data[secretConfig] == nil {
			t.Fatal("the cache that was held back does not show a config that may be served again")
		}
	})

	t.Run("the disk boot is confirmed after another process took the installer's last status", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		capability := p.capability()
		p.want("the installer's status", p.installerStatus(0, capability, "started"), http.StatusNoContent)
		p.caughtUp()
		p.freeze(true)
		p.want("the installer's status", p.installerStatus(0, capability, "written"), http.StatusNoContent)
		p.want("the disk boot confirmation", p.confirmDiskBoot(1), http.StatusNoContent)
	})

	t.Run("the report is taken after another process confirmed the disk boot", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		capability := p.capability()
		for _, state := range []string{"started", "written"} {
			p.want("the installer's status", p.installerStatus(0, capability, state), http.StatusNoContent)
		}
		p.caughtUp()
		p.freeze(true)
		p.want("a report before the disk boot", p.report(1), http.StatusTooEarly)
		p.want("the disk boot confirmation", p.confirmDiskBoot(0), http.StatusNoContent)
		p.want("the report", p.report(1), http.StatusOK)
		if window, _ := p.stores[1].windows.inCache(p.key); window.Status.ReportPhase == bootv1.ReportPhaseDiskBootObserved {
			t.Fatal("the cache that was held back shows the disk boot")
		}
	})

	t.Run("the report is taken after another process pinned the window", func(t *testing.T) {
		// The window waits for no disk boot, so nothing about it but the
		// missing pin stands between the second process and the report.
		p := newPair(t, c, Options{})
		p.request.RequireDiskBoot = false
		p.open()
		p.caughtUp()
		p.freeze(true)
		p.want("the loader", p.loader(0), http.StatusOK)
		p.want("the report", p.report(1), http.StatusOK)
		if window, _ := p.stores[1].windows.inCache(p.key); window.Status.Source != "" {
			t.Fatal("the cache that was held back shows the pin")
		}
		if report := c.object(t, p.namespace, p.key).Status.Report; report == nil {
			t.Fatal("the report that was answered 200 is not kept")
		}
	})

	t.Run("a window is closed after another process opened it under a key this process emptied", func(t *testing.T) {
		// What the second process learned stays its answer for long enough
		// that the test cannot outlast it.
		p := newPair(t, c, Options{Reuse: time.Minute})
		p.request.RequireDiskBoot = false
		p.open()
		first := p.opened
		p.caughtUp()
		p.freeze(true)
		// The second process drops the window, and the first opens the next
		// one under the key. The second has not heard of that one: all it
		// knows is that it emptied the key.
		if err := p.stores[1].Delete(ctx, p.key, first.BootSecretSHA256); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the first process to see the window dropped", func() bool {
			_, cached := p.stores[0].windows.inCache(p.key)
			return !cached
		})
		p.open()
		if p.opened.BootSecret == first.BootSecret {
			t.Fatal("the open was answered with the window that was dropped")
		}
		p.want("the close", p.e[1].ask(true, http.MethodPost, httpsboot.EvidenceWindowClosePath(p.key), workerSource, nil), http.StatusNoContent)
		if !c.object(t, p.namespace, p.key).Status.Closed {
			t.Fatal("the close was answered 204 and the window is still open")
		}
	})

	t.Run("a refusal that cannot be read for is answered 503", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		p.caughtUp()
		p.freeze(true)
		capability := p.capability()
		p.api.failing.Store(true)
		for what, got := range map[string]*httptest.ResponseRecorder{
			"the script":             p.script(1),
			"the kernel":             p.file(1, capability, httpsboot.WindowKernel),
			"the config":             p.file(1, capability, httpsboot.WindowConfig),
			"the installer's status": p.installerStatus(1, capability, "started"),
			"the report":             p.report(1),
		} {
			p.want(what+" while the API server does not answer", got, http.StatusServiceUnavailable)
		}
		p.api.failing.Store(false)
		p.want("the script once the API server answers", p.script(1), http.StatusOK)
	})

	// own is a boot-port request that presented its window's capability.
	own := httpsboot.WithReadCaller(ctx, httpsboot.ReadCaller{Verified: true, Source: serverSource})

	t.Run("a refusal past the bound on reads is answered 503", func(t *testing.T) {
		p := newPair(t, c, Options{FreshPerSecond: 0.001, FreshBurst: 1, ProbePerSecond: 0.001, ProbeBurst: 1, WorkerPerSecond: 0.001, WorkerBurst: 1})
		p.open()
		p.caughtUp()
		p.freeze(true)
		// The one read each bound allows, made before the pin so that it
		// teaches the process nothing about it: one for a secret that matches
		// no window the process holds, one for the worker, and one about the
		// window, asked by its own server.
		before := p.api.lists.Load()
		p.want("an unknown boot secret", p.e[1].ask(false, http.MethodGet, httpsboot.BootSecretPath(httpsboot.SecretSHA256("guess")), serverSource, nil), http.StatusNotFound)
		p.want("the worker's read of an unknown window", p.e[1].ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(storetest.Key("unknown")), workerSource, nil), http.StatusNotFound)
		if _, err := p.stores[1].Fresh(own, p.key, time.Now()); err != nil {
			t.Fatalf("the one read about a held window the bound allows: %v", err)
		}
		capability := p.capability()
		for what, got := range map[string]*httptest.ResponseRecorder{
			"the script":             p.script(1),
			"the kernel":             p.file(1, capability, httpsboot.WindowKernel),
			"an unknown boot secret": p.e[1].ask(false, http.MethodGet, httpsboot.BootSecretPath(httpsboot.SecretSHA256("another guess")), serverSource, nil),
			"an unknown window":      p.e[1].ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(storetest.Key("unknown")), workerSource, nil),
		} {
			p.want(what+" past the bound", got, http.StatusServiceUnavailable)
		}
		if _, err := p.stores[1].Fresh(own, p.key, time.Now()); !errors.Is(err, errLimited) {
			t.Fatalf("a fresh read past the bound: %v", err)
		}
		if made := p.api.lists.Load() - before; made < 1 || made > 3 {
			t.Fatalf("the process read every window %d times past three bounds of one", made)
		}
	})

	// Guesses draw on their own, smaller budget. Spent, it leaves the reads
	// of a window's own server, and the worker's, untouched.
	t.Run("guesses past their bound starve neither a window's server nor the worker", func(t *testing.T) {
		p := newPair(t, c, Options{FreshPerSecond: 10000, FreshBurst: 10000, WorkerPerSecond: 10000, WorkerBurst: 10000, ProbePerSecond: 0.001, ProbeBurst: 1})
		p.open()
		p.caughtUp()
		p.freeze(true)
		p.want("the first guess", p.e[1].ask(false, http.MethodGet, httpsboot.BootSecretPath(httpsboot.SecretSHA256("guess")), serverSource, nil), http.StatusNotFound)
		for what, got := range map[string]*httptest.ResponseRecorder{
			"an unknown boot secret":     p.e[1].ask(false, http.MethodGet, httpsboot.BootSecretPath(httpsboot.SecretSHA256("another guess")), serverSource, nil),
			"an unknown capability":      p.file(1, sum([]byte("guess")), httpsboot.WindowKernel),
			"an unknown MAC":             p.e[1].ask(false, http.MethodGet, httpsboot.NextPath("aa:aa:aa:aa:aa:99"), serverSource, nil),
			"an unknown window's report": p.e[1].ask(false, http.MethodPost, httpsboot.ReportPath(storetest.Key("unknown")), serverSource, []byte("{}")),
		} {
			p.want(what+" past the bound on guesses", got, http.StatusServiceUnavailable)
		}
		// The worker presented the bearer token: its reads of a key this
		// process does not hold draw on its own budget, so the open and the
		// reads of an install are not turned into 503s by guessing.
		for range 5 {
			p.want("the worker's read of an unknown window, with the guesses spent",
				p.e[1].ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(storetest.Key("unknown")), workerSource, nil), http.StatusNotFound)
		}
		other := p.image.request("deviceinstallation.other.1", "default/server-other", "aa:aa:aa:aa:aa:42")
		p.want("the worker's open, with the guesses spent", p.e[1].open(other), http.StatusOK)

		capability := p.capability()
		// The capability names the window as only its server can, so the read
		// that shows this process the pin draws on the window's budget.
		p.want("the kernel of the held window", p.file(1, capability, httpsboot.WindowKernel), http.StatusOK)
		for range 5 {
			if _, err := p.stores[1].Fresh(own, p.key, time.Now()); err != nil {
				t.Fatalf("a read about a held window, with the guesses spent: %v", err)
			}
		}
	})

	// Anyone may fetch a marker, and each looks its window up as a guess. The
	// diagnostic of a site with its own token still reads its server's marker.
	t.Run("guesses past their bound do not hide a marker from the sites", func(t *testing.T) {
		p := newPair(t, c, Options{ProbePerSecond: 0.001, ProbeBurst: 1})
		marker := func(mac string) {
			p.want("the marker", p.e[1].ask(false, http.MethodGet, httpsboot.MarkerPrefix+strings.ReplaceAll(mac, ":", "-"), serverSource, nil), http.StatusOK)
		}
		for range 20 {
			marker("aa:aa:aa:aa:aa:98")
		}
		p.want("a guess past the bound", p.e[1].ask(false, http.MethodGet, httpsboot.NextPath("aa:aa:aa:aa:aa:97"), serverSource, nil), http.StatusServiceUnavailable)
		const free = "aa:aa:aa:aa:aa:99"
		marker(free)
		for _, bearer := range []string{siteAToken, siteBToken} {
			if got := p.e[1].deliveries(bearer); !strings.Contains(got, free) {
				t.Errorf("a site does not read the marker of a server without a window: %s", got)
			}
		}
	})

	// A MAC is no secret. A caller that knows a booting server's MAC, and is
	// not the address its window is pinned to, is a guess like any other: it
	// draws on the guesses' budget, never on the one the window's own server
	// needs.
	t.Run("a caller that knows a held window's MAC is a guess", func(t *testing.T) {
		p := newPair(t, c, Options{FreshPerSecond: 0.001, FreshBurst: 1, ProbePerSecond: 10000, ProbeBurst: 10000})
		p.open()
		p.capability()
		p.caughtUp()
		for range 5 {
			p.want("the script asked for by another address", p.e[1].ask(false, http.MethodGet, httpsboot.NextPath(pairMAC), otherSource, nil), http.StatusNotFound)
			p.want("the report posted by another address", p.e[1].ask(false, http.MethodPost, httpsboot.ReportPath(p.key), otherSource, []byte("{}")), http.StatusNotFound)
		}
		if _, err := p.stores[1].Fresh(own, p.key, time.Now()); err != nil {
			t.Fatalf("the one read the window's own server may rest a refusal on was spent by a caller that knew its MAC: %v", err)
		}
		// From the pinned address the same lookups are the window's own: with
		// the guesses spent they are still read.
		q := newPair(t, c, Options{FreshPerSecond: 10000, FreshBurst: 10000, ProbePerSecond: 0.001, ProbeBurst: 1})
		q.open()
		q.capability()
		q.caughtUp()
		q.want("the first guess", q.e[1].ask(false, http.MethodGet, httpsboot.BootSecretPath(httpsboot.SecretSHA256("guess")), serverSource, nil), http.StatusNotFound)
		pinned := httpsboot.WithReadCaller(ctx, httpsboot.ReadCaller{Source: serverSource})
		for range 3 {
			if found, err := q.stores[1].FreshList(pinned, httpsboot.WindowSelector{MAC: pairMAC}, time.Now()); err != nil || len(found) != 1 {
				t.Fatalf("a lookup by MAC from the pinned address, with the guesses spent: %d windows, %v", len(found), err)
			}
			if _, err := q.stores[1].Fresh(pinned, q.key, time.Now()); err != nil {
				t.Fatalf("a lookup by key from the pinned address, with the guesses spent: %v", err)
			}
		}
		if _, err := q.stores[1].FreshList(httpsboot.WithReadCaller(ctx, httpsboot.ReadCaller{Source: otherSource}), httpsboot.WindowSelector{MAC: pairMAC}, time.Now()); !errors.Is(err, errLimited) {
			t.Fatalf("a lookup by MAC from another address, with the guesses spent: %v", err)
		}
	})

	t.Run("the repeat of an open is answered after another process replaced its window", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		first := p.opened
		ended, err := p.stores[0].Get(ctx, p.key)
		if err != nil {
			t.Fatal(err)
		}
		ended.Closed, ended.ClosedAt = true, time.Now()
		if _, err := p.stores[0].Update(ctx, ended); err != nil {
			t.Fatal(err)
		}
		p.caughtUp()
		p.freeze(true)
		// The first process drops the ended window and opens the next one
		// under the key.
		if err := p.stores[0].Delete(ctx, p.key, first.BootSecretSHA256); err != nil {
			t.Fatal(err)
		}
		p.open()
		again, err := httpsboot.DecodeOpenedWindow(p.want("the repeat of the open", p.e[1].open(p.request), http.StatusOK).Body)
		if err != nil || again.BootSecret != p.opened.BootSecret || again.BootSecret == first.BootSecret {
			t.Fatalf("the repeat was not answered with the window now under the key: %v", err)
		}
	})

	t.Run("a window opened under a key this process just emptied is read", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		p.caughtUp()
		p.freeze(true)
		if err := p.stores[1].Delete(ctx, p.key, p.opened.BootSecretSHA256); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the first process to see the window go", func() bool {
			_, cached := p.stores[0].windows.inCache(p.key)
			return !cached
		})
		p.open()
		p.want("the window's status", p.e[1].ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(p.key), workerSource, nil), http.StatusOK)
	})

	t.Run("the repeat of an open whose boot secret was dropped is refused", func(t *testing.T) {
		p := newPair(t, c, Options{})
		p.open()
		if err := p.stores[0].DropSecrets(ctx, p.key, p.opened.BootSecretSHA256, httpsboot.SecretBoot); err != nil {
			t.Fatal(err)
		}
		again := p.want("the repeat of the open", p.e[0].open(p.request), http.StatusConflict)
		if _, err := httpsboot.DecodeOpenedWindow(again.Body); err == nil {
			t.Fatal("the refusal decodes as an opened window")
		}
	})
}

// hookedAPI runs beforeDelete ahead of each delete a store makes.
type hookedAPI struct {
	client.Client
	beforeDelete func(client.Object)
}

func (h *hookedAPI) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	h.beforeDelete(object)
	return h.Client.Delete(ctx, object, options...)
}

// guardTests check the store's preconditions and expiries one at a time.
func guardTests(t *testing.T, c *cluster) {
	ctx := context.Background()
	admission := httpsboot.Admission{Now: storetest.Now}
	// twoProcesses are a process that writes and one whose trust in what it
	// learned is short, with one window the second has seen.
	twoProcesses := func(t *testing.T) (first, second *Store, window httpsboot.Window) {
		t.Helper()
		namespace := c.namespace(t)
		first, second = c.process(t, namespace), c.processWith(t, c.endpoint, Options{Namespace: namespace, Reuse: 100 * time.Millisecond})
		window, err := first.Create(ctx, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"), storetest.Secrets("a"), admission)
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "the second process to see the window", func() bool {
			seen, cached := second.windows.inCache(window.Key)
			return cached && seen.ResourceVersion == window.Revision
		})
		return first, second, window
	}

	t.Run("a leftover whose open finished behind the cache's back is not removed", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.processWith(t, c.endpoint, Options{Namespace: namespace, Grace: 3 * time.Second})
		left := c.leftover(t, namespace, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"))
		eventually(t, "the store to see the leftover", func() bool {
			_, cached := store.windows.inCache(left.Name)
			return cached
		})
		holdBack(store.windows)
		// Another process finishes the open.
		left.Status.SecretWritten = true
		if err := c.direct.Status().Update(ctx, left); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3100 * time.Millisecond)
		if again, err := store.reapOne(ctx, left.Name); err != nil || again != 0 {
			t.Fatalf("the sweep of a window whose open finished: again in %s, %v", again, err)
		}
		if seen, _ := store.windows.inCache(left.Name); seen.Status.SecretWritten {
			t.Fatal("the cache that was held back shows the finished open")
		}
		if object := c.object(t, namespace, left.Name); object.UID != left.UID || object.DeletionTimestamp != nil {
			t.Fatal("the sweep removed a window whose open had finished")
		}
	})

	t.Run("what a process learned stops answering once it is too old to trust", func(t *testing.T) {
		first, second, window := twoProcesses(t)
		holdBack(second.windows)
		window.Source = netip.MustParseAddr("192.0.2.10")
		pinned, err := second.Update(ctx, window)
		if err != nil {
			t.Fatal(err)
		}
		// The first process writes after it, and the second's cache shows
		// neither write.
		var current httpsboot.Window
		eventually(t, "the first process to see the pin", func() bool {
			current, err = first.Get(ctx, window.Key)
			return err == nil && current.Revision == pinned.Revision
		})
		current.ConfigTaken = true
		taken, err := first.Update(ctx, current)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if read, err := second.Get(ctx, window.Key); err != nil || read.Revision != taken.Revision || !read.ConfigTaken {
			t.Fatalf("a read after the trust in this process's own write ran out: revision %s, want %s: %v", read.Revision, taken.Revision, err)
		}
	})

	t.Run("a fresh read that is too old to trust is made again", func(t *testing.T) {
		first, second, window := twoProcesses(t)
		holdBack(second.windows)
		api := counted(second)
		write := func(change func(*httpsboot.Window)) httpsboot.Window {
			t.Helper()
			change(&window)
			stored, err := first.Update(ctx, window)
			if err != nil {
				t.Fatal(err)
			}
			window = stored
			return stored
		}
		since := time.Now()
		pinned := write(func(w *httpsboot.Window) { w.Source = netip.MustParseAddr("192.0.2.10") })
		if read, err := second.Fresh(ctx, window.Key, since); err != nil || read.Revision != pinned.Revision {
			t.Fatalf("a fresh read: revision %s, want %s: %v", read.Revision, pinned.Revision, err)
		}
		// The read above started after since, and is too old to answer by
		// the time it is asked for again.
		taken := write(func(w *httpsboot.Window) { w.ConfigTaken = true })
		time.Sleep(300 * time.Millisecond)
		before := api.lists.Load()
		if read, err := second.Fresh(ctx, window.Key, since); err != nil || read.Revision != taken.Revision {
			t.Fatalf("a fresh read after the last one ran out: revision %s, want %s: %v", read.Revision, taken.Revision, err)
		}
		if made := api.lists.Load() - before; made != 1 {
			t.Fatalf("the fresh read made %d reads of every window, want 1", made)
		}
		closed := write(func(w *httpsboot.Window) { w.Closed, w.ClosedAt = true, storetest.Now })
		time.Sleep(300 * time.Millisecond)
		found, err := second.FreshList(ctx, httpsboot.WindowSelector{Device: "default/one"}, since)
		if err != nil || len(found) != 1 || found[0].Revision != closed.Revision {
			t.Fatalf("a fresh lookup after the last read ran out found %d windows: %v", len(found), err)
		}
	})

	t.Run("a create is not refused for a window another process ended", func(t *testing.T) {
		first, second, window := twoProcesses(t)
		holdBack(second.windows)
		window.Closed, window.ClosedAt = true, storetest.Now
		if _, err := first.Update(ctx, window); err != nil {
			t.Fatal(err)
		}
		if _, err := second.Create(ctx, storetest.Window("b", "default/one", "aa:aa:aa:aa:aa:01"), storetest.Secrets("b"), admission); err != nil {
			t.Fatalf("a create for the Device of a window another process closed: %v", err)
		}
	})

	t.Run("a Secret written under the name while an old one is replaced is left alone", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		name := client.ObjectKey{Namespace: namespace, Name: SecretNamePrefix + window.Key}
		secret := func(boot string) *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name.Name, Annotations: map[string]string{BootSecretAnnotation: httpsboot.SecretSHA256(boot)}, OwnerReferences: earlierWindow(window.Key)},
				Data: map[string][]byte{secretBoot: []byte(boot)}}
		}
		old := secret("an earlier window's boot secret")
		if err := c.direct.Create(ctx, old); err != nil {
			t.Fatal(err)
		}
		// Between the store's read of the old Secret and its delete, the old
		// Secret goes and another is written under the name.
		later := secret("a later window's boot secret")
		var swapped atomic.Bool
		store.api = &hookedAPI{Client: store.api, beforeDelete: func(object client.Object) {
			if _, ok := object.(*corev1.Secret); !ok || !swapped.CompareAndSwap(false, true) {
				return
			}
			if err := c.direct.Delete(ctx, old.DeepCopy()); err != nil {
				t.Error(err)
			}
			if err := c.direct.Create(ctx, later); err != nil {
				t.Error(err)
			}
		}}
		if _, err := store.Create(ctx, window, storetest.Secrets("a"), admission); err == nil {
			t.Fatal("a create whose Secret name was taken by a later Secret was admitted")
		}
		if !swapped.Load() {
			t.Fatal("the store never deleted the old Secret")
		}
		var kept corev1.Secret
		if err := c.admin.Get(ctx, name, &kept); err != nil || kept.UID != later.UID {
			t.Fatalf("the Secret written under the name meanwhile was removed or replaced: %v", err)
		}
		var gone bootv1.BootWindow
		if err := c.admin.Get(ctx, types.NamespacedName{Namespace: namespace, Name: window.Key}, &gone); !apierrors.IsNotFound(err) {
			t.Fatalf("the window of the refused create is still kept: %v", err)
		}
	})

	t.Run("a window without secretWritten hands out no plaintext, even with its Secret written", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		// An open that stopped between writing the Secret and ending.
		left := c.leftover(t, namespace, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"))
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SecretNamePrefix + left.Name, Annotations: map[string]string{BootSecretAnnotation: left.Spec.BootSecretSHA256},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: bootv1.GroupVersion.String(), Kind: "BootWindow", Name: left.Name, UID: left.UID}}},
			Data: map[string][]byte{secretBoot: []byte("boot-a"), secretCapability: []byte("capability-a")}}
		if err := c.direct.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the store to see the window and its Secret", func() bool {
			_, window := store.windows.inCache(left.Name)
			_, kept := store.secrets.inCache(secret.Name)
			return window && kept
		})
		if kept, err := store.Secrets(ctx, left.Name); !errors.Is(err, httpsboot.ErrStoreUnsettled) {
			t.Fatalf("the secrets of a window whose open has not finished: %+v %v", kept, err)
		}
	})

	t.Run("a window the store could not read is forgotten once it can be read or is gone", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		bad := c.leftover(t, namespace, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"))
		write := func(source string) {
			t.Helper()
			bad.Status = bootv1.BootWindowStatus{SecretWritten: true, Source: source}
			if err := c.direct.Status().Update(ctx, bad); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the store to see the window's status", func() bool {
				seen, cached := store.windows.inCache(bad.Name)
				return cached && seen.ResourceVersion == bad.ResourceVersion
			})
		}
		logged := func() bool {
			if _, err := store.List(ctx, httpsboot.WindowSelector{}); err != nil {
				t.Fatal(err)
			}
			_, kept := store.unreadable.Load(bad.Name)
			return kept
		}
		write("not-an-address")
		if !logged() {
			t.Fatal("a window the store cannot read was not recorded")
		}
		// The kind lets no write make this window readable again, so the
		// record of one that reads again is stood in for by a record of a
		// window that reads.
		good, err := store.Create(ctx, storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02"), storetest.Secrets("b"), admission)
		if err != nil {
			t.Fatal(err)
		}
		store.unreadable.Store(good.Key, "an older resourceVersion")
		logged()
		if _, kept := store.unreadable.Load(good.Key); kept {
			t.Fatal("a window the store can read is still recorded as unreadable")
		}
		if err := c.direct.Delete(ctx, bad); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the record of a deleted window to go", func() bool {
			_, kept := store.unreadable.Load(bad.Name)
			return !kept
		})
	})
}
