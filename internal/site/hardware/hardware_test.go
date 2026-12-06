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
		"no-devices":      `{"site":"example","devices":{}}`,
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
