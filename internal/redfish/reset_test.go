package redfish

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Discovery reads offered reset types inline or from the System's own
// ActionInfo, with GETs only. An empty list is advertised, a reset action
// without a list is not, and a reset target off the System records none with
// the reason.
func TestInventoryRecordsResetTypes(t *testing.T) {
	bmc := newInventoryBMC()
	bmc.docs["/redfish/v1/Systems"] = map[string]any{"Members": []any{
		map[string]string{"@odata.id": "/redfish/v1/Systems/1"},
		map[string]string{"@odata.id": "/redfish/v1/Systems/2"},
		map[string]string{"@odata.id": "/redfish/v1/Systems/3"},
		map[string]string{"@odata.id": "/redfish/v1/Systems/4"},
		map[string]string{"@odata.id": "/redfish/v1/Systems/5"},
		map[string]string{"@odata.id": "/redfish/v1/Systems/6"},
	}}
	bmc.docs["/redfish/v1/Systems/1"].(map[string]any)["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{
		"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": "/redfish/v1/Systems/1/ResetActionInfo"}}
	bmc.docs["/redfish/v1/Systems/1/ResetActionInfo"] = map[string]any{"Parameters": []any{map[string]any{
		"Name": "ResetType", "Required": "true", "DataType": "String", "AllowableValues": []string{"On", "ForceOff", "ForceRestart"}}}}
	bmc.docs["/redfish/v1/Systems/2"] = map[string]any{"Id": "2", "UUID": "00000000-0000-4000-8000-0000000000b2", "Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{
		"target": "/redfish/v1/Systems/2/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On", "PowerCycle"}}}}
	bmc.docs["/redfish/v1/Systems/3"] = map[string]any{"Id": "3", "UUID": "00000000-0000-4000-8000-0000000000c3", "Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{
		"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On"}}}}
	bmc.docs["/redfish/v1/Systems/4"] = map[string]any{"Id": "4", "Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{
		"target": "/redfish/v1/Systems/4/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{}}}}
	bmc.docs["/redfish/v1/Systems/5"] = map[string]any{"Id": "5", "Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{
		"target": "/redfish/v1/Systems/5/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": "/redfish/v1/Systems/5/ResetActionInfo"}}}
	bmc.docs["/redfish/v1/Systems/5/ResetActionInfo"] = map[string]any{"Parameters": []any{map[string]any{"Name": "ResetType", "DataType": "String", "AllowableValues": []string{}}}}
	bmc.docs["/redfish/v1/Systems/6"] = map[string]any{"Id": "6", "Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{
		"target": "/redfish/v1/Systems/6/Actions/ComputerSystem.Reset"}}}
	server := httptest.NewTLSServer(bmc)
	t.Cleanup(server.Close)
	client, err := NewPinnedClient(server.URL, "operator", "synthetic-secret", PublicKeySHA256(server.Certificate()), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := client.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Systems) != 6 || !slices.Equal(inv.Systems[0].ResetTypes, []string{"On", "ForceOff", "ForceRestart"}) ||
		!slices.Equal(inv.Systems[1].ResetTypes, []string{"On", "PowerCycle"}) || inv.Systems[2].ResetTypes != nil || inv.Systems[2].ResetTypesAdvertised || !errors.Is(inv.Systems[2].ResetTypesUnread, ErrUnsupported) {
		t.Fatalf("systems = %+v", inv.Systems)
	}
	for _, i := range []int{3, 4} {
		if s := inv.Systems[i]; !s.ResetTypesAdvertised || len(s.ResetTypes) != 0 || s.ResetTypesUnread != nil {
			t.Fatalf("System %s offers none: %#v, %v", s.ID, s.ResetTypes, s.ResetTypesUnread)
		}
	}
	for _, i := range []int{0, 1, 5} {
		if s := inv.Systems[i]; s.ResetTypesUnread != nil || s.ResetTypesAdvertised != (i != 5) || (i == 5 && s.ResetTypes != nil) {
			t.Fatalf("System %s: %#v, %v", s.ID, s.ResetTypes, s.ResetTypesUnread)
		}
	}
	requests, _ := bmc.seen()
	for _, request := range requests {
		if !strings.HasPrefix(request, "GET ") || strings.Contains(request, "/Actions/") {
			t.Fatalf("discovery issued %s", request)
		}
	}
}

// An ActionInfo that cannot be read records no reset types, keeps the rest of
// the inventory, and says why.
func TestInventoryKeepsTheSystemWhenActionInfoFails(t *testing.T) {
	for name, info := range map[string]any{"missing": nil, "malformed": "not an ActionInfo"} {
		t.Run(name, func(t *testing.T) {
			bmc := newInventoryBMC()
			bmc.docs["/redfish/v1/Systems/1"].(map[string]any)["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{
				"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": "/redfish/v1/Systems/1/ResetActionInfo"}}
			if info != nil {
				bmc.docs["/redfish/v1/Systems/1/ResetActionInfo"] = info
			}
			server := httptest.NewTLSServer(bmc)
			t.Cleanup(server.Close)
			client, err := NewPinnedClient(server.URL, "operator", "synthetic-secret", PublicKeySHA256(server.Certificate()), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			inv, err := client.Inventory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(inv.Systems) != 1 || inv.Systems[0].ResetTypes != nil || inv.Systems[0].ResetTypesAdvertised || inv.Systems[0].PowerState != "Off" || len(inv.Systems[0].NetworkInterfaces) != 1 {
				t.Fatalf("systems = %+v", inv.Systems)
			}
			unread := inv.Systems[0].ResetTypesUnread
			if name == "missing" && !errors.Is(unread, Status{http.StatusNotFound}) || name == "malformed" && !errors.Is(unread, ErrMalformed) {
				t.Fatalf("unread = %v", unread)
			}
		})
	}
}

// An off-schema Actions document records no reset types and keeps the rest
// of the System, as the lenient decode does for any other property.
func TestInventoryKeepsTheSystemWhenActionsAreMalformed(t *testing.T) {
	for name, actions := range map[string]any{
		"actions string": "not actions",
		"numeric types": map[string]any{"#ComputerSystem.Reset": map[string]any{
			"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []int{1, 2}}},
		"action info object": map[string]any{"#ComputerSystem.Reset": map[string]any{
			"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": map[string]string{"@odata.id": "/redfish/v1/Systems/1/ResetActionInfo"}}},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newInventoryBMC()
			bmc.docs["/redfish/v1/Systems/1"].(map[string]any)["Actions"] = actions
			inv := inventoryOf(t, bmc)
			if len(inv.Systems) != 1 || inv.Systems[0].ResetTypes != nil || inv.Systems[0].ResetTypesAdvertised || inv.Systems[0].PowerState != "Off" || len(inv.Systems[0].NetworkInterfaces) != 1 ||
				!errors.Is(inv.Systems[0].ResetTypesUnread, ErrUnsupported) {
				t.Fatalf("systems = %+v", inv.Systems)
			}
		})
	}
}

// An ActionInfo under the System's Actions, off the System, or outside the
// service is never read, so discovery sends no request under /Actions/.
func TestInventoryNeverReadsAGuardedActionInfo(t *testing.T) {
	offered := map[string]any{"Parameters": []any{map[string]any{"Name": "ResetType", "AllowableValues": []string{"On"}}}}
	for name, info := range map[string]string{
		"reset target":   "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset",
		"under actions":  "/redfish/v1/Systems/1/Actions/ResetActionInfo",
		"actions itself": "/redfish/v1/Systems/1/Actions",
		"other system":   "/redfish/v1/Systems/2/ResetActionInfo",
		"dot segments":   "/redfish/v1/Systems/1/../2/ResetActionInfo",
		"absolute url":   "https://bmc.example.invalid/redfish/v1/Systems/1/ResetActionInfo",
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newInventoryBMC()
			bmc.docs["/redfish/v1/Systems/1"].(map[string]any)["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{
				"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": info}}
			for _, p := range []string{"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "/redfish/v1/Systems/1/Actions/ResetActionInfo",
				"/redfish/v1/Systems/1/Actions", "/redfish/v1/Systems/2/ResetActionInfo"} {
				bmc.docs[p] = offered
			}
			inv := inventoryOf(t, bmc)
			if len(inv.Systems) != 1 || inv.Systems[0].ResetTypes != nil || inv.Systems[0].ResetTypesAdvertised || len(inv.Systems[0].NetworkInterfaces) != 1 || inv.Systems[0].ResetTypesUnread == nil {
				t.Fatalf("systems = %+v", inv.Systems)
			}
			requests, _ := bmc.seen()
			for _, request := range requests {
				if !strings.HasPrefix(request, "GET ") || strings.Contains(request, "/Actions") || strings.Contains(request, "/Systems/2") {
					t.Fatalf("discovery issued %s", request)
				}
			}
		})
	}
}

// A failed ActionInfo read records none and keeps the inventory, except a
// rejected credential, which fails the read like any other.
func TestInventoryActionInfoStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		fatal  bool
	}{{http.StatusInternalServerError, false}, {http.StatusServiceUnavailable, false}, {http.StatusUnauthorized, true}, {http.StatusForbidden, false}} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			bmc := newInventoryBMC()
			bmc.docs["/redfish/v1/Systems/1"].(map[string]any)["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{
				"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": "/redfish/v1/Systems/1/ResetActionInfo"}}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redfish/v1/Systems/1/ResetActionInfo" {
					w.WriteHeader(tc.status)
					return
				}
				bmc.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			client, err := NewPinnedClient(server.URL, "operator", "synthetic-secret", PublicKeySHA256(server.Certificate()), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			inv, err := client.Inventory(context.Background())
			if tc.fatal {
				if !errors.Is(err, ErrUnauthorized) || len(inv.Systems) != 0 {
					t.Fatalf("inventory = %+v, err = %v", inv, err)
				}
				return
			}
			if err != nil || len(inv.Systems) != 1 || inv.Systems[0].ResetTypes != nil || inv.Systems[0].ResetTypesAdvertised || len(inv.Systems[0].NetworkInterfaces) != 1 ||
				!errors.Is(inv.Systems[0].ResetTypesUnread, Status{tc.status}) || ReadStage(inv.Systems[0].ResetTypesUnread) != "reset-action-info" {
				t.Fatalf("inventory = %+v, err = %v", inv, err)
			}
		})
	}
}

// An ActionInfo read that times out records no reset types and keeps the
// inventory, as unreadable rather than missing or malformed.
func TestInventoryActionInfoTimeout(t *testing.T) {
	bmc := newInventoryBMC()
	bmc.docs["/redfish/v1/Systems/1"].(map[string]any)["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{
		"target": "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", "@Redfish.ActionInfo": "/redfish/v1/Systems/1/ResetActionInfo"}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redfish/v1/Systems/1/ResetActionInfo" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		bmc.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := NewPinnedClient(server.URL, "operator", "synthetic-secret", PublicKeySHA256(server.Certificate()), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := client.Inventory(context.Background())
	if err != nil || len(inv.Systems) != 1 || inv.Systems[0].ResetTypes != nil || inv.Systems[0].ResetTypesAdvertised || len(inv.Systems[0].NetworkInterfaces) != 1 {
		t.Fatalf("inventory = %+v, err = %v", inv, err)
	}
	var status Status
	if unread := inv.Systems[0].ResetTypesUnread; unread == nil || errors.As(unread, &status) || errors.Is(unread, ErrMalformed) {
		t.Fatalf("unread = %v", unread)
	}
}

func inventoryOf(t *testing.T, bmc *inventoryBMC) Inventory {
	t.Helper()
	server := httptest.NewTLSServer(bmc)
	t.Cleanup(server.Close)
	client, err := NewPinnedClient(server.URL, "operator", "synthetic-secret", PublicKeySHA256(server.Certificate()), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := client.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return inv
}
