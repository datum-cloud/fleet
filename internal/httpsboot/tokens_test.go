package httpsboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	siteAToken = strings.Repeat("a", 40)
	siteBToken = strings.Repeat("b", 40)
)

// newSitesFixture is an endpoint that accepts the shared token and one token
// each for site-a and site-b.
func newSitesFixture(t *testing.T, options ...func(*InstallOptions)) *installFixture {
	t.Helper()
	f := newInstallFixture(t, options...)
	sites := filepath.Join(t.TempDir(), "sites")
	os.WriteFile(sites, []byte("site-a "+siteAToken+"\nsite-b "+siteBToken+"\n"), 0o600)
	tokens, err := NewEvidenceTokens(tokenFile(t), sites, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.evidence = f.server.SiteEvidenceHandler(tokens)
	return f
}

func ask(handler http.Handler, bearer, method, target string, body []byte) response {
	request := httptest.NewRequest(method, target, strings.NewReader(string(body)))
	request.RemoteAddr = workerSource.String() + ":40000"
	request.Header.Set("Authorization", "Bearer "+bearer)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return response{code: recorder.Code, body: recorder.Body.String(), header: recorder.Header()}
}

func (f *installFixture) openAs(bearer string, request OpenRequest) response {
	f.t.Helper()
	data, _ := json.Marshal(request)
	got := ask(f.evidence, bearer, http.MethodPut, EvidenceWindowPath(WindowKey(request.Operation)), data)
	if got.code == http.StatusOK {
		opened, err := DecodeOpenedWindow(strings.NewReader(got.body))
		if err != nil {
			f.t.Fatal(err)
		}
		f.secrets[WindowKey(request.Operation)] = opened.BootSecret
	}
	return got
}

func TestEvidenceTokensAreReadAgain(t *testing.T) {
	dir := t.TempDir()
	shared, sites := filepath.Join(dir, "token"), filepath.Join(dir, "sites")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewEvidenceTokens(shared, sites, nil); err == nil {
		t.Fatal("accepted no token at all")
	}
	write(shared, token+"\n")
	events := &eventLog{}
	tokens, err := NewEvidenceTokens(shared, sites, func(e map[string]string) { events.add(e) })
	if err != nil {
		t.Fatalf("the shared token alone was refused: %v", err)
	}
	expect := func(when string, want map[string]string) {
		t.Helper()
		for _, bearer := range []string{token, siteAToken, siteBToken, strings.Repeat("c", 40), ""} {
			site, ok := tokens.identify("Bearer " + bearer)
			if named, accepted := want[bearer]; ok != accepted || site != named {
				t.Fatalf("%s: a token named site %q, accepted %t; want %q, %t", when, site, ok, named, accepted)
			}
		}
		if _, ok := tokens.identify(token); ok {
			t.Fatalf("%s: accepted a token without the Bearer scheme", when)
		}
	}
	expect("shared alone", map[string]string{token: ""})
	write(sites, "# two sites\n\nsite-a "+siteAToken+"\n  site-b\t"+siteBToken+"  \n")
	tokens.Refresh()
	expect("both", map[string]string{token: "", siteAToken: "site-a", siteBToken: "site-b"})

	// What does not validate changes nothing and is reported once, without
	// the token on the refused line.
	bad := strings.Repeat("secretvalue", 4)
	for name, content := range map[string]string{
		"a short token":                "site-a short",
		"a line without a site":        bad,
		"a site name in another form":  "Site_A " + bad,
		"more than a name and a token": "site-a " + bad + " more",
		"one token for two sites":      "site-a " + bad + "\nsite-b " + bad,
		"the shared token":             "site-a " + token,
	} {
		write(sites, "site-a "+siteAToken+"\nsite-b "+siteBToken+"\n")
		tokens.Refresh()
		before := len(events.String())
		write(sites, content)
		tokens.Refresh()
		tokens.Refresh()
		expect(name, map[string]string{token: "", siteAToken: "site-a", siteBToken: "site-b"})
		if reported := events.String()[before:]; strings.Count(reported, "evidence-tokens-rejected") != 1 {
			t.Fatalf("%s was reported as %q", name, reported)
		}
		if _, err := NewEvidenceTokens(shared, sites, nil); err == nil {
			t.Fatalf("%s did not stop a start", name)
		}
	}

	next := strings.Repeat("c", 40)
	write(sites, "site-a "+siteAToken+"\nsite-a "+next+"\nsite-b "+siteBToken+"\n")
	tokens.Refresh()
	expect("a site's new token beside its old one", map[string]string{token: "", siteAToken: "site-a", next: "site-a", siteBToken: "site-b"})
	write(sites, "site-a "+next+"\nsite-b "+siteBToken+"\n")
	os.Remove(shared)
	tokens.Refresh()
	expect("the old and the shared token gone", map[string]string{next: "site-a", siteBToken: "site-b"})
	write(shared, "")
	tokens.Refresh()
	expect("an empty shared token", map[string]string{next: "site-a", siteBToken: "site-b"})
	os.Remove(shared)
	os.Remove(sites)
	tokens.Refresh()
	expect("the last token taken away", map[string]string{next: "site-a", siteBToken: "site-b"})
	if got := strings.Count(events.String(), "evidence-tokens-rejected"); got != 8 {
		t.Fatalf("%d refusals were reported, want one for each of the 8", got)
	}
	for _, secret := range []string{token, siteAToken, siteBToken, next, bad} {
		if strings.Contains(events.String(), secret) {
			t.Fatalf("an event carries a token: %s", events.String())
		}
	}
	if !strings.Contains(events.String(), "site-a,site-b") {
		t.Fatalf("no event names the sites: %s", events.String())
	}
}

// Every route that acts on a window answers a caller the window does not
// belong to as an endpoint without that window answers, and changes nothing.
// The owner's same request then succeeds, so it was the caller that was
// refused and not the request.
func TestAWindowAnswersOnlyTheSiteThatOpenedIt(t *testing.T) {
	bearers := map[string]string{"site-a": siteAToken, "site-b": siteBToken, "": token}
	for owner := range bearers {
		t.Run("opened by "+fmt.Sprintf("%q", owner), func(t *testing.T) {
			f, empty := newSitesFixture(t), newSitesFixture(t)
			install := f.defaultRequest()
			install.RequireDiskBoot = true
			erase := f.eraseRequest()
			for _, request := range []OpenRequest{install, erase} {
				if got := f.openAs(bearers[owner], request); got.code != http.StatusOK {
					t.Fatalf("open: %d %s", got.code, got.body)
				}
			}
			f.pin(install, installSource)
			if got := call(f.boot, http.MethodPost, WindowPath(f.capability(installSource, install.MACs[0]), WindowStatusFile), installSource, []byte(`{"state":"written"}`), false); got.code != http.StatusNoContent {
				t.Fatalf("written: %d", got.code)
			}
			eraseSource := netip.MustParseAddr("198.51.100.77")
			f.pin(erase, eraseSource)
			capability := f.capability(eraseSource, erase.MACs[0])
			call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), eraseSource, nil, false)
			ready, _ := json.Marshal(erasePost(EraseReady))
			if got := call(f.boot, http.MethodPost, WindowPath(capability, WindowStatusFile), eraseSource, ready, false); got.code != http.StatusAccepted {
				t.Fatalf("ready: %d", got.code)
			}
			proof := func(request OpenRequest) []byte {
				data, _ := json.Marshal(DiskBootConfirmation{Operation: request.Operation, Fence: request.Fence, BootSecretSHA256: SecretSHA256(f.secret(request))})
				return data
			}
			grant, _ := json.Marshal(EraseAuthorization{Operation: erase.Operation, Fence: erase.Fence, BootSecretSHA256: SecretSHA256(f.secret(erase)), Run: eraseRun})
			installPath, erasePath := EvidenceWindowPath(WindowKey(install.Operation)), EvidenceWindowPath(WindowKey(erase.Operation))
			routes := []struct {
				name, method, path string
				body               []byte
				want               int
			}{
				{"read", http.MethodGet, installPath, nil, http.StatusOK},
				{"confirm the disk boot", http.MethodPost, installPath + EvidenceDiskBootSuffix, proof(install), http.StatusNoContent},
				{"authorize the erase", http.MethodPost, erasePath + EvidenceAuthorizeEraseSuffix, grant, http.StatusNoContent},
				{"close", http.MethodPost, erasePath + EvidenceWindowCloseSuffix, nil, http.StatusNoContent},
				{"close as the owner", http.MethodPost, installPath + closeOwnedSuffix, proof(install), http.StatusNoContent},
			}
			before, events := fmt.Sprint(revisions(f)), f.events.String()
			for caller, bearer := range bearers {
				if caller == owner {
					continue
				}
				for _, route := range routes {
					got, missing := ask(f.evidence, bearer, route.method, route.path, route.body), ask(empty.evidence, bearer, route.method, route.path, route.body)
					if got.code != missing.code || got.body != missing.body || fmt.Sprint(got.header) != fmt.Sprint(missing.header) {
						t.Errorf("%s by %q: %d %q, and without the window %d %q", route.name, caller, got.code, got.body, missing.code, missing.body)
					}
				}
				for _, request := range []OpenRequest{install, erase} {
					if got := f.openAs(bearer, request); got.code != http.StatusConflict || !strings.Contains(got.body, "the window key is taken") {
						t.Errorf("the same open by %q: %d %q", caller, got.code, got.body)
					}
				}
			}
			if after := fmt.Sprint(revisions(f)); after != before || f.events.String() != events {
				t.Fatalf("another caller changed a window: %s, then %s", before, after)
			}
			for _, route := range routes {
				if got := ask(f.evidence, bearers[owner], route.method, route.path, route.body); got.code != route.want {
					t.Errorf("%s by its owner: %d %q", route.name, got.code, got.body)
				}
			}
			for _, w := range f.windows() {
				if !w.Closed || w.Site != owner {
					t.Errorf("window %s of site %q closed %t", w.Key, w.Site, w.Closed)
				}
			}
		})
	}
}

func revisions(f *installFixture) map[string]string {
	out := map[string]string{}
	for _, w := range f.windows() {
		out[w.Key] = w.Revision
	}
	return out
}

func TestDeliveriesOfAWindowGoToItsSite(t *testing.T) {
	f := newSitesFixture(t)
	request := f.defaultRequest()
	f.openAs(siteAToken, request)
	f.pin(request, installSource)
	f.capability(installSource, request.MACs[0])
	call(f.boot, http.MethodGet, LoaderPath, installSource, nil, false)
	// The window's loader fetches the marker, and so does the diagnostic, on
	// a server without a window.
	f.marker(request.MACs[0])
	f.marker("02:00:00:00:00:99")
	for bearer, want := range map[string]string{siteAToken: "window-loader next loader marker " + request.MACs[0] + " marker 02:00:00:00:00:99", siteBToken: "loader marker 02:00:00:00:00:99", token: "loader marker 02:00:00:00:00:99"} {
		var snapshot Snapshot
		got := ask(f.evidence, bearer, http.MethodGet, EvidencePath, nil)
		if err := json.Unmarshal([]byte(got.body), &snapshot); err != nil {
			t.Fatal(err)
		}
		var routes []string
		for _, d := range snapshot.Deliveries {
			routes = append(routes, d.Route)
			if d.Route == RouteMarker {
				routes = append(routes, d.MAC)
			}
		}
		if strings.Join(routes, " ") != want || snapshot.Next != 6 {
			t.Errorf("a caller reads the deliveries %q up to %d, want %q", routes, snapshot.Next, want)
		}
	}
}

func (f *installFixture) marker(mac string) {
	f.t.Helper()
	if got := call(f.boot, http.MethodGet, MarkerPrefix+strings.ReplaceAll(mac, ":", "-"), installSource, nil, false); got.code != http.StatusOK {
		f.t.Fatalf("marker: %d", got.code)
	}
}

type unlistedStore struct {
	WindowStore
	down *bool
}

func (s unlistedStore) List(ctx context.Context, selector WindowSelector) ([]Window, error) {
	if *s.down {
		return nil, errors.New("the windows cannot be read")
	}
	return s.WindowStore.List(ctx, selector)
}

func (s unlistedStore) FreshList(ctx context.Context, selector WindowSelector, since time.Time) ([]Window, error) {
	if *s.down {
		return nil, errors.New("the windows cannot be read")
	}
	return s.WindowStore.FreshList(ctx, selector, since)
}

// TestAMarkerOfAnUnknownServerWaitsForItsWindow: a marker fetched while the
// windows cannot be read is answered, and no site is shown the server until a
// later evidence read tells whose it is.
func TestAMarkerOfAnUnknownServerWaitsForItsWindow(t *testing.T) {
	const free = "02:00:00:00:00:99"
	down := false
	f := newSitesFixture(t, func(o *InstallOptions) { o.Store = unlistedStore{NewMemoryWindowStore(), &down} })
	request := f.defaultRequest()
	f.openAs(siteAToken, request)
	held := request.MACs[0]
	reads := func(when string, want map[string][2]bool) {
		t.Helper()
		for _, bearer := range []string{siteBToken, siteAToken, token} {
			body := ask(f.evidence, bearer, http.MethodGet, EvidencePath, nil).body
			if got := [2]bool{strings.Contains(body, held), strings.Contains(body, free)}; got != want[bearer] {
				t.Errorf("%s, a caller reads the held and the free server's markers %v, want %v: %s", when, got, want[bearer], body)
			}
		}
	}
	nobody := map[string][2]bool{siteAToken: {}, siteBToken: {}, token: {true, true}}

	down = true
	f.marker(held)
	f.marker(free)
	reads("while the windows cannot be read", nobody)
	// The window ends before anyone looks: it still held the server then.
	down = false
	ask(f.evidence, siteAToken, http.MethodPost, EvidenceWindowPath(WindowKey(request.Operation))+EvidenceWindowCloseSuffix, nil)
	reads("once they can", map[string][2]bool{siteAToken: {true, true}, siteBToken: {false, true}, token: {false, true}})
}

func TestAnOldMarkerOfAnUnknownServerStaysUnknown(t *testing.T) {
	down := true
	f := newSitesFixture(t, func(o *InstallOptions) { o.Store = unlistedStore{NewMemoryWindowStore(), &down} })
	f.marker("02:00:00:00:00:99")
	down = false
	f.clock.Advance(markerLookback)
	if got := ask(f.evidence, siteAToken, http.MethodGet, EvidencePath, nil); strings.Contains(got.body, "02:00:00:00:00:99") {
		t.Errorf("a site reads a marker whose window may be forgotten: %s", got.body)
	}
}

func TestOneSitesOpensDoNotDropAnothersEndedWindows(t *testing.T) {
	f := newSitesFixture(t)
	kept := f.request("op-kept", "default/kept", "02:00:00:00:00:01")
	f.openAs(siteAToken, kept)
	path := EvidenceWindowPath(WindowKey(kept.Operation))
	ask(f.evidence, siteAToken, http.MethodPost, path+EvidenceWindowCloseSuffix, nil)
	for n := range retainedWindows + 5 {
		f.clock.Advance(time.Second)
		request := f.request(fmt.Sprintf("op-%d", n), "default/busy", "02:00:00:00:00:02")
		if got := f.openAs(siteBToken, request); got.code != http.StatusOK {
			t.Fatalf("open %d: %d %s", n, got.code, got.body)
		}
		ask(f.evidence, siteBToken, http.MethodPost, EvidenceWindowClosePath(WindowKey(request.Operation)), nil)
	}
	if got := ask(f.evidence, siteAToken, http.MethodGet, path, nil); got.code != http.StatusOK {
		t.Fatalf("another site's opens dropped the window: %d", got.code)
	}
	if windows := f.windows(); len(windows) > retainedWindows+2 {
		t.Fatalf("%d windows kept", len(windows))
	}
}

type sitelessStore struct{ WindowStore }

func (s sitelessStore) Create(ctx context.Context, w Window, secrets WindowSecrets, admission Admission) (Window, error) {
	w.Site = ""
	return s.WindowStore.Create(ctx, w, secrets, admission)
}

func TestAnOpenWhoseStoreDropsTheSiteIsRefused(t *testing.T) {
	f := newSitesFixture(t, func(o *InstallOptions) { o.Store = sitelessStore{NewMemoryWindowStore()} })
	for range 2 {
		if got := f.openAs(siteAToken, f.defaultRequest()); got.code != http.StatusInternalServerError || !strings.Contains(got.body, SiteDroppedMessage) {
			t.Fatalf("open: %d %s", got.code, got.body)
		}
		if windows := f.windows(); len(windows) != 0 {
			t.Fatalf("the refused open left %d windows", len(windows))
		}
	}
	if got := f.openAs(token, f.defaultRequest()); got.code != http.StatusOK {
		t.Fatalf("the shared token on the same store: %d %s", got.code, got.body)
	}
}
