package hardware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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

const systemUUID = "00000000-0000-4000-8000-000000000031"

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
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

// A credential read by the name alone is logged once for each Device, with
// the prefix its files need and no value. A namespaced one is not logged.
func TestNameOnlyCredentialsAreLoggedOncePerDevice(t *testing.T) {
	dir := t.TempDir()
	var logged bytes.Buffer
	credentials := &fileCredentials{Dir: dir, Logger: slog.New(slog.NewJSONHandler(&logged, nil))}
	pin := strings.Repeat("ab", 32)
	read := func(device string) {
		t.Helper()
		for range 3 {
			if _, ok, err := credentials.Lookup(t.Context(), device); err != nil || !ok {
				t.Fatalf("%s = %v, %v", device, ok, err)
			}
		}
	}
	credentialFiles(t, dir, "default_server-example-032", pin)
	read("default/server-example-032")
	if logged.Len() != 0 {
		t.Fatalf("a namespaced credential was logged: %s", logged.String())
	}
	credentialFiles(t, dir, "server-example-031", pin)
	read("default/server-example-031")
	read("other/server-example-031")
	lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d warnings for two Devices: %s", len(lines), logged.String())
	}
	for index, namespace := range []string{"default", "other"} {
		for _, want := range []string{`"level":"WARN"`, `"device":"` + namespace + `/server-example-031"`, `"neededPrefix":"` + namespace + `_server-example-031"`} {
			if !strings.Contains(lines[index], want) {
				t.Errorf("warning %s lacks %s", lines[index], want)
			}
		}
	}
	for _, value := range []string{"operator", "synthetic-secret", pin} {
		if strings.Contains(logged.String(), value) {
			t.Errorf("a credential value was logged: %s", logged.String())
		}
	}
}

// credentialFiles writes a Device's BMC credential files, approving pin.
func credentialFiles(t *testing.T, dir, name, pin string) {
	t.Helper()
	writeFile(t, dir, name+".username", "operator\n")
	writeFile(t, dir, name+".password", "synthetic-secret\n")
	writeFile(t, dir, name+".tlsPublicKeySHA256", pin+"\n")
}

// The site holds no per-Device configuration: it serves any Device on the
// target its admitted snapshot names, with the Device's own credential files
// and the key discovery recorded, and refuses a snapshot that does not fully
// name the target before it reads a credential or opens a connection.
func TestADeviceRunsOnItsSnapshotTarget(t *testing.T) {
	bmc, requests := bmcServer(t)
	_, port, _ := net.SplitHostPort(bmc.Listener.Addr().String())
	pin := redfish.PublicKeySHA256(bmc.Certificate())
	dir := t.TempDir()
	credentialFiles(t, dir, "server-example-031", pin)
	store := site.NewStore(nil)
	runner := Runner("example", store, site.NewResults(store), dir, nil, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})
	if len(runner.Kinds) != 0 || runner.Site != "example" {
		t.Fatalf("the site runs %v before a kind is registered", runner.Kinds)
	}
	assignment := func(kind string) site.Assignment {
		return site.Assignment{Device: "default/server-example-031", Operation: ops.OperationReference{Kind: kind, Name: "example"},
			Snapshot: ops.DeviceSnapshot{BMCEndpoint: "https://127.0.0.1:" + port, SystemUUID: systemUUID, BMCPublicKeySHA256: pin,
				Extra: map[string]string{custody.SnapshotSystemID: "Self"}}}
	}
	for _, kind := range []string{"DeviceInstallation", "DevicePowerOperation", "DeviceCommissioning"} {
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

// The site's one proxy carries the connection to every BMC, and the pin
// still decides. A site with no proxy dials each BMC at its own endpoint.
func TestRunnerDialsThroughTheSiteProxy(t *testing.T) {
	bmc, requests := bmcServer(t)
	address, tunnels := connectProxy(t, bmc.Listener.Addr().String())
	// Nothing answers at the endpoint: a reply came by the proxy.
	const endpoint = "https://192.0.2.41:443"
	proxy, err := redfish.ProxyDial("http://"+address, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store := site.NewStore(nil)
	access := Runner("example", store, site.NewResults(store), dir, proxy, nil).Access.(site.RedfishAccess)
	pin := redfish.PublicKeySHA256(bmc.Certificate())
	target := redfish.Target{Device: "default/server-example-041", Endpoint: endpoint, SystemID: "Self", SystemUUID: systemUUID}
	client, err := access.Dial(endpoint, "operator", "synthetic-secret", pin)
	if err != nil {
		t.Fatal(err)
	}
	if system, err := client.Identify(t.Context(), target); err != nil || system.UUID != systemUUID || tunnels.Load() == 0 {
		t.Fatalf("through the proxy = %+v, %v, %d tunnels", system, err, tunnels.Load())
	}
	served := requests.Load()
	if client, err = access.Dial(endpoint, "operator", "synthetic-secret", strings.Repeat("1", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Identify(t.Context(), target); !errors.Is(err, redfish.ErrPinMismatch) || requests.Load() != served {
		t.Fatalf("another key through the proxy = %v, %d requests sent", err, requests.Load()-served)
	}
	opened := tunnels.Load()
	_, port, _ := net.SplitHostPort(bmc.Listener.Addr().String())
	target.Endpoint = "https://127.0.0.1:" + port
	direct := Runner("example", store, site.NewResults(store), dir, nil, nil).Access.(site.RedfishAccess)
	if client, err = direct.Dial(target.Endpoint, "operator", "synthetic-secret", pin); err != nil {
		t.Fatal(err)
	}
	if system, err := client.Identify(t.Context(), target); err != nil || system.UUID != systemUUID || tunnels.Load() != opened {
		t.Fatalf("with no proxy = %+v, %v, %d more tunnels", system, err, tunnels.Load()-opened)
	}
}

// A snapshot endpoint outside the site's management networks is refused
// before any credential is read or connection opened, whether the site
// dials the BMC itself or through its proxy. A site that names no network
// refuses every assignment.
func TestTheSiteRefusesABMCOutsideItsNetworks(t *testing.T) {
	bmc, requests := bmcServer(t)
	address, tunnels := connectProxy(t, bmc.Listener.Addr().String())
	proxy, err := redfish.ProxyDial("http://"+address, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(bmc.Listener.Addr().String())
	pin := redfish.PublicKeySHA256(bmc.Certificate())
	dir := t.TempDir()
	credentialFiles(t, dir, "server-example-031", pin)
	store := site.NewStore(nil)
	assignment := func(device, endpoint string) site.Assignment {
		return site.Assignment{Device: device, Operation: ops.OperationReference{Kind: "DevicePowerOperation", Name: "example"},
			Snapshot: ops.DeviceSnapshot{BMCEndpoint: endpoint, SystemUUID: systemUUID, BMCPublicKeySHA256: pin,
				Extra: map[string]string{custody.SnapshotSystemID: "Self"}}}
	}
	management := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/25")}
	for name, test := range map[string]struct {
		proxy    redfish.Dial
		networks []netip.Prefix
		endpoint string
		message  string
	}{
		"direct-outside":     {nil, management, "https://127.0.0.1:" + port, "outside this site's management networks"},
		"direct-unset":       {nil, nil, "https://127.0.0.1:" + port, "no BMC management networks configured"},
		"proxy-outside":      {proxy, management, "https://203.0.113.41:443", "outside this site's management networks"},
		"proxy-next-network": {proxy, management, "https://198.51.100.200:443", "outside this site's management networks"},
		"proxy-unset":        {proxy, nil, "https://192.0.2.41:443", "no BMC management networks configured"},
	} {
		runner := Runner("example", store, site.NewResults(store), dir, test.proxy, test.networks)
		// The second Device has no credential files: the same refusal, never
		// CredentialMissing, shows no credential was read first.
		for _, device := range []string{"default/server-example-031", "default/server-example-099"} {
			access := runner.Access.(site.RedfishAccess)
			for entry, prepare := range map[string]func() (any, *custody.Refusal){
				"Prepare": func() (any, *custody.Refusal) { return access.Prepare(t.Context(), assignment(device, test.endpoint)) },
				"PrepareFirstRun": func() (any, *custody.Refusal) {
					return access.PrepareFirstRun(t.Context(), assignment(device, test.endpoint))
				},
				"PrepareManager": func() (any, *custody.Refusal) {
					return access.PrepareManager(t.Context(), assignment(device, test.endpoint), true)
				},
				"resumed manager": func() (any, *custody.Refusal) {
					return access.PrepareManager(t.Context(), assignment(device, test.endpoint), false)
				},
			} {
				if connection, refusal := prepare(); connection != nil || refusal == nil || refusal.Reason != site.ReasonNotEnrolled || !strings.Contains(refusal.Message, test.message) {
					t.Errorf("%s, %s for %s = %+v, %+v", name, entry, device, connection, refusal)
				}
			}
		}
	}
	if requests.Load() != 0 || tunnels.Load() != 0 {
		t.Fatalf("a refused endpoint sent %d requests over %d tunnels", requests.Load(), tunnels.Load())
	}
	direct := Runner("example", store, site.NewResults(store), dir, nil, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})
	if _, refusal := direct.Access.Prepare(t.Context(), assignment("default/server-example-031", "https://127.0.0.1:"+port)); refusal != nil {
		t.Fatalf("a BMC inside the site's networks = %+v", refusal)
	}
	proxied := Runner("example", store, site.NewResults(store), dir, proxy, management)
	if _, refusal := proxied.Access.Prepare(t.Context(), assignment("default/server-example-031", "https://192.0.2.41:443")); refusal != nil || tunnels.Load() == 0 {
		t.Fatalf("a BMC inside the site's networks through the proxy = %+v, %d tunnels", refusal, tunnels.Load())
	}
}
