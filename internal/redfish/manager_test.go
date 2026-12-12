package redfish

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

type managerBMC struct {
	managers []string
	doc      map[string]any
	info     map[string]any
	posts    []string
	status   int
}

func newManagerBMC() *managerBMC {
	return &managerBMC{managers: []string{"1"}, doc: map[string]any{
		"ManagerType": "BMC",
		"Links":       map[string]any{"ManagerForServers": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/Self"}}},
		"Actions": map[string]any{"#Manager.Reset": map[string]any{"target": "/redfish/v1/Managers/1/Actions/Manager.Reset",
			"ResetType@Redfish.AllowableValues": []string{"ForceRestart", "GracefulRestart"}}},
	}}
}

func (b *managerBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const managers = "/redfish/v1/Managers"
	switch path := strings.TrimSuffix(r.URL.Path, "/"); {
	case r.Method == http.MethodPost:
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		b.posts = append(b.posts, path+" "+body["ResetType"])
		w.WriteHeader(b.status)
	case path == "/redfish/v1":
		json.NewEncoder(w).Encode(map[string]any{"@odata.id": path, "Managers": map[string]string{"@odata.id": managers}})
	case path == managers:
		members := []any{}
		for _, id := range b.managers {
			members = append(members, map[string]string{"@odata.id": managers + "/" + id})
		}
		json.NewEncoder(w).Encode(map[string]any{"Members": members})
	case path == managers+"/1":
		json.NewEncoder(w).Encode(b.doc)
	case path == managers+"/1/ResetActionInfo":
		json.NewEncoder(w).Encode(b.info)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func managerClient(t *testing.T, b *managerBMC) (*Client, System) {
	t.Helper()
	server := httptest.NewServer(b)
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "operator", "synthetic-secret", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client, System{Path: "/redfish/v1/Systems/Self", ID: "Self", UUID: bootUUID}
}

func TestRestartManagerSendsOneGracefulRestart(t *testing.T) {
	for name, change := range map[string]func(*managerBMC){
		"inline": func(*managerBMC) {},
		"action info": func(b *managerBMC) {
			b.doc["Actions"] = map[string]any{"#Manager.Reset": map[string]any{"target": "/redfish/v1/Managers/1/Actions/Manager.Reset", "@Redfish.ActionInfo": "/redfish/v1/Managers/1/ResetActionInfo"}}
			b.info = map[string]any{"Parameters": []any{map[string]any{"Name": "ResetType", "DataType": "String", "AllowableValues": []string{"GracefulRestart"}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newManagerBMC()
			bmc.status = http.StatusNoContent
			change(bmc)
			client, system := managerClient(t, bmc)
			manager, err := client.RestartableManager(t.Context(), system)
			if err != nil {
				t.Fatal(err)
			}
			if err := client.RestartManager(t.Context(), manager); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(bmc.posts, []string{"/redfish/v1/Managers/1/Actions/Manager.Reset GracefulRestart"}) {
				t.Fatalf("posts %v", bmc.posts)
			}
			bmc.status = http.StatusServiceUnavailable
			var status Status
			if err := client.RestartManager(t.Context(), manager); !errors.As(err, &status) || status.Code != http.StatusServiceUnavailable || len(bmc.posts) != 2 {
				t.Fatalf("%v after posts %v", err, bmc.posts)
			}
		})
	}
}

func TestRestartableManagerRefuses(t *testing.T) {
	servers := func(paths ...string) map[string]any {
		links := []any{}
		for _, path := range paths {
			links = append(links, map[string]string{"@odata.id": path})
		}
		return map[string]any{"ManagerForServers": links}
	}
	for name, change := range map[string]func(*managerBMC){
		"no manager":      func(b *managerBMC) { b.managers = nil },
		"two managers":    func(b *managerBMC) { b.managers = []string{"1", "2"} },
		"another type":    func(b *managerBMC) { b.doc["ManagerType"] = "EnclosureManager" },
		"no server link":  func(b *managerBMC) { delete(b.doc, "Links") },
		"another server":  func(b *managerBMC) { b.doc["Links"] = servers("/redfish/v1/Systems/Other") },
		"shared by two":   func(b *managerBMC) { b.doc["Links"] = servers("/redfish/v1/Systems/Self", "/redfish/v1/Systems/Other") },
		"no reset action": func(b *managerBMC) { delete(b.doc, "Actions") },
		"target elsewhere": func(b *managerBMC) {
			b.doc["Actions"] = map[string]any{"#Manager.Reset": map[string]any{"target": "/redfish/v1/Systems/Self/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"GracefulRestart"}}}
		},
		"no graceful": func(b *managerBMC) {
			b.doc["Actions"] = map[string]any{"#Manager.Reset": map[string]any{"target": "/redfish/v1/Managers/1/Actions/Manager.Reset", "ResetType@Redfish.AllowableValues": []string{"ForceRestart"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newManagerBMC()
			change(bmc)
			client, system := managerClient(t, bmc)
			if _, err := client.RestartableManager(t.Context(), system); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("got %v", err)
			}
			if len(bmc.posts) != 0 {
				t.Fatalf("posts %v", bmc.posts)
			}
		})
	}
}

func TestNothingRunning(t *testing.T) {
	for name, test := range map[string]struct {
		docs map[string]string
		want error
		ok   bool
	}{
		"idle":                 {ok: true},
		"component updating":   {docs: map[string]string{"/redfish/v1/UpdateService/FirmwareInventory/BMC": `{"Status":{"State":"Updating"}}`}, want: ErrBMCBusy},
		"service updating":     {docs: map[string]string{"/redfish/v1/UpdateService": `{"Status":{"State":"Updating"}}`}, want: ErrBMCBusy},
		"task running":         {docs: map[string]string{"/redfish/v1/TaskService/Tasks/1": `{"TaskState":"Running"}`}, want: ErrBMCBusy},
		"task without a state": {docs: map[string]string{"/redfish/v1/TaskService/Tasks/1": `{}`}, want: ErrBMCBusy},
		"no tasks link":        {docs: map[string]string{"/redfish/v1/TaskService": `{}`}, want: ErrUnsupported},
		"no update service":    {docs: map[string]string{"/redfish/v1": `{"@odata.id":"/redfish/v1","Tasks":{"@odata.id":"/redfish/v1/TaskService"}}`}, want: ErrUnsupported},
		"unreadable service":   {docs: map[string]string{"/redfish/v1/UpdateService": ""}},
		"unreadable component": {docs: map[string]string{"/redfish/v1/UpdateService/FirmwareInventory/BMC": ""}},
		"unreadable task":      {docs: map[string]string{"/redfish/v1/TaskService/Tasks/1": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			docs := map[string]string{
				"/redfish/v1":                                     `{"@odata.id":"/redfish/v1","UpdateService":{"@odata.id":"/redfish/v1/UpdateService"},"Tasks":{"@odata.id":"/redfish/v1/TaskService"}}`,
				"/redfish/v1/UpdateService":                       `{"Status":{"State":"Enabled"},"FirmwareInventory":{"@odata.id":"/redfish/v1/UpdateService/FirmwareInventory"}}`,
				"/redfish/v1/UpdateService/FirmwareInventory":     `{"Members":[{"@odata.id":"/redfish/v1/UpdateService/FirmwareInventory/BMC"}]}`,
				"/redfish/v1/UpdateService/FirmwareInventory/BMC": `{"Status":{"State":"StandbyOffline"}}`,
				"/redfish/v1/TaskService":                         `{"Tasks":{"@odata.id":"/redfish/v1/TaskService/Tasks"}}`,
				"/redfish/v1/TaskService/Tasks":                   `{"Members":[{"@odata.id":"/redfish/v1/TaskService/Tasks/1"}]}`,
				"/redfish/v1/TaskService/Tasks/1":                 `{"TaskState":"Completed"}`,
			}
			for path, doc := range test.docs {
				docs[path] = doc
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if doc := docs[strings.TrimSuffix(r.URL.Path, "/")]; doc != "" {
					w.Write([]byte(doc))
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			client, err := NewClient(server.URL, "operator", "synthetic-secret", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			err = client.NothingRunning(t.Context())
			if (err == nil) != test.ok || (test.want != nil && !errors.Is(err, test.want)) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
