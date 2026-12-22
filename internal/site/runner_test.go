package site

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

const (
	testUUID   = "00000000-0000-4000-8000-000000000001"
	otherUUID  = "00000000-0000-4000-8000-000000000002"
	testDevice = "default/server-example-001"
	testMAC    = "02:00:00:00:00:01"
)

// bmc is a TLS Redfish stub that records every request it receives.
type bmc struct {
	mu   sync.Mutex
	uuid string
	// bootTargets defaults to Pxe and Hdd.
	bootTargets []string
	requests    []string
	server      *httptest.Server
}

// newBMC serves a Redfish stub over TLS with its own freshly generated key.
// httptest's default certificate is shared by every test server, so each BMC
// gets its own.
func newBMC(t *testing.T, uuid string) *bmc {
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
	b := &bmc{uuid: uuid}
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

func (b *bmc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	b.requests = append(b.requests, r.Method+" "+r.URL.Path)
	uuid := b.uuid
	targets := b.bootTargets
	if targets == nil {
		targets = []string{"Pxe", "Hdd"}
	}
	b.mu.Unlock()
	path := "/redfish/v1/Systems/A"
	docs := map[string]any{
		"/redfish/v1/":        map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}},
		"/redfish/v1/Systems": map[string]any{"Members": []any{map[string]string{"@odata.id": path}}},
		path: map[string]any{"@odata.id": path, "Id": "A", "UUID": uuid, "PowerState": "Off",
			"Boot":    map[string]any{"BootSourceOverrideEnabled": "Disabled", "BootSourceOverrideTarget": "None", "BootSourceOverrideTarget@Redfish.AllowableValues": targets},
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": path + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On", "ForceOff"}}}},
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	doc, ok := docs[strings.TrimSuffix(r.URL.Path, "/")]
	if r.URL.Path == "/redfish/v1/" {
		doc, ok = docs["/redfish/v1/"]
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(doc)
}

func (b *bmc) count(filter func(string) bool) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, request := range b.requests {
		if filter(request) {
			n++
		}
	}
	return n
}

func notGet(request string) bool { return !strings.HasPrefix(request, "GET ") }
func any_(string) bool           { return true }

type fixedCredentials struct {
	credential bmcdiscovery.Credential
	found      bool
}

func (f fixedCredentials) Lookup(context.Context, string) (bmcdiscovery.Credential, bool, error) {
	return f.credential, f.found, nil
}

// fakeKind journals one step per entry of steps and records each send.
type fakeKind struct {
	steps []string
	runs  atomic.Int32
	sends atomic.Int32
	// fail is what a blocked send returns once unblocked.
	fail error
	// idempotent marks every step safe to send again.
	idempotent bool
	block      chan struct{}
	observe    func(context.Context, json.RawMessage) (bool, error)
	check      func(*Work)
	// stuck makes a blocked step ignore cancellation, as a worker that does
	// not stop would.
	stuck bool
}

func (k *fakeKind) Check(_ context.Context, work *Work) *custody.Refusal {
	if k.check != nil {
		k.check(work)
	}
	return nil
}

func (k *fakeKind) Run(ctx context.Context, work *Work) (any, error) {
	k.runs.Add(1)
	for _, step := range k.steps {
		err := work.Step(ctx, Step{Name: step, Payload: map[string]string{"step": step}, Send: func(ctx context.Context) error {
			k.sends.Add(1)
			if k.block != nil {
				if k.stuck {
					<-k.block
					return nil
				}
				select {
				case <-k.block:
					return k.fail
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			}
			return nil
		}, Observe: k.observe, Idempotent: k.idempotent})
		if err != nil {
			return nil, err
		}
	}
	return ops.InstallationEvidence{Steps: []ops.StepEvidence{{Name: "done"}}}, nil
}

type fixture struct {
	runner *Runner
	bmc    *bmc
	kind   *fakeKind
}

func newFixture(t *testing.T, uuid string) *fixture {
	t.Helper()
	store := newStore(t)
	b := newBMC(t, uuid)
	kind := &fakeKind{steps: []string{"power-off", "boot"}}
	runner := &Runner{
		Site: "site-example-a", Store: store, Results: NewResults(store), Begun: &ProcessBeginnings{},
		Access: &RedfishAccess{
			Credentials: fixedCredentials{credential: bmcdiscovery.Credential{Username: "operator", Password: "synthetic-secret", Pin: b.pin()}, found: true},
			Targets:     StaticTargets{testDevice: {Device: "server-example-001", Endpoint: b.server.URL, SystemID: "A", SystemUUID: testUUID}},
		},
		Kinds: map[string]Kind{"DeviceInstallation": kind},
		Poll:  10 * time.Millisecond,
	}
	return &fixture{runner: runner, bmc: b, kind: kind}
}

func (f *fixture) access() *RedfishAccess { return f.runner.Access.(*RedfishAccess) }

func testKey(fence int64, uid string) string {
	return custody.OperationKey(ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-example-install-" + uid}, fence)
}

func (f *fixture) assignment(fence int64, uid string) Assignment {
	inputs := json.RawMessage(`{"image":"debian-12"}`)
	sum := sha256.Sum256(inputs)
	return Assignment{
		Device:      testDevice,
		Operation:   ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-example-install-" + uid},
		Fence:       fence,
		AdmittedAt:  time.Now(),
		Deadline:    time.Now().Add(time.Minute),
		Snapshot:    ops.DeviceSnapshot{BMCEndpoint: f.bmc.server.URL, SystemUUID: testUUID, BootMACAddress: testMAC, BMCPublicKeySHA256: f.bmc.pin()},
		InputDigest: "sha256:" + hex.EncodeToString(sum[:]),
		Inputs:      inputs,
	}
}

func TestRunSucceedsWithFencedTypedEvidence(t *testing.T) {
	f := newFixture(t, testUUID)
	result, err := f.runner.Run(context.Background(), f.assignment(3, "op-1"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || result.Fence != 3 || result.Site != "site-example-a" || result.Device != "server-example-001" || f.kind.sends.Load() != 2 {
		t.Fatalf("result = %+v, sends %d", result, f.kind.sends.Load())
	}
	var evidence ops.InstallationEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil || len(evidence.Steps) != 1 {
		t.Fatalf("evidence = %s", result.Evidence)
	}
	journal, _ := f.runner.Store.Journal(testDevice)
	if len(journal) != 2 || journal[0].State != StepDone || journal[1].State != StepDone {
		t.Fatalf("journal = %+v", journal)
	}
}

// TestPinMismatchSendsNothing proves that a BMC presenting another key gets
// no request at all: the handshake is aborted before any request is written,
// so no credential reaches it.
func TestPinMismatchSendsNothing(t *testing.T) {
	f := newFixture(t, testUUID)
	impostor := newBMC(t, testUUID)
	// Enrollment and the snapshot name the impostor's endpoint, while the
	// approved pin and the snapshot's key are the real BMC's.
	f.access().Targets = StaticTargets{testDevice: {Endpoint: impostor.server.URL, SystemID: "A", SystemUUID: testUUID}}
	assignment := f.assignment(1, "op-pin")
	assignment.Snapshot.BMCEndpoint = impostor.server.URL
	result, err := f.runner.Run(context.Background(), assignment)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonPublicKeyMismatch {
		t.Fatalf("result = %+v", result)
	}
	if n := impostor.count(any_); n != 0 {
		t.Fatalf("the impostor BMC received %d requests", n)
	}
	if f.kind.sends.Load() != 0 {
		t.Fatal("the kind sent a step")
	}
	// An approved pin that differs from the key discovery recorded is
	// refused before any connection.
	g := newFixture(t, testUUID)
	stale := g.assignment(1, "op-stale-key")
	stale.Snapshot.BMCPublicKeySHA256 = strings.Repeat("0", 64)
	result, _ = g.runner.Run(context.Background(), stale)
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonPublicKeyMismatch || g.bmc.count(any_) != 0 {
		t.Fatalf("result = %+v, requests %d", result, g.bmc.count(any_))
	}
}

// TestIdentityMismatchSendsNothing proves a BMC reporting another system is
// read but never changed.
func TestIdentityMismatchSendsNothing(t *testing.T) {
	f := newFixture(t, otherUUID)
	result, err := f.runner.Run(context.Background(), f.assignment(1, "op-identity"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonDeviceIdentityMismatch {
		t.Fatalf("result = %+v", result)
	}
	if n := f.bmc.count(notGet); n != 0 || f.kind.sends.Load() != 0 {
		t.Fatalf("%d changing requests and %d steps reached the BMC", n, f.kind.sends.Load())
	}
	// Enrollment that disagrees with the snapshot is refused before the BMC
	// is contacted.
	g := newFixture(t, testUUID)
	moved := g.assignment(1, "op-moved")
	moved.Snapshot.BMCEndpoint = "https://192.0.2.99:443"
	result, _ = g.runner.Run(context.Background(), moved)
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonDeviceIdentityMismatch || g.bmc.count(any_) != 0 {
		t.Fatalf("result = %+v, requests %d", result, g.bmc.count(any_))
	}
}

func TestPreEffectRefusalsSendNothing(t *testing.T) {
	cases := map[string]func(*fixture, *Assignment){
		ReasonCredentialMissing: func(f *fixture, _ *Assignment) { f.access().Credentials = fixedCredentials{} },
		ReasonPinNotApproved: func(f *fixture, _ *Assignment) {
			f.access().Credentials = fixedCredentials{credential: bmcdiscovery.Credential{Username: "operator", Password: "synthetic-secret"}, found: true}
		},
		ReasonInputMismatch:   func(_ *fixture, a *Assignment) { a.Inputs = json.RawMessage(`{"image":"other"}`) },
		ReasonNotEnrolled:     func(f *fixture, _ *Assignment) { f.access().Targets = StaticTargets{} },
		ReasonUnsupportedKind: func(_ *fixture, a *Assignment) { a.Operation.Kind = "DeviceTestUnknown" },
	}
	for reason, mutate := range cases {
		t.Run(reason, func(t *testing.T) {
			f := newFixture(t, testUUID)
			assignment := f.assignment(1, "op-"+reason)
			mutate(f, &assignment)
			result, err := f.runner.Run(context.Background(), assignment)
			if err != nil {
				t.Fatal(err)
			}
			if result.Phase != ops.PhaseFailed || result.Reason != reason || f.bmc.count(notGet) != 0 || f.kind.sends.Load() != 0 {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestAStaleAssignmentIsRefusedAndStoresNothing(t *testing.T) {
	f := newFixture(t, testUUID)
	if err := f.runner.Store.Raise(testDevice, 9); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.Run(context.Background(), f.assignment(8, "op-old")); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale assignment: %v", err)
	}
	if pending, _ := f.runner.Results.Pending(); len(pending) != 0 || f.bmc.count(any_) != 0 {
		t.Fatal("a stale assignment stored a result or reached the BMC")
	}
}

// TestANewerFenceStopsTheOlderWorker runs an older worker that blocks inside
// a step, then stores a newer fence. The older worker stops and journals
// nothing more.
func TestANewerFenceStopsTheOlderWorker(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block = make(chan struct{})
	older := make(chan custody.SiteResult, 1)
	go func() {
		result, err := f.runner.Run(context.Background(), f.assignment(1, "op-older"))
		if err != nil {
			t.Error(err)
		}
		older <- result
	}()
	waitFor(t, func() bool { return f.kind.sends.Load() == 1 })
	if err := f.runner.Store.Raise(testDevice, 2); err != nil {
		t.Fatal(err)
	}
	result := <-older
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonSuperseded || result.Fence != 1 {
		t.Fatalf("older result = %+v", result)
	}
	if fence, _ := f.runner.Store.Current(testDevice); fence != 2 {
		t.Fatalf("fence %d", fence)
	}
	// The older worker journaled nothing after the newer fence.
	journal, _ := f.runner.Store.Journal(testDevice)
	if len(journal) != 1 || journal[0].Step != "power-off" || journal[0].State != StepIntended {
		t.Fatalf("journal = %+v", journal)
	}
	if f.kind.sends.Load() != 1 {
		t.Fatalf("%d sends", f.kind.sends.Load())
	}
}

func TestAWorkerStopsAtItsDeadline(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block = make(chan struct{})
	assignment := f.assignment(1, "op-deadline")
	assignment.Deadline = time.Now().Add(300 * time.Millisecond)
	result, err := f.runner.Run(context.Background(), assignment)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonDeadline {
		t.Fatalf("result = %+v", result)
	}
	if time.Now().After(assignment.Deadline.Add(time.Second)) {
		t.Fatal("the worker ran past its deadline")
	}
}

func TestAReplayedStepIsObservedNotSentAgain(t *testing.T) {
	f := newFixture(t, testUUID)
	assignment := f.assignment(1, "op-replay")
	// A previous worker journaled the first step and crashed.
	if err := f.runner.Store.Raise(testDevice, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.Store.Intend(testDevice, 1, testKey(1, "op-replay"), "power-off"); err != nil {
		t.Fatal(err)
	}
	var observed atomic.Int32
	f.kind.observe = func(_ context.Context, payload json.RawMessage) (bool, error) {
		observed.Add(1)
		// A step journaled by an earlier worker carries no payload here.
		return payload == nil, nil
	}
	result, err := f.runner.Run(context.Background(), assignment)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || observed.Load() != 1 || f.kind.sends.Load() != 1 {
		t.Fatalf("result %+v, observed %d, sent %d", result, observed.Load(), f.kind.sends.Load())
	}
	// An observation that cannot prove the step fails the operation.
	g := newFixture(t, testUUID)
	if err := g.runner.Store.Raise(testDevice, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := g.runner.Store.Intend(testDevice, 1, testKey(1, "op-replay"), "power-off"); err != nil {
		t.Fatal(err)
	}
	g.kind.observe = func(context.Context, json.RawMessage) (bool, error) { return false, nil }
	result, _ = g.runner.Run(context.Background(), g.assignment(1, "op-replay"))
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonStep || g.kind.sends.Load() != 0 {
		t.Fatalf("result %+v, sent %d", result, g.kind.sends.Load())
	}
}

func TestResultsAreDeletedOnceTheCoordinatorAnswers(t *testing.T) {
	f := newFixture(t, testUUID)
	for index, uid := range []string{"op-a", "op-b", "op-c"} {
		if _, err := f.runner.Run(context.Background(), f.assignment(int64(index+1), uid)); err != nil {
			t.Fatal(err)
		}
	}
	answers := map[string]error{"alloc-example-install-op-a": nil, "alloc-example-install-op-b": custody.ErrStaleFence, "alloc-example-install-op-c": errors.New("coordinator unreachable")}
	err := f.runner.Results.Deliver(context.Background(), func(_ context.Context, result custody.SiteResult) error {
		return answers[result.Operation.Name]
	})
	if err == nil {
		t.Fatal("the failed delivery was not reported")
	}
	pending, _ := f.runner.Results.Pending()
	if len(pending) != 1 || pending[0].Result.Operation.Name != "alloc-example-install-op-c" {
		t.Fatalf("pending = %+v", pending)
	}
}

func TestAssignmentValidation(t *testing.T) {
	f := newFixture(t, testUUID)
	valid := f.assignment(1, "op")
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Assignment){
		"device":   func(a *Assignment) { a.Device = "server-example-001" },
		"nested":   func(a *Assignment) { a.Device = "default/a/b" },
		"name":     func(a *Assignment) { a.Operation.Name = "" },
		"fence":    func(a *Assignment) { a.Fence = 0 },
		"deadline": func(a *Assignment) { a.Deadline = time.Time{} },
		"inputs":   func(a *Assignment) { a.Inputs = make(json.RawMessage, custody.MaxAssignmentInputs+1) },
		"snapshot": func(a *Assignment) { a.Snapshot.BMCPublicKeySHA256 = "" },
	} {
		assignment := valid
		mutate(&assignment)
		if assignment.Validate() == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestAResumedWorkerThatCannotReachTheBMCFails proves that a refusal after
// an earlier run journaled steps ends the operation Failed with the
// refusal's reason.
func TestAResumedWorkerThatCannotReachTheBMCFails(t *testing.T) {
	f := newFixture(t, testUUID)
	if err := f.runner.Store.Raise(testDevice, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.Store.Intend(testDevice, 1, testKey(1, "op-resumed"), "power-off"); err != nil {
		t.Fatal(err)
	}
	f.access().Credentials = fixedCredentials{}
	result, err := f.runner.Run(context.Background(), f.assignment(1, "op-resumed"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonCredentialMissing {
		t.Fatalf("result = %+v", result)
	}
}

// orderedBeginnings is a begun record that notes how many sends the kind had
// made when each record was confirmed, and can fail.
type orderedBeginnings struct {
	ProcessBeginnings
	kind       *fakeKind
	sendsAt    []int32
	read, fail error
}

func (b *orderedBeginnings) Began(ctx context.Context, assignment Assignment) (bool, error) {
	if b.read != nil {
		return false, b.read
	}
	return b.ProcessBeginnings.Began(ctx, assignment)
}

func (b *orderedBeginnings) Begin(ctx context.Context, assignment Assignment) error {
	if b.fail != nil {
		return b.fail
	}
	b.sendsAt = append(b.sendsAt, b.kind.sends.Load())
	return b.ProcessBeginnings.Begin(ctx, assignment)
}

// TestTheBegunRecordIsConfirmedBeforeTheFirstEffect: the runner writes the
// record before the kind runs, so before anything is sent, and a worker
// whose record cannot be read or confirmed sends nothing and stores no
// result, so it is started again.
func TestTheBegunRecordIsConfirmedBeforeTheFirstEffect(t *testing.T) {
	f := newFixture(t, testUUID)
	begun := &orderedBeginnings{kind: f.kind}
	f.runner.Begun = begun
	assignment := f.assignment(1, "op-begun")
	if result, err := f.runner.Run(context.Background(), assignment); err != nil || result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if len(begun.sendsAt) != 1 || begun.sendsAt[0] != 0 || f.kind.sends.Load() != 2 {
		t.Fatalf("the record was confirmed after %v sends of %d", begun.sendsAt, f.kind.sends.Load())
	}
	if began, _ := begun.Began(context.Background(), assignment); !began {
		t.Fatal("no record was kept")
	}
	for name, configure := range map[string]func(*orderedBeginnings){
		"the write is not confirmed": func(b *orderedBeginnings) { b.fail = errors.New("the API server did not answer") },
		"the record cannot be read":  func(b *orderedBeginnings) { b.read = errors.New("the API server did not answer") },
	} {
		t.Run(name, func(t *testing.T) {
			g := newFixture(t, testUUID)
			failing := &orderedBeginnings{kind: g.kind}
			configure(failing)
			g.runner.Begun = failing
			assignment := g.assignment(1, "op-unconfirmed")
			if result, err := g.runner.Run(context.Background(), assignment); err == nil {
				t.Fatalf("the worker went on: %+v", result)
			}
			if g.kind.runs.Load() != 0 || g.kind.sends.Load() != 0 || g.bmc.count(notGet) != 0 {
				t.Fatalf("%d runs, %d sends, %d writes to the BMC", g.kind.runs.Load(), g.kind.sends.Load(), g.bmc.count(notGet))
			}
			if _, found, _ := g.runner.Results.Get(testDevice, assignment.Operation, assignment.Fence); found {
				t.Fatal("a result was stored")
			}
			// Once the record can be written the same assignment runs.
			failing.fail, failing.read = nil, nil
			if result, err := g.runner.Run(context.Background(), assignment); err != nil || result.Phase != ops.PhaseSucceeded {
				t.Fatalf("result = %+v, %v", result, err)
			}
		})
	}
	// A runner with no record at all runs nothing.
	h := newFixture(t, testUUID)
	h.runner.Begun = nil
	if _, err := h.runner.Run(context.Background(), h.assignment(1, "op-no-record")); err == nil || h.kind.runs.Load() != 0 {
		t.Fatalf("err = %v, %d runs", err, h.kind.runs.Load())
	}
}

// TestANeverBegunAssignmentRunsHoweverOld: an assignment with no begun
// record was begun by no site process, so nothing ran. Inside its deadline
// it runs, however long ago it was admitted, as one created while the site
// was draining must. Past its deadline it ends as nothing ran, with nothing
// read from or sent to the server.
func TestANeverBegunAssignmentRunsHoweverOld(t *testing.T) {
	for _, recoverable := range []bool{false, true} {
		f := newFixture(t, testUUID)
		kind := &recoveringKind{fakeKind: f.kind}
		if recoverable {
			f.runner.Kinds["DeviceInstallation"] = kind
		}
		old := f.assignment(1, "op-old")
		old.AdmittedAt, old.Deadline = time.Now().Add(-6*time.Hour), time.Now().Add(time.Hour)
		result, err := f.runner.Run(context.Background(), old)
		if err != nil || result.Phase != ops.PhaseSucceeded || f.kind.sends.Load() != 2 || kind.recovers.Load() != 0 {
			t.Fatalf("recoverable %t: result = %+v, %v, %d sends, %d recoveries", recoverable, result, err, f.kind.sends.Load(), kind.recovers.Load())
		}

		g := newFixture(t, testUUID)
		kind = &recoveringKind{fakeKind: g.kind}
		if recoverable {
			g.runner.Kinds["DeviceInstallation"] = kind
		}
		expired := g.assignment(1, "op-expired")
		expired.AdmittedAt, expired.Deadline = time.Now().Add(-6*time.Hour), time.Now().Add(-time.Second)
		result, err = g.runner.Run(context.Background(), expired)
		if err != nil {
			t.Fatal(err)
		}
		if result.Phase != ops.PhaseFailed || result.Reason != ReasonStale || !strings.Contains(result.Message, "before any site process began it") {
			t.Fatalf("recoverable %t: result = %+v", recoverable, result)
		}
		if g.bmc.count(any_) != 0 || g.kind.runs.Load() != 0 || kind.recovers.Load() != 0 {
			t.Fatalf("recoverable %t: %d BMC requests, %d runs, %d recoveries", recoverable, g.bmc.count(any_), g.kind.runs.Load(), kind.recovers.Load())
		}
		if began, _ := g.runner.Begun.Began(context.Background(), expired); began {
			t.Fatal("an assignment that never ran was recorded as begun")
		}
	}
}

// TestAStoppedRunResumesWhateverTheRecordSays: a run stopped in this process
// left its journal, so the runner resumes it without asking the record.
func TestAStoppedRunResumesWhateverTheRecordSays(t *testing.T) {
	g := newFixture(t, testUUID)
	g.runner.Kinds["DeviceInstallation"] = &recoveringKind{fakeKind: g.kind}
	resumed := g.assignment(1, "op-resume-late")
	resumed.AdmittedAt = time.Now().Add(-time.Hour)
	if err := g.runner.Begun.Begin(context.Background(), resumed); err != nil {
		t.Fatal(err)
	}
	if err := g.runner.Store.Raise(testDevice, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := g.runner.Store.Intend(testDevice, 1, testKey(1, "op-resume-late"), "power-off"); err != nil {
		t.Fatal(err)
	}
	g.kind.observe = func(context.Context, json.RawMessage) (bool, error) { return true, nil }
	if result, _ := g.runner.Run(context.Background(), resumed); result.Phase != ops.PhaseSucceeded {
		t.Fatalf("resumed result = %+v", result)
	}
}

// TestABegunKindThatMayRunTwiceRunsAgain: a kind that is not a Recoverer is
// written to run again from its first step, and does when an earlier site
// process began it and lost its journal.
func TestABegunKindThatMayRunTwiceRunsAgain(t *testing.T) {
	f := newFixture(t, testUUID)
	assignment := f.assignment(1, "op-again")
	if err := f.runner.Begun.Begin(context.Background(), assignment); err != nil {
		t.Fatal(err)
	}
	if result, err := f.runner.Run(context.Background(), assignment); err != nil || result.Phase != ops.PhaseSucceeded || f.kind.sends.Load() != 2 {
		t.Fatalf("result = %+v, %v, %d sends", result, err, f.kind.sends.Load())
	}
}

// TestRunWaitsForItsFenceWatcher proves the fence watcher has stopped, while
// the worker still holds the run lock, by the time Run returns. A watcher
// that outlives Run reads the store, which recreates the Device's directory
// and lock file, after the worker is gone.
func TestRunWaitsForItsFenceWatcher(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fixture, *Assignment)
		phase ops.Phase
	}{
		{name: "succeeded", phase: ops.PhaseSucceeded},
		{name: "recovered", phase: ops.PhaseFailed, setup: func(f *fixture, a *Assignment) {
			f.runner.Kinds["DeviceInstallation"] = &recoveringKind{fakeKind: f.kind}
			if err := f.runner.Begun.Begin(context.Background(), *a); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, testUUID)
			assignment := f.assignment(1, "op-watched")
			if tc.setup != nil {
				tc.setup(f, &assignment)
			}
			var stopped, unlocked atomic.Bool
			f.runner.watchStopped = func() {
				if lock := f.runner.Store.tryRunLock(testDevice, "test"); lock != nil {
					unlocked.Store(true)
					lock.release()
				}
				stopped.Store(true)
			}
			result, err := f.runner.Run(context.Background(), assignment)
			if err != nil || result.Phase != tc.phase {
				t.Fatalf("result = %+v, %v", result, err)
			}
			if !stopped.Load() || unlocked.Load() {
				t.Fatalf("Run returned with its fence watcher running (stopped=%v) or the run lock released first (%v)", stopped.Load(), unlocked.Load())
			}
		})
	}
}

func TestAStepPayloadIsJournaledAndReadBack(t *testing.T) {
	store := newStore(t)
	if err := store.Raise(testDevice, 1); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"powerBefore":"Off"}`)
	if _, _, err := store.IntendWithPayload(testDevice, 1, "op", "reset", payload); err != nil {
		t.Fatal(err)
	}
	_, recorded, err := store.IntendWithPayload(testDevice, 1, "op", "reset", json.RawMessage(`{"powerBefore":"changed"}`))
	if !errors.Is(err, ErrStepReplayed) || string(recorded) != string(payload) {
		t.Fatalf("replay = %s %v", recorded, err)
	}
	if _, _, err := store.IntendWithPayload(testDevice, 1, "op", "too-big", make(json.RawMessage, maxPayload+1)); err == nil {
		t.Fatal("an oversized payload was journaled")
	}
}

// TestIdentityIsSeparateFromInstallCapabilities proves the framework checks
// only the pin and the System, so a kind that needs no network boot, such as
// power, runs on a System that offers no boot override.
func TestIdentityIsSeparateFromInstallCapabilities(t *testing.T) {
	f := newFixture(t, testUUID)
	f.bmc.mu.Lock()
	f.bmc.bootTargets = []string{}
	f.bmc.mu.Unlock()
	var system redfish.System
	f.kind.check = func(work *Work) {
		if connection, ok := work.Connection.(*RedfishConnection); ok {
			system = connection.System
		}
	}
	result, err := f.runner.Run(context.Background(), f.assignment(1, "op-power-like"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseSucceeded || system.UUID != testUUID || len(system.BootTargets) != 0 {
		t.Fatalf("result = %+v, system = %+v", result, system)
	}
}

// TestARedeliveryWhileTheSameOperationRunsStoresNothing reproduces a rolling
// restart that overlaps two workers for one assignment. The second cannot get
// the run lock and leaves the result to the first, which has sent a step.
func TestARedeliveryWhileTheSameOperationRunsStoresNothing(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block = make(chan struct{})
	first := make(chan custody.SiteResult, 1)
	go func() {
		result, err := f.runner.Run(context.Background(), f.assignment(1, "op-same"))
		if err != nil {
			t.Error(err)
		}
		first <- result
	}()
	waitFor(t, func() bool { return f.kind.sends.Load() == 1 })
	again := f.assignment(1, "op-same")
	again.Deadline = time.Now().Add(200 * time.Millisecond)
	if _, err := f.runner.Run(context.Background(), again); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("redelivery: %v", err)
	}
	if _, found, _ := f.runner.Results.Get(testDevice, ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-example-install-op-same"}, 1); found {
		t.Fatal("the redelivery stored a result while the first worker ran")
	}
	close(f.kind.block)
	if result := <-first; result.Phase != ops.PhaseSucceeded {
		t.Fatalf("first worker = %+v", result)
	}
}

// TestACopyWaitingForTheLockReturnsTheStoredResult covers a same-fence
// redelivery that waits for the run lock while the first worker runs. The
// first worker's send fails and it stores Failed. The copy then takes
// the lock and must return that result, not resume from the journal: its
// step is safe to send again, so running would send to the server a second
// time after the outcome was recorded.
func TestACopyWaitingForTheLockReturnsTheStoredResult(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block, f.kind.fail, f.kind.idempotent = make(chan struct{}), errors.New("the BMC dropped the request"), true
	first := make(chan custody.SiteResult, 1)
	go func() {
		result, err := f.runner.Run(context.Background(), f.assignment(1, "op-same"))
		if err != nil {
			t.Error(err)
		}
		first <- result
	}()
	waitFor(t, func() bool { return f.kind.sends.Load() == 1 })
	waiting := make(chan struct{}, 1)
	f.runner.waiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	copied := make(chan custody.SiteResult, 1)
	go func() {
		result, err := f.runner.Run(context.Background(), f.assignment(1, "op-same"))
		if err != nil {
			t.Error(err)
		}
		copied <- result
	}()
	<-waiting
	close(f.kind.block)
	stored := <-first
	if stored.Phase != ops.PhaseFailed {
		t.Fatalf("first worker = %+v", stored)
	}
	if result := <-copied; result.Phase != stored.Phase || result.Reason != stored.Reason || result.Message != stored.Message {
		t.Fatalf("copy = %+v, want the stored %+v", result, stored)
	}
	if runs, sends := f.kind.runs.Load(), f.kind.sends.Load(); runs != 1 || sends != 1 {
		t.Fatalf("runs = %d, sends = %d, want one run and one send", runs, sends)
	}
}

// TestANewerAssignmentThatCannotStopTheOlderWorkerSendsNothing covers an
// older worker that does not stop: the newer assignment sent nothing, so it
// ends Failed.
func TestANewerAssignmentThatCannotStopTheOlderWorkerSendsNothing(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block, f.kind.stuck = make(chan struct{}), true
	done := make(chan struct{})
	defer func() { close(f.kind.block); <-done }()
	go func() { defer close(done); _, _ = f.runner.Run(context.Background(), f.assignment(1, "op-stuck")) }()
	waitFor(t, func() bool { return f.kind.sends.Load() == 1 })
	newer := f.assignment(2, "op-newer")
	newer.Deadline = time.Now().Add(300 * time.Millisecond)
	result, err := f.runner.Run(context.Background(), newer)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonWorkerRunning || f.kind.sends.Load() != 1 {
		t.Fatalf("result = %+v", result)
	}
}

// TestAStoredResultSurvivesARedelivery proves a success still waiting for
// delivery is never replaced by a redelivered assignment's refusal.
func TestAStoredResultSurvivesARedelivery(t *testing.T) {
	f := newFixture(t, testUUID)
	first, err := f.runner.Run(context.Background(), f.assignment(1, "op-kept"))
	if err != nil || first.Phase != ops.PhaseSucceeded {
		t.Fatalf("first = %+v %v", first, err)
	}
	// A redelivery returns the stored result without running again.
	again, err := f.runner.Run(context.Background(), f.assignment(1, "op-kept"))
	if err != nil || again.Phase != ops.PhaseSucceeded || f.kind.sends.Load() != 2 {
		t.Fatalf("redelivered = %+v %v, sends %d", again, err, f.kind.sends.Load())
	}
	f.access().Credentials = fixedCredentials{}
	again, err = f.runner.Run(context.Background(), f.assignment(1, "op-kept"))
	if err != nil || again.Phase != ops.PhaseSucceeded || f.kind.sends.Load() != 2 {
		t.Fatalf("redelivered = %+v %v, sends %d", again, err, f.kind.sends.Load())
	}
	// Put keeps the first result even when called again directly.
	stored, err := f.runner.Results.Put(testDevice, custody.SiteResult{Operation: first.Operation, Fence: 1, Phase: ops.PhaseFailed})
	if err != nil || stored.Phase != ops.PhaseSucceeded {
		t.Fatalf("stored = %+v %v", stored, err)
	}
}

func TestAWorkerStoppedFromOutsideStoresNoResult(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitFor(t, func() bool { return f.kind.sends.Load() == 1 })
		cancel()
	}()
	if _, err := f.runner.Run(ctx, f.assignment(1, "op-shutdown")); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown: %v", err)
	}
	if _, found, _ := f.runner.Results.Get(testDevice, ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-example-install-op-shutdown"}, 1); found {
		t.Fatal("a worker shut down from outside stored a result")
	}
}

func TestAShutdownWhileWaitingForTheRunLockStoresNothing(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block, f.kind.stuck = make(chan struct{}), true
	done := make(chan struct{})
	defer func() { close(f.kind.block); <-done }()
	go func() { defer close(done); _, _ = f.runner.Run(context.Background(), f.assignment(1, "op-holder")) }()
	waitFor(t, func() bool { return f.kind.sends.Load() == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := f.runner.Run(ctx, f.assignment(2, "op-waiting")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown while waiting: %v", err)
	}
	if _, found, _ := f.runner.Results.Get(testDevice, ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-example-install-op-waiting"}, 2); found {
		t.Fatal("a worker shut down while waiting stored a result")
	}
}

func TestAFenceRaisedBetweenJournalAndSendStopsTheStep(t *testing.T) {
	f := newFixture(t, testUUID)
	beforeSend = func() {
		_ = f.runner.Store.Raise(testDevice, 2)
	}
	defer func() { beforeSend = nil }()
	result, err := f.runner.Run(context.Background(), f.assignment(1, "op-raced"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonSuperseded || f.kind.sends.Load() != 0 {
		t.Fatalf("result = %+v, sends %d", result, f.kind.sends.Load())
	}
}

func TestAShutdownDuringTheChecksStoresNothing(t *testing.T) {
	f := newFixture(t, testUUID)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The shutdown arrives while the framework looks up the credential, so
	// the lookup's refusal must not be stored.
	f.access().Credentials = cancellingCredentials{cancel: cancel}
	if _, err := f.runner.Run(ctx, f.assignment(1, "op-checks")); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown during checks: %v", err)
	}
	if _, found, _ := f.runner.Results.Get(testDevice, ops.OperationReference{Kind: "DeviceInstallation", Name: "alloc-example-install-op-checks"}, 1); found {
		t.Fatal("a worker shut down during its checks stored a result")
	}
}

// cancellingCredentials cancels the worker's context, as a shutdown would,
// and then reports no credential.
type cancellingCredentials struct{ cancel context.CancelFunc }

func (c cancellingCredentials) Lookup(context.Context, string) (bmcdiscovery.Credential, bool, error) {
	c.cancel()
	return bmcdiscovery.Credential{}, false, nil
}

func TestSanitizeKeepsANamedCauseAndHidesItsDetail(t *testing.T) {
	detail := errors.New("PATCH https://192.0.2.10/redfish/v1/Systems/1: 500 {\"error\":\"body\"}")
	err := fmt.Errorf("worker: %w", &Cause{Message: "the restore was sent and could not be proven", Err: detail})
	if got := sanitize(err); got != "the restore was sent and could not be proven" {
		t.Fatalf("message %q", got)
	}
	if got := sanitize(detail); got != "the worker stopped before the operation finished" {
		t.Fatalf("an unnamed error reached the status: %q", got)
	}
	if got := sanitize(&Cause{Message: "m", Err: errSuperseded}); got != errSuperseded.Error() {
		t.Fatalf("a superseded worker reported %q", got)
	}
}

// TestAFailingKindIsLoggedWithItsErrorAndStoredSanitized proves that the
// site logs the error behind a Failed result once, while the stored message
// stays free of it.
func TestAFailingKindIsLoggedWithItsErrorAndStoredSanitized(t *testing.T) {
	f := newFixture(t, testUUID)
	detail := errors.New("PATCH https://192.0.2.10/redfish/v1/Systems/A: 500 synthetic-body")
	f.kind.block, f.kind.fail = make(chan struct{}), detail
	close(f.kind.block)
	var logged bytes.Buffer
	f.runner.Logger = slog.New(slog.NewJSONHandler(&logged, nil))
	assignment := f.assignment(1, "op-logged")
	result, err := f.runner.Run(context.Background(), assignment)
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonStep || result.Message != "the worker stopped before the operation finished" {
		t.Fatalf("result = %+v", result)
	}
	lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("logged %d records: %s", len(lines), logged.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"level": "ERROR", "device": testDevice, "kind": assignment.Operation.Kind, "operation": assignment.Operation.Name,
		"fence": float64(1), "reason": ReasonStep, "message": result.Message, "error": detail.Error(),
	}
	for key, value := range want {
		if record[key] != value {
			t.Errorf("log %s = %v, want %v", key, record[key], value)
		}
	}
	if strings.Contains(logged.String(), "synthetic-secret") {
		t.Fatal("the credential reached the log")
	}
	// A redelivery returns the stored result and logs nothing more.
	if _, err := f.runner.Run(context.Background(), assignment); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(logged.String(), "\n"); got != 1 {
		t.Fatalf("a redelivery logged again: %s", logged.String())
	}
}

// recoveringKind is a kind whose effects outlive the site process. Recover
// answers with outcome and records what the runner handed it.
type recoveringKind struct {
	*fakeKind
	outcome  error
	recovers atomic.Int32
	refused  atomic.Pointer[custody.Refusal]
	// expired reports whether the context Recover got had already ended.
	expired atomic.Bool
}

func (*recoveringKind) RecoverWithin() time.Duration { return time.Minute }

func (k *recoveringKind) Recover(ctx context.Context, _ *Work, refused *custody.Refusal) error {
	k.recovers.Add(1)
	k.refused.Store(refused)
	k.expired.Store(ctx.Err() != nil)
	return k.outcome
}

// TestABegunAssignmentWithNoJournalIsRecoveredNotRun is a worker that finds
// a begun record and no journal: an earlier site process began the
// operation and lost its journal. The runner never runs the kind again, at
// any age. It asks the kind to recover and reports the outcome unknown,
// whatever the recovery returns: a recovery that claims nothing ran is not
// believed, so the result never carries the reason that says so.
func TestABegunAssignmentWithNoJournalIsRecoveredNotRun(t *testing.T) {
	unknown := &Cause{Message: "an earlier site process began it; the outcome is unknown"}
	claimed := &custody.Refusal{Reason: ReasonStale, Message: "the server is off, so nothing ran"}
	const unproven = "an earlier site process began the operation and its recovery could not tell what ran; the outcome is unknown"
	for _, tc := range []struct {
		name            string
		outcome         error
		justAdmitted    bool
		pastDeadline    bool
		noCredential    bool
		reason, message string
	}{
		{name: "unknown", outcome: unknown, reason: ReasonStep, message: unknown.Message},
		{name: "just admitted", outcome: unknown, justAdmitted: true, reason: ReasonStep, message: unknown.Message},
		{name: "claims nothing ran", outcome: claimed, reason: ReasonStep, message: unproven},
		{name: "silent", reason: ReasonStep, message: unproven},
		{name: "past the deadline", outcome: unknown, pastDeadline: true, reason: ReasonDeadline, message: "the operation's deadline passed; " + unknown.Message},
		{name: "past the deadline and claims nothing ran", outcome: claimed, pastDeadline: true, reason: ReasonDeadline, message: "the operation's deadline passed; " + unproven},
		{name: "unreachable", outcome: unknown, noCredential: true, reason: ReasonStep, message: unknown.Message},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, testUUID)
			kind := &recoveringKind{fakeKind: f.kind, outcome: tc.outcome}
			f.runner.Kinds["DeviceInstallation"] = kind
			if tc.noCredential {
				f.access().Credentials = fixedCredentials{}
			}
			assignment := f.assignment(1, "op-recover")
			if !tc.justAdmitted {
				assignment.AdmittedAt = time.Now().Add(-time.Hour)
			}
			if tc.pastDeadline {
				assignment.Deadline = time.Now().Add(-time.Minute)
			}
			// An earlier site process recorded that it began the assignment;
			// this one holds no journal of it.
			if err := f.runner.Begun.Begin(context.Background(), assignment); err != nil {
				t.Fatal(err)
			}
			result, err := f.runner.Run(context.Background(), assignment)
			if err != nil {
				t.Fatal(err)
			}
			if result.Phase != ops.PhaseFailed || result.Reason != tc.reason || result.Message != tc.message {
				t.Fatalf("result = %+v", result)
			}
			if kind.recovers.Load() != 1 || kind.runs.Load() != 0 || kind.sends.Load() != 0 {
				t.Fatalf("%d recoveries, %d runs, %d sends", kind.recovers.Load(), kind.runs.Load(), kind.sends.Load())
			}
			if kind.expired.Load() {
				t.Fatal("the recovery got a context that had already ended")
			}
			if refused := kind.refused.Load(); (refused != nil) != tc.noCredential {
				t.Fatalf("the recovery was told the checks refused: %+v", refused)
			}
		})
	}
	// A record of an earlier fence is not this assignment's: it runs.
	f := newFixture(t, testUUID)
	kind := &recoveringKind{fakeKind: f.kind, outcome: unknown}
	f.runner.Kinds["DeviceInstallation"] = kind
	if err := f.runner.Begun.Begin(context.Background(), f.assignment(1, "op-refenced")); err != nil {
		t.Fatal(err)
	}
	if result, err := f.runner.Run(context.Background(), f.assignment(2, "op-refenced")); err != nil || result.Phase != ops.PhaseSucceeded || kind.recovers.Load() != 0 {
		t.Fatalf("result = %+v, %v, %d recoveries", result, err, kind.recovers.Load())
	}
}

func TestALongFailureMessageIsStoredBounded(t *testing.T) {
	f := newFixture(t, testUUID)
	f.kind.block, f.kind.fail = make(chan struct{}), &custody.Refusal{Reason: ReasonStep, Message: strings.Repeat("é", 5000) + "; that is not undone"}
	close(f.kind.block)
	assignment := f.assignment(1, "op-long")
	result, err := f.runner.Run(context.Background(), assignment)
	if err != nil {
		t.Fatal(err)
	}
	stored, found, err := f.runner.Results.Get(assignment.Device, assignment.Operation, assignment.Fence)
	if err != nil || !found {
		t.Fatalf("stored result found %v: %v", found, err)
	}
	for _, got := range []custody.SiteResult{result, stored} {
		if runes := []rune(got.Message); got.Phase != ops.PhaseFailed || len(runes) != custody.MaxMessageRunes || !strings.Contains(got.Message, " [truncated] ") || !strings.HasSuffix(got.Message, "; that is not undone") {
			t.Fatalf("phase %s, message is %d runes", got.Phase, len(runes))
		}
	}
}

type notedKind struct {
	*fakeKind
	note string
}

func (k *notedKind) Run(ctx context.Context, work *Work) (any, error) {
	evidence, err := k.fakeKind.Run(ctx, work)
	if err != nil {
		return nil, err
	}
	return Noted{Evidence: evidence, Message: k.note}, nil
}

func TestATruncatedSuccessNoteIsLoggedInFull(t *testing.T) {
	for name, tc := range map[string]struct {
		note   string
		logged bool
	}{
		"long":  {strings.Repeat("é", 5000), true},
		"short": {"the window could not be shown closed", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testUUID)
			f.runner.Kinds["DeviceInstallation"] = &notedKind{fakeKind: f.kind, note: tc.note}
			var logged bytes.Buffer
			f.runner.Logger = slog.New(slog.NewJSONHandler(&logged, nil))
			result, err := f.runner.Run(context.Background(), f.assignment(1, "op-noted"))
			if err != nil {
				t.Fatal(err)
			}
			if result.Phase != ops.PhaseSucceeded || result.Message != custody.BoundMessage(tc.note) {
				t.Fatalf("phase %s, message %q", result.Phase, result.Message)
			}
			if !tc.logged {
				if logged.Len() != 0 {
					t.Fatalf("a short note was logged: %s", logged.String())
				}
				return
			}
			var record map[string]any
			if err := json.Unmarshal(logged.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			if record["message"] != tc.note || record["operation"] != "alloc-example-install-op-noted" {
				t.Fatalf("log record = %v", record)
			}
		})
	}
}

// switched is a kind a site setting turns on or off.
type switched struct {
	Kind
	on bool
}

func (s switched) Enabled() bool { return s.on }

// capable is a kind that says what it erases.
type capable struct {
	Kind
	erases custody.WipeCapability
}

func (c capable) WipeCapability() custody.WipeCapability { return c.erases }

// switchedCapable is a kind that says what it erases, and that a site
// setting turns on or off.
type switchedCapable struct {
	capable
	on bool
}

func (s switchedCapable) Enabled() bool { return s.on }

// TestARunnerReportsWhatItsReleaseWipeErases reports what a site says about
// release wipes: nothing without a worker that is on and says what it
// erases.
func TestARunnerReportsWhatItsReleaseWipeErases(t *testing.T) {
	erases := OverwriteWipe
	for name, test := range map[string]struct {
		kinds map[string]Kind
		want  bool
	}{
		"no worker":                            {map[string]Kind{"DeviceInstallation": capable{erases: erases}}, false},
		"a worker that does not say":           {map[string]Kind{KindReleaseWipe: struct{ Kind }{}}, false},
		"a worker turned on that does not say": {map[string]Kind{KindReleaseWipe: switched{on: true}}, false},
		"a worker that says":                   {map[string]Kind{KindReleaseWipe: capable{erases: erases}}, true},
		"a worker turned on":                   {map[string]Kind{KindReleaseWipe: switchedCapable{capable{erases: erases}, true}}, true},
		"a worker turned off":                  {map[string]Kind{KindReleaseWipe: switchedCapable{capable: capable{erases: erases}}}, false},
	} {
		got := (&Runner{Kinds: test.kinds}).ReleaseWipe()
		if got.Wipes() != test.want || (test.want && (got.MaxDrives != erases.MaxDrives || len(got.Protocols) != len(erases.Protocols) || len(got.Methods) != len(erases.Methods))) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
