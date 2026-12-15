package redfish

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

//go:embed testdata/msi-cx171-s4056-manager.json
var cx171Manager []byte

func TestControllerAcceptsTheRecordedManagerThatNamesNoServer(t *testing.T) {
	var recorded map[string]any
	if err := json.Unmarshal(cx171Manager, &recorded); err != nil {
		t.Fatal(err)
	}
	if _, named := recorded["/redfish/v1/Managers/Self"].(map[string]any)["Links"].(map[string]any)["ManagerForServers"]; named {
		t.Fatal("the recorded Manager names a server")
	}
	b := cx171Stub(t, nil)
	for path, doc := range recorded {
		b.docs[path] = doc
	}
	b.docs["/redfish/v1/"].(map[string]any)["Managers"] = map[string]string{"@odata.id": "/redfish/v1/Managers"}
	b.status["GET /redfish/v1/Systems/Self"] = http.StatusInternalServerError
	c := stubClient(t, b, time.Second)
	target := Target{SystemID: "Self", SystemUUID: cx171UUID}
	if _, err := c.Identify(context.Background(), target); !SystemFault(err) {
		t.Fatalf("a hung System reads as %v", err)
	}
	controller, err := c.Controller(context.Background(), target)
	if err != nil || controller.Path != "/redfish/v1/Managers/Self" || controller.ResetType() != "ForceRestart" {
		t.Fatalf("controller %+v: %v", controller, err)
	}
}
