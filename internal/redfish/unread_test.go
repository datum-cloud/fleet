package redfish

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func withManagers(b *bmcStub) {
	b.docs["/redfish/v1/"].(map[string]any)["Managers"] = map[string]string{"@odata.id": "/redfish/v1/Managers"}
	b.docs["/redfish/v1/Managers"] = map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Managers/1"}, map[string]string{"@odata.id": "/redfish/v1/Managers/2"}}}
	b.docs["/redfish/v1/Managers/1"] = map[string]any{"Id": "1", "Model": "EXAMPLE-BMC"}
	b.docs["/redfish/v1/Managers/2"] = map[string]any{"Id": "2", "Model": "EXAMPLE-BMC"}
}

func withSystemInterfaces(b *bmcStub) {
	a := "/redfish/v1/Systems/A"
	b.docs[a].(map[string]any)["EthernetInterfaces"] = map[string]string{"@odata.id": a + "/EthernetInterfaces"}
	b.docs[a+"/EthernetInterfaces"] = map[string]any{"Members": []any{map[string]string{"@odata.id": a + "/EthernetInterfaces/1"}}}
	b.docs[a+"/EthernetInterfaces/1"] = map[string]any{"Id": "1", "MACAddress": "02:00:00:00:00:01"}
}

func TestInventoryLeavesOutAnUnreadableDocumentAndNamesIt(t *testing.T) {
	a, c := "/redfish/v1/Systems/A", "/redfish/v1/Chassis/1"
	for _, tc := range []struct {
		name, section, resource string
		setup                   func(b *bmcStub)
		want                    error
	}{
		{"a drive answers HTTP 500", "System A storage", "Drive 1", func(b *bmcStub) {
			withStorage(b)
			b.status["GET "+a+"/Storage/1/Drives/1"] = http.StatusInternalServerError
		}, Status{http.StatusInternalServerError}},
		{"a volume is missing", "System A storage", "Volume 1", func(b *bmcStub) {
			withStorage(b)
			delete(b.docs, a+"/Storage/1/Volumes/1")
		}, Status{http.StatusNotFound}},
		{"a drive is malformed", "System A storage", "Drive 1", func(b *bmcStub) {
			withStorage(b)
			b.docs[a+"/Storage/1/Drives/1"].(map[string]any)["SerialNumber"] = 42
		}, ErrMalformed},
		{"a chassis answers HTTP 503", "System A storage", "Chassis 1", func(b *bmcStub) {
			withChassisDrives(b, true)
			b.status["GET "+c] = http.StatusServiceUnavailable
		}, Status{http.StatusServiceUnavailable}},
		{"a chassis drive is missing", "System A storage", "Drive M.2-2", func(b *bmcStub) {
			withChassisDrives(b, false)
			delete(b.docs, c+"/Drives/M.2-2")
		}, Status{http.StatusNotFound}},
		{"the System links storage off-schema", "System A storage", "ComputerSystem A", func(b *bmcStub) {
			withStorage(b)
			b.docs[a].(map[string]any)["Storage"] = "Storage"
		}, ErrMalformed},
		{"the System's interfaces answer HTTP 500", "System A EthernetInterfaces", "EthernetInterfaces collection", func(b *bmcStub) {
			withSystemInterfaces(b)
			b.status["GET "+a+"/EthernetInterfaces"] = http.StatusInternalServerError
		}, Status{http.StatusInternalServerError}},
		{"a Manager answers HTTP 500", "", "Manager 1", func(b *bmcStub) {
			withManagers(b)
			b.status["GET /redfish/v1/Managers/1"] = http.StatusInternalServerError
		}, Status{http.StatusInternalServerError}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newStub()
			tc.setup(b)
			inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
			if err != nil {
				t.Fatalf("one unreadable document must not fail the inventory: %v", err)
			}
			if len(inv.Unread) != 1 {
				t.Fatalf("unread = %+v", inv.Unread)
			}
			unread := inv.Unread[0]
			if unread.Section != tc.section || ReadResource(unread.Err) != tc.resource || !errors.Is(unread.Err, tc.want) {
				t.Fatalf("unread = %q %q %v", unread.Section, ReadResource(unread.Err), unread.Err)
			}
			noSecret(t, unread.Err)
			if len(inv.Systems) != 2 || inv.Systems[0].UUID != uuidA || inv.Systems[0].PowerState != "Off" || inv.Systems[1].UUID != uuidB {
				t.Fatalf("identity and power must still be read: %+v", inv.Systems)
			}
			if tc.section == "System A storage" && (inv.Systems[0].StorageReported || inv.Systems[0].Drives != nil) {
				t.Fatalf("storage left out must be unknown, not partial: %+v", inv.Systems[0])
			}
			if tc.section == "System A EthernetInterfaces" && inv.Systems[0].NetworkInterfaces != nil {
				t.Fatalf("interfaces left out must be empty: %+v", inv.Systems[0])
			}
			if tc.resource == "Manager 1" && (len(inv.Managers) != 1 || inv.Managers[0].ID != "2") {
				t.Fatalf("managers = %+v", inv.Managers)
			}
		})
	}
}

func TestInventoryStillFailsOnADocumentItNeeds(t *testing.T) {
	a := "/redfish/v1/Systems/A"
	for _, tc := range []struct {
		name, kind, resource string
		setup                func(b *bmcStub)
		want                 error
	}{
		{"the System answers HTTP 500", KindSystem, "ComputerSystem A", func(b *bmcStub) {
			b.status["GET "+a] = http.StatusInternalServerError
		}, Status{http.StatusInternalServerError}},
		{"the System is malformed", KindSystem, "ComputerSystem A", func(b *bmcStub) {
			b.docs[a].(map[string]any)["UUID"] = 7
		}, ErrMalformed},
		{"a drive answers HTTP 401", "", "Drive 1", func(b *bmcStub) {
			withStorage(b)
			b.status["GET "+a+"/Storage/1/Drives/1"] = http.StatusUnauthorized
		}, ErrUnauthorized},
		{"a drive answers HTTP 403", "", "Drive 1", func(b *bmcStub) {
			withStorage(b)
			b.status["GET "+a+"/Storage/1/Drives/1"] = http.StatusForbidden
		}, Status{http.StatusForbidden}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newStub()
			tc.setup(b)
			_, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
			if !errors.Is(err, tc.want) || ReadResource(err) != tc.resource || (tc.kind != "" && ReadKind(err) != tc.kind) {
				t.Fatalf("err = %v, resource %q, kind %q", err, ReadResource(err), ReadKind(err))
			}
			noSecret(t, err)
		})
	}
}

func TestInventoryFailsWhenItsOwnDeadlinePasses(t *testing.T) {
	last := "/redfish/v1/Systems/B"
	b := newStub()
	b.docs[last].(map[string]any)["EthernetInterfaces"] = map[string]string{"@odata.id": last + "/EthernetInterfaces"}
	b.docs[last+"/EthernetInterfaces"] = map[string]any{"Members": []any{}}
	b.hold["GET "+last+"/EthernetInterfaces"] = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	inv, err := stubClient(t, b, 5*time.Second).Inventory(ctx)
	if err == nil {
		t.Fatalf("a read cut short was recorded as one unreadable document: %+v", inv.Unread)
	}
}
