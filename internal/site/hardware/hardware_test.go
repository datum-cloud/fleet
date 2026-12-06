package hardware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

const (
	hostKey    = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	systemUUID = "00000000-0000-4000-8000-000000000031"
	enrolled   = `{"bmc":{"endpoint":"https://192.0.2.31:443","systemID":"Self","systemUUID":"` + systemUUID + `"},"ssh":{"endpoint":"198.51.100.31:22","hostKey":"` + hostKey + `"}}`
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadConfig(t *testing.T) {
	dir := t.TempDir()
	config, err := ReadConfig(writeFile(t, dir, "valid.json", `{"site":"example","devices":{"default/server-example-031":`+enrolled+`}}`))
	if err != nil || config.Site != "example" || len(config.Devices) != 1 {
		t.Fatalf("valid enrollment = %+v, %v", config, err)
	}
	second := strings.NewReplacer("192.0.2.31", "192.0.2.32", "198.51.100.31", "198.51.100.32", systemUUID, "00000000-0000-4000-8000-000000000032").Replace(enrolled)
	// Another system behind the first server's BMC.
	sameBMC := strings.NewReplacer(`"Self"`, `"Other"`, "198.51.100.31", "198.51.100.32", systemUUID, "00000000-0000-4000-8000-000000000032").Replace(enrolled)
	for name, body := range map[string]string{
		"no-site":         `{"devices":{"default/a":` + enrolled + `}}`,
		"ssh-without-bmc": `{"site":"example","devices":{"default/a":{"ssh":{"endpoint":"198.51.100.31:22","hostKey":"` + hostKey + `"}}}}`,
		"half-bmc":        `{"site":"example","devices":{"default/a":{"bmc":{"endpoint":"https://192.0.2.31:443"}}}}`,
		"same-name":       `{"site":"example","devices":{"default/a":{},"other/a":{}}}`,
		"no-namespace":    `{"site":"example","devices":{"a":` + enrolled + `}}`,
		"unknown-field":   `{"site":"example","password":"x","devices":{"default/a":` + enrolled + `}}`,
		"trailing":        `{"site":"example","devices":{"default/a":` + enrolled + `}} {}`,
		"http-bmc":        `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, "https://", "http://", 1) + `}}`,
		"loose-endpoint":  `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, ":443", ":443/", 1) + `}}`,
		"no-system-id":    `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, `"Self"`, `""`, 1) + `}}`,
		"uppercase-uuid":  `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, systemUUID, "00000000-0000-4000-8000-0000000000AB", 1) + `}}`,
		"no-ssh-port":     `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, "198.51.100.31:22", "198.51.100.31", 1) + `}}`,
		"md5-host-key":    `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, hostKey, "MD5:00:11", 1) + `}}`,
		"same-server":     `{"site":"example","devices":{"default/a":` + enrolled + `,"default/b":` + enrolled + `}}`,
		"same-ssh":        `{"site":"example","devices":{"default/a":` + enrolled + `,"default/b":` + strings.Replace(second, "198.51.100.32", "198.51.100.31", 1) + `}}`,
		"gateway-url":     `{"site":"example","devices":{"default/a":` + viaGateway(enrolled, "https://bmc-gateway-031.example:8443") + `}}`,
		"gateway-no-port": `{"site":"example","devices":{"default/a":` + viaGateway(enrolled, "bmc-gateway-031.example") + `}}`,
		"shared-gateway":  `{"site":"example","devices":{"default/a":` + viaGateway(enrolled, "bmc-gateway-031.example:8443") + `,"default/b":` + viaGateway(second, "bmc-gateway-031.example:8443") + `}}`,
		"split-route":     `{"site":"example","devices":{"default/a":` + viaGateway(enrolled, "bmc-gateway-031.example:8443") + `,"default/b":` + sameBMC + `}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadConfig(writeFile(t, dir, name+".json", body)); err == nil {
				t.Fatal("want the enrollment refused")
			}
		})
	}
	if _, err := ReadConfig(writeFile(t, dir, "two.json", `{"site":"example","devices":{"default/a":`+enrolled+`,"default/b":`+second+`}}`)); err != nil {
		t.Fatalf("two distinct servers: %v", err)
	}
	// The site reaches a BMC itself or through its gateway. An SSH relay
	// for BMC connections is no part of the enrollment.
	relayed := `{"site":"example","relay":{"endpoint":"198.51.100.40:22","hostKey":"` + hostKey + `"},"devices":{"default/a":` + enrolled + `}}`
	if _, err := ReadConfig(writeFile(t, dir, "relay.json", relayed)); err == nil || !strings.Contains(err.Error(), `unknown field "relay"`) {
		t.Fatalf("an enrollment with a relay = %v, want an unknown field", err)
	}
	if _, err := ReadConfig(""); err == nil {
		t.Fatal("want a missing path refused")
	}
	// An enrollment is optional in every part: no Device, a Device with no
	// running host to commission, and a Device whose BMC the admitted
	// snapshot names.
	bmcOnly := `{"bmc":{"endpoint":"https://192.0.2.31:443","systemID":"Self","systemUUID":"` + systemUUID + `"}}`
	for name, body := range map[string]string{
		"no-devices":   `{"site":"example","devices":{}}`,
		"site-only":    `{"site":"example"}`,
		"bmc-only":     `{"site":"example","devices":{"default/a":` + bmcOnly + `}}`,
		"no-bmc":       `{"site":"example","devices":{"default/a":{}}}`,
		"install-only": `{"site":"example","devices":{"default/a":{"httpsInstall":{"source":"203.0.113.22"}}}}`,
	} {
		config, err := ReadConfig(writeFile(t, dir, "optional-"+name+".json", body))
		if err != nil || config.CommissionsHosts() {
			t.Fatalf("%s = %+v, %v", name, config, err)
		}
	}
	if !config.CommissionsHosts() {
		t.Fatal("an enrollment with a running host commissions none")
	}
	// One Device behind a gateway beside one the site reaches itself, and
	// two systems of one BMC behind its one gateway.
	for name, body := range map[string]string{
		"mixed":   `{"site":"example","devices":{"default/a":` + viaGateway(enrolled, "bmc-gateway-031.example:8443") + `,"default/b":` + second + `}}`,
		"one-bmc": `{"site":"example","devices":{"default/a":` + viaGateway(enrolled, "192.0.2.131:8443") + `,"default/b":` + viaGateway(sameBMC, "192.0.2.131:8443") + `}}`,
		"per-bmc": `{"site":"example","devices":{"default/a":` + viaGateway(enrolled, "bmc-gateway-031.example:8443") + `,"default/b":` + viaGateway(second, "bmc-gateway-032.example:8443") + `}}`,
	} {
		if _, err := ReadConfig(writeFile(t, dir, "gateway-"+name+".json", body)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// viaGateway is a server's enrollment with its BMC behind a gateway.
func viaGateway(server, gateway string) string {
	return strings.Replace(server, `"systemUUID":`, `"gateway":"`+gateway+`","systemUUID":`, 1)
}

// bmcServer is a TLS server that answers as a BMC with one system, and
// counts the requests that reached it.
func bmcServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/redfish/v1":
			fmt.Fprint(w, `{"@odata.id":"/redfish/v1","Systems":{"@odata.id":"/redfish/v1/Systems"}}`)
		case "/redfish/v1/Systems":
			fmt.Fprint(w, `{"Members":[{"@odata.id":"/redfish/v1/Systems/Self"}]}`)
		case "/redfish/v1/Systems/Self":
			fmt.Fprint(w, `{"@odata.id":"/redfish/v1/Systems/Self","Id":"Self","UUID":"`+systemUUID+`","PowerState":"On","Boot":{"BootSourceOverrideEnabled":"Disabled","BootSourceOverrideTarget":"None","BootSourceOverrideTarget@Redfish.AllowableValues":["Pxe","Hdd"]},"Actions":{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/Self/Actions/ComputerSystem.Reset","ResetType@Redfish.AllowableValues":["On","ForceOff"]}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

// forwarder is a TCP listener that copies every connection to upstream and
// counts them. It ends no TLS.
func forwarder(t *testing.T, upstream string) (string, *atomic.Int64) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var accepted atomic.Int64
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer conn.Close()
				out, err := net.Dial("tcp", upstream)
				if err != nil {
					return
				}
				defer out.Close()
				go func() { _, _ = io.Copy(out, conn); _ = out.(*net.TCPConn).CloseWrite() }()
				_, _ = io.Copy(conn, out)
			}()
		}
	}()
	return listener.Addr().String(), &accepted
}

// The site dials a BMC's gateway instead of its endpoint, and the pin still
// decides: the forwarder carries TCP, so only the BMC's own key is accepted.
func TestRunnerDialsThroughTheGateway(t *testing.T) {
	bmc, requests := bmcServer(t)
	gateway, forwarded := forwarder(t, bmc.Listener.Addr().String())
	// Nothing answers at the enrolled endpoint: a reply came by the gateway.
	const endpoint = "https://192.0.2.31:443"
	dir := t.TempDir()
	config, err := ReadConfig(writeFile(t, dir, "site.json", `{"site":"example","devices":{"default/server-example-031":`+viaGateway(enrolled, gateway)+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	store := site.NewStore(nil)
	access := config.Runner(store, site.NewResults(store), dir, filepath.Join(dir, "key")).Access.(site.RedfishAccess)
	target, _ := access.Targets.Target("default/server-example-031")
	if target.Endpoint != endpoint {
		t.Fatalf("target = %+v", target)
	}
	client, err := access.Dial(endpoint, "operator", "synthetic-secret", redfish.PublicKeySHA256(bmc.Certificate()))
	if err != nil {
		t.Fatal(err)
	}
	if system, err := client.Identify(t.Context(), target); err != nil || system.UUID != systemUUID || forwarded.Load() == 0 {
		t.Fatalf("approved key through the gateway = %+v, %v, %d forwarded", system, err, forwarded.Load())
	}
	served := requests.Load()
	client, err = access.Dial(endpoint, "operator", "synthetic-secret", strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Identify(t.Context(), target); !errors.Is(err, redfish.ErrPinMismatch) || requests.Load() != served {
		t.Fatalf("another key through the gateway = %v, %d requests sent", err, requests.Load()-served)
	}
}

// A Device with no gateway is dialed at its own endpoint, also when another
// Device of the site has one.
func TestRunnerDialsDirectlyWithoutAGateway(t *testing.T) {
	bmc, _ := bmcServer(t)
	_, port, _ := net.SplitHostPort(bmc.Listener.Addr().String())
	endpoint := "https://127.0.0.1:" + port
	other, _ := bmcServer(t)
	gateway, forwarded := forwarder(t, other.Listener.Addr().String())
	second := strings.NewReplacer("192.0.2.31", "192.0.2.32", "198.51.100.31", "198.51.100.32", systemUUID, "00000000-0000-4000-8000-000000000032").Replace(enrolled)
	dir := t.TempDir()
	config, err := ReadConfig(writeFile(t, dir, "site.json", `{"site":"example","devices":{"default/server-example-031":`+strings.Replace(enrolled, "https://192.0.2.31:443", endpoint, 1)+`,"default/server-example-032":`+viaGateway(second, gateway)+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	store := site.NewStore(nil)
	access := config.Runner(store, site.NewResults(store), dir, filepath.Join(dir, "key")).Access.(site.RedfishAccess)
	target, _ := access.Targets.Target("default/server-example-031")
	client, err := access.Dial(target.Endpoint, "operator", "synthetic-secret", redfish.PublicKeySHA256(bmc.Certificate()))
	if err != nil {
		t.Fatal(err)
	}
	if system, err := client.Identify(t.Context(), target); err != nil || system.UUID != systemUUID || forwarded.Load() != 0 {
		t.Fatalf("direct dial = %+v, %v, %d forwarded", system, err, forwarded.Load())
	}
}

func TestFileCredentials(t *testing.T) {
	dir := t.TempDir()
	pin := strings.Repeat("ab", 32)
	credentials := fileCredentials{Dir: dir}
	ctx := context.Background()
	if _, found, err := credentials.Lookup(ctx, "default/server-example-031"); found || err != nil {
		t.Fatalf("absent credential = %v, %v", found, err)
	}
	writeFile(t, dir, "server-example-031.username", "operator\n")
	writeFile(t, dir, "server-example-031.password", "synthetic-password\n")
	if _, found, err := credentials.Lookup(ctx, "default/server-example-031"); found || err != nil {
		t.Fatalf("partial credential = %v, %v", found, err)
	}
	writeFile(t, dir, "server-example-031.tlsPublicKeySHA256", strings.ToUpper(pin)+"\n")
	first, found, err := credentials.Lookup(ctx, "default/server-example-031")
	if err != nil || !found || first.Username != "operator" || first.Password != "synthetic-password" || first.Pin != pin || first.Version == "" {
		t.Fatalf("credential = %+v, %v, %v", first, found, err)
	}
	// A rotated file is read on the next use, as a new version.
	writeFile(t, dir, "server-example-031.password", "rotated-password\n")
	second, _, err := credentials.Lookup(ctx, "default/server-example-031")
	if err != nil || second.Password != "rotated-password" || second.Version == first.Version {
		t.Fatalf("rotated credential = %+v, %v", second, err)
	}
	writeFile(t, dir, "server-example-031.tlsPublicKeySHA256", "not-a-pin\n")
	if _, _, err := credentials.Lookup(ctx, "default/server-example-031"); err == nil {
		t.Fatal("want an invalid pin refused")
	}
	for _, device := range []string{"server-example-031", "default/../escape", "default/"} {
		if _, found, err := credentials.Lookup(ctx, device); found || err == nil {
			t.Fatalf("%q read a credential", device)
		}
	}
}

// Files named "<namespace>_<name>" are one Device's credential. They win
// over the files named for the name alone, which a Device of the same name
// in another namespace would read, and an incomplete namespaced entry is
// never completed from the shared name.
func TestFileCredentialsByNamespace(t *testing.T) {
	dir := t.TempDir()
	credentials := fileCredentials{Dir: dir}
	shared, own := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	credentialFiles(t, dir, "server-example-031", shared)
	for _, device := range []string{"default/server-example-031", "other/server-example-031"} {
		if found, ok, err := credentials.Lookup(t.Context(), device); err != nil || !ok || found.Pin != shared {
			t.Fatalf("%s by name alone = %+v, %v, %v", device, found, ok, err)
		}
	}
	writeFile(t, dir, "other_server-example-031.username", "other-operator\n")
	if _, ok, err := credentials.Lookup(t.Context(), "other/server-example-031"); ok || err != nil {
		t.Fatalf("an incomplete namespaced credential = %v, %v", ok, err)
	}
	writeFile(t, dir, "other_server-example-031.password", "other-secret\n")
	writeFile(t, dir, "other_server-example-031.tlsPublicKeySHA256", own+"\n")
	found, ok, err := credentials.Lookup(t.Context(), "other/server-example-031")
	if err != nil || !ok || found.Username != "other-operator" || found.Password != "other-secret" || found.Pin != own {
		t.Fatalf("the namespaced credential = %+v, %v, %v", found, ok, err)
	}
	if found, ok, err := credentials.Lookup(t.Context(), "default/server-example-031"); err != nil || !ok || found.Pin != shared {
		t.Fatalf("the other namespace's Device = %+v, %v, %v", found, ok, err)
	}
	// A namespace is a DNS label, so it cannot reach another prefix.
	for _, device := range []string{"a_b/server-example-031", "a.b/server-example-031", "/server-example-031"} {
		if _, ok, err := credentials.Lookup(t.Context(), device); ok || err == nil {
			t.Fatalf("%q read a credential", device)
		}
	}
}

func TestRunnerBindsEachServer(t *testing.T) {
	dir := t.TempDir()
	config, err := ReadConfig(writeFile(t, dir, "site.json", `{"site":"example","devices":{"default/server-example-031":`+enrolled+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	store := site.NewStore(nil)
	runner := config.Runner(store, site.NewResults(store), dir, filepath.Join(dir, "key"))
	kinds, ok := runner.Kinds["DeviceCommissioning"].(hostKinds)
	if !ok || len(runner.Kinds) != 1 || runner.Site != "example" {
		t.Fatalf("runner serves %v", runner.Kinds)
	}
	worker := kinds["default/server-example-031"]
	if host := worker.RunningHost; host == nil || host.Device != "default/server-example-031" || host.SystemUUID != systemUUID || host.UID != "" || host.CallbackOrigin != "" || host.Endpoint != "198.51.100.31:22" || host.HostKey != hostKey {
		t.Fatalf("bound host = %+v", worker.RunningHost)
	}
	access := runner.Access.(site.RedfishAccess)
	if target, ok := access.Targets.Target("default/server-example-031"); !ok || target.SystemID != "Self" || target.SystemUUID != systemUUID || access.Dial == nil {
		t.Fatalf("access = %+v", access)
	}
	// A Device the site does not enroll is refused before any worker runs.
	other := &site.Work{Assignment: site.Assignment{Device: "default/server-example-099"}}
	if refusal := kinds.Check(context.Background(), other); refusal == nil || refusal.Reason != site.ReasonNotEnrolled {
		t.Fatalf("unenrolled Device check = %+v", refusal)
	}
	if _, err := kinds.Run(context.Background(), other); err == nil {
		t.Fatal("an unenrolled Device ran")
	}
}

// withInstall is a server's enrollment opted into HTTPS install from source.
func withInstall(server, source string) string {
	return strings.TrimSuffix(server, "}") + `,"httpsInstall":{"source":"` + source + `"}}`
}

func TestReadConfigHTTPSInstall(t *testing.T) {
	dir := t.TempDir()
	second := strings.NewReplacer("192.0.2.31", "192.0.2.32", "198.51.100.31", "198.51.100.32", systemUUID, "00000000-0000-4000-8000-000000000032").Replace(enrolled)
	config, err := ReadConfig(writeFile(t, dir, "opted.json", `{"site":"example","devices":{"default/a":`+withInstall(enrolled, "203.0.113.22")+`,"default/b":`+second+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	sources := config.HTTPSInstallSources()
	if len(sources) != 1 || sources["default/a"].String() != "203.0.113.22" {
		t.Fatalf("sources = %v", sources)
	}
	if plain, err := ReadConfig(writeFile(t, dir, "plain.json", `{"site":"example","devices":{"default/a":`+enrolled+`}}`)); err != nil || len(plain.HTTPSInstallSources()) != 0 {
		t.Fatalf("an enrollment without the opt-in = %v, %v", plain, err)
	}
	for name, body := range map[string]string{
		"ipv6":          withInstall(enrolled, "2001:db8::22"),
		"prefix":        withInstall(enrolled, "203.0.113.22/32"),
		"leading-zero":  withInstall(enrolled, "203.0.113.022"),
		"unspecified":   withInstall(enrolled, "0.0.0.0"),
		"loopback":      withInstall(enrolled, "127.0.0.1"),
		"empty":         withInstall(enrolled, ""),
		"unknown-field": strings.TrimSuffix(enrolled, "}") + `,"httpsInstall":{"source":"203.0.113.22","trust":"Enrolled"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadConfig(writeFile(t, dir, name+".json", `{"site":"example","devices":{"default/a":`+body+`}}`)); err == nil {
				t.Fatal("want the enrollment refused")
			}
		})
	}
	shared := `{"site":"example","devices":{"default/a":` + withInstall(enrolled, "203.0.113.22") + `,"default/b":` + withInstall(second, "203.0.113.22") + `}}`
	if _, err := ReadConfig(writeFile(t, dir, "shared.json", shared)); err == nil {
		t.Fatal("want two servers with one source refused")
	}
}

// credentialFiles writes a Device's BMC credential files, approving pin.
func credentialFiles(t *testing.T, dir, name, pin string) {
	t.Helper()
	writeFile(t, dir, name+".username", "operator\n")
	writeFile(t, dir, name+".password", "synthetic-secret\n")
	writeFile(t, dir, name+".tlsPublicKeySHA256", pin+"\n")
}

// A site with no enrollment serves a Device on the target its admitted
// snapshot names, with the Device's own credential files and the key
// discovery recorded, and refuses a snapshot that does not fully name the
// target before it reads a credential or opens a connection.
func TestAnUnenrolledDeviceRunsOnItsSnapshotTarget(t *testing.T) {
	bmc, requests := bmcServer(t)
	_, port, _ := net.SplitHostPort(bmc.Listener.Addr().String())
	pin := redfish.PublicKeySHA256(bmc.Certificate())
	dir := t.TempDir()
	credentialFiles(t, dir, "server-example-031", pin)
	store := site.NewStore(nil)
	runner := NoEnrollment("example").Runner(store, site.NewResults(store), dir, "")
	if kinds := runner.Kinds["DeviceCommissioning"].(hostKinds); len(kinds) != 0 || runner.Site != "example" {
		t.Fatalf("a site with no enrollment commissions %v", kinds)
	}
	assignment := func(kind string) site.Assignment {
		return site.Assignment{Device: "default/server-example-031", Operation: ops.OperationReference{Kind: kind, Name: "example"},
			Snapshot: ops.DeviceSnapshot{BMCEndpoint: "https://127.0.0.1:" + port, SystemUUID: systemUUID, BMCPublicKeySHA256: pin,
				Extra: map[string]string{custody.SnapshotSystemID: "Self"}}}
	}
	for _, kind := range []string{"DeviceInstallation", "DevicePowerOperation"} {
		prepared, refusal := runner.Access.Prepare(t.Context(), assignment(kind))
		if refusal != nil {
			t.Fatalf("%s on the snapshot target = %+v", kind, refusal)
		}
		connection := prepared.(*site.RedfishConnection)
		if connection.Target.SystemID != "Self" || connection.System.UUID != systemUUID || connection.Target.Endpoint != "https://127.0.0.1:"+port {
			t.Fatalf("%s connection = %+v", kind, connection.Target)
		}
	}
	served := requests.Load()
	// Running-host commissioning needs the enrolled host.
	if _, refusal := runner.Access.Prepare(t.Context(), assignment("DeviceCommissioning")); refusal == nil || refusal.Reason != site.ReasonNotEnrolled {
		t.Fatalf("commissioning with no enrollment = %+v", refusal)
	}
	for name, test := range map[string]struct {
		change  func(*ops.DeviceSnapshot)
		reason  string
		message string
	}{
		"no-endpoint":  {func(s *ops.DeviceSnapshot) { s.BMCEndpoint = "" }, site.ReasonNotEnrolled, "no BMC endpoint"},
		"no-uuid":      {func(s *ops.DeviceSnapshot) { s.SystemUUID = "" }, site.ReasonNotEnrolled, "no system UUID"},
		"no-system-id": {func(s *ops.DeviceSnapshot) { s.Extra = nil }, site.ReasonNotEnrolled, "no Redfish System ID"},
		"no-key":       {func(s *ops.DeviceSnapshot) { s.BMCPublicKeySHA256 = "" }, site.ReasonPublicKeyMismatch, "no BMC TLS key"},
		"another-key":  {func(s *ops.DeviceSnapshot) { s.BMCPublicKeySHA256 = strings.Repeat("1", 64) }, site.ReasonPublicKeyMismatch, "differs from the key discovery recorded"},
	} {
		install := assignment("DeviceInstallation")
		test.change(&install.Snapshot)
		_, refusal := runner.Access.Prepare(t.Context(), install)
		if refusal == nil || refusal.Reason != test.reason || !strings.Contains(refusal.Message, test.message) {
			t.Errorf("%s = %+v", name, refusal)
		}
		// The approved key is compared only once a credential is read.
		if name == "another-key" {
			continue
		}
		// A Device with no credential files gets the same refusal, never
		// CredentialMissing: the snapshot is refused before any credential
		// is read.
		install.Device = "default/server-example-099"
		_, refusal = runner.Access.Prepare(t.Context(), install)
		if refusal == nil || refusal.Reason != test.reason || !strings.Contains(refusal.Message, test.message) {
			t.Errorf("%s with no credential files = %+v", name, refusal)
		}
	}
	// A Device with no credential entry is refused the same way.
	other := assignment("DeviceInstallation")
	other.Device = "default/server-example-099"
	if _, refusal := runner.Access.Prepare(t.Context(), other); refusal == nil || refusal.Reason != site.ReasonCredentialMissing {
		t.Fatalf("a Device with no credential = %+v", refusal)
	}
	if requests.Load() != served {
		t.Fatalf("a refused snapshot sent %d requests", requests.Load()-served)
	}
}

// connectProxy is an HTTP proxy that tunnels every CONNECT to upstream,
// whatever target it names, and counts the tunnels.
func connectProxy(t *testing.T, upstream string) (string, *atomic.Int64) {
	t.Helper()
	var tunnels atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		out, err := net.Dial("tcp", upstream)
		if err != nil {
			http.Error(w, "unreachable", http.StatusBadGateway)
			return
		}
		defer out.Close()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		tunnels.Add(1)
		fmt.Fprint(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() { _, _ = io.Copy(out, conn); _ = out.(*net.TCPConn).CloseWrite() }()
		_, _ = io.Copy(conn, out)
	}))
	t.Cleanup(proxy.Close)
	return proxy.Listener.Addr().String(), &tunnels
}

// The site's one proxy carries the connection to a BMC with no gateway of
// its own, enrolled or not, and the pin still decides. A BMC with a gateway
// is dialed there and never through the proxy.
func TestRunnerDialsThroughTheSiteProxy(t *testing.T) {
	bmc, requests := bmcServer(t)
	address, tunnels := connectProxy(t, bmc.Listener.Addr().String())
	gateway, forwarded := forwarder(t, bmc.Listener.Addr().String())
	// Nothing answers at either endpoint: a reply came by the proxy or the
	// gateway.
	const unenrolled, behindGateway = "https://192.0.2.41:443", "https://192.0.2.31:443"
	dir := t.TempDir()
	config, err := ReadConfig(writeFile(t, dir, "site.json", `{"site":"example","devices":{"default/server-example-031":`+viaGateway(enrolled, gateway)+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	if config.Proxy, err = redfish.ProxyDial("http://"+address, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	store := site.NewStore(nil)
	access := config.Runner(store, site.NewResults(store), dir, filepath.Join(dir, "key")).Access.(site.RedfishAccess)
	pin := redfish.PublicKeySHA256(bmc.Certificate())
	target := redfish.Target{Device: "default/server-example-041", Endpoint: unenrolled, SystemID: "Self", SystemUUID: systemUUID}
	client, err := access.Dial(unenrolled, "operator", "synthetic-secret", pin)
	if err != nil {
		t.Fatal(err)
	}
	if system, err := client.Identify(t.Context(), target); err != nil || system.UUID != systemUUID || tunnels.Load() == 0 || forwarded.Load() != 0 {
		t.Fatalf("through the proxy = %+v, %v, %d tunnels, %d forwarded", system, err, tunnels.Load(), forwarded.Load())
	}
	served := requests.Load()
	if client, err = access.Dial(unenrolled, "operator", "synthetic-secret", strings.Repeat("1", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Identify(t.Context(), target); !errors.Is(err, redfish.ErrPinMismatch) || requests.Load() != served {
		t.Fatalf("another key through the proxy = %v, %d requests sent", err, requests.Load()-served)
	}
	opened := tunnels.Load()
	if client, err = access.Dial(behindGateway, "operator", "synthetic-secret", pin); err != nil {
		t.Fatal(err)
	}
	target.Endpoint = behindGateway
	if _, err := client.Identify(t.Context(), target); err != nil || forwarded.Load() == 0 || tunnels.Load() != opened {
		t.Fatalf("a BMC with a gateway = %v, %d forwarded, %d more tunnels", err, forwarded.Load(), tunnels.Load()-opened)
	}
}
