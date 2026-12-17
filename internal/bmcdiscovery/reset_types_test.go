package bmcdiscovery

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

// resetBMC serves one System whose reset action and ActionInfo a test sets.
type resetBMC struct {
	mu       sync.Mutex
	actions  string // the System's Actions JSON; empty for none
	info     func(w http.ResponseWriter, r *http.Request)
	requests []string
}

func (b *resetBMC) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.requests)
}

func (b *resetBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	b.requests = append(b.requests, r.Method+" "+r.URL.Path)
	actions, info := b.actions, b.info
	b.mu.Unlock()
	if user, pass, _ := r.BasicAuth(); r.URL.Path != "/redfish/v1/" && (user != "operator" || pass != "synthetic-secret") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if actions != "" {
		actions = `,"Actions":` + actions
	}
	docs := map[string]string{
		"/redfish/v1/":          `{"RedfishVersion":"1.15.0","Systems":{"@odata.id":"/redfish/v1/Systems"},"Managers":{"@odata.id":"/redfish/v1/Managers"}}`,
		"/redfish/v1/Managers":  `{"Members":[]}`,
		"/redfish/v1/Systems":   `{"Members":[{"@odata.id":"/redfish/v1/Systems/1"}]}`,
		"/redfish/v1/Systems/1": `{"Id":"1","UUID":"00000000-0000-4000-8000-000000000001","Model":"Example 1U","SerialNumber":"SYNTHETIC-0001","PowerState":"Off"` + actions + `}`,
	}
	if r.URL.Path == "/redfish/v1/Systems/1/ResetActionInfo" && info != nil && r.Method == http.MethodGet {
		info(w, r)
		return
	}
	doc, ok := docs[r.URL.Path]
	if !ok || r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Write([]byte(doc))
}

const (
	inlineReset = `{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset","ResetType@Redfish.AllowableValues":%s}}`
	infoReset   = `{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset","@Redfish.ActionInfo":"/redfish/v1/Systems/1/ResetActionInfo"}}`
)

func actionInfo(values string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"Parameters":[{"Name":"ResetType","Required":"true","DataType":"String","AllowableValues":` + values + `}]}`))
	}
}

func replyStatus(code int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// resetHarness reconciles one Device against bmc over TLS with an approved
// pin, through the real Redfish client and a status merge patch.
func resetHarness(t *testing.T, bmc *resetBMC) (*harness, func() *inventory.Device) {
	t.Helper()
	server := httptest.NewTLSServer(bmc)
	t.Cleanup(server.Close)
	h := newHarness(t, device("example-device-01", server.URL), secret("example-device-01", redfish.PublicKeySHA256(server.Certificate())))
	h.r.BMC = RedfishBMC{Timeout: time.Second}
	return h, func() *inventory.Device {
		h.reconcile(t, "example-device-01")
		h.now = h.now.Add(2 * time.Hour)
		return h.get(t, "example-device-01")
	}
}

// systemJSON is the stored System as the API serializes it.
func systemJSON(t *testing.T, d *inventory.Device) string {
	t.Helper()
	if d.Status.Discovery == nil || d.Status.Discovery.Inventory == nil || len(d.Status.Discovery.Inventory.Systems) != 1 {
		t.Fatalf("no recorded System: %+v", d.Status)
	}
	b, err := json.Marshal(d.Status.Discovery.Inventory.Systems[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// afterPowerState is the stored System's JSON after powerState: the reset
// type fields, as the API serializes them.
func afterPowerState(t *testing.T, d *inventory.Device) string {
	t.Helper()
	stored := systemJSON(t, d)
	i := strings.Index(stored, `"powerState":"Off"`)
	if i < 0 {
		t.Fatalf("stored System = %s", stored)
	}
	return stored[i+len(`"powerState":"Off"`):]
}

// Each way the BMC can describe its reset action is stored distinctly.
// resetTypesObserved is true for an advertised list read without error, even
// an empty one; otherwise it is absent, and a failed read sets ResetTypesRead
// False with the reason. None of them changes Discovered.
func TestResetTypesStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		actions string
		info    func(http.ResponseWriter, *http.Request)
		want    string // the stored System JSON after powerState
		status  metav1.ConditionStatus
		reason  string
	}{
		"inline values":    {strings.Replace(inlineReset, "%s", `["On","ForceOff"]`, 1), nil, `,"resetTypes":["On","ForceOff"],"resetTypesObserved":true}`, metav1.ConditionTrue, ReasonResetTypesRead},
		"inline empty":     {strings.Replace(inlineReset, "%s", `[]`, 1), nil, `,"resetTypesObserved":true}`, metav1.ConditionTrue, ReasonResetTypesRead},
		"actioninfo":       {infoReset, actionInfo(`["On","ForceOff","ForceRestart"]`), `,"resetTypes":["On","ForceOff","ForceRestart"],"resetTypesObserved":true}`, metav1.ConditionTrue, ReasonResetTypesRead},
		"actioninfo empty": {infoReset, actionInfo(`[]`), `,"resetTypesObserved":true}`, metav1.ConditionTrue, ReasonResetTypesRead},
		"actioninfo without values": {infoReset, func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"Parameters":[{"Name":"ResetType","DataType":"String"}]}`))
		}, "}", metav1.ConditionTrue, ReasonResetTypesRead},
		"inline empty beside actioninfo without values": {`{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset","ResetType@Redfish.AllowableValues":[],"@Redfish.ActionInfo":"/redfish/v1/Systems/1/ResetActionInfo"}}`,
			func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"Parameters":[{"Name":"ResetType","DataType":"String"}]}`))
			}, "}", metav1.ConditionTrue, ReasonResetTypesRead},
		"inline empty beside actioninfo empty": {`{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset","ResetType@Redfish.AllowableValues":[],"@Redfish.ActionInfo":"/redfish/v1/Systems/1/ResetActionInfo"}}`,
			actionInfo(`[]`), `,"resetTypesObserved":true}`, metav1.ConditionTrue, ReasonResetTypesRead},
		"no actions":      {"", nil, "}", metav1.ConditionTrue, ReasonResetTypesRead},
		"no reset action": {`{"#ComputerSystem.Other":{}}`, nil, "}", metav1.ConditionTrue, ReasonResetTypesRead},
		"no list":         {`{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset"}}`, nil, "}", metav1.ConditionTrue, ReasonResetTypesRead},
		"actioninfo 404":  {infoReset, replyStatus(http.StatusNotFound), "}", metav1.ConditionFalse, ReasonActionInfoNotFound},
		"actioninfo 500":  {infoReset, replyStatus(http.StatusInternalServerError), "}", metav1.ConditionFalse, ReasonActionInfoUnreadable},
		"actioninfo timeout": {infoReset, func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}, "}", metav1.ConditionFalse, ReasonActionInfoUnreadable},
		"actioninfo malformed": {infoReset, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"Parameters":"none"}`)) }, "}", metav1.ConditionFalse, ReasonActionInfoMalformed},
		"actioninfo not json":  {infoReset, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`<html>`)) }, "}", metav1.ConditionFalse, ReasonActionInfoMalformed},
		"actioninfo truncated": {infoReset, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"Parameters":[{"Name":"ResetType"`)) }, "}", metav1.ConditionFalse, ReasonActionInfoMalformed},
		"inline blanks":        {strings.Replace(inlineReset, "%s", `[null,""]`, 1), nil, "}", metav1.ConditionFalse, ReasonResetActionMalformed},
		"actions malformed":    {`"not actions"`, nil, "}", metav1.ConditionFalse, ReasonResetActionMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := &resetBMC{actions: tc.actions, info: tc.info}
			_, reconcile := resetHarness(t, bmc)
			got := reconcile()
			if tail := afterPowerState(t, got); tail != tc.want {
				t.Fatalf("stored System ends %s, want %s", tail, tc.want)
			}
			if c := condition(t, got.Status, inventory.ConditionResetTypesRead); c.Status != tc.status || c.Reason != tc.reason || c.ObservedGeneration != 1 {
				t.Fatalf("ResetTypesRead = %+v", c)
			}
			if c := condition(t, got.Status, inventory.ConditionDiscovered); c.Status != metav1.ConditionTrue || c.Reason != ReasonInventoryRead {
				t.Fatalf("Discovered = %+v", c)
			}
			for _, r := range bmc.seen() {
				if !strings.HasPrefix(r, "GET ") || strings.Contains(r, "/Actions") {
					t.Fatalf("discovery issued %s", r)
				}
			}
		})
	}
}

func TestPinnedReadDiagnosis(t *testing.T) {
	for _, tc := range []struct{ path, stage, label string }{
		{"/redfish/v1/", "authenticated-root", "authenticated-root"}, {"/redfish/v1/Systems", "collection", "Systems collection"}, {"/redfish/v1/Systems/1", "member", "ComputerSystem 1"},
		{"/redfish/v1/Systems/1/ResetActionInfo", "reset-action-info", "reset-action-info"},
	} {
		for _, code := range []int{401, 403, 503} {
			t.Run(fmt.Sprintf("%s/%d", tc.stage, code), func(t *testing.T) {
				bmc := &resetBMC{actions: infoReset}
				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == tc.path && r.Header.Get("Authorization") != "" {
						http.Error(w, "synthetic-secret at https://example.invalid/private", code)
						return
					}
					bmc.ServeHTTP(w, r)
				}))
				t.Cleanup(server.Close)
				name := "example-device-01"
				h := newHarness(t, device(name, server.URL), secret(name, redfish.PublicKeySHA256(server.Certificate())))
				h.r.BMC = RedfishBMC{Timeout: time.Second}
				delay := h.reconcile(t, name).RequeueAfter
				status := h.get(t, name).Status
				auth, discovered := condition(t, status, inventory.ConditionAuthenticated), condition(t, status, inventory.ConditionDiscovered)
				wantAuth, wantDiscovery, reason := metav1.ConditionUnknown, metav1.ConditionFalse, ReasonInventoryAccessDenied
				diagnosis := discovered
				if tc.stage == "reset-action-info" && code != 401 {
					wantDiscovery, reason = metav1.ConditionTrue, ReasonInventoryRead
					if code == 503 {
						wantAuth = metav1.ConditionTrue
					}
					diagnosis = condition(t, status, inventory.ConditionResetTypesRead)
					if diagnosis.Status != metav1.ConditionFalse || diagnosis.Reason != ReasonActionInfoUnreadable || afterPowerState(t, h.get(t, name)) != "}" {
						t.Fatal(diagnosis)
					}
				} else if code == 503 && tc.stage == "member" {
					wantDiscovery, reason = metav1.ConditionUnknown, ReasonSystemUnanswered
				} else if code == 503 {
					wantDiscovery, reason = metav1.ConditionUnknown, ReasonReadFailed
				} else if tc.stage == "authenticated-root" {
					wantAuth, reason = metav1.ConditionFalse, ReasonCredentialRejected
				}
				if auth.Status != wantAuth || discovered.Status != wantDiscovery || discovered.Reason != reason || !strings.Contains(diagnosis.Message, fmt.Sprintf("%s: redfish: HTTP %d", tc.label, code)) {
					t.Fatalf("auth=%+v discovered=%+v diagnosis=%+v", auth, discovered, diagnosis)
				}
				fault := reason
				if wantDiscovery == metav1.ConditionTrue {
					fault = ""
				}
				if got := custody.BMCFault(h.get(t, name)); got != fault {
					t.Fatalf("custody reads the fault as %q, want %q", got, fault)
				}
				if wantDiscovery != metav1.ConditionTrue && status.Discovery.Inventory != nil {
					t.Fatal("failed required read published inventory")
				}
				wantInterval := code != 503 || tc.stage == "authenticated-root"
				if wantInterval && delay != time.Hour || !wantInterval && wantDiscovery == metav1.ConditionUnknown && delay >= time.Hour {
					t.Fatalf("unexpected retry %v", delay)
				}
				for _, c := range status.Conditions {
					if c.Type == inventory.ConditionResetTypesRead && wantDiscovery != metav1.ConditionTrue {
						t.Fatal("reset types condition set without inventory")
					}
					for _, bad := range []string{"synthetic-secret", "example.invalid", "/redfish/", server.URL} {
						if strings.Contains(c.Message, bad) {
							t.Fatalf("%s leaked diagnostic input", c.Type)
						}
					}
				}
			})
		}
	}
}

// The stored fields move between observed with a list, observed empty and
// unobserved across reads, through the status patch. A failed read clears a
// previously observed list rather than keeping a stale one.
func TestResetTypesTransitionsThroughTheStatusPatch(t *testing.T) {
	bmc := &resetBMC{actions: infoReset, info: actionInfo(`["On","ForceOff"]`)}
	_, reconcile := resetHarness(t, bmc)
	for _, step := range []struct {
		info func(http.ResponseWriter, *http.Request)
		want string
	}{
		{actionInfo(`["On","ForceOff"]`), `,"resetTypes":["On","ForceOff"],"resetTypesObserved":true}`},
		{actionInfo(`[]`), `,"resetTypesObserved":true}`},
		{replyStatus(http.StatusNotFound), `}`},
		{actionInfo(`[]`), `,"resetTypesObserved":true}`},
		{actionInfo(`["On"]`), `,"resetTypes":["On"],"resetTypesObserved":true}`},
	} {
		bmc.mu.Lock()
		bmc.info = step.info
		bmc.mu.Unlock()
		if tail := afterPowerState(t, reconcile()); tail != step.want {
			t.Fatalf("stored System ends %s, want %s", tail, step.want)
		}
	}
}

func TestStuckRedfishIsNotAWrongPassword(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var mu sync.Mutex
			stuck := true
			bmc := &resetBMC{actions: infoReset}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				refuse := stuck
				mu.Unlock()
				if refuse {
					w.WriteHeader(code)
					return
				}
				bmc.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			name := "example-device-01"
			h := newHarness(t, device(name, server.URL), secret(name, redfish.PublicKeySHA256(server.Certificate())))
			h.r.BMC = RedfishBMC{Timeout: time.Second}
			if delay := h.reconcile(t, name).RequeueAfter; delay != time.Hour {
				t.Fatalf("next attempt after %v, want the normal interval", delay)
			}
			status := h.get(t, name).Status
			auth, discovered := condition(t, status, inventory.ConditionAuthenticated), condition(t, status, inventory.ConditionDiscovered)
			if auth.Status != metav1.ConditionUnknown || auth.Reason != ReasonRedfishStuck {
				t.Fatalf("Authenticated = %+v, want the credential left unjudged", auth)
			}
			if discovered.Status != metav1.ConditionFalse || discovered.Reason != ReasonRedfishStuck || !strings.Contains(discovered.Message, "refuses every request") ||
				!strings.Contains(discovered.Message, "out of band") || strings.Contains(discovered.Message, server.URL) {
				t.Fatalf("Discovered = %+v", discovered)
			}
			if fault := custody.BMCFault(h.get(t, name)); fault != custody.ReasonBMCRedfishStuck {
				t.Fatalf("custody reads the fault as %q", fault)
			}
			mu.Lock()
			stuck = false
			mu.Unlock()
			h.now = h.now.Add(time.Hour)
			h.reconcile(t, name)
			if c := condition(t, h.get(t, name).Status, inventory.ConditionDiscovered); c.Status != metav1.ConditionTrue {
				t.Fatalf("after the BMC reset, Discovered = %+v", c)
			}
		})
	}
}

func TestWrongPasswordIsStillRejected(t *testing.T) {
	bmc := &resetBMC{actions: infoReset}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, authed := r.BasicAuth(); authed && (user != "operator" || pass != "synthetic-secret") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		bmc.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	name := "example-device-01"
	credential := secret(name, redfish.PublicKeySHA256(server.Certificate()))
	credential.Data[PasswordKey] = []byte("synthetic-wrong")
	h := newHarness(t, device(name, server.URL), credential)
	h.r.BMC = RedfishBMC{Timeout: time.Second}
	if delay := h.reconcile(t, name).RequeueAfter; delay != time.Hour {
		t.Fatalf("next attempt after %v, want the normal interval", delay)
	}
	status := h.get(t, name).Status
	for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered} {
		if c := condition(t, status, kind); c.Status != metav1.ConditionFalse || c.Reason != ReasonCredentialRejected {
			t.Fatalf("%s = %+v, want CredentialRejected", kind, c)
		}
	}
}
