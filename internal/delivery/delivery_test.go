package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
)

const operationName = "alloc-example-install-1"

func courier(t *testing.T, objects ...client.Object) *Courier {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &Courier{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Namespace: "default"}
}

func sealedFor(t *testing.T, operation string) *ops.SealedPayload {
	t.Helper()
	payload, err := sealed.Seal(sealed.Payload{SSHAuthorizedKeys: "ssh-ed25519 AAAAExampleOnly"}, operation, "alloc-example", "default")
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func assignmentNaming(payload *ops.SealedPayload) site.Assignment {
	inputs := json.RawMessage(fmt.Sprintf(`{"bootstrap":{"ref":%q,"digest":%q}}`, payload.Name, payload.Spec.Digest))
	return site.Assignment{Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: operationName}, Inputs: inputs}
}

// TestTheCourierDeliversOnlyTheAdmittedPayload reads the payload the
// admitted inputs name, checks it again, and refuses a missing, altered or
// foreign one rather than deliver it.
func TestTheCourierDeliversOnlyTheAdmittedPayload(t *testing.T) {
	ctx := context.Background()
	good := sealedFor(t, operationName)
	if payload, err := courier(t, good).payload(ctx, assignmentNaming(good)); err != nil || payload == nil || payload.Digest != good.Spec.Digest {
		t.Fatalf("payload = %+v, %v", payload, err)
	}
	if payload, err := courier(t).payload(ctx, site.Assignment{Inputs: json.RawMessage(`{}`)}); err != nil || payload != nil {
		t.Fatalf("no bootstrap: %+v, %v", payload, err)
	}
	altered := sealedFor(t, operationName)
	reference := assignmentNaming(altered)
	altered.Spec.Data = []byte(`{"userData":"other"}`)
	foreign := sealedFor(t, "alloc-other-install-1")
	for name, test := range map[string]struct {
		courier    *Courier
		assignment site.Assignment
	}{
		"missing":             {courier(t), assignmentNaming(good)},
		"altered":             {courier(t, altered), reference},
		"another operation's": {courier(t, foreign), assignmentNaming(foreign)},
	} {
		if payload, err := test.courier.payload(ctx, test.assignment); err == nil || payload != nil {
			t.Errorf("%s payload delivered: %+v", name, payload)
		}
	}
}

type siteWith struct {
	Site
	carries bool
}

func TestForeignResultsNeverReachCustodyOrGetAcknowledged(t *testing.T) {
	for _, device := range []struct{ stored, result string }{{"default/physical", "physical"}, {"elsewhere/fixture", "fixture"}, {"default/fixture", "physical"}} {
		var forgot []site.Stored
		held := heldResult(device.result)
		held.Device = device.stored
		courier := Courier{Namespace: "default", Coordinator: coordinator(t, runningCustody("physical"), runningCustody("fixture")), Sites: &Sites{Devices: map[string]string{"physical": "cell", "fixture": "sim"}, Sites: map[string]Site{"sim": holdingSite{held: []site.Stored{held}, forgot: &forgot}}}}
		if err := courier.Collect(context.Background()); err == nil || len(forgot) != 0 {
			t.Fatalf("accepted foreign result %s: %v, forgot %v", device.stored, err, forgot)
		}
	}
}

func TestProviderIdentityFailureStopsPassBeforeIO(t *testing.T) {
	unavailable := errors.New("provider lifetime unavailable")
	loop := Loop{VerifyProvider: func(context.Context) error { return unavailable }}
	if err := loop.Pass(context.Background()); !errors.Is(err, unavailable) {
		t.Fatal(err)
	}
}

func (s siteWith) CarriesPayloads() bool { return s.carries }

func TestADeviceCarriesPayloadsOnlyIfItsSiteDoes(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001"}}
	for name, test := range map[string]struct {
		sites map[string]Site
		want  bool
	}{
		"its site carries":        {map[string]Site{"a": siteWith{carries: true}, "b": siteWith{carries: false}}, true},
		"its site does not":       {map[string]Site{"a": siteWith{carries: false}, "b": siteWith{carries: true}}, false},
		"a site that cannot tell": {map[string]Site{"a": nil}, false},
		"no site serves it":       {map[string]Site{}, false},
	} {
		sites := &Sites{Sites: test.sites, Devices: map[string]string{device.Name: "a"}}
		if got := sites.CarriesPayloads(device); got != test.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	var _ custody.PayloadCarriers = (*Sites)(nil)
}

// TestOneSiteServesEachDevice refuses a routing that names a site twice or
// gives a Device to two sites, so an assignment is never delivered twice.
func TestOneSiteServesEachDevice(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001"}}
	sites := NewSites()
	if got := sites.Serving(device); len(got) != 0 {
		t.Fatalf("an unrouted Device is served by %v", got)
	}
	if err := sites.Attach("a", siteWith{}, "server-example-001", "server-example-002"); err != nil {
		t.Fatal(err)
	}
	if got := sites.Serving(device); len(got) != 1 || got[0] != "a" {
		t.Fatalf("serving = %v", got)
	}
	if err := sites.Attach("a", siteWith{}, "server-example-003"); err == nil {
		t.Fatal("a site name was attached twice")
	}
	if err := sites.Attach("b", siteWith{}, "server-example-004", "server-example-001"); err == nil {
		t.Fatal("a Device gained a second site")
	}
	if got := sites.Serving(device); len(got) != 1 || got[0] != "a" {
		t.Fatalf("serving after the refusal = %v", got)
	}
	if err := sites.Route("server-example-005", "absent"); err == nil {
		t.Fatal("a Device was routed to a site that is not attached")
	}
	// The default site serves the Devices no site names, and only those.
	unnamed := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-009"}}
	if err := sites.AttachDefault("cell", siteWith{carries: true}); err != nil {
		t.Fatal(err)
	}
	if got := sites.Serving(unnamed); len(got) != 1 || got[0] != "cell" {
		t.Fatalf("an unnamed Device is served by %v", got)
	}
	if got := sites.Serving(device); len(got) != 1 || got[0] != "a" {
		t.Fatalf("a named Device is served by %v", got)
	}
	if !sites.CarriesPayloads(unnamed) || sites.CarriesPayloads(device) {
		t.Fatal("payload support did not follow the serving site")
	}
	if err := sites.AttachDefault("other", siteWith{}); err == nil {
		t.Fatal("a second default site attached")
	}
}

type sweeping struct {
	siteWith
	kept *[][]site.Assignment
}

func (s sweeping) SweepPayloads(_ context.Context, keep []site.Assignment) error {
	*s.kept = append(*s.kept, keep)
	return nil
}

// TestPayloadsAreSweptOnlyAfterACompletePass never tells a site to drop
// payloads after a pass that could not reconcile or deliver every Device,
// because it would drop one an active operation needs.
func TestPayloadsAreSweptOnlyAfterACompletePass(t *testing.T) {
	var kept [][]site.Assignment
	delivered := []site.Assignment{{Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: "op-active"}}}
	c := &Courier{Sites: &Sites{Sites: map[string]Site{"a": sweeping{kept: &kept}}}, delivered: delivered}
	if err := c.SweepPayloads(context.Background()); err != nil || len(kept) != 0 {
		t.Fatalf("swept after an incomplete pass: %v, %v", kept, err)
	}
	if held := testutil.ToFloat64(sweepHeld); held != 1 {
		t.Fatalf("sweep held = %v after an incomplete pass", held)
	}
	c.complete = true
	if err := c.SweepPayloads(context.Background()); err != nil || len(kept) != 1 || len(kept[0]) != 1 || kept[0][0].Operation.Name != "op-active" {
		t.Fatalf("kept = %v, %v", kept, err)
	}
}

// TestOnlyTheAdmittedOperationIsDelivered never builds an assignment from
// an operation that does not carry the fence custody admitted it at, so a
// same-name operation created later is never delivered as the admitted one.
func TestOnlyTheAdmittedOperationIsDelivered(t *testing.T) {
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}, Spec: ops.DeviceCustodySpec{
		ActiveOperation: &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-example"}, Fence: 2}}}
	for _, tt := range []struct {
		name      string
		admission *ops.OperationAdmission
		delivered bool
	}{
		{"recreated, with no admission record", nil, false},
		{"admitted at another fence", &ops.OperationAdmission{Fence: 1}, false},
		{"admitted at the active fence", &ops.OperationAdmission{Fence: 2}, true},
	} {
		operation := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: "wipe-example", Namespace: "default"}, Status: ops.OperationStatus{Admission: tt.admission}}
		assignment, err := Assignment(state, operation)
		if delivered := err == nil; delivered != tt.delivered {
			t.Fatalf("%s: delivered = %v, %v", tt.name, delivered, err)
		}
		if tt.delivered && assignment.Fence != 2 {
			t.Fatalf("%s: fence = %d", tt.name, assignment.Fence)
		}
	}
}

// TestAStoppingOperationIsDeliveredAsAStop delivers a stopping operation at
// the stop's fence, naming the run's fence, with the run's inputs exactly as
// they were admitted: the stop request is not one of them.
func TestAStoppingOperationIsDeliveredAsAStop(t *testing.T) {
	session := &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Name: "alloc-example-session-1", Namespace: "default"}, Spec: ops.DeviceManagementSessionSpec{
		Sequence: 1, Profile: ops.ProfilePower, ClientPublicKey: "ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", TTL: metav1.Duration{Duration: 30 * time.Minute},
	}, Status: ops.OperationStatus{Admission: &ops.OperationAdmission{Fence: 4}}}
	digest, err := custody.DeviceManagementSessionKind().Digest(session)
	if err != nil {
		t.Fatal(err)
	}
	active := &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceManagementSession", Name: session.Name}, Fence: 4, InputDigest: digest,
		AdmittedAt: metav1.NewTime(time.Unix(1_700_000_000, 0)), Deadline: metav1.NewTime(time.Unix(1_700_001_800, 0)),
		Snapshot: ops.DeviceSnapshot{BMCEndpoint: "https://192.0.2.10", SystemUUID: "00000000-0000-4000-8000-000000000001", BMCPublicKeySHA256: "sha256-example"}}
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}, Spec: ops.DeviceCustodySpec{Fence: 4, ActiveOperation: active}}
	run, err := Assignment(state, session)
	if err != nil || run.Fence != 4 || run.Stop != nil {
		t.Fatalf("run = %+v, %v", run, err)
	}
	session.Spec.StopRequested = true
	active.Stop = &ops.OperationStop{Fence: 5, Reason: ops.StopRequested}
	state.Spec.Fence = 5
	stop, err := Assignment(state, session)
	if err != nil {
		t.Fatal(err)
	}
	if stop.Fence != 5 || stop.Stop == nil || stop.Stop.RunFence != 4 || string(stop.Inputs) != string(run.Inputs) {
		t.Fatalf("stop = %+v, run = %+v", stop, run)
	}
	if again := stop.Run(); again.Fence != run.Fence || again.Stop != nil || again.Key() != run.Key() {
		t.Fatalf("the stop's run = %+v, want %+v", again, run)
	}
	var inputs ops.DeviceManagementSessionSpec
	if err := json.Unmarshal(stop.Inputs, &inputs); err != nil || inputs.StopRequested {
		t.Fatalf("inputs = %s, %v", stop.Inputs, err)
	}
	if got, err := custody.SpecDigest(inputs); err != nil || got != digest {
		t.Fatalf("the delivered inputs digest to %s, admitted %s: %v", got, digest, err)
	}
	if err := stop.Validate(); err != nil {
		t.Fatal(err)
	}
}

type relaying struct {
	siteWith
	endpoint string
	reported bool
	err      error
	asked    *[]string
}

func (s relaying) RelayEndpoint(_ context.Context, device string) (string, bool, error) {
	*s.asked = append(*s.asked, device)
	return s.endpoint, s.reported, s.err
}

type wiping struct {
	siteWith
	erases custody.WipeCapability
	asked  *[]string
}

func (s wiping) ReleaseWipe(_ context.Context, device string) (custody.WipeCapability, error) {
	*s.asked = append(*s.asked, device)
	return s.erases, nil
}

var overwrites = custody.WipeCapability{Protocols: []ops.DriveProtocol{ops.ProtocolNVMe}, Methods: []ops.CleaningMethod{ops.MethodOverwrite}, MaxDrives: 4}

// TestWhatASiteErasesComesFromThatSite asks the named site for its own
// Device, and a site that is not configured erases nothing.
func TestWhatASiteErasesComesFromThatSite(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}}
	var asked, other []string
	sites := NewSites()
	if err := sites.Attach("a", wiping{erases: overwrites, asked: &asked}, device.Name); err != nil {
		t.Fatal(err)
	}
	if err := sites.Attach("b", wiping{asked: &other}, "server-example-002"); err != nil {
		t.Fatal(err)
	}
	if erases, err := sites.ReleaseWipe(context.Background(), "a", device); err != nil || erases.MaxDrives != 4 || len(asked) != 1 || asked[0] != "default/server-example-001" || len(other) != 0 {
		t.Fatalf("site a: %+v, %v, asked %v, other %v", erases, err, asked, other)
	}
	if erases, err := custody.ReleaseWipeCapabilities(context.Background(), sites, device); err != nil || len(erases) != 1 || erases[0].MaxDrives != 4 {
		t.Fatalf("the serving site wipes: %+v, %v", erases, err)
	}
	if erases, err := sites.ReleaseWipe(context.Background(), "unknown", device); err != nil || erases.Wipes() {
		t.Fatalf("a site that is not configured: %+v, %v", erases, err)
	}
	unrouted := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-009", Namespace: "default"}}
	if erases, err := custody.ReleaseWipeCapabilities(context.Background(), sites, unrouted); !errors.Is(err, custody.ErrNoReleaseWipe) || len(erases) != 0 {
		t.Fatalf("a Device no site serves: %+v, %v", erases, err)
	}
}

// TestTheRelayEndpointComesFromTheServingSite asks only the site serving the
// Device and refuses an endpoint that is not a plain HTTPS origin.
func TestTheRelayEndpointComesFromTheServingSite(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}}
	unavailable := errors.New("site unreachable")
	for name, test := range map[string]struct {
		remote   relaying
		want     string
		reported bool
		fails    bool
	}{
		"reported":            {remote: relaying{endpoint: "https://relay.ex1.example.com", reported: true}, want: "https://relay.ex1.example.com", reported: true},
		"reported with port":  {remote: relaying{endpoint: "https://relay.example.com:8443", reported: true}, want: "https://relay.example.com:8443", reported: true},
		"not reported":        {remote: relaying{}},
		"plain HTTP":          {remote: relaying{endpoint: "http://relay.example.com", reported: true}, fails: true},
		"with a path":         {remote: relaying{endpoint: "https://relay.example.com/session", reported: true}, fails: true},
		"with credentials":    {remote: relaying{endpoint: "https://user:secret@relay.example.com", reported: true}, fails: true},
		"the site is offline": {remote: relaying{err: unavailable}, fails: true},
	} {
		var asked, other []string
		test.remote.asked = &asked
		sites := NewSites()
		if err := sites.Attach("a", test.remote, device.Name); err != nil {
			t.Fatal(err)
		}
		if err := sites.Attach("b", relaying{endpoint: "https://other.example.com", reported: true, asked: &other}, "server-example-002"); err != nil {
			t.Fatal(err)
		}
		endpoint, reported, err := sites.RelayEndpoint(context.Background(), device)
		if (err != nil) != test.fails || endpoint != test.want || reported != test.reported {
			t.Errorf("%s: %q, %v, %v", name, endpoint, reported, err)
		}
		if len(asked) != 1 || asked[0] != "default/server-example-001" || len(other) != 0 {
			t.Errorf("%s: asked %v, other %v", name, asked, other)
		}
	}
	unrouted := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-009", Namespace: "default"}}
	if endpoint, reported, err := NewSites().RelayEndpoint(context.Background(), unrouted); endpoint != "" || reported || err != nil {
		t.Fatalf("an unrouted Device: %q, %v, %v", endpoint, reported, err)
	}
}

type burning struct {
	siteWith
	digest string
}

func (s burning) BurnInDigest(_ context.Context, device string) (string, error) {
	return s.digest + " for " + device, nil
}

// TestTheBurnInDigestComesFromTheServingSite asks the site that serves the
// Device. A Device no site serves has no digest.
func TestTheBurnInDigestComesFromTheServingSite(t *testing.T) {
	sites := NewSites()
	for site, device := range map[string]string{"a": "server-example-001", "b": "server-example-002"} {
		if err := sites.Attach(site, burning{digest: site}, device); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{"server-example-001": "a for default/server-example-001", "server-example-002": "b for default/server-example-002", "server-example-009": ""} {
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
		if got, err := sites.BurnInDigest(context.Background(), device); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, want)
		}
	}
}
