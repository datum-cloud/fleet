package bmcdiscovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

type storageBMC struct {
	resetBMC
	mu        sync.Mutex
	driveCode int
}

func (b *storageBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	code := b.driveCode
	b.mu.Unlock()
	authorized := r.Header.Get("Authorization") != ""
	switch {
	case !authorized || r.Method != http.MethodGet:
		b.resetBMC.ServeHTTP(w, r)
	case r.URL.Path == "/redfish/v1/Systems/1":
		w.Write([]byte(`{"Id":"1","UUID":"00000000-0000-4000-8000-000000000001","Model":"Example 1U","SerialNumber":"SYNTHETIC-0001","PowerState":"On","Storage":{"@odata.id":"/redfish/v1/Systems/1/Storage"}}`))
	case r.URL.Path == "/redfish/v1/Systems/1/Storage":
		w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/1/Storage/1"}]}`))
	case r.URL.Path == "/redfish/v1/Systems/1/Storage/1":
		w.Write([]byte(`{"Drives":[{"@odata.id":"/redfish/v1/Systems/1/Storage/1/Drives/0"}]}`))
	case r.URL.Path == "/redfish/v1/Systems/1/Storage/1/Drives/0" && code != 0:
		http.Error(w, "synthetic-secret at https://example.invalid/private", code)
	case r.URL.Path == "/redfish/v1/Systems/1/Storage/1/Drives/0":
		w.Write([]byte(`{"Id":"0","SerialNumber":"EXAMPLE-SN-0001","CapacityBytes":1000}`))
	default:
		b.resetBMC.ServeHTTP(w, r)
	}
}

func TestAnUnreadableDriveLeavesDiscoveryCurrentAndNamesTheDocument(t *testing.T) {
	bmc := &storageBMC{}
	server := httptest.NewTLSServer(bmc)
	t.Cleanup(server.Close)
	name := "example-device-01"
	d := device(name, server.URL)
	d.Spec.Identity.SystemUUID = "00000000-0000-4000-8000-000000000001"
	h := newHarness(t, d, secret(name, redfish.PublicKeySHA256(server.Certificate())))
	h.r.BMC = RedfishBMC{Timeout: time.Second}
	h.reconcile(t, name)
	got := h.get(t, name)
	if c := condition(t, got.Status, inventory.ConditionDocumentsRead); c.Status != metav1.ConditionTrue || c.Reason != ReasonDocumentsRead {
		t.Fatalf("DocumentsRead = %+v", c)
	}
	if s := got.Status.Discovery.Inventory.Systems[0]; s.Storage == nil || len(s.Storage.Drives) != 1 {
		t.Fatalf("storage = %+v", s.Storage)
	}

	bmc.mu.Lock()
	bmc.driveCode = http.StatusInternalServerError
	bmc.mu.Unlock()
	maxAge := 30 * time.Minute
	h.now = h.now.Add(2 * maxAge)
	h.reconcile(t, name)
	got = h.get(t, name)
	if c := condition(t, got.Status, inventory.ConditionDiscovered); c.Status != metav1.ConditionTrue || c.Reason != ReasonInventoryRead {
		t.Fatalf("Discovered = %+v", c)
	}
	c := condition(t, got.Status, inventory.ConditionDocumentsRead)
	if c.Status != metav1.ConditionFalse || c.Reason != inventory.ReasonStorageUnread || !strings.Contains(c.Message, "System 1 storage left out, Drive 0: redfish: HTTP 500") {
		t.Fatalf("DocumentsRead = %+v", c)
	}
	for _, bad := range []string{"synthetic-secret", "example.invalid", "/redfish/", server.URL} {
		if strings.Contains(c.Message, bad) {
			t.Fatalf("DocumentsRead leaked %q: %s", bad, c.Message)
		}
	}
	inv := got.Status.Discovery.Inventory
	if !inv.ObservedAt.Time.Equal(h.now.UTC().Truncate(time.Second)) || inv.Systems[0].PowerState != "On" {
		t.Fatalf("the read must record current identity and power: %+v", inv)
	}
	if inv.Systems[0].Storage != nil {
		t.Fatalf("storage that could not be read must be unknown, not the old list: %+v", inv.Systems[0].Storage)
	}
	if !custody.DiscoveryCurrent(got, h.now, maxAge) {
		t.Fatalf("an unreadable drive must not hold back power: %+v", got.Status.Conditions)
	}
}

func TestADeniedReadIsNotRetriedSoonerForAnUnreadableDocument(t *testing.T) {
	drive := []redfish.UnreadDocument{{Section: "System 1 storage", Storage: true, Err: redfish.Status{Code: http.StatusInternalServerError}}}
	for name, tc := range map[string]struct {
		resetTypes error
		soon       bool
	}{
		"only a drive failed":                  {nil, true},
		"a drive failed and a read was denied": {redfish.Status{Code: http.StatusForbidden}, false},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newFakeBMC()
			bmc.inv = redfish.Inventory{Systems: []redfish.InventorySystem{{ID: "1", ResetTypesUnread: tc.resetTypes}}, Unread: drive}
			a := contact(context.Background(), bmc, "https://192.0.2.10:443", Credential{Username: "operator", Password: "synthetic-secret", Pin: pinA}, nil, t0)
			if a.uncertain != tc.soon {
				t.Fatalf("retried on the short backoff = %t, want %t", a.uncertain, tc.soon)
			}
			var status inventory.DeviceStatus
			apply(&status, a, 1)
			if c := condition(t, status, inventory.ConditionDocumentsRead); c.Reason != inventory.ReasonStorageUnread {
				t.Fatalf("DocumentsRead = %+v", c)
			}
		})
	}
}
