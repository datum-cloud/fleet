package bmcdiscovery

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
)

// resetBMC serves one System whose reset action and ActionInfo a test sets.
type resetBMC struct {
	mu       sync.Mutex
	actions  string // the System's Actions JSON; empty for none
	info     func(w http.ResponseWriter, r *http.Request)
	requests []string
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

// Each way the BMC can describe its reset action is stored distinctly:
// a list, an empty list (offers none), or omitted (unknown) with
// ResetTypesRead False and the reason. None of them changes Discovered.
func TestResetTypesStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		actions string
		info    func(http.ResponseWriter, *http.Request)
		want    string // the stored resetTypes JSON; empty for omitted
		status  metav1.ConditionStatus
		reason  string
	}{
		"inline values":    {strings.Replace(inlineReset, "%s", `["On","ForceOff"]`, 1), nil, `"resetTypes":["On","ForceOff"]`, metav1.ConditionTrue, ReasonResetTypesRead},
		"inline empty":     {strings.Replace(inlineReset, "%s", `[]`, 1), nil, `"resetTypes":[]`, metav1.ConditionTrue, ReasonResetTypesRead},
		"actioninfo":       {infoReset, actionInfo(`["On","ForceOff","ForceRestart"]`), `"resetTypes":["On","ForceOff","ForceRestart"]`, metav1.ConditionTrue, ReasonResetTypesRead},
		"actioninfo empty": {infoReset, actionInfo(`[]`), `"resetTypes":[]`, metav1.ConditionTrue, ReasonResetTypesRead},
		"no actions":       {"", nil, "", metav1.ConditionTrue, ReasonResetTypesRead},
		"no reset action":  {`{"#ComputerSystem.Other":{}}`, nil, "", metav1.ConditionTrue, ReasonResetTypesRead},
		"no list":          {`{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset"}}`, nil, "", metav1.ConditionTrue, ReasonResetTypesRead},
		"actioninfo 404":   {infoReset, replyStatus(http.StatusNotFound), "", metav1.ConditionFalse, ReasonActionInfoNotFound},
		"actioninfo 500":   {infoReset, replyStatus(http.StatusInternalServerError), "", metav1.ConditionFalse, ReasonActionInfoUnreadable},
		"actioninfo timeout": {infoReset, func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}, "", metav1.ConditionFalse, ReasonActionInfoUnreadable},
		"actioninfo malformed": {infoReset, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"Parameters":"none"}`)) }, "", metav1.ConditionFalse, ReasonActionInfoMalformed},
		"actioninfo not json":  {infoReset, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`<html>`)) }, "", metav1.ConditionFalse, ReasonActionInfoMalformed},
		"actioninfo truncated": {infoReset, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"Parameters":[{"Name":"ResetType"`)) }, "", metav1.ConditionFalse, ReasonActionInfoMalformed},
		"inline blanks":        {strings.Replace(inlineReset, "%s", `[null,""]`, 1), nil, "", metav1.ConditionFalse, ReasonResetActionMalformed},
		"actions malformed":    {`"not actions"`, nil, "", metav1.ConditionFalse, ReasonResetActionMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := &resetBMC{actions: tc.actions, info: tc.info}
			_, reconcile := resetHarness(t, bmc)
			got := reconcile()
			stored := systemJSON(t, got)
			if tc.want == "" && strings.Contains(stored, "resetTypes") || tc.want != "" && !strings.Contains(stored, tc.want) {
				t.Fatalf("stored System = %s, want %s", stored, tc.want)
			}
			if c := condition(t, got.Status, inventory.ConditionResetTypesRead); c.Status != tc.status || c.Reason != tc.reason || c.ObservedGeneration != 1 {
				t.Fatalf("ResetTypesRead = %+v", c)
			}
			if c := condition(t, got.Status, inventory.ConditionDiscovered); c.Status != metav1.ConditionTrue || c.Reason != ReasonInventoryRead {
				t.Fatalf("Discovered = %+v", c)
			}
			for _, r := range bmc.requests {
				if !strings.HasPrefix(r, "GET ") || strings.Contains(r, "/Actions") {
					t.Fatalf("discovery issued %s", r)
				}
			}
		})
	}
}

// A rejected credential on the ActionInfo still fails the whole read, as for
// any other document, and records no inventory or ResetTypesRead.
func TestResetTypesRejectedCredentialFailsTheRead(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		_, reconcile := resetHarness(t, &resetBMC{actions: infoReset, info: replyStatus(code)})
		got := reconcile()
		if got.Status.Discovery.Inventory != nil {
			t.Fatalf("%d: inventory recorded: %+v", code, got.Status.Discovery.Inventory)
		}
		if c := condition(t, got.Status, inventory.ConditionDiscovered); c.Status != metav1.ConditionFalse || c.Reason != ReasonCredentialRejected {
			t.Fatalf("%d: Discovered = %+v", code, c)
		}
		for _, c := range got.Status.Conditions {
			if c.Type == inventory.ConditionResetTypesRead {
				t.Fatalf("%d: ResetTypesRead set without an inventory: %+v", code, c)
			}
		}
	}
}

// The stored list moves between present, empty and omitted across reads: the
// status patch carries an empty list and removes an omitted one. A failed
// read clears a previously recorded list rather than keeping a stale one.
func TestResetTypesTransitionsThroughTheStatusPatch(t *testing.T) {
	bmc := &resetBMC{actions: infoReset, info: actionInfo(`["On","ForceOff"]`)}
	_, reconcile := resetHarness(t, bmc)
	for _, step := range []struct {
		info func(http.ResponseWriter, *http.Request)
		want string
	}{
		{actionInfo(`["On","ForceOff"]`), `"resetTypes":["On","ForceOff"]`},
		{actionInfo(`[]`), `"resetTypes":[]`},
		{replyStatus(http.StatusNotFound), ""},
		{actionInfo(`[]`), `"resetTypes":[]`},
		{actionInfo(`["On"]`), `"resetTypes":["On"]`},
	} {
		bmc.mu.Lock()
		bmc.info = step.info
		bmc.mu.Unlock()
		stored := systemJSON(t, reconcile())
		if step.want == "" && strings.Contains(stored, "resetTypes") || step.want != "" && !strings.Contains(stored, step.want) {
			t.Fatalf("stored System = %s, want %s", stored, step.want)
		}
	}
}
