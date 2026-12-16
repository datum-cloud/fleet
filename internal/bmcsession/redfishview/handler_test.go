package redfishview

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// The site's connection is passed straight to the handler.
var _ Connection = (*site.RedfishConnection)(nil)

type fakeBMC struct {
	mu        sync.Mutex
	power     redfish.Power
	resets    []string
	boots     []string
	loseReply bool
	failRead  bool
}

func (f *fakeBMC) Observe(context.Context) (redfish.Power, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRead {
		return redfish.Power{}, errors.New("unreachable")
	}
	return f.power, nil
}

func (f *fakeBMC) Reset(_ context.Context, kind string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets = append(f.resets, kind)
	switch kind {
	case "ForceOff":
		f.power.State = "Off"
	case "On":
		f.power.State = "On"
	}
	if f.loseReply {
		return errors.New("read tcp: connection reset by peer")
	}
	return nil
}

func (f *fakeBMC) SetBootOnce(_ context.Context, target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boots = append(f.boots, target)
	f.power.OverrideEnabled, f.power.OverrideTarget = "Once", target
	if f.loseReply {
		return errors.New("context deadline exceeded")
	}
	return nil
}

func (f *fakeBMC) sent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.resets) + len(f.boots)
}

var allCapabilities = Capabilities{
	ResetTypes:  []string{"On", "ForceOff", "GracefulShutdown", "ForceRestart", "PowerCycle", "Nmi"},
	BootTargets: []string{"None", "Pxe", "Hdd", "Cd", "UefiHttp"},
}

func newHandler(bmc *fakeBMC, profile Profile) *Handler {
	if bmc.power.State == "" {
		bmc.power = redfish.Power{State: "On", OverrideEnabled: "Disabled", OverrideTarget: "None"}
	}
	return &Handler{Connection: bmc, Profile: profile, Capabilities: allCapabilities, SessionID: "session-a"}
}

func do(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const (
	systemPath = "/redfish/v1/Systems/1"
	resetPath  = systemPath + "/Actions/ComputerSystem.Reset"
)

func TestAllowedReads(t *testing.T) {
	h := newHandler(&fakeBMC{}, ProfileObserve)
	for _, path := range []string{
		"/redfish/v1", "/redfish/v1/", "/redfish/v1/SessionService", "/redfish/v1/SessionService/Sessions",
		"/redfish/v1/Systems", systemPath, systemPath + "/", "/redfish/v1/TaskService", "/redfish/v1/TaskService/Tasks",
	} {
		if w := do(h, http.MethodGet, path, ""); w.Code != http.StatusOK {
			t.Errorf("GET %s = %d %s", path, w.Code, w.Body)
		}
	}
}

func TestServiceRootLinks(t *testing.T) {
	h := newHandler(&fakeBMC{}, ProfileObserve)
	w := do(h, http.MethodGet, "/redfish/v1/", "")
	var root struct {
		UUID  string
		Tasks map[string]string
		Links map[string]map[string]string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}
	if root.Tasks["@odata.id"] != "/redfish/v1/TaskService" || root.Links["Sessions"]["@odata.id"] != "/redfish/v1/SessionService/Sessions" {
		t.Fatalf("root = %s", w.Body)
	}
	if root.UUID != serviceUUID("session-a") || root.UUID == serviceUUID("session-b") {
		t.Fatalf("service UUID %q is not session-local", root.UUID)
	}
}

func TestOneSystem(t *testing.T) {
	h := newHandler(&fakeBMC{}, ProfileObserve)
	w := do(h, http.MethodGet, "/redfish/v1/Systems", "")
	var col struct {
		Members []map[string]string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &col); err != nil || len(col.Members) != 1 || col.Members[0]["@odata.id"] != systemPath {
		t.Fatalf("collection = %s", w.Body)
	}
	h.SystemID = "local-7"
	if w := do(h, http.MethodGet, "/redfish/v1/Systems/local-7", ""); w.Code != http.StatusOK {
		t.Fatalf("custom system ID = %d", w.Code)
	}
	if w := do(h, http.MethodGet, systemPath, ""); w.Code != http.StatusNotFound {
		t.Fatalf("default ID with a custom one = %d", w.Code)
	}
}

func TestRefusedPaths(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfileBoot)
	cases := []struct{ method, target string }{
		{"GET", "/redfish/v1/AccountService"},
		{"GET", "/redfish/v1/Managers"},
		{"GET", "/redfish/v1/Managers/1/VirtualMedia"},
		{"GET", "/redfish/v1/UpdateService"},
		{"GET", "/redfish/v1/Chassis"},
		{"GET", "/redfish/v1/Systems/2"},
		{"GET", "/redfish/v1/Systems/1/LogServices"},
		{"GET", "/redfish/v1/Systems/1/Oem/Vendor"},
		{"GET", "/redfish/v1/Systems/1/Bios"},
		{"GET", "/redfish/v1/TaskService/Tasks/1/Monitor"},
		{"GET", "/redfish/v2"},
		{"GET", "/"},
		{"GET", "/redfish/v1/Systems/../Managers"},
		{"GET", "/redfish/v1/Systems/./1"},
		{"GET", "/redfish/v1//Systems"},
		{"GET", "/redfish/v1/Systems/%31"},
		{"GET", "/redfish/v1/Systems%2F1"},
		{"GET", "/redfish/v1/Systems/1?$expand=*"},
		{"GET", "/redfish/v1/Systems/1;x"},
		{"GET", "/redfish/v1/Systems/1%00"},
		{"POST", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset/"},
		{"POST", "/redfish/v1/Systems/1/Actions/Oem/Vendor.Reset"},
		{"POST", "/redfish/v1/Managers/1/Actions/Manager.Reset"},
		{"POST", "/redfish/v1/SessionService/Sessions"},
		{"DELETE", "/redfish/v1/SessionService/Sessions/1"},
		{"PUT", systemPath},
		{"DELETE", systemPath},
		{"HEAD", systemPath},
		{"POST", "/redfish/v1/TaskService/Tasks"},
	}
	for _, c := range cases {
		w := do(h, c.method, c.target, `{"ResetType":"On"}`)
		if w.Code < 400 {
			t.Errorf("%s %s = %d, want refused", c.method, c.target, w.Code)
		}
	}
	if bmc.sent() != 0 {
		t.Fatalf("refused requests reached the BMC: %d", bmc.sent())
	}
}

func TestAbsoluteTargetRefused(t *testing.T) {
	h := newHandler(&fakeBMC{}, ProfileObserve)
	r := httptest.NewRequest(http.MethodGet, "http://bmc.example.invalid/redfish/v1/Systems", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("absolute target = %d", w.Code)
	}
}

func TestProfileGating(t *testing.T) {
	reset := `{"ResetType":"ForceOff"}`
	boot := `{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`
	cases := []struct {
		profile         Profile
		resetOK, bootOK bool
	}{
		{ProfileObserve, false, false},
		{ProfilePower, true, false},
		{ProfileBoot, true, true},
	}
	for _, c := range cases {
		t.Run(string(c.profile), func(t *testing.T) {
			bmc := &fakeBMC{}
			h := newHandler(bmc, c.profile)
			if w := do(h, http.MethodPost, resetPath, reset); (w.Code == http.StatusNoContent) != c.resetOK {
				t.Fatalf("reset = %d %s", w.Code, w.Body)
			} else if !c.resetOK && w.Code != http.StatusForbidden {
				t.Fatalf("refused reset = %d, want 403", w.Code)
			}
			if w := do(h, http.MethodPatch, systemPath, boot); (w.Code == http.StatusNoContent) != c.bootOK {
				t.Fatalf("boot = %d %s", w.Code, w.Body)
			} else if !c.bootOK && w.Code != http.StatusForbidden {
				t.Fatalf("refused boot = %d, want 403", w.Code)
			}
			var sys map[string]any
			_ = json.Unmarshal(do(h, http.MethodGet, systemPath, "").Body.Bytes(), &sys)
			if _, ok := sys["Actions"]; ok != c.resetOK {
				t.Fatalf("Actions shown = %v", ok)
			}
			if _, ok := sys["Boot"].(map[string]any)["BootSourceOverrideTarget@Redfish.AllowableValues"]; ok != c.bootOK {
				t.Fatalf("boot targets shown = %v", ok)
			}
		})
	}
}

func TestResetTypesAllowlistedAndAdvertised(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfilePower)
	h.Capabilities.ResetTypes = []string{"On", "ForceOff", "GracefulShutdown", "Nmi"}
	for _, kind := range []string{"GracefulShutdown", "Nmi", "ForceRestart", "PowerCycle", "PushPowerButton", ""} {
		if w := do(h, http.MethodPost, resetPath, `{"ResetType":"`+kind+`"}`); w.Code != http.StatusBadRequest {
			t.Errorf("ResetType %q = %d", kind, w.Code)
		}
	}
	var sys struct {
		Actions map[string]map[string]any
	}
	_ = json.Unmarshal(do(h, http.MethodGet, systemPath, "").Body.Bytes(), &sys)
	got := sys.Actions["#ComputerSystem.Reset"]["ResetType@Redfish.AllowableValues"]
	if b, _ := json.Marshal(got); string(b) != `["On","ForceOff"]` {
		t.Fatalf("allowable reset types = %s", b)
	}
	if bmc.sent() != 0 {
		t.Fatal("refused reset reached the BMC")
	}
	if w := do(h, http.MethodPost, resetPath, `{"ResetType":"On"}`); w.Code != http.StatusNoContent {
		t.Fatalf("On = %d %s", w.Code, w.Body)
	}
}

func TestMalformedBodies(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfileBoot)
	resets := []string{
		``, `null`, `[]`, `{}`, `{"ResetType":"On","Extra":1}`, `{"ResetType":"On"}{}`,
		`{"ResetType":"Nmi","ResetType":"On"}`, `{"ResetType":1}`, strings.Repeat(" ", maxBody+1) + `{"ResetType":"On"}`,
	}
	for _, body := range resets {
		if w := do(h, http.MethodPost, resetPath, body); w.Code != http.StatusBadRequest {
			t.Errorf("reset body %.40q = %d", body, w.Code)
		}
	}
	boots := []string{
		`{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Cd"}}`,
		`{"Boot":{"BootSourceOverrideEnabled":"Continuous","BootSourceOverrideTarget":"Pxe"}}`,
		`{"Boot":{"BootSourceOverrideTarget":"Pxe"}}`,
		`{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe","BootSourceOverrideMode":"UEFI"}}`,
		`{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"},"AssetTag":"x"}`,
		`{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Cd","BootSourceOverrideTarget":"Pxe"}}`,
		`{"AssetTag":"x"}`,
	}
	for _, body := range boots {
		if w := do(h, http.MethodPatch, systemPath, body); w.Code != http.StatusBadRequest {
			t.Errorf("boot body %q = %d", body, w.Code)
		}
	}
	if bmc.sent() != 0 {
		t.Fatalf("malformed bodies reached the BMC: %d", bmc.sent())
	}
}

func TestBootTargetMustBeAdvertisedAndOffered(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfileBoot)
	h.Capabilities.BootTargets = []string{"Hdd", "Cd"}
	if w := do(h, http.MethodPatch, systemPath, `{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unadvertised Pxe = %d", w.Code)
	}
	if w := do(h, http.MethodPatch, systemPath, `{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Hdd"}}`); w.Code != http.StatusNoContent {
		t.Fatalf("Hdd = %d %s", w.Code, w.Body)
	}
	if len(bmc.boots) != 1 || bmc.boots[0] != "Hdd" {
		t.Fatalf("boots = %v", bmc.boots)
	}
}

func TestCapabilitiesOf(t *testing.T) {
	sys := redfish.System{ResetTypes: []string{"On"}, BootTargets: []string{"Pxe"}}
	c := CapabilitiesOf(sys)
	if len(c.ResetTypes) != 1 || len(c.BootTargets) != 1 {
		t.Fatalf("capabilities = %+v", c)
	}
}

func TestStepHookRecordsEachCommand(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfileBoot)
	type call struct {
		name    string
		payload StepPayload
	}
	var calls []call
	h.Step = func(ctx context.Context, name string, payload any, send func(context.Context) error) error {
		calls = append(calls, call{name, payload.(StepPayload)})
		return send(ctx)
	}
	do(h, http.MethodPost, resetPath, `{"ResetType":"ForceOff"}`)
	do(h, http.MethodPatch, systemPath, `{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`)
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	if calls[0].name == calls[1].name {
		t.Fatalf("step names repeat: %q", calls[0].name)
	}
	if calls[0].payload.Action != "ForceOff" || calls[0].payload.Before.State != "On" {
		t.Fatalf("reset payload = %+v", calls[0].payload)
	}
	if calls[1].payload.Action != "BootOnce" || calls[1].payload.Target != "Pxe" || calls[1].payload.Before.State != "Off" {
		t.Fatalf("boot payload = %+v", calls[1].payload)
	}
	cmds := h.Commands()
	if len(cmds) != 2 || cmds[0].State != "Completed" || cmds[1].State != "Completed" {
		t.Fatalf("commands = %+v", cmds)
	}
	if w := do(h, http.MethodGet, "/redfish/v1/TaskService/Tasks/2", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Completed"`) {
		t.Fatalf("task = %d %s", w.Code, w.Body)
	}
}

func TestStepRefusalSendsNothing(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfilePower)
	h.Step = func(context.Context, string, any, func(context.Context) error) error {
		return errors.New("a newer operation was admitted for the Device")
	}
	w := do(h, http.MethodPost, resetPath, `{"ResetType":"ForceOff"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "CommandNotSent") {
		t.Fatalf("refused step = %d %s", w.Code, w.Body)
	}
	if bmc.sent() != 0 {
		t.Fatal("a refused step reached the BMC")
	}
}

func TestStepThatSkipsSendIsNotSuccess(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfilePower)
	h.Step = func(context.Context, string, any, func(context.Context) error) error { return nil }
	w := do(h, http.MethodPost, resetPath, `{"ResetType":"ForceOff"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "CommandNotSent") {
		t.Fatalf("skipped send = %d %s", w.Code, w.Body)
	}
	if bmc.sent() != 0 {
		t.Fatal("a skipped send reached the BMC")
	}
	if cmds := h.Commands(); len(cmds) != 1 || cmds[0].State != "Cancelled" {
		t.Fatalf("commands = %+v", cmds)
	}
}

func TestStepNamesAreUniquePerSession(t *testing.T) {
	names := map[string]string{}
	for _, session := range []string{"session-a", "session-b"} {
		h := newHandler(&fakeBMC{}, ProfilePower)
		h.SessionID = session
		h.Step = func(ctx context.Context, name string, _ any, send func(context.Context) error) error {
			names[session] = name
			return send(ctx)
		}
		do(h, http.MethodPost, resetPath, `{"ResetType":"ForceOff"}`)
	}
	if names["session-a"] == "" || names["session-a"] == names["session-b"] {
		t.Fatalf("names = %+v", names)
	}
	if !strings.Contains(names["session-a"], "session-a") {
		t.Fatalf("name %q omits the session", names["session-a"])
	}
}

func TestLostResponseReadsBackAndNeverResends(t *testing.T) {
	bmc := &fakeBMC{loseReply: true}
	h := newHandler(bmc, ProfilePower)
	w := do(h, http.MethodPost, resetPath, `{"ResetType":"ForceOff"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("lost response = %d %s", w.Code, w.Body)
	}
	var body struct {
		Error struct {
			Code    string
			Message string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "Fleet.1.0.CommandOutcomeUnknown" || !strings.Contains(body.Error.Message, "PowerState Off") {
		t.Fatalf("error = %+v", body.Error)
	}
	if len(bmc.resets) != 1 {
		t.Fatalf("reset sent %d times", len(bmc.resets))
	}
	if w.Header().Get("Location") == "" {
		t.Fatal("no task for the uncertain command")
	}
	if cmds := h.Commands(); len(cmds) != 1 || cmds[0].State != "Exception" {
		t.Fatalf("commands = %+v", cmds)
	}
}

func TestLostResponseWithUnreadableSystem(t *testing.T) {
	bmc := &fakeBMC{loseReply: true}
	h := newHandler(bmc, ProfileBoot)
	h.Step = func(ctx context.Context, _ string, _ any, send func(context.Context) error) error {
		err := send(ctx)
		bmc.mu.Lock()
		bmc.failRead = true
		bmc.mu.Unlock()
		return err
	}
	w := do(h, http.MethodPatch, systemPath, `{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "could not be read afterwards") {
		t.Fatalf("lost response = %d %s", w.Code, w.Body)
	}
	if len(bmc.boots) != 1 {
		t.Fatalf("boot sent %d times", len(bmc.boots))
	}
}

func TestUnsupportedByBMCIsNotSent(t *testing.T) {
	h := newHandler(&fakeBMC{}, ProfilePower)
	h.Connection = unsupported{h.Connection}
	w := do(h, http.MethodPost, resetPath, `{"ResetType":"On"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unsupported = %d %s", w.Code, w.Body)
	}
}

type unsupported struct{ Connection }

func (unsupported) Reset(context.Context, string) error {
	return redfish.ErrUnsupported
}

func TestUnreadableBMCSendsNothing(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfilePower)
	bmc.failRead = true
	if w := do(h, http.MethodPost, resetPath, `{"ResetType":"On"}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("reset with unreadable BMC = %d", w.Code)
	}
	if w := do(h, http.MethodGet, systemPath, ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("read with unreadable BMC = %d", w.Code)
	}
	if bmc.sent() != 0 {
		t.Fatal("command sent without a prior read")
	}
}

func TestCommandLimit(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfilePower)
	h.MaxCommands = 2
	for i := range 2 {
		if w := do(h, http.MethodPost, resetPath, `{"ResetType":"On"}`); w.Code != http.StatusNoContent {
			t.Fatalf("command %d = %d", i, w.Code)
		}
	}
	if w := do(h, http.MethodPost, resetPath, `{"ResetType":"On"}`); w.Code != http.StatusTooManyRequests {
		t.Fatalf("over the limit = %d", w.Code)
	}
	if len(bmc.resets) != 2 {
		t.Fatalf("resets = %d", len(bmc.resets))
	}
}

func TestCommandOutlivesClient(t *testing.T) {
	bmc := &fakeBMC{}
	h := newHandler(bmc, ProfilePower)
	var stepCtxErr error
	h.Step = func(ctx context.Context, _ string, _ any, send func(context.Context) error) error {
		stepCtxErr = ctx.Err()
		return send(ctx)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, resetPath, strings.NewReader(`{"ResetType":"On"}`))
	h.ServeHTTP(httptest.NewRecorder(), r)
	if stepCtxErr != nil {
		t.Fatalf("command context ended with the client: %v", stepCtxErr)
	}
}
