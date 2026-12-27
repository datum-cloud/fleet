package redfish

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

func TestControllerNeedsBothCollections(t *testing.T) {
	managers, systems := map[string]string{"@odata.id": "/redfish/v1/Managers"}, map[string]string{"@odata.id": "/redfish/v1/Systems"}
	for name, test := range map[string]struct {
		root     map[string]any
		unproven bool
	}{
		"no Systems":  {map[string]any{"Managers": managers}, true},
		"no Managers": {map[string]any{"Systems": systems}, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := cx171Stub(t, nil)
			b.docs["/redfish/v1/"] = test.root
			_, err := stubClient(t, b, time.Second).Controller(context.Background(), Target{SystemID: "Self", SystemUUID: cx171UUID})
			if !errors.Is(err, ErrUnsupported) || errors.Is(err, ErrManagerUnproven) != test.unproven {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestAControllerIsBusyWhateverElseCannotBeRead(t *testing.T) {
	const collection = "/redfish/v1/TaskService/Tasks"
	link := func(path string) map[string]string { return map[string]string{"@odata.id": path} }
	state := func(state string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{"TaskState": state})
		}
	}
	answers := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = w.Write([]byte(body)) }
	}
	drops := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	page := func(next string, paths ...string) http.HandlerFunc {
		members := []any{}
		for _, path := range paths {
			members = append(members, link(path))
		}
		return func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"Members": members, "Members@odata.nextLink": next})
		}
	}
	for name, unreadable := range map[string]http.HandlerFunc{
		"no JSON": answers(http.StatusOK, "<html>"), "cut short": answers(http.StatusOK, `{"TaskState":`), "412": answers(http.StatusPreconditionFailed, "{}"),
		"404": answers(http.StatusNotFound, "{}"), "500": answers(http.StatusInternalServerError, "{}"), "a dropped connection": drops,
	} {
		for order, c := range map[string]struct {
			handlers map[string]http.HandlerFunc
			busy     bool
		}{
			"before the running task": {map[string]http.HandlerFunc{collection: page("", collection+"/1", collection+"/2"), collection + "/1": unreadable, collection + "/2": state("Running")}, true},
			"after the running task":  {map[string]http.HandlerFunc{collection: page("", collection+"/1", collection+"/2"), collection + "/1": state("Running"), collection + "/2": unreadable}, true},
			"beside an ended task":    {map[string]http.HandlerFunc{collection: page("", collection+"/1", collection+"/2"), collection + "/1": unreadable, collection + "/2": state("Completed")}, false},
			"as the second page": {map[string]http.HandlerFunc{collection: page(collection+"/page2", collection+"/1"), collection + "/1": state("Running"),
				collection + "/page2": unreadable}, true},
			"as the second page, after an ended task": {map[string]http.HandlerFunc{collection: page(collection+"/page2", collection+"/1"), collection + "/1": state("Completed"),
				collection + "/page2": unreadable}, false},
		} {
			t.Run(name+" "+order, func(t *testing.T) {
				if err := idleWith(t, time.Second, c.handlers); err == nil || errors.Is(err, ErrControllerBusy) != c.busy {
					t.Fatalf("error = %v, want busy %v", err, c.busy)
				}
			})
		}
	}
	t.Run("a link outside the collection before the running task", func(t *testing.T) {
		err := idleWith(t, time.Second, map[string]http.HandlerFunc{collection: page("", "/redfish/v1/Other/1", collection+"/2"), collection + "/2": state("Running")})
		if !errors.Is(err, ErrControllerBusy) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("a BMC that stops answering is asked once", func(t *testing.T) {
		var asked atomic.Int32
		silent := func(_ http.ResponseWriter, r *http.Request) { asked.Add(1); <-r.Context().Done() }
		// Long enough for the TLS handshake on a busy runner.
		err := idleWith(t, 2*time.Second, map[string]http.HandlerFunc{collection: page("", collection+"/1", collection+"/2"), collection + "/1": silent, collection + "/2": silent})
		if err == nil || errors.Is(err, ErrControllerBusy) || asked.Load() != 1 {
			t.Fatalf("error = %v after %d reads", err, asked.Load())
		}
	})
}

func idleWith(t *testing.T, timeout time.Duration, handlers map[string]http.HandlerFunc) error {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSuffix(r.URL.Path, "/")
		switch handler := handlers[path]; {
		case handler != nil:
			handler(w, r)
		case path == "/redfish/v1":
			_, _ = w.Write([]byte(`{"Tasks":{"@odata.id":"/redfish/v1/TaskService"}}`))
		case path == "/redfish/v1/TaskService":
			_, _ = w.Write([]byte(`{"Tasks":{"@odata.id":"/redfish/v1/TaskService/Tasks"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	pin := sha256.Sum256(server.Certificate().RawSubjectPublicKeyInfo)
	c, err := NewPinnedClient(server.URL, "operator", "synthetic-secret", hex.EncodeToString(pin[:]), timeout)
	if err != nil {
		t.Fatal(err)
	}
	return c.ControllerIdle(t.Context(), Controller{})
}
