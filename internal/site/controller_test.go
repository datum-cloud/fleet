package site

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/custody"
)

type hungBMC struct {
	mu            sync.Mutex
	hung          bool
	managerDown   bool
	unlinked      bool
	otherSystem   bool
	otherLinked   bool
	onlyOther     bool
	noReset       bool
	mediaOutside  bool
	managerType   string
	recover       bool
	resetTypes    []string
	resetCode     int
	mediaInserted bool
	taskState     string
	resets        []string
	posts         int
	server        *httptest.Server
}

func newHungBMC(t *testing.T) *hungBMC {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	b := &hungBMC{hung: true, recover: true, resetTypes: []string{"ForceRestart"}, resetCode: http.StatusNoContent, taskState: "Completed", managerType: "BMC"}
	b.server = httptest.NewUnstartedServer(b)
	b.server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	b.server.StartTLS()
	t.Cleanup(b.server.Close)
	return b
}

func (b *hungBMC) pin() string {
	certificate, _ := x509.ParseCertificate(b.server.TLS.Certificates[0].Certificate[0])
	sum := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func (b *hungBMC) set(change func(*hungBMC)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b)
}

func (b *hungBMC) counts() (resets []string, posts int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.resets...), b.posts
}

func (b *hungBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const system, manager = "/redfish/v1/Systems/A", "/redfish/v1/Managers/M"
	path := strings.TrimSuffix(r.URL.Path, "/")
	if r.Method != http.MethodGet {
		b.posts++
		if path == manager+"/Actions/Manager.Reset" {
			var body struct{ ResetType string }
			json.NewDecoder(r.Body).Decode(&body)
			b.resets = append(b.resets, body.ResetType)
			if b.recover && b.resetCode < 300 {
				b.hung = false
			}
			w.WriteHeader(b.resetCode)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	switch {
	case b.hung && (path == system || b.onlyOther && path == "/redfish/v1/Systems/B"):
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "<pre>[web.lua] Error in RequestHandler, thread: 0x7485b640 is dead.\n</pre>")
		return
	case b.managerDown && strings.HasPrefix(path, "/redfish/v1/Managers"):
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	systems, links := []any{map[string]string{"@odata.id": system}}, map[string]any{"ManagerForServers": []any{map[string]string{"@odata.id": system}}}
	if b.otherSystem {
		systems = append(systems, map[string]string{"@odata.id": "/redfish/v1/Systems/B"})
	}
	if b.onlyOther {
		systems = []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}
	}
	if b.unlinked {
		links = map[string]any{}
	}
	if b.otherLinked {
		links = map[string]any{"ManagerForServers": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}}
	}
	docs := map[string]any{
		"/redfish/v1": map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"},
			"Managers": map[string]string{"@odata.id": "/redfish/v1/Managers"}, "UpdateService": map[string]string{"@odata.id": "/redfish/v1/UpdateService"},
			"Tasks": map[string]string{"@odata.id": "/redfish/v1/TaskService"}},
		"/redfish/v1/Systems": map[string]any{"Members": systems},
		system: map[string]any{"@odata.id": system, "Id": "A", "UUID": testUUID, "PowerState": "On",
			"Boot":    map[string]any{"BootSourceOverrideEnabled": "Disabled", "BootSourceOverrideTarget": "None", "BootSourceOverrideTarget@Redfish.AllowableValues": []string{"Pxe", "Hdd"}},
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": system + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On", "ForceOff"}}}},
		"/redfish/v1/Managers": map[string]any{"Members": []any{map[string]string{"@odata.id": manager}}},
		manager: map[string]any{"@odata.id": manager, "Id": "M", "ManagerType": b.managerType,
			"Links":        links,
			"VirtualMedia": map[string]string{"@odata.id": manager + "/VirtualMedia"},
			"Actions":      map[string]any{"#Manager.Reset": map[string]any{"target": manager + "/Actions/Manager.Reset", "ResetType@Redfish.AllowableValues": b.resetTypes}}},
		manager + "/VirtualMedia":         map[string]any{"Members": []any{map[string]string{"@odata.id": manager + "/VirtualMedia/CD"}}},
		manager + "/VirtualMedia/CD":      map[string]any{"Id": "CD", "Inserted": b.mediaInserted},
		"/redfish/v1/UpdateService":       map[string]any{"Status": map[string]string{"State": "Enabled"}},
		"/redfish/v1/TaskService":         map[string]any{"Tasks": map[string]string{"@odata.id": "/redfish/v1/TaskService/Tasks"}},
		"/redfish/v1/TaskService/Tasks":   map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/TaskService/Tasks/1"}}},
		"/redfish/v1/TaskService/Tasks/1": map[string]any{"Id": "1", "TaskState": b.taskState},
	}
	if b.mediaOutside {
		docs[manager].(map[string]any)["VirtualMedia"] = map[string]string{"@odata.id": "/redfish/v1/Chassis/C/VirtualMedia"}
	}
	if b.noReset {
		docs[manager].(map[string]any)["Actions"] = map[string]any{}
	}
	if b.otherSystem {
		docs["/redfish/v1/Systems/B"] = map[string]any{"@odata.id": "/redfish/v1/Systems/B", "Id": "B", "UUID": "11111111-2222-3333-4444-555555555555"}
	}
	doc, ok := docs[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(doc)
}

type controllerFixture struct {
	runner *Runner
	bmc    *hungBMC
	kind   *fakeKind
	resets *ControllerResets
	offset atomic.Int64
}

func newControllerFixture(t *testing.T, resetting bool) *controllerFixture {
	t.Helper()
	f := &controllerFixture{bmc: newHungBMC(t), kind: &fakeKind{steps: []string{"power-off", "boot"}}}
	store := newStore(t)
	access := &RedfishAccess{
		Credentials: fixedCredentials{credential: bmcdiscovery.Credential{Username: "operator", Password: "synthetic-secret", Pin: f.bmc.pin()}, found: true},
		Targets:     StaticTargets{testDevice: {Device: "server-example-001", Endpoint: f.bmc.server.URL, SystemID: "A", SystemUUID: testUUID}},
	}
	if resetting {
		f.resets = &ControllerResets{Within: 300 * time.Millisecond, Poll: 10 * time.Millisecond,
			Now: func() time.Time { return time.Now().Add(time.Duration(f.offset.Load())) }}
		access.ControllerResets = f.resets
	}
	f.runner = &Runner{Site: "site-example-a", Store: store, Results: NewResults(store), Begun: &ProcessBeginnings{}, Access: access,
		Kinds: map[string]Kind{"DeviceInstallation": f.kind}, Poll: 10 * time.Millisecond}
	return f
}

func (f *controllerFixture) advance(by time.Duration) { f.offset.Add(int64(by)) }

func (f *controllerFixture) assignment(fence int64, uid string) Assignment {
	inputs := json.RawMessage(`{"image":"debian-12"}`)
	sum := sha256.Sum256(inputs)
	return Assignment{
		Device:      testDevice,
		Operation:   ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-example-install-" + uid},
		Fence:       fence,
		AdmittedAt:  time.Now(),
		Deadline:    time.Now().Add(72 * time.Hour),
		Snapshot:    ops.DeviceSnapshot{BMCEndpoint: f.bmc.server.URL, SystemUUID: testUUID, BootMACAddress: testMAC, BMCPublicKeySHA256: f.bmc.pin()},
		InputDigest: "sha256:" + hex.EncodeToString(sum[:]),
		Inputs:      inputs,
	}
}

func (f *controllerFixture) run(t *testing.T, fence int64, uid string) custody.SiteResult {
	t.Helper()
	result, err := f.runner.Run(context.Background(), f.assignment(fence, uid))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSystemUnansweredIsNamedApartFromAnUnreadableBMC(t *testing.T) {
	f := newControllerFixture(t, false)
	result := f.run(t, 1, "op-hung")
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBMCSystemUnanswered ||
		!strings.Contains(result.Message, "answers for its manager but not for the System") || !strings.Contains(result.Message, "out of band") {
		t.Fatalf("result = %+v", result)
	}
	if resets, posts := f.bmc.counts(); len(resets) != 0 || posts != 0 || f.kind.runs.Load() != 0 {
		t.Fatalf("resets %v, posts %d, runs %d", resets, posts, f.kind.runs.Load())
	}
	g := newControllerFixture(t, true)
	g.bmc.set(func(b *hungBMC) { b.managerDown = true })
	result = g.run(t, 1, "op-down")
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBMCUnavailable {
		t.Fatalf("result = %+v", result)
	}
	if resets, posts := g.bmc.counts(); len(resets) != 0 || posts != 0 {
		t.Fatalf("resets %v, posts %d", resets, posts)
	}
}

func TestFailedRunNamesASystemThatStoppedAnswering(t *testing.T) {
	f := newControllerFixture(t, true)
	f.bmc.set(func(b *hungBMC) { b.hung = false })
	f.kind.steps = []string{"boot"}
	f.kind.block = make(chan struct{})
	close(f.kind.block)
	f.kind.fail = errors.New("the host booted")
	f.runner.Kinds["DeviceInstallation"] = &hangingKind{fakeKind: f.kind, bmc: f.bmc}
	result := f.run(t, 1, "op-mid-run")
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || !strings.Contains(result.Message, "answers for its manager but not for the System") {
		t.Fatalf("result = %+v", result)
	}
	if resets, _ := f.bmc.counts(); len(resets) != 0 {
		t.Fatalf("a failed run reset the BMC: %v", resets)
	}
}

type hangingKind struct {
	*fakeKind
	bmc *hungBMC
}

func (k *hangingKind) Run(ctx context.Context, work *Work) (any, error) {
	k.bmc.set(func(b *hungBMC) { b.hung = true })
	return k.fakeKind.Run(ctx, work)
}

func TestControllerResetRecoversTheSystem(t *testing.T) {
	cases := map[string]struct {
		offered []string
		want    string
	}{
		"only ForceRestart": {[]string{"ForceRestart"}, "ForceRestart"},
		"graceful first":    {[]string{"ForceRestart", "GracefulRestart"}, "GracefulRestart"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newControllerFixture(t, true)
			f.bmc.set(func(b *hungBMC) { b.resetTypes = c.offered })
			result := f.run(t, 1, "op-recover")
			if result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, "the site reset the BMC's manager with "+c.want) {
				t.Fatalf("result = %+v", result)
			}
			if resets, posts := f.bmc.counts(); len(resets) != 1 || resets[0] != c.want || posts != 1 || f.kind.sends.Load() != 2 {
				t.Fatalf("resets %v, posts %d, sends %d", resets, posts, f.kind.sends.Load())
			}
		})
	}
}

func TestControllerResetRecoversABMCWhoseManagerNamesNoServer(t *testing.T) {
	f := newControllerFixture(t, true)
	f.bmc.set(func(b *hungBMC) { b.unlinked = true })
	result := f.run(t, 1, "op-unlinked")
	if result.Phase != ops.PhaseSucceeded || !strings.Contains(result.Message, "the site reset the BMC's manager with ForceRestart") {
		t.Fatalf("result = %+v", result)
	}
	if resets, _ := f.bmc.counts(); len(resets) != 1 {
		t.Fatalf("resets %v", resets)
	}
}

func TestControllerResetNeedsAProvenManagerAndReset(t *testing.T) {
	const unproven = "cannot show that the manager serves this server alone"
	cases := map[string]struct {
		change func(*hungBMC)
		says   string
		logged string
	}{
		"no server named and two systems":     {func(b *hungBMC) { b.unlinked, b.otherSystem = true, true }, unproven, "the Systems collection lists 2 Systems"},
		"no server named and another system":  {func(b *hungBMC) { b.unlinked, b.onlyOther = true, true }, unproven, "the Systems collection lists a System other than the enrolled one"},
		"another server named":                {func(b *hungBMC) { b.otherLinked = true }, unproven, "the Manager names a System other than the enrolled one"},
		"no manager type":                     {func(b *hungBMC) { b.unlinked, b.managerType = true, "" }, unproven, "the Manager does not report type BMC"},
		"this server alone, no reset offered": {func(b *hungBMC) { b.noReset = true }, "does not describe a manager reset the site can send", "read the Manager"},
		"virtual media outside the manager":   {func(b *hungBMC) { b.mediaOutside = true }, "links its virtual media outside its manager", "virtual media outside the Manager"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			f := newControllerFixture(t, true)
			f.runner.Logger = slog.New(slog.NewTextHandler(&log, nil))
			f.bmc.set(c.change)
			result := f.run(t, 1, "op-ambiguous")
			if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBMCSystemUnanswered || !strings.Contains(result.Message, c.says) {
				t.Fatalf("result = %+v", result)
			}
			if !strings.Contains(log.String(), c.logged) {
				t.Fatalf("log misses %q: %s", c.logged, log.String())
			}
			if resets, posts := f.bmc.counts(); len(resets) != 0 || posts != 0 {
				t.Fatalf("resets %v, posts %d", resets, posts)
			}
		})
	}
}

func TestUnreadableBMCLogsTheUnderlyingError(t *testing.T) {
	var log bytes.Buffer
	f := newControllerFixture(t, true)
	f.runner.Logger = slog.New(slog.NewTextHandler(&log, nil))
	f.bmc.set(func(b *hungBMC) { b.managerDown = true })
	result := f.run(t, 1, "op-down")
	if result.Reason != custody.ReasonBMCUnavailable || strings.Contains(result.Message, "HTTP 500") {
		t.Fatalf("result = %+v", result)
	}
	for _, want := range []string{"read the System: redfish: HTTP 500", "read the Manager: collection: redfish: HTTP 500"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("log misses %q: %s", want, log.String())
		}
	}
	for _, leak := range []string{"web.lua", "synthetic-secret", f.bmc.server.URL} {
		if strings.Contains(log.String(), leak) {
			t.Fatalf("log carries %q: %s", leak, log.String())
		}
	}
}

func TestControllerResetGivesUpAfterRepeatedFailure(t *testing.T) {
	f := newControllerFixture(t, true)
	f.bmc.set(func(b *hungBMC) { b.recover = false })
	for attempt := 1; attempt <= 2; attempt++ {
		result := f.run(t, int64(attempt), "op-fail-"+string(rune('0'+attempt)))
		if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBMCSystemUnanswered || !strings.Contains(result.Message, "still did not answer within") {
			t.Fatalf("attempt %d: result = %+v", attempt, result)
		}
		f.advance(2 * time.Hour)
	}
	result := f.run(t, 3, "op-gave-up")
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBMCSystemUnanswered || !strings.Contains(result.Message, "gives up: a person must reset the BMC out of band") {
		t.Fatalf("result = %+v", result)
	}
	if resets, _ := f.bmc.counts(); len(resets) != 2 || f.kind.runs.Load() != 0 {
		t.Fatalf("resets %v, runs %d", resets, f.kind.runs.Load())
	}
}

func TestControllerResetIsRateLimited(t *testing.T) {
	f := newControllerFixture(t, true)
	if result := f.run(t, 1, "op-first"); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result = %+v", result)
	}
	f.bmc.set(func(b *hungBMC) { b.hung = true })
	f.advance(10 * time.Minute)
	result := f.run(t, 2, "op-too-soon")
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonBMCSystemUnanswered || !strings.Contains(result.Message, "resets it again no sooner than") {
		t.Fatalf("result = %+v", result)
	}
	if resets, _ := f.bmc.counts(); len(resets) != 1 {
		t.Fatalf("resets %v", resets)
	}
	f.advance(time.Hour)
	if result := f.run(t, 3, "op-later"); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result = %+v", result)
	}
	if resets, _ := f.bmc.counts(); len(resets) != 2 {
		t.Fatalf("resets %v", resets)
	}
}

func TestControllerResetWaitsForASafePhase(t *testing.T) {
	cases := map[string]struct {
		prepare func(*testing.T, *controllerFixture, *Assignment)
		want    string
	}{
		"operation already began": {func(t *testing.T, f *controllerFixture, a *Assignment) {
			if err := f.runner.Store.Raise(a.Device, a.Fence); err != nil {
				t.Fatal(err)
			}
			if _, err := f.runner.Store.Intend(a.Device, a.Fence, a.Key(), "power-off"); err != nil {
				t.Fatal(err)
			}
		}, "operation it began on the server is unfinished"},
		"virtual media inserted": {func(_ *testing.T, f *controllerFixture, _ *Assignment) {
			f.bmc.set(func(b *hungBMC) { b.mediaInserted = true })
		}, "virtual media inserted, an update or a task running"},
		"task running": {func(_ *testing.T, f *controllerFixture, _ *Assignment) {
			f.bmc.set(func(b *hungBMC) { b.taskState = "Running" })
		}, "virtual media inserted, an update or a task running"},
		"deadline too close": {func(_ *testing.T, _ *controllerFixture, a *Assignment) {
			a.Deadline = time.Now().Add(400 * time.Millisecond)
		}, "deadline leaves too little time"},
		"no restart advertised": {func(_ *testing.T, f *controllerFixture, _ *Assignment) {
			f.bmc.set(func(b *hungBMC) { b.resetTypes = []string{"ResetAll"} })
		}, "advertises no manager restart"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newControllerFixture(t, true)
			assignment := f.assignment(1, "op-unsafe")
			c.prepare(t, f, &assignment)
			result, err := f.runner.Run(context.Background(), assignment)
			if err != nil {
				t.Fatal(err)
			}
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, c.want) {
				t.Fatalf("result = %+v", result)
			}
			if resets, posts := f.bmc.counts(); len(resets) != 0 || posts != 0 {
				t.Fatalf("resets %v, posts %d", resets, posts)
			}
		})
	}
}
