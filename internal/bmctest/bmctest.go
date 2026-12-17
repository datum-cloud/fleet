// Package bmctest provides a fake BMC with the faults real ones have shown.
// Its Manager and System documents are the ones recorded from an MSI
// CX171-S4056 in internal/redfish/testdata. Every fault is an entry in
// docs/troubleshooting/bmc-faults.yaml. It is test support only and is never
// linked into a binary.
package bmctest

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.datum.net/fleet/internal/redfish"
)

const (
	Username   = "operator"
	Password   = "synthetic-secret"
	SystemID   = "Self"
	SystemUUID = "00000000-0000-4000-8000-000000000002"
	Model      = "CX171-S4056"
	SystemPath = "/redfish/v1/Systems/" + SystemID

	managerPath = "/redfish/v1/Managers/Self"
	resetPath   = managerPath + "/Actions/Manager.Reset"
)

// DeadHandler is the body the MSI controller answers for a System it stopped
// serving.
const DeadHandler = "<pre>[web.lua] Error in RequestHandler, thread: 0x00000000 is dead.\n</pre>"

// Fault is how the BMC misbehaves until it restarts. The zero Fault is a
// healthy BMC.
type Fault struct {
	// SystemStatus is answered for the System while everything else answers.
	SystemStatus int
	// SystemReads is how many reads of the System the BMC serves before it
	// answers HTTP 500 for it. Zero is no limit.
	SystemReads int
	// RefuseStatus is answered to every request, the anonymous service root
	// included.
	RefuseStatus int
	// Silent completes the TLS handshake and never answers a request.
	Silent bool
	// NoHandshake accepts the TCP connection and never answers the handshake.
	NoHandshake bool
}

var (
	SystemFails     = Fault{SystemStatus: http.StatusInternalServerError}
	RefusesEveryone = Fault{RefuseStatus: http.StatusUnauthorized}
	NeverReplies    = Fault{Silent: true}
	NeverHandshakes = Fault{NoHandshake: true}
)

// Server is one fake BMC behind a self-signed TLS endpoint.
type Server struct {
	URL string
	Pin string

	mu       sync.Mutex
	fault    Fault
	docs     map[string]json.RawMessage
	reads    map[string]int
	requests []string
	resets   []string
	closing  chan struct{}
}

// New starts a BMC with fault.
func New(t testing.TB, fault Fault) *Server {
	t.Helper()
	s := &Server{fault: fault, docs: documents(t), reads: map[string]int{}, closing: make(chan struct{})}
	server := httptest.NewUnstartedServer(s)
	server.TLS = &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if s.current().NoHandshake {
			select {
			case <-hello.Context().Done():
			case <-s.closing:
			}
		}
		return nil, nil
	}}
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(s.closing) })
	s.URL, s.Pin = server.URL, redfish.PublicKeySHA256(server.Certificate())
	return s
}

// Restart clears the fault and the count of reads, as a reset of the real
// controller does.
func (s *Server) Restart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restart()
}

func (s *Server) restart() {
	s.fault, s.reads = Fault{}, map[string]int{}
}

// Serve adds or replaces one document.
func (s *Server) Serve(path, document string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docs[path] = json.RawMessage(document)
}

// Resets are the reset types the Manager accepted.
func (s *Server) Resets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.resets...)
}

// Requests are the requests received, each "METHOD path", with " authenticated"
// after those that carried a credential.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func (s *Server) current() Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fault
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	username, password, authenticated := r.BasicAuth()
	s.mu.Lock()
	request := r.Method + " " + path
	if authenticated {
		request += " authenticated"
	}
	s.requests = append(s.requests, request)
	s.reads[path]++
	fault, read, doc := s.fault, s.reads[path], s.docs[path]
	s.mu.Unlock()

	switch {
	case fault.Silent:
		select {
		case <-r.Context().Done():
		case <-s.closing:
		}
	case fault.RefuseStatus != 0:
		w.WriteHeader(fault.RefuseStatus)
	case path != "/redfish/v1" && (username != Username || password != Password):
		w.WriteHeader(http.StatusUnauthorized)
	case r.Method == http.MethodPost && path == resetPath:
		s.reset(w, r)
	case r.Method != http.MethodGet:
		w.WriteHeader(http.StatusMethodNotAllowed)
	case path == SystemPath && fault.SystemStatus != 0:
		hung(w, fault.SystemStatus)
	case path == SystemPath && fault.SystemReads != 0 && read > fault.SystemReads:
		hung(w, http.StatusInternalServerError)
	case doc == nil:
		w.WriteHeader(http.StatusNotFound)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.Write(doc)
	}
}

func hung(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(status)
	io.WriteString(w, DeadHandler)
}

func (s *Server) reset(w http.ResponseWriter, r *http.Request) {
	var body struct{ ResetType string }
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.ResetType != "ForceRestart" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resets = append(s.resets, body.ResetType)
	s.restart()
	w.WriteHeader(http.StatusNoContent)
}

func documents(t testing.TB) map[string]json.RawMessage {
	t.Helper()
	docs := map[string]json.RawMessage{}
	for path, doc := range map[string]string{
		"/redfish/v1": `{"@odata.id":"/redfish/v1","RedfishVersion":"1.15.0","Systems":{"@odata.id":"/redfish/v1/Systems"},"Managers":{"@odata.id":"/redfish/v1/Managers"},` +
			`"UpdateService":{"@odata.id":"/redfish/v1/UpdateService"},"Tasks":{"@odata.id":"/redfish/v1/TaskService"}}`,
		"/redfish/v1/UpdateService":         `{"Status":{"State":"Enabled"}}`,
		"/redfish/v1/TaskService":           `{"Tasks":{"@odata.id":"/redfish/v1/TaskService/Tasks"}}`,
		"/redfish/v1/TaskService/Tasks":     `{"Members":[]}`,
		managerPath + "/EthernetInterfaces": `{"Members":[]}`,
		managerPath + "/VirtualMedia":       `{"Members":[]}`,
		SystemPath + "/ResetActionInfo":     `{"Parameters":[{"Name":"ResetType","AllowableValues":["On","ForceOff","ForceRestart"]}]}`,
	} {
		docs[path] = json.RawMessage(doc)
	}
	var recorded map[string]json.RawMessage
	decode(t, "msi-cx171-s4056-manager.json", &recorded)
	maps.Copy(docs, recorded)
	var system json.RawMessage
	decode(t, "msi-cx171-s4056-system-off.json", &system)
	docs[SystemPath] = system
	return docs
}

func decode(t testing.TB, name string, out any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(Root(t), "internal", "redfish", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// Root is the module's root directory.
func Root(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = parent
	}
}
