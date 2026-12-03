package redfish

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestVirtualMediaVerifiedOwnership(t *testing.T) {
	const systemPath = "/redfish/v1/Systems/A"
	const managerPath = "/redfish/v1/Managers/Self"
	for _, scenario := range []struct {
		name     string
		change   func(map[string]any, map[string]any, map[string]any)
		accepted bool
		wantErr  error
		member   string
	}{
		{name: "exclusive reciprocal manager", accepted: true},
		{name: "system collection", accepted: true, change: func(system, manager, media map[string]any) {
			system["VirtualMedia"] = map[string]string{"@odata.id": systemPath + "/VirtualMedia"}
		}},
		{name: "no manager", wantErr: ErrUnsupported, change: func(system, manager, media map[string]any) { delete(system, "Links") }},
		{name: "missing manager media", wantErr: ErrUnsupported, change: func(system, manager, media map[string]any) { delete(manager, "VirtualMedia") }},
		{name: "malformed manager path", change: func(system, manager, media map[string]any) {
			system["Links"] = map[string]any{"ManagedBy": []any{map[string]string{"@odata.id": managerPath + "/Other"}}}
		}},
		{name: "encoded manager traversal", change: func(system, manager, media map[string]any) {
			system["Links"] = map[string]any{"ManagedBy": []any{map[string]string{"@odata.id": "/redfish/v1/Managers/%2e%2e"}}}
		}},
		{name: "foreign manager", change: func(system, manager, media map[string]any) {
			system["Links"] = map[string]any{"ManagedBy": []any{map[string]string{"@odata.id": "https://foreign.invalid/manager"}}}
		}},
		{name: "multiple managers", wantErr: ErrUnsupported, change: func(system, manager, media map[string]any) {
			system["Links"] = map[string]any{"ManagedBy": []any{map[string]string{"@odata.id": managerPath}, map[string]string{"@odata.id": managerPath}}}
		}},
		{name: "wrong manager identity", change: func(system, manager, media map[string]any) { manager["Id"] = "Other" }},
		{name: "wrong manager path", change: func(system, manager, media map[string]any) { manager["@odata.id"] = managerPath + "/Other" }},
		{name: "missing reciprocal link", change: func(system, manager, media map[string]any) { delete(manager, "Links") }},
		{name: "other server", change: func(system, manager, media map[string]any) {
			manager["Links"] = map[string]any{"ManagerForServers": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}}
		}},
		{name: "shared manager", change: func(system, manager, media map[string]any) {
			manager["Links"] = map[string]any{"ManagerForServers": []any{map[string]string{"@odata.id": systemPath}, map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}}
		}},
		{name: "foreign collection", change: func(system, manager, media map[string]any) {
			manager["VirtualMedia"] = map[string]string{"@odata.id": "/redfish/v1/Managers/Other/VirtualMedia"}
		}},
		{name: "foreign action", change: func(system, manager, media map[string]any) {
			media["Actions"] = map[string]any{"#VirtualMedia.InsertMedia": map[string]string{"target": "/redfish/v1/Managers/Other/VirtualMedia/CD/Actions/VirtualMedia.InsertMedia"}}
		}},
		{name: "foreign member", member: "/redfish/v1/Managers/Other/VirtualMedia/CD"},
		{name: "foreign eject action", change: func(system, manager, media map[string]any) {
			media["Actions"] = map[string]any{"#VirtualMedia.EjectMedia": map[string]string{"target": "/redfish/v1/Managers/Other/VirtualMedia/CD/Actions/VirtualMedia.EjectMedia"}}
		}},
		{name: "retained system changed", change: func(system, manager, media map[string]any) { system["UUID"] = uuidB }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			stub := newStub()
			system := stub.docs[systemPath].(map[string]any)
			system["Links"] = map[string]any{"ManagedBy": []any{map[string]string{"@odata.id": managerPath}}}
			manager := map[string]any{"Id": "Self", "@odata.id": managerPath, "VirtualMedia": map[string]string{"@odata.id": managerPath + "/VirtualMedia"}, "Links": map[string]any{"ManagerForServers": []any{map[string]string{"@odata.id": systemPath}}}}
			media := map[string]any{"Id": "CD", "MediaTypes": []string{"CD"}, "Inserted": false, "Actions": map[string]any{"#VirtualMedia.InsertMedia": map[string]string{"target": managerPath + "/VirtualMedia/CD/Actions/VirtualMedia.InsertMedia"}}}
			if scenario.change != nil {
				scenario.change(system, manager, media)
			}
			stub.docs[managerPath] = manager
			member := scenario.member
			if member == "" {
				member = managerPath + "/VirtualMedia/CD"
			}
			stub.docs[managerPath+"/VirtualMedia"] = map[string]any{"Members": []any{map[string]string{"@odata.id": member}}}
			stub.docs[managerPath+"/VirtualMedia/CD"] = media
			stub.docs[systemPath+"/VirtualMedia"] = map[string]any{"Members": []any{map[string]string{"@odata.id": systemPath + "/VirtualMedia/CD"}}}
			stub.docs[systemPath+"/VirtualMedia/CD"] = map[string]any{"Id": "CD", "MediaTypes": []string{"CD"}, "Actions": map[string]any{"#VirtualMedia.InsertMedia": map[string]string{"target": systemPath + "/VirtualMedia/CD/Actions/VirtualMedia.InsertMedia"}}}
			devices, err := stubClient(t, stub, time.Second).VirtualMedia(context.Background(), System{Path: systemPath, ID: "A", UUID: uuidA})
			if (err == nil) != scenario.accepted {
				t.Fatalf("devices=%v error=%v", devices, err)
			}
			if !scenario.accepted {
				wantErr := scenario.wantErr
				if wantErr == nil {
					wantErr = ErrIdentity
				}
				if !errors.Is(err, wantErr) {
					t.Fatalf("error=%v, want %v", err, wantErr)
				}
			}
			if scenario.accepted && (len(devices) != 1 || !devices[0].CanInsert() || !devices[0].Empty()) {
				t.Fatalf("unexpected media: %+v", devices)
			}
			if stub.count("POST")+stub.count("PATCH") != 0 {
				t.Fatal("discovery mutated hardware")
			}
			stub.mu.Lock()
			requests := append([]string(nil), stub.requests...)
			stub.mu.Unlock()
			for _, request := range requests {
				switch request {
				case "GET /redfish/v1/", "GET " + systemPath, "GET " + managerPath,
					"GET " + managerPath + "/VirtualMedia", "GET " + managerPath + "/VirtualMedia/CD",
					"GET " + systemPath + "/VirtualMedia", "GET " + systemPath + "/VirtualMedia/CD":
				default:
					t.Errorf("unexpected request to unverified resource: %s", request)
				}
			}
		})
	}
}
