package redfish

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHostPortAddress(t *testing.T) {
	for _, address := range []string{"gateway.example:8443", "127.0.0.1:443", "[::1]:443"} {
		if err := ValidateHostPort(address); err != nil {
			t.Errorf("%q: %v", address, err)
		}
	}
	for _, address := range []string{"", "https://gateway:443", ":443", "gateway:0", "gateway:65536", "gateway:443/path", "user@gateway:443", "gateway:0443"} {
		if ValidateHostPort(address) == nil {
			t.Errorf("accepted %q", address)
		}
	}
}

func TestPinnedClientReadsProtectedServiceRoot(t *testing.T) {
	stub := newStub()
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.TrimSuffix(request.URL.Path, "/") == "/redfish/v1" {
			user, password, ok := request.BasicAuth()
			if !ok || user != "operator" || password != "synthetic-secret" {
				writer.WriteHeader(http.StatusForbidden)
				return
			}
		}
		stub.ServeHTTP(writer, request)
	}))
	defer server.Close()
	pinned, err := NewPinnedClient(server.URL, "operator", "synthetic-secret", PublicKeySHA256(server.Certificate()), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pinned.Identify(t.Context(), Target{SystemID: "A", SystemUUID: uuidA}); err != nil {
		t.Fatal(err)
	}
}

// bmcStub serves fixed Redfish documents and records every request.
type bmcStub struct {
	mu       sync.Mutex
	docs     map[string]any
	headers  map[string]http.Header
	status   map[string]int // "METHOD path" -> status
	hold     map[string]time.Duration
	requests []string
	ifMatch  []string
	bodies   []string
	agents   []string
	// override, when set, answers a request itself when it returns true.
	override func(http.ResponseWriter, *http.Request) bool
}

func newStub() *bmcStub {
	sys := func(id, uuid string) map[string]any {
		p := "/redfish/v1/Systems/" + id
		return map[string]any{"@odata.id": p, "Id": id, "UUID": uuid, "PowerState": "Off",
			"Boot": map[string]any{"BootSourceOverrideEnabled": "Disabled", "BootSourceOverrideTarget": "None",
				"BootSourceOverrideTarget@Redfish.AllowableValues": []string{"Pxe", "Hdd"}},
			"@Redfish.Settings": map[string]any{"SettingsObject": map[string]string{"@odata.id": p + "/Settings"}},
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": p + "/Actions/ComputerSystem.Reset",
				"ResetType@Redfish.AllowableValues": []string{"On", "ForceOff"}}}}
	}
	return &bmcStub{docs: map[string]any{
		"/redfish/v1/":                 map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}},
		"/redfish/v1/Systems":          map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/A"}}, "Members@odata.nextLink": "/redfish/v1/Systems?$skip=1"},
		"/redfish/v1/Systems?$skip=1":  map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}},
		"/redfish/v1/Systems/A":        sys("A", uuidA),
		"/redfish/v1/Systems/B":        sys("B", uuidB),
		"/redfish/v1/Systems/Settings": map[string]any{},
	}, headers: map[string]http.Header{}, status: map[string]int{}, hold: map[string]time.Duration{}}
}

func (b *bmcStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	override := b.override
	b.mu.Unlock()
	if override != nil && override(w, r) {
		return
	}
	key := r.URL.Path
	if r.URL.RawQuery != "" {
		key += "?" + r.URL.RawQuery
	}
	b.mu.Lock()
	b.requests = append(b.requests, r.Method+" "+key)
	b.agents = append(b.agents, r.Header.Get("User-Agent"))
	if r.Method != http.MethodGet {
		b.ifMatch = append(b.ifMatch, r.Header.Get("If-Match"))
		body, _ := io.ReadAll(r.Body)
		b.bodies = append(b.bodies, string(body))
	}
	doc, ok := b.docs[key]
	code, coded := b.status[r.Method+" "+key]
	hold := b.hold[r.Method+" "+key]
	for k, v := range b.headers[key] {
		w.Header()[k] = v
	}
	b.mu.Unlock()
	time.Sleep(hold)
	if user, pass, _ := r.BasicAuth(); key != "/redfish/v1/" && (user != "operator" || pass != "synthetic-secret" || r.Header.Get("OData-Version") != "4.0") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case coded:
		w.WriteHeader(code)
		w.Write([]byte(`{"error":{"message":"echo synthetic-secret"}}`))
	case r.Method != http.MethodGet:
		w.WriteHeader(http.StatusNoContent)
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	default:
		json.NewEncoder(w).Encode(doc)
	}
}

func (b *bmcStub) count(prefix string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, r := range b.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func stubClient(t *testing.T, b *bmcStub, timeout time.Duration) *Client {
	t.Helper()
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, "operator", "synthetic-secret", timeout)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func noSecret(t *testing.T, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), "synthetic-secret") || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte("operator:synthetic-secret"))) || strings.Contains(err.Error(), "127.0.0.1")) {
		t.Fatalf("error exposes a credential, body or endpoint: %v", err)
	}
}

func TestPinnedCommissioningBootRequiresExplicitAllowableValues(t *testing.T) {
	for _, scenario := range []string{"both", "active-only", "missing-target", "missing-once", "wrong-uuid", "wrong-pin", "no-auth"} {
		t.Run(scenario, func(t *testing.T) {
			stub := newStub()
			boot := stub.docs["/redfish/v1/Systems/A"].(map[string]any)["Boot"].(map[string]any)
			boot["BootSourceOverrideEnabled"] = "Once"
			boot["BootSourceOverrideTarget"] = "Pxe"
			boot["BootSourceOverrideEnabled@Redfish.AllowableValues"] = []string{"Once"}
			switch scenario {
			case "active-only":
				delete(boot, "BootSourceOverrideEnabled@Redfish.AllowableValues")
				delete(boot, "BootSourceOverrideTarget@Redfish.AllowableValues")
			case "missing-target":
				boot["BootSourceOverrideTarget@Redfish.AllowableValues"] = []string{"Hdd"}
			case "missing-once":
				delete(boot, "BootSourceOverrideEnabled@Redfish.AllowableValues")
			}
			server := httptest.NewTLSServer(stub)
			defer server.Close()
			pin, uuid, password := PublicKeySHA256(server.Certificate()), uuidA, "synthetic-secret"
			switch scenario {
			case "wrong-pin":
				pin = strings.Repeat("1", 64)
			case "wrong-uuid":
				uuid = uuidB
			case "no-auth":
				password = "wrong"
			}
			client, err := NewPinnedClient(server.URL, "operator", password, pin, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			system, err := client.Identify(context.Background(), Target{SystemID: "A", SystemUUID: uuid})
			if (err == nil && system.ExplicitPXEOnce()) != (scenario == "both") {
				t.Fatalf("unexpected qualification: %v", err)
			}
			if stub.count("GET ") != len(stub.requests) {
				t.Fatal("qualification mutated hardware")
			}
			if scenario == "wrong-pin" && len(stub.requests) != 0 {
				t.Fatal("sent request to unpinned peer")
			}
		})
	}
}

func TestDiscoveryWalksEveryPageOfTheSystemsCollection(t *testing.T) {
	b := newStub()
	c := stubClient(t, b, time.Second)
	s, err := c.Discover(context.Background(), Target{SystemID: "B", SystemUUID: strings.ToUpper(uuidB)})
	if err != nil || s.Path != "/redfish/v1/Systems/B" || s.ResetTarget != s.Path+"/Actions/ComputerSystem.Reset" || strings.Join(s.BootTargets, ",") != "Pxe,Hdd" {
		t.Fatalf("paged discovery: %+v %v", s, err)
	}
	// The enrolled UUID also on a later page is ambiguous, never first-match.
	b.docs["/redfish/v1/Systems/B"].(map[string]any)["UUID"] = uuidA
	if _, err := c.Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA}); !errors.Is(err, ErrIdentity) {
		t.Fatalf("duplicate UUID on a later page: %v", err)
	}
	if n := b.count("POST") + b.count("PATCH"); n != 0 {
		t.Fatalf("discovery mutated: %d", n)
	}
}

// cx171Off is the System an MSI CX171-S4056's AMI BMC served while powered
// off with no override set: BootSourceOverrideMode null, UEFI allowed. Its
// UUID is synthetic.
//
//go:embed testdata/msi-cx171-s4056-system-off.json
var cx171Off []byte

const cx171UUID = "00000000-0000-4000-8000-000000000002"

func cx171Stub(t *testing.T, edit func(boot map[string]any)) *bmcStub {
	t.Helper()
	var system map[string]any
	if err := json.Unmarshal(cx171Off, &system); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(system["Boot"].(map[string]any))
	}
	return &bmcStub{docs: map[string]any{
		"/redfish/v1/":             map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}},
		"/redfish/v1/Systems":      map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/Self"}}},
		"/redfish/v1/Systems/Self": system,
		"/redfish/v1/Systems/Self/ResetActionInfo": map[string]any{"Parameters": []any{map[string]any{"Name": "ResetType", "DataType": "String",
			"AllowableValues": []string{"On", "ForceOff", "GracefulShutdown"}}}},
	}, headers: map[string]http.Header{}, status: map[string]int{}, hold: map[string]time.Duration{}}
}

// An override mode the BMC does not report is the override's, not the
// firmware's: the System offers a UEFI override when it allows one. A
// reported Legacy never does, and BootMode stays what the BMC reported.
func TestDiscoveryOffersAUEFIOverride(t *testing.T) {
	for name, test := range map[string]struct {
		edit     func(boot map[string]any)
		bootMode string
		offers   bool
	}{
		"recorded":               {nil, "", true},
		"null-without-allowable": {func(b map[string]any) { delete(b, "BootSourceOverrideMode@Redfish.AllowableValues") }, "", false},
		"null-allowing-legacy":   {func(b map[string]any) { b["BootSourceOverrideMode@Redfish.AllowableValues"] = []string{"Legacy"} }, "", false},
		"legacy-allowing-uefi":   {func(b map[string]any) { b["BootSourceOverrideMode"] = "Legacy" }, "BIOS", false},
		"uefi-allowing-uefi":     {func(b map[string]any) { b["BootSourceOverrideMode"] = "UEFI" }, "UEFI", true},
		"uefi-without-allowable": {func(b map[string]any) {
			b["BootSourceOverrideMode"] = "UEFI"
			delete(b, "BootSourceOverrideMode@Redfish.AllowableValues")
		}, "UEFI", true},
		"unknown-allowing-uefi": {func(b map[string]any) { b["BootSourceOverrideMode"] = "Other" }, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			b := cx171Stub(t, test.edit)
			c := stubClient(t, b, time.Second)
			s, err := c.Discover(context.Background(), Target{SystemID: "Self", SystemUUID: cx171UUID})
			if err != nil || s.BootMode != test.bootMode || s.OffersUEFIOverride() != test.offers || !s.OffersOnce() || !contains(s.BootTargets, "UefiHttp") {
				t.Fatalf("boot mode %q, offers UEFI %v: %v", s.BootMode, s.OffersUEFIOverride(), err)
			}
			settings, err := c.BootSettings(context.Background(), s)
			if err != nil || settings.UEFIOverride() != test.offers {
				t.Fatalf("boot settings offer UEFI %v: %v", settings.UEFIOverride(), err)
			}
			if n := b.count("POST") + b.count("PATCH"); n != 0 {
				t.Fatalf("discovery mutated: %d", n)
			}
		})
	}
}

// The recorded System reads as cleared, with no URI, and is cleared with
// the empty string its BMC accepts.
func TestTheRecordedSystemReadsCleared(t *testing.T) {
	c := stubClient(t, cx171Stub(t, nil), time.Second)
	s, err := c.Identify(context.Background(), Target{SystemID: "Self", SystemUUID: cx171UUID})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := c.BootSettings(context.Background(), s)
	if err != nil || settings.OverrideMode != "" || settings.URIState != URINull || settings.PowerState != "Off" || !Cleared(settings) {
		t.Fatalf("%+v %v", settings, err)
	}
	if style := HTTPBootURIClearStyle(settings.Manufacturer, settings.Model); style != ClearWithEmptyString {
		t.Fatalf("clear style for %q %q = %s", settings.Manufacturer, settings.Model, style)
	}
}

// TestDiscoveryReadsTheBootMode maps the System's BootSourceOverrideMode
// to a firmware mode, and leaves it empty when the BMC reports neither,
// so commissioning evidence never names a mode the BMC did not report.
func TestDiscoveryReadsTheBootMode(t *testing.T) {
	for reported, want := range map[string]string{"UEFI": "UEFI", "Legacy": "BIOS", "": ""} {
		b := newStub()
		if reported != "" {
			b.docs["/redfish/v1/Systems/A"].(map[string]any)["Boot"].(map[string]any)["BootSourceOverrideMode"] = reported
		}
		c := stubClient(t, b, time.Second)
		s, err := c.Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA})
		if err != nil || s.BootMode != want {
			t.Fatalf("reported %q: boot mode %q, %v", reported, s.BootMode, err)
		}
	}
}

func TestSetUserAgentMarksEveryRequestOnlyWhenSet(t *testing.T) {
	b := newStub()
	c := stubClient(t, b, time.Second)
	if _, err := c.Discover(context.Background(), Target{SystemID: "B", SystemUUID: uuidB}); err != nil {
		t.Fatal(err)
	}
	for _, a := range b.agents {
		if strings.HasPrefix(a, "fleet-") {
			t.Fatalf("a client without SetUserAgent sent %q", a)
		}
	}
	// Once connected, the identity can no longer change mid-stream.
	if err := c.SetUserAgent("fleet-redfish-probe/late"); err == nil {
		t.Fatal("set a user agent after the first request")
	}

	b = newStub()
	c = stubClient(t, b, time.Second)
	for _, bad := range []string{"", "two\nlines", strings.Repeat("x", 129), "caf\u00e9"} {
		if err := c.SetUserAgent(bad); err == nil {
			t.Fatalf("accepted user agent %q", bad)
		}
	}
	if err := c.SetUserAgent("fleet-redfish-probe/0123abcd"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Discover(context.Background(), Target{SystemID: "B", SystemUUID: uuidB}); err != nil {
		t.Fatal(err)
	}
	if len(b.agents) == 0 {
		t.Fatal("no request reached the BMC")
	}
	for i, a := range b.agents {
		if a != "fleet-redfish-probe/0123abcd" {
			t.Fatalf("request %s carried user agent %q", b.requests[i], a)
		}
	}
}

func TestDiscoveryRefusesPartialOrForeignCollections(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*bmcStub)
		want   error
	}{
		"unreadable member": {func(b *bmcStub) { b.status["GET /redfish/v1/Systems/B"] = http.StatusInternalServerError }, Status{}},
		"rejected member":   {func(b *bmcStub) { b.status["GET /redfish/v1/Systems/B"] = http.StatusForbidden }, ErrUnauthorized},
		"member under another collection": {func(b *bmcStub) {
			b.docs["/redfish/v1/Systems/B"].(map[string]any)["@odata.id"] = "/redfish/v1/Managers/B"
		}, ErrIdentity},
		"absolute Systems link to another host": {func(b *bmcStub) {
			b.docs["/redfish/v1/"] = map[string]any{"Systems": map[string]string{"@odata.id": "http://198.51.100.1/redfish/v1/Systems"}}
		}, ErrIdentity},
		"reset target off the System": {func(b *bmcStub) {
			b.docs["/redfish/v1/Systems/A"].(map[string]any)["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{"target": "/redfish/v1/Systems/B/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On", "ForceOff"}}}
		}, ErrUnsupported},
		"ActionInfo off the System": {func(b *bmcStub) {
			b.docs["/redfish/v1/Systems/A"].(map[string]any)["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{"target": "/redfish/v1/Systems/A/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": "/redfish/v1/Systems/B/ResetActionInfo"}}
		}, ErrUnsupported},
		"one-time override not advertised": {func(b *bmcStub) {
			b.docs["/redfish/v1/Systems/A"].(map[string]any)["Boot"].(map[string]any)["BootSourceOverrideEnabled@Redfish.AllowableValues"] = []string{"Continuous"}
		}, ErrUnsupported},
		"oversized response": {func(b *bmcStub) {
			b.docs["/redfish/v1/Systems/B"].(map[string]any)["Pad"] = strings.Repeat("x", maxBody)
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			tc.mutate(b)
			_, err := stubClient(t, b, time.Second).Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA})
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want) && !errors.As(err, new(Status))) || (tc.want == nil && errors.Is(err, ErrIdentity)) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if _, isStatus := tc.want.(Status); isStatus && !errors.As(err, new(Status)) {
				t.Fatalf("got %v, want an HTTP status", err)
			}
			noSecret(t, err)
			if n := b.count("POST") + b.count("PATCH"); n != 0 {
				t.Fatalf("discovery mutated: %d", n)
			}
		})
	}
}

func TestBootOverrideIsOneConditionalPatchWithoutFallback(t *testing.T) {
	b := newStub()
	b.headers["/redfish/v1/Systems/A"] = http.Header{"Etag": {`W/"7"`}}
	c := stubClient(t, b, time.Second)
	sys, err := c.Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA})
	if err != nil {
		t.Fatal(err)
	}
	b.status["PATCH /redfish/v1/Systems/A"] = http.StatusPreconditionFailed
	err = c.SetBootOnce(context.Background(), sys, "Pxe")
	if !errors.Is(err, ErrPrecondition) || b.count("PATCH") != 1 || b.ifMatch[0] != `W/"7"` || b.count("GET /redfish/v1/Systems/A/Settings")+b.count("PATCH /redfish/v1/Systems/A/Settings") != 0 {
		t.Fatalf("412 must be one conditional PATCH, no retry or Settings fallback: %v %v %v", err, b.requests, b.ifMatch)
	}
	noSecret(t, err)
	delete(b.status, "PATCH /redfish/v1/Systems/A")
	b.status["PATCH /redfish/v1/Systems/A"] = http.StatusInternalServerError
	if err := c.SetBootOnce(context.Background(), sys, "Pxe"); !errors.As(err, new(Status)) || b.count("PATCH") != 2 {
		t.Fatalf("a failed PATCH must not fall back to the Settings resource: %v %v", err, b.requests)
	}
	if err := c.SetBootOnce(context.Background(), sys, "Cd"); !errors.Is(err, ErrUnsupported) || b.count("PATCH") != 2 {
		t.Fatal("unadvertised boot target was sent")
	}
}

func TestResetIsOnePostOnFailureOrLostResponse(t *testing.T) {
	b := newStub()
	b.headers["/redfish/v1/Systems/A"] = http.Header{"Etag": {`"7"`}}
	c := stubClient(t, b, 200*time.Millisecond)
	sys, err := c.Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA})
	if err != nil {
		t.Fatal(err)
	}
	reset := "POST /redfish/v1/Systems/A/Actions/ComputerSystem.Reset"
	for i, inject := range []func(){
		func() { b.status[reset] = http.StatusPreconditionFailed },
		func() { b.status[reset] = http.StatusServiceUnavailable },
		func() { delete(b.status, reset); b.hold[reset] = time.Second },
	} {
		inject()
		err := c.Reset(context.Background(), sys, "On")
		if err == nil || b.count(reset) != i+1 {
			t.Fatalf("case %d: a failed or lost Reset must be sent exactly once and reported: %v %v", i, err, b.requests)
		}
		noSecret(t, err)
	}
	for _, m := range b.ifMatch {
		if m != "" {
			t.Fatalf("Reset carried the System ETag as If-Match: %v", b.ifMatch)
		}
	}
	if err := c.Reset(context.Background(), sys, "GracefulRestart"); !errors.Is(err, ErrUnsupported) || b.count(reset) != 3 {
		t.Fatal("unadvertised ResetType was sent")
	}
	if b.count("POST /redfish/v1/SessionService") != 0 {
		t.Fatal("client created a session")
	}
}

func TestClientRejectsUntrustedTLSAndEnvironmentProxy(t *testing.T) {
	reached := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer srv.Close()
	c, err := NewClient(srv.URL, "operator", "synthetic-secret", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA})
	if err == nil || reached {
		t.Fatalf("untrusted certificate accepted: %v", err)
	}
	noSecret(t, err)
	if c.config.HTTPClient.Transport.(guard).next.(*http.Transport).Proxy != nil {
		t.Fatal("BMC requests may be sent through an environment proxy")
	}
}

// Observe reads the BMC's LastResetTime in the forms BMCs send, and leaves it
// zero when the BMC reports none or an unreadable time, flagging the latter.
func TestObserveReadsTheLastResetTime(t *testing.T) {
	b := newStub()
	c := stubClient(t, b, time.Second)
	sys, err := c.Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA})
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[any]struct {
		at         time.Time
		unreadable bool
	}{
		"2026-01-02T03:04:05.123456+00:00": {at: time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)},
		"2026-01-02T03:04:05Z":             {at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		"2026-01-02T05:04:05+0200":         {at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		"2026-01-02T03:04:05":              {at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		"not a time":                       {unreadable: true},
		"":                                 {},
		nil:                                {},
	} {
		doc := b.docs["/redfish/v1/Systems/A"].(map[string]any)
		if value == nil {
			delete(doc, "LastResetTime")
		} else {
			doc["LastResetTime"] = value
		}
		power, err := c.Observe(context.Background(), sys)
		if err != nil || !power.LastResetTime.Equal(want.at) || power.ResetTimeUnreadable != want.unreadable {
			t.Fatalf("LastResetTime %v: got %v unreadable %v, %v", value, power.LastResetTime, power.ResetTimeUnreadable, err)
		}
	}
}

// The boot override carries the boot mode the System reports, unchanged:
// AMI MegaRAC answers 400 to an override without it. A System that reports
// no mode, or a mode its allowable list leaves out, gets none.
func TestBootOverrideCarriesTheSystemsBootMode(t *testing.T) {
	for name, check := range map[string]struct {
		mode, sent string
		allowed    []string
	}{
		"uefi":             {mode: "UEFI", sent: "UEFI"},
		"legacy":           {mode: "Legacy", sent: "Legacy"},
		"none":             {},
		"listed":           {mode: "UEFI", sent: "UEFI", allowed: []string{"Legacy", "UEFI"}},
		"not listed":       {mode: "UEFI", allowed: []string{"Legacy"}},
		"empty allow list": {mode: "UEFI", allowed: []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			boot := b.docs["/redfish/v1/Systems/A"].(map[string]any)["Boot"].(map[string]any)
			if check.mode != "" {
				boot["BootSourceOverrideMode"] = check.mode
			}
			if check.allowed != nil {
				boot["BootSourceOverrideMode@Redfish.AllowableValues"] = check.allowed
			}
			c := stubClient(t, b, time.Second)
			sys, err := c.Discover(context.Background(), Target{SystemID: "A", SystemUUID: uuidA})
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetBootOnce(context.Background(), sys, "Pxe")
			if len(b.bodies) != 1 {
				t.Fatalf("PATCH bodies = %v", b.bodies)
			}
			var sent struct {
				Boot map[string]string
			}
			if err := json.Unmarshal([]byte(b.bodies[0]), &sent); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"BootSourceOverrideEnabled": "Once", "BootSourceOverrideTarget": "Pxe"}
			if check.sent != "" {
				want["BootSourceOverrideMode"] = check.sent
			}
			if !maps.Equal(sent.Boot, want) {
				t.Fatalf("sent %v, want %v", sent.Boot, want)
			}
		})
	}
}

// A BMC did not answer for its System when a read of the System gets a 5xx,
// or any request gets none. A 5xx to another request is an answer.
func TestUnansweredIsOnlyASilentBMCOrSystem(t *testing.T) {
	sys := System{ID: "A", UUID: uuidA, Path: "/redfish/v1/Systems/A"}
	for code, want := range map[int]bool{http.StatusInternalServerError: true, http.StatusServiceUnavailable: true, http.StatusNotImplemented: false, http.StatusUnauthorized: false, http.StatusNotFound: false} {
		b := newStub()
		b.status["GET "+sys.Path] = code
		client := stubClient(t, b, time.Second)
		_, observed := client.Observe(context.Background(), sys)
		_, settings := client.BootSettings(context.Background(), sys)
		_, hardware := client.Hardware(context.Background(), sys)
		for name, err := range map[string]error{"Observe": observed, "BootSettings": settings, "Hardware": hardware} {
			var status Status
			if err == nil || Unanswered(err) != want || !errors.As(err, &status) || status.Code != code {
				t.Errorf("%s, HTTP %d: %v", name, code, err)
			}
		}
	}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{"another request's 5xx": {Status{http.StatusInternalServerError}, false}, "no reply": {errTimedOut{}, true}, "another key": {ErrPinMismatch, false}, "nothing": {nil, false}} {
		if Unanswered(tc.err) != tc.want {
			t.Errorf("%s: %v", name, tc.err)
		}
	}
}

// A reply that Fleet cannot use is still a reply. A dropped connection is not.
func TestAnUnusableReplyIsAnAnswer(t *testing.T) {
	sys := System{ID: "A", UUID: uuidA, Path: "/redfish/v1/Systems/A"}
	for name, tc := range map[string]struct {
		reply http.HandlerFunc
		want  bool
	}{
		"not JSON": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }, false},
		"too large": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"Id":"` + strings.Repeat("x", maxBody) + `"}`))
		}, false},
		"a dropped connection": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			client := stubClient(t, b, time.Second)
			if _, err := client.Observe(context.Background(), sys); err != nil {
				t.Fatal(err)
			}
			b.mu.Lock()
			b.override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != sys.Path {
					return false
				}
				tc.reply(w, r)
				return true
			}
			b.mu.Unlock()
			_, err := client.Observe(context.Background(), sys)
			if !errors.Is(err, errTransport) || Unanswered(err) != tc.want {
				t.Fatalf("Unanswered(%v) = %v, want %v", err, Unanswered(err), tc.want)
			}
		})
	}
}
