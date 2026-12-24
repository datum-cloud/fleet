package sessionwork_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/bmcsession/relay"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/sessionwork"
	"go.datum.net/fleet/internal/site/simwork"
)

const (
	uuid      = "00000000-0000-4000-8000-0000000000c1"
	otherUUID = "00000000-0000-4000-8000-0000000000d2"
	device    = "default/server-example-001"
	systemID  = "A"
	path      = "/redfish/v1/Systems/A"
	siteName  = "site-example-a"
	siteToken = "synthetic-site-token-0123456789abcdef"
)

// bmc is one server behind a TLS Redfish BMC. It counts every command it
// receives, applied or not.
type bmc struct {
	mu       sync.Mutex
	power    string
	reset    time.Time
	override string
	commands []string
	uuid     string
	// lose applies a reset and withholds the response past the client's
	// timeout; drop withholds it without applying it.
	lose, drop bool
	server     *httptest.Server
}

func newBMC(t *testing.T) *bmc {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	b := &bmc{power: "On", reset: time.Now().Add(-time.Hour).UTC().Truncate(time.Second), uuid: uuid}
	b.server = httptest.NewUnstartedServer(b)
	b.server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	b.server.StartTLS()
	t.Cleanup(b.server.Close)
	return b
}

func (b *bmc) pin() string {
	certificate, _ := x509.ParseCertificate(b.server.TLS.Certificates[0].Certificate[0])
	sum := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func (b *bmc) set(change func(*bmc)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b)
}

func (b *bmc) sent() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.commands...)
}

func (b *bmc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == path+"/Actions/ComputerSystem.Reset":
		var body struct{ ResetType string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		b.mu.Lock()
		b.commands = append(b.commands, body.ResetType)
		lose, drop := b.lose, b.drop
		if !drop {
			switch body.ResetType {
			case "On":
				b.power = "On"
			case "ForceOff":
				b.power = "Off"
			default:
				b.power, b.override = "On", ""
				b.reset = time.Now().UTC().Add(time.Second).Truncate(time.Second)
			}
		}
		b.mu.Unlock()
		if lose || drop {
			time.Sleep(time.Second)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPatch && r.URL.Path == path:
		var body struct {
			Boot struct{ BootSourceOverrideTarget string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		b.mu.Lock()
		b.commands = append(b.commands, "Boot"+body.Boot.BootSourceOverrideTarget)
		b.override = body.Boot.BootSourceOverrideTarget
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	b.mu.Lock()
	enabled, target := "Disabled", "None"
	if b.override != "" {
		enabled, target = "Once", b.override
	}
	system := map[string]any{"@odata.id": path, "Id": systemID, "UUID": b.uuid, "PowerState": b.power, "LastResetTime": b.reset.Format(time.RFC3339),
		"Boot": map[string]any{"BootSourceOverrideEnabled": enabled, "BootSourceOverrideTarget": target,
			"BootSourceOverrideEnabled@Redfish.AllowableValues": []string{"Disabled", "Once"},
			"BootSourceOverrideTarget@Redfish.AllowableValues":  []string{"None", "Pxe", "Hdd"}},
		"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": path + "/Actions/ComputerSystem.Reset",
			"ResetType@Redfish.AllowableValues": []string{"On", "ForceOff", "ForceRestart", "PowerCycle"}}}}
	b.mu.Unlock()
	docs := map[string]any{
		"/redfish/v1":         map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}},
		"/redfish/v1/Systems": map[string]any{"Members": []any{map[string]string{"@odata.id": path}}},
		path:                  system,
	}
	doc, ok := docs[strings.TrimSuffix(r.URL.Path, "/")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(doc)
}

// credentials is the operator's approved key, which a test can revoke.
type credentials struct {
	mu  sync.Mutex
	pin string
}

func (c *credentials) Lookup(context.Context, string) (bmcdiscovery.Credential, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bmcdiscovery.Credential{Username: "operator", Password: "synthetic-secret", Pin: c.pin}, true, nil
}

// world is a relay, a site with a session worker and its fake BMC.
type world struct {
	t           *testing.T
	bmc         *bmc
	credentials *credentials
	runner      *site.Runner
	relayAddr   string
	roots       *x509.CertPool
	caFile      string
	progressed  chan site.Assignment
}

func newWorld(t *testing.T) *world {
	t.Helper()
	cert, roots, caPEM := relayCert(t)
	server := &relay.Server{Tokens: relay.StaticTokens{siteName: siteToken}}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", relay.ServerTLS(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil }))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})
	dir := t.TempDir()
	write := func(name, data string) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	caFile := write("ca.pem", caPEM)
	listen, err := sessionwork.RelayConfig{
		Address: listener.Addr().String(), CAFile: caFile, Site: siteName,
		TokenFile: write("token", siteToken+"\n"), Endpoint: "https://relay.example.invalid",
	}.Listener()
	if err != nil {
		t.Fatal(err)
	}
	b := newBMC(t)
	creds := &credentials{pin: b.pin()}
	store := site.NewStore(nil)
	access := site.RedfishAccess{Credentials: creds,
		Targets: site.StaticTargets{device: {Device: device, Endpoint: b.server.URL, SystemID: systemID, SystemUUID: uuid}},
		Dial: func(endpoint, username, password, pin string) (*redfish.Client, error) {
			return redfish.NewPinnedClient(endpoint, username, password, pin, 300*time.Millisecond)
		}}
	w := &world{t: t, bmc: b, credentials: creds, relayAddr: listener.Addr().String(), roots: roots, caFile: caFile, progressed: make(chan site.Assignment, 8)}
	w.runner = &site.Runner{
		Site: siteName, Store: store, Results: site.NewResults(store), Begun: &site.ProcessBeginnings{}, Access: access,
		Kinds: map[string]site.Kind{sessionwork.Kind: sessionwork.Session{Access: access, Relay: listen,
			Poll: 20 * time.Millisecond, ProveWithin: 2 * time.Second, Retry: 50 * time.Millisecond}},
		Poll:       10 * time.Millisecond,
		Progressed: func(assignment site.Assignment) { w.progressed <- assignment },
	}
	return w
}

func relayCert(t *testing.T) (tls.Certificate, *x509.CertPool, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "relay.test"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func spec(profile ops.ManagementProfile, key ed25519.PublicKey) ops.DeviceManagementSessionSpec {
	return ops.DeviceManagementSessionSpec{
		OperationEnvelope: ops.OperationEnvelope{Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: "allocation-a"}}},
		Sequence:          1, Profile: profile, ClientPublicKey: "ed25519:" + base64.StdEncoding.EncodeToString(key),
		TTL: metav1.Duration{Duration: time.Minute},
	}
}

func (w *world) assignment(spec ops.DeviceManagementSessionSpec, deadline time.Duration) site.Assignment {
	inputs, _ := json.Marshal(spec)
	sum := sha256.Sum256(inputs)
	return site.Assignment{
		Device: device, Operation: ops.OperationReference{Kind: sessionwork.Kind, Name: custody.SessionName("allocation-a", 1)}, Fence: 1,
		AdmittedAt: time.Now(), Deadline: time.Now().Add(deadline),
		Snapshot:    ops.DeviceSnapshot{BMCEndpoint: w.bmc.server.URL, SystemUUID: uuid, BMCPublicKeySHA256: w.bmc.pin()},
		InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs,
	}
}

// outcome is a run's stored result.
type outcome struct {
	result custody.SiteResult
	err    error
}

func (w *world) start(assignment site.Assignment) <-chan outcome {
	done := make(chan outcome, 1)
	go func() {
		result, err := w.runner.Run(context.Background(), assignment)
		done <- outcome{result, err}
	}()
	return done
}

// connection waits for the session's published connection and checks the
// coordinator would accept it as progress.
func (w *world) connection(spec ops.DeviceManagementSessionSpec, assignment site.Assignment) ops.SessionConnection {
	w.t.Helper()
	select {
	case <-w.progressed:
	case <-time.After(5 * time.Second):
		w.t.Fatal("the session never published its connection")
	}
	progress, found, err := w.runner.Results.Progressed(assignment.Device, assignment.Operation, assignment.Fence)
	if err != nil || !found || progress.Phase != ops.PhaseDispatched {
		w.t.Fatalf("progress = %+v, %v, %v", progress, found, err)
	}
	kind := custody.DeviceManagementSessionKind()
	if _, err := kind.Evidence(&ops.DeviceManagementSession{Spec: spec}, progress.Evidence); err != nil {
		w.t.Fatalf("the coordinator would refuse the progress %s: %v", progress.Evidence, err)
	}
	var evidence ops.SessionEvidence
	if err := json.Unmarshal(progress.Evidence, &evidence); err != nil || evidence.Connection == nil {
		w.t.Fatalf("progress evidence %s: %v", progress.Evidence, err)
	}
	return *evidence.Connection
}

// customer is the customer's connector serving loopback Redfish.
type customer struct {
	t      *testing.T
	local  connector.Local
	client *http.Client
	served chan error
	stop   context.CancelFunc
}

func (w *world) connect(key ed25519.PrivateKey, connection ops.SessionConnection) *customer {
	w.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	session := connector.Session{Name: "session-a", RouteID: connection.Route, GatewayPin: connection.GatewayPin}
	dialer := &relay.Client{Address: w.relayAddr, TLS: relay.ClientTLS("127.0.0.1", w.roots)}
	stream, err := connector.Connect(ctx, dialer, nil, session)
	if err != nil {
		stop()
		w.t.Fatal(err)
	}
	c := &customer{t: w.t, served: make(chan error, 1), stop: stop}
	ready := make(chan connector.Local, 1)
	go func() {
		c.served <- connector.Serve(ctx, stream, key, session, connector.Options{Ready: func(local connector.Local) { ready <- local }})
	}()
	select {
	case c.local = <-ready:
	case <-time.After(5 * time.Second):
		w.t.Fatal("the connector never served")
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(c.local.CA)
	c.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	w.t.Cleanup(stop)
	return c
}

func (c *customer) do(method, path string, body any) (int, string) {
	c.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	request, _ := http.NewRequest(method, strings.TrimSuffix(c.local.Endpoint, "/redfish/v1/")+path, reader)
	request.SetBasicAuth(c.local.Username, c.local.Password)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.client.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	defer response.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(response.Body)
	return response.StatusCode, out.String()
}

func (c *customer) reset(kind string) (int, string) {
	return c.do(http.MethodPost, "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", map[string]string{"ResetType": kind})
}

func (c *customer) bootOnce(target string) (int, string) {
	return c.do(http.MethodPatch, "/redfish/v1/Systems/1", map[string]any{"Boot": map[string]string{"BootSourceOverrideEnabled": "Once", "BootSourceOverrideTarget": target}})
}

// closed waits for the gateway to end the customer's stream.
func (c *customer) closed() {
	c.t.Helper()
	select {
	case err := <-c.served:
		if !errors.Is(err, connector.ErrStreamClosed) {
			c.t.Fatalf("the connector stopped with %v, not the stream closing", err)
		}
	case <-time.After(5 * time.Second):
		c.t.Fatal("the gateway did not close the stream")
	}
}

func wait(t *testing.T, done <-chan outcome) custody.SiteResult {
	t.Helper()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.result
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	return custody.SiteResult{}
}

// evidence checks the result's evidence as the coordinator would, and
// decodes it.
func evidence(t *testing.T, spec ops.DeviceManagementSessionSpec, result custody.SiteResult) ops.SessionEvidence {
	t.Helper()
	kind, operation := custody.DeviceManagementSessionKind(), &ops.DeviceManagementSession{Spec: spec}
	canonical, err := kind.Evidence(operation, result.Evidence)
	if err != nil {
		t.Fatalf("the coordinator would refuse the evidence %s: %v", result.Evidence, err)
	}
	if result.Phase == ops.PhaseSucceeded {
		if err := kind.ProvesSuccess(operation, canonical); err != nil {
			t.Fatalf("the coordinator would not count the success %s: %v", result.Evidence, err)
		}
	}
	var out ops.SessionEvidence
	if err := json.Unmarshal(result.Evidence, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func commands(evidence ops.SessionEvidence) []string {
	var out []string
	for _, command := range evidence.Commands {
		proven := "unproven"
		if command.Proven {
			proven = "proven"
		}
		out = append(out, string(command.Command)+" "+proven)
	}
	return out
}

func equal(left, right []string) bool { return strings.Join(left, ",") == strings.Join(right, ",") }

func keys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return public, private
}

func TestOneTimeBootAndPowerCycleAreProvenThroughTheRelay(t *testing.T) {
	w := newWorld(t)
	public, private := keys(t)
	spec := spec(ops.ProfileBoot, public)
	assignment := w.assignment(spec, time.Minute)
	done := w.start(assignment)
	c := w.connect(private, w.connection(spec, assignment))

	if status, body := c.bootOnce("Pxe"); status != http.StatusNoContent {
		t.Fatalf("boot once: %d %s", status, body)
	}
	if status, body := c.reset("PowerCycle"); status != http.StatusNoContent {
		t.Fatalf("power cycle: %d %s", status, body)
	}
	// The customer leaves, which ends the session.
	c.stop()
	result := wait(t, done)
	if result.Phase != ops.PhaseSucceeded || result.Fence != 1 {
		t.Fatalf("result = %+v", result)
	}
	got := evidence(t, spec, result)
	if want := []string{"BootOncePxe proven", "PowerCycle proven"}; !equal(commands(got), want) || got.Connection != nil {
		t.Fatalf("evidence = %v, connection %v; want %v", commands(got), got.Connection, want)
	}
	if sent := w.bmc.sent(); !equal(sent, []string{"BootPxe", "PowerCycle"}) {
		t.Fatalf("the BMC received %v", sent)
	}
	if _, found, _ := w.runner.Results.Progressed(assignment.Device, assignment.Operation, assignment.Fence); found {
		t.Fatal("the final result left the progress behind")
	}
}

func TestStopClosesTheStreamAndSettlesTheSession(t *testing.T) {
	w := newWorld(t)
	public, private := keys(t)
	spec := spec(ops.ProfilePower, public)
	assignment := w.assignment(spec, time.Minute)
	done := w.start(assignment)
	c := w.connect(private, w.connection(spec, assignment))
	if status, body := c.reset("ForceOff"); status != http.StatusNoContent {
		t.Fatalf("force off: %d %s", status, body)
	}

	stop := assignment
	stop.Fence, stop.Stop = 2, &site.StopAssignment{RunFence: 1}
	stopped := w.start(stop)
	c.closed()
	// The stopped run's own result is at the old fence, which custody
	// refuses as stale.
	if run := wait(t, done); run.Fence != 1 || run.Phase != ops.PhaseFailed || run.Reason != site.ReasonSuperseded {
		t.Fatalf("the stopped run reported %+v", run)
	}
	result := wait(t, stopped)
	if result.Phase != ops.PhaseSucceeded || result.Reason != custody.ReasonStopped || result.Fence != 2 {
		t.Fatalf("stop result = %+v", result)
	}
	if got := evidence(t, spec, result); !equal(commands(got), []string{"ForceOff proven"}) {
		t.Fatalf("evidence = %v", commands(got))
	}
}

func TestLostResponseIsProvenByReadingTheServer(t *testing.T) {
	w := newWorld(t)
	public, private := keys(t)
	spec := spec(ops.ProfilePower, public)
	assignment := w.assignment(spec, time.Minute)
	done := w.start(assignment)
	c := w.connect(private, w.connection(spec, assignment))

	w.bmc.set(func(b *bmc) { b.lose = true })
	if status, body := c.reset("ForceRestart"); status != http.StatusNoContent {
		t.Fatalf("a restart the server shows was reported %d %s", status, body)
	}
	// A response withheld from a command the BMC never applied stays
	// unproven, and is never sent again.
	w.bmc.set(func(b *bmc) { b.lose, b.drop = false, true })
	if status, body := c.reset("ForceOff"); status != http.StatusBadGateway || !strings.Contains(body, "CommandUnrecorded") && !strings.Contains(body, "CommandOutcomeUnknown") {
		t.Fatalf("an unshown command was reported %d %s", status, body)
	}
	c.stop()
	result := wait(t, done)
	if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep {
		t.Fatalf("result = %+v", result)
	}
	if got := evidence(t, spec, result); !equal(commands(got), []string{"ForceRestart proven", "ForceOff unproven"}) {
		t.Fatalf("evidence = %v", commands(got))
	}
	if sent := w.bmc.sent(); !equal(sent, []string{"ForceRestart", "ForceOff"}) {
		t.Fatalf("the BMC received %v", sent)
	}
}

func TestIdentityChangeIsRefusedBeforeACommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*world)
		reason string
	}{
		{name: "another system", change: func(w *world) { w.bmc.set(func(b *bmc) { b.uuid = otherUUID }) }, reason: custody.ReasonDeviceIdentityMismatch},
		{name: "approved key changed", change: func(w *world) {
			w.credentials.mu.Lock()
			w.credentials.pin = strings.Repeat("0", 64)
			w.credentials.mu.Unlock()
		}, reason: site.ReasonPublicKeyMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			public, private := keys(t)
			spec := spec(ops.ProfilePower, public)
			assignment := w.assignment(spec, time.Minute)
			done := w.start(assignment)
			c := w.connect(private, w.connection(spec, assignment))
			if status, body := c.reset("ForceOff"); status != http.StatusNoContent {
				t.Fatalf("force off: %d %s", status, body)
			}
			tc.change(w)
			if status, body := c.reset("On"); status != http.StatusServiceUnavailable {
				t.Fatalf("a command after the change was answered %d %s", status, body)
			}
			c.closed()
			result := wait(t, done)
			if result.Phase != ops.PhaseFailed || result.Reason != tc.reason {
				t.Fatalf("result = %+v", result)
			}
			// The command sent before the change stays in the evidence.
			if got := evidence(t, spec, result); !equal(commands(got), []string{"ForceOff proven"}) {
				t.Fatalf("evidence = %v", commands(got))
			}
			if sent := w.bmc.sent(); !equal(sent, []string{"ForceOff"}) {
				t.Fatalf("the BMC received %v", sent)
			}
		})
	}
}

func TestDeadlineEndsTheSession(t *testing.T) {
	w := newWorld(t)
	public, private := keys(t)
	spec := spec(ops.ProfilePower, public)
	assignment := w.assignment(spec, 2*time.Second)
	done := w.start(assignment)
	c := w.connect(private, w.connection(spec, assignment))
	if status, body := c.reset("ForceOff"); status != http.StatusNoContent {
		t.Fatalf("force off: %d %s", status, body)
	}
	c.closed()
	result := wait(t, done)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result = %+v", result)
	}
	if got := evidence(t, spec, result); !equal(commands(got), []string{"ForceOff proven"}) {
		t.Fatalf("evidence = %v", commands(got))
	}
}

func TestObserveProfileRefusesCommands(t *testing.T) {
	w := newWorld(t)
	public, private := keys(t)
	spec := spec(ops.ProfileObserve, public)
	assignment := w.assignment(spec, time.Minute)
	done := w.start(assignment)
	c := w.connect(private, w.connection(spec, assignment))
	if status, body := c.do(http.MethodGet, "/redfish/v1/Systems/1", nil); status != http.StatusOK || !strings.Contains(body, `"PowerState":"On"`) {
		t.Fatalf("read: %d %s", status, body)
	}
	if status, _ := c.reset("ForceOff"); status != http.StatusForbidden {
		t.Fatalf("an Observe session's command was answered %d", status)
	}
	c.stop()
	result := wait(t, done)
	if result.Phase != ops.PhaseSucceeded || len(evidence(t, spec, result).Commands) != 0 || len(w.bmc.sent()) != 0 {
		t.Fatalf("result = %+v, BMC received %v", result, w.bmc.sent())
	}
}

func TestSiteWithoutRelayRefusesBeforeReadingACredential(t *testing.T) {
	public, _ := keys(t)
	session := sessionwork.Session{}
	inputs, _ := json.Marshal(spec(ops.ProfilePower, public))
	if refusal := session.CheckInputs(site.Assignment{Inputs: inputs}); refusal == nil || refusal.Reason != site.ReasonUnsupportedKind {
		t.Fatalf("refusal = %v", refusal)
	}
}

// TestSimulatedBMCServesASession: the simulator site serves a session on its
// simulated server's record, as the standalone and multi-plane runs do.
func TestSimulatedBMCServesASession(t *testing.T) {
	w := newWorld(t)
	store := w.runner.Store
	enrollment := fixture.Enrollment{device: {BMCEndpoint: w.bmc.server.URL, SystemUUID: uuid, BMCPublicKeySHA256: w.bmc.pin(), Disks: []string{"disk-0"}}}
	access := fixture.Access{Enrollment: enrollment}
	bmc := simwork.SessionBMC(store)
	w.runner.Access = access
	w.runner.Kinds[sessionwork.Kind] = sessionwork.Session{Access: access, Relay: w.runner.Kinds[sessionwork.Kind].(sessionwork.Session).Relay,
		Adapt: func(prepared any) (sessionwork.Connection, bool) { return bmc(prepared) },
		Poll:  20 * time.Millisecond, ProveWithin: 2 * time.Second, Retry: 50 * time.Millisecond}
	public, private := keys(t)
	spec := spec(ops.ProfileBoot, public)
	assignment := w.assignment(spec, time.Minute)
	done := w.start(assignment)
	c := w.connect(private, w.connection(spec, assignment))
	if status, body := c.reset("On"); status != http.StatusNoContent {
		t.Fatalf("on: %d %s", status, body)
	}
	if status, body := c.bootOnce("Hdd"); status != http.StatusNoContent {
		t.Fatalf("boot once: %d %s", status, body)
	}
	if status, body := c.reset("ForceRestart"); status != http.StatusNoContent {
		t.Fatalf("restart: %d %s", status, body)
	}
	c.stop()
	result := wait(t, done)
	if result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result = %+v", result)
	}
	if got := evidence(t, spec, result); !equal(commands(got), []string{"On proven", "BootOnceHdd proven", "ForceRestart proven"}) {
		t.Fatalf("evidence = %v", commands(got))
	}
	if server, _ := simwork.ReadServer(store, device); server.Power != "On" || server.BootOnce != "" {
		t.Fatalf("simulated server = %+v", server)
	}
	if len(w.bmc.sent()) != 0 {
		t.Fatal("the simulator session reached the Redfish BMC")
	}
}

// relayUnavailableAfterRefusal lets the real relay refuse its token, then
// makes every later registration fail before it reaches the relay.
type relayUnavailableAfterRefusal struct {
	relay.Listener
	mu      sync.Mutex
	refused bool
}

func (r *relayUnavailableAfterRefusal) Listen(ctx context.Context, routeID string) (relay.Route, error) {
	r.mu.Lock()
	refused := r.refused
	r.mu.Unlock()
	if refused {
		return nil, errors.New("the relay is unavailable after its refusal")
	}
	route, err := r.Listener.Listen(ctx, routeID)
	var refusal *relay.RefusedError
	if errors.As(err, &refusal) {
		r.mu.Lock()
		r.refused = true
		r.mu.Unlock()
	}
	return route, err
}

// TestRelayRefusalIsLogged: a site whose relay refuses its token ends the
// session, and the site's log says why. The status keeps fixed words.
func TestRelayRefusalIsLogged(t *testing.T) {
	w := newWorld(t)
	var logged bytes.Buffer
	w.runner.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	wrong := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(wrong, []byte("synthetic-wrong-token-0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	listen, err := sessionwork.RelayConfig{
		Address: w.relayAddr, CAFile: w.caFile, Site: siteName,
		TokenFile: wrong, Endpoint: "https://relay.example.invalid",
	}.Listener()
	if err != nil {
		t.Fatal(err)
	}
	session := w.runner.Kinds[sessionwork.Kind].(sessionwork.Session)
	session.Relay = &relayUnavailableAfterRefusal{Listener: listen}
	w.runner.Kinds[sessionwork.Kind] = session
	public, _ := keys(t)
	result := wait(t, w.start(w.assignment(spec(ops.ProfilePower, public), 5*time.Second)))
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "never held") || strings.Contains(result.Message, "relay refused") {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(logged.String(), "relay refused") {
		t.Fatalf("the site log does not say why: %s", logged.String())
	}
}
