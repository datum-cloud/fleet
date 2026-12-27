package coordination

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
)

const (
	namespace = "fleet-coordination"
	cellName  = "cell-example-a"
	device    = "fleet-provider/server-example-001"
	keyDigest = "1111111111111111111111111111111111111111111111111111111111111111"
)

func hubClient() dynamic.Interface {
	return fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[k8sschema.GroupVersionResource]string{Resource: Kind + "List", PayloadResource: PayloadKind + "List"})
}

// cellClient is the cell's API as the site reads it: typed handoffs with a
// status subresource, and payloads.
func cellClient(t *testing.T) ctrlclient.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&MachineAllocationHandoff{}).Build()
}

// federation copies hub handoffs to the cell and aggregates cell status
// back, as Karmada's propagation and status interpreter do.
type federation struct {
	t          *testing.T
	hub        dynamic.Interface
	cell       ctrlclient.Client
	clusterFor string
}

func (f federation) sync() {
	f.t.Helper()
	ctx := context.Background()
	hub := f.hub.Resource(Resource).Namespace(namespace)
	list, err := hub.List(ctx, metav1.ListOptions{LabelSelector: CellLabel + "=" + f.clusterFor})
	if err != nil {
		f.t.Fatal(err)
	}
	for index := range list.Items {
		object := list.Items[index]
		spec, err := decode(&object, nil)
		if err != nil {
			f.t.Fatal(err)
		}
		existing := &MachineAllocationHandoff{}
		if err := f.cell.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: object.GetName()}, existing); err != nil {
			copied := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: object.GetName(), Labels: object.GetLabels()}, Spec: spec}
			if err := f.cell.Create(ctx, copied); err != nil {
				f.t.Fatal(err)
			}
			continue
		}
		existing.Labels = object.GetLabels()
		if err := f.cell.Update(ctx, existing); err != nil {
			f.t.Fatal(err)
		}
		if existing.Status.Observation != nil {
			data, _ := json.Marshal(HubStatus{Reflected: []Reflected{{ClusterName: f.clusterFor, Observation: *existing.Status.Observation}}})
			var status map[string]any
			_ = json.Unmarshal(data, &status)
			object.Object["status"] = status
			if _, err := hub.UpdateStatus(ctx, &object, metav1.UpdateOptions{}); err != nil {
				f.t.Fatal(err)
			}
		}
	}
}

// syncPayloads mirrors the hub's payload objects to the cell, creating
// those it lacks and deleting those the hub deleted, as Karmada's
// propagation does.
func (f federation) syncPayloads() {
	f.t.Helper()
	ctx := context.Background()
	list, err := f.hub.Resource(PayloadResource).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: RoleLabel + "=" + RolePayload + "," + CellLabel + "=" + f.clusterFor})
	if err != nil {
		f.t.Fatal(err)
	}
	keep := map[string]bool{}
	for index := range list.Items {
		object := list.Items[index]
		keep[object.GetName()] = true
		key := ctrlclient.ObjectKey{Namespace: namespace, Name: object.GetName()}
		if f.cell.Get(ctx, key, &MachineAllocationPayload{}) == nil {
			continue
		}
		cell, _, _ := unstructured.NestedString(object.Object, "spec", "cell")
		payload, _, _ := unstructured.NestedString(object.Object, "spec", "payload")
		copied := &MachineAllocationPayload{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: object.GetName(), Labels: object.GetLabels()}, Spec: PayloadSpec{Cell: cell, Payload: payload}}
		if err := f.cell.Create(ctx, copied); err != nil {
			f.t.Fatal(err)
		}
	}
	existing := &MachineAllocationPayloadList{}
	if err := f.cell.List(ctx, existing, ctrlclient.InNamespace(namespace)); err != nil {
		f.t.Fatal(err)
	}
	for index := range existing.Items {
		if !keep[existing.Items[index].Name] {
			_ = f.cell.Delete(ctx, &existing.Items[index])
		}
	}
}

type rig struct {
	t        *testing.T
	ctx      context.Context
	hub      *Hub
	cell     *SiteReconciler
	fed      federation
	store    *site.Store
	results  *site.Results
	runner   *site.Runner
	snapshot ops.DeviceSnapshot
}

func newFixture(t *testing.T) *rig { return newCell(t, hubClient(), cellName) }

// newCell is one cell of a hub, which other cells can share.
func newCell(t *testing.T, hubAPI dynamic.Interface, cellName string) *rig {
	cellAPI := cellClient(t)
	store := site.NewStore(nil)
	snapshot := ops.DeviceSnapshot{BMCEndpoint: "https://[2001:db8::1]", SystemUUID: "00000000-0000-4000-8000-000000000001", BootMACAddress: "02:00:00:00:00:01", BMCPublicKeySHA256: keyDigest}
	enrollment := fixture.Enrollment{device: {BMCEndpoint: snapshot.BMCEndpoint, SystemUUID: snapshot.SystemUUID, BootMACAddress: snapshot.BootMACAddress, BMCPublicKeySHA256: keyDigest, Disks: []string{"disk-0"}}}
	results := site.NewResults(store)
	runner := &site.Runner{Site: cellName, Store: store, Results: results, Access: fixture.Access{Enrollment: enrollment}, Kinds: map[string]site.Kind{"DeviceWipe": simwork.Wipe{}}, Poll: 10 * time.Millisecond}
	return &rig{
		t: t, ctx: context.Background(), store: store, results: results, snapshot: snapshot, runner: runner,
		hub: &Hub{BootstrapPayloads: true, API: hubAPI, Namespace: namespace, Cell: cellName},
		// Dispatch is off, so reconciling a handoff only reports it; a test
		// runs an assignment's worker itself, with work.
		cell: &SiteReconciler{BootstrapPayloads: true, Client: cellAPI, Reader: cellAPI, Namespace: namespace, Cell: cellName, Runner: runner, Dispatch: func() bool { return false }, Writer: newWriter(t)},
		fed:  federation{t: t, hub: hubAPI, cell: cellAPI, clusterFor: cellName},
	}
}

// newWriter names a new site process, as site.go does.
func newWriter(t *testing.T) string {
	t.Helper()
	writer, err := NewWriter()
	if err != nil {
		t.Fatal(err)
	}
	return writer
}

// work runs the named handoff's assignment as its worker would, and
// returns when it stored a result or stopped.
func (f *rig) work(name string) error {
	handoff := &MachineAllocationHandoff{}
	if err := f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
		return err
	}
	assignment, err := f.cell.assignment(handoff)
	if err != nil {
		return err
	}
	return f.cell.work(f.ctx, assignment)
}

// deliver creates a handoff at the cell, as federation would.
func (f *rig) deliver(name, role string, spec Spec) {
	f.t.Helper()
	handoff := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{CellLabel: spec.Cell, RoleLabel: role}}, Spec: spec}
	if err := f.cell.Client.Create(f.ctx, handoff); err != nil {
		f.t.Fatal(err)
	}
}

// handoff reads a handoff from the cell's API server.
func (f *rig) handoff(name string) *MachineAllocationHandoff {
	f.t.Helper()
	handoff := &MachineAllocationHandoff{}
	if err := f.fed.cell.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
		f.t.Fatal(err)
	}
	return handoff
}

func (f *rig) wipe(fence int64, uid string) site.Assignment {
	spec := ops.DeviceWipeSpec{OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "release", UID: "u"}, DeviceRef: ops.DeviceReference{Name: "server-example-001"}, Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: "alloc-example"}}},
		Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: "sha256:" + keyDigest}, Assurance: ops.AssuranceClear, Drives: []ops.PlannedDrive{overwriteDrive("disk-0")}}
	inputs, _ := json.Marshal(spec)
	digest, _ := custody.SpecDigest(spec)
	now := time.Now().UTC()
	return site.Assignment{Device: device, Operation: ops.OperationReference{Kind: "DeviceWipe", Name: "alloc-example-wipe-1-" + uid}, Fence: fence, AdmittedAt: now, Deadline: now.Add(time.Minute), Snapshot: f.snapshot, InputDigest: digest, Inputs: inputs}
}

func (f *rig) observe() {
	f.t.Helper()
	list := &MachineAllocationHandoffList{}
	if err := f.cell.Client.List(f.ctx, list, ctrlclient.InNamespace(namespace)); err != nil {
		f.t.Fatal(err)
	}
	for index := range list.Items {
		if _, err := f.cell.Reconcile(f.ctx, reconcile.Request{NamespacedName: ctrlclient.ObjectKeyFromObject(&list.Items[index])}); err != nil {
			f.t.Fatal(err)
		}
	}
	f.fed.sync()
}

// TestAssignmentRoundTrip delivers an assignment through the federation,
// runs it at the cell, reports its result back, and answers it.
func TestAssignmentRoundTrip(t *testing.T) {
	f := newFixture(t)
	if _, reported, err := f.hub.Fence(f.ctx, device); err != nil || reported {
		t.Fatalf("an unobserved report counts: %v %v", reported, err)
	}
	f.fed.sync()
	f.observe()
	if report, reported, err := f.hub.Fence(f.ctx, device); err != nil || !reported || report != (custody.SiteFence{}) {
		t.Fatalf("report = %+v %v %v", report, reported, err)
	}
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000101")
	if err := f.hub.Deliver(f.ctx, assignment, nil); err != nil {
		t.Fatal(err)
	}
	// Delivery is idempotent; other contents under the same name conflict.
	if err := f.hub.Deliver(f.ctx, assignment, nil); err != nil {
		t.Fatal(err)
	}
	changed := assignment
	changed.Deadline = changed.Deadline.Add(time.Second)
	if err := f.hub.Deliver(f.ctx, changed, nil); err != ErrConflict {
		t.Fatalf("changed delivery err = %v", err)
	}
	f.fed.sync()
	if err := f.work(AssignmentName(assignment)); err != nil {
		t.Fatal(err)
	}
	f.observe()
	held, err := f.hub.Results(f.ctx)
	if err != nil || len(held) != 1 || held[0].Result.Phase != ops.PhaseSucceeded || held[0].Result.Fence != 3 || held[0].Device != device {
		t.Fatalf("results = %+v, %v", held, err)
	}
	if report, _, _ := f.hub.Fence(f.ctx, device); report.Seen != 3 {
		t.Fatalf("fence after the wipe = %+v", report)
	}
	if err := f.hub.Forget(f.ctx, held[0]); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	f.observe()
	if _, found, _ := f.results.Get(device, assignment.Operation, 3); found {
		t.Fatal("the cell kept a result the coordinator answered")
	}
	if held, _ := f.hub.Results(f.ctx); len(held) != 0 {
		t.Fatalf("answered results are offered again: %+v", held)
	}
}

func TestReflectionIsRejectedUnlessItIsThisCellsObservation(t *testing.T) {
	cases := map[string]func(*HubStatus, *Spec){
		"another cluster":  func(s *HubStatus, _ *Spec) { s.Reflected[0].ClusterName = "cell-example-b" },
		"another cell":     func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.Cell = "cell-example-b" },
		"two cells":        func(s *HubStatus, _ *Spec) { s.Reflected = append(s.Reflected, s.Reflected[0]) },
		"none":             func(s *HubStatus, _ *Spec) { s.Reflected = nil },
		"other inputs":     func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.AssignmentDigest = keyDigest },
		"another fence":    func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.Result.Fence++ },
		"another op":       func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.Result.Operation.Name = "other" },
		"another device":   func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.Result.Device = "server-example-002" },
		"spec of another":  func(_ *HubStatus, spec *Spec) { spec.Cell = "cell-example-b" },
		"no observed time": func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.ObservedAt = time.Time{} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			assignment := f.wipe(2, "00000000-0000-4000-8000-000000000102")
			data, _ := json.Marshal(assignment)
			spec := Spec{Cell: cellName, Device: device, AssignmentJSON: string(data)}
			result := custody.SiteResult{Site: cellName, Device: "server-example-001", Operation: assignment.Operation, Fence: 2, Phase: ops.PhaseSucceeded}
			status := HubStatus{Reflected: []Reflected{{ClusterName: cellName, Observation: Observation{Cell: cellName, AssignmentDigest: Digest(spec.AssignmentJSON), ObservedAt: time.Now().Add(-time.Second), Result: &result}}}}
			// The unchanged reflection is accepted, so each case fails only
			// for its one change.
			if got := f.reflect(t, assignment, spec, status); len(got) != 1 {
				t.Fatalf("a valid reflection was rejected: %+v", got)
			}
			mutate(&status, &spec)
			if got := f.reflect(t, assignment, spec, status); len(got) != 0 {
				t.Fatalf("accepted %+v", got)
			}
		})
	}
}

func (f *rig) reflect(t *testing.T, assignment site.Assignment, spec Spec, status HubStatus) []site.Stored {
	t.Helper()
	api := f.hub.api()
	_ = api.Delete(f.ctx, AssignmentName(assignment), metav1.DeleteOptions{})
	object := newObject(namespace, AssignmentName(assignment), RoleAssignment, Spec{Cell: cellName, Device: spec.Device, AssignmentJSON: spec.AssignmentJSON})
	data, _ := json.Marshal(spec)
	var fields map[string]any
	_ = json.Unmarshal(data, &fields)
	object.Object["spec"] = fields
	created, err := api.Create(f.ctx, object, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data, _ = json.Marshal(status)
	var raw map[string]any
	_ = json.Unmarshal(data, &raw)
	created.Object["status"] = raw
	if _, err := api.UpdateStatus(f.ctx, created, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	held, err := f.hub.Results(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// TestTheCellRunsOnlyItsOwnAssignments refuses a handoff for another cell
// or under another name, before anything is sent.
func TestTheCellRunsOnlyItsOwnAssignments(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(4, "00000000-0000-4000-8000-000000000104")
	data, _ := json.Marshal(assignment)
	type handoff struct {
		name, role string
		spec       Spec
	}
	for name, object := range map[string]handoff{
		"another cell": {AssignmentName(assignment), RoleAssignment, Spec{Cell: "cell-example-b", Device: device, AssignmentJSON: string(data)}},
		// The handoff names another Device than its assignment.
		"another device": {AssignmentName(assignment), RoleAssignment, Spec{Cell: cellName, Device: "fleet-provider/server-example-002", AssignmentJSON: string(data)}},
		"another name":   {"op-" + fmt.Sprintf("%040d", 1), RoleAssignment, Spec{Cell: cellName, Device: device, AssignmentJSON: string(data)}},
		"a report":       {ReportName(device) + "x", RoleReport, Spec{Cell: cellName, Device: device, AssignmentJSON: string(data)}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.deliver(object.name, object.role, object.spec)
			if err := f.work(object.name); err != ErrNotDelivered {
				t.Fatalf("err = %v", err)
			}
			// Reconciling it starts nothing and reports nothing, even
			// with dispatch on.
			f.cell.Dispatch = nil
			f.observe()
			stored := &MachineAllocationHandoff{}
			if err := f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: object.name}, stored); err != nil || stored.Status.Observation != nil {
				t.Fatalf("a refused handoff was reported: %+v, %v", stored.Status.Observation, err)
			}
			if journal, _ := f.store.Journal(device); len(journal) != 0 {
				t.Fatalf("journal = %+v", journal)
			}
		})
	}
}

// overwriteDrive is one planned drive the site cleans by overwriting it and
// reading it back.
func overwriteDrive(name string) ops.PlannedDrive {
	return ops.PlannedDrive{ManifestDrive: ops.ManifestDrive{Name: name, SerialNumber: "EXAMPLE-SN-0001", Model: "EXAMPLE-NVME", Firmware: "EX1", Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD, CapacityBytes: 2 << 30, Rule: "nvme-ssd"},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: &ops.VerifySpec{Mode: ops.VerifyFull}}
}

// sealedWipe is a wipe assignment whose admitted inputs name a sealed
// payload, and the payload.
func (f *rig) sealedWipe(fence int64, uid string) (site.Assignment, site.Payload) {
	assignment := f.wipe(fence, uid)
	salt := make([]byte, 32)
	data := []byte(`{"userData":"#cloud-config\n"}`)
	hash := sha256.New()
	hash.Write(salt)
	hash.Write(data)
	payload := site.Payload{Ref: "sealed-example", Digest: "sha256:" + hex.EncodeToString(hash.Sum(nil)), Salt: salt, Data: data}
	var inputs map[string]any
	_ = json.Unmarshal(assignment.Inputs, &inputs)
	inputs["bootstrap"] = map[string]string{"ref": payload.Ref, "digest": payload.Digest}
	assignment.Inputs, _ = json.Marshal(inputs)
	sum := sha256.Sum256(assignment.Inputs)
	assignment.InputDigest = "sha256:" + hex.EncodeToString(sum[:])
	return assignment, payload
}

func TestFederationRefusesSeedsBeforeAnyWrite(t *testing.T) {
	fixture := newFixture(t)
	assignment, payload := fixture.sealedWipe(2, "00000000-0000-4000-8000-000000000121")
	hub := &Hub{API: fixture.fed.hub, Namespace: namespace, Cell: cellName}
	if hub.CarriesPayloads() {
		t.Fatal("ordinary federation advertises seed transport")
	}
	for _, candidate := range []*site.Payload{nil, &payload} {
		if err := hub.Deliver(fixture.ctx, assignment, candidate); !errors.Is(err, ErrBootstrapUnsupported) {
			t.Fatalf("deliver: %v", err)
		}
	}
	if len(fixture.fed.hub.(*fake.FakeDynamicClient).Actions()) != 0 {
		t.Fatal("refusal touched the hub API")
	}
}

// TestFederationCarriesAPayloadBesideItsHandoff: the hub writes the payload
// object before the handoff that names it; a worker that runs before the
// object reaches the cell stores nothing and is retried; the worker reads
// it; and answering the result deletes the hub's copy and so the cell's.
func TestFederationCarriesAPayloadBesideItsHandoff(t *testing.T) {
	f := newFixture(t)
	payloads := HandoffPayloads{Reader: f.cell.Client, Namespace: namespace, Cell: cellName}
	f.runner.Payloads = payloads
	assignment, payload := f.sealedWipe(3, "00000000-0000-4000-8000-000000000121")
	if err := f.hub.Deliver(f.ctx, assignment, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("an assignment naming a payload was delivered without it: %v", err)
	}
	altered := payload
	altered.Data = []byte(`{"userData":"other"}`)
	if err := f.hub.Deliver(f.ctx, assignment, &altered); !errors.Is(err, ErrConflict) {
		t.Fatalf("an altered payload was delivered: %v", err)
	}
	if err := f.hub.Deliver(f.ctx, assignment, &payload); err != nil {
		t.Fatal(err)
	}
	if err := f.hub.Deliver(f.ctx, assignment, &payload); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	handoff, err := f.hub.api().Get(f.ctx, AssignmentName(assignment), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if spec, _ := decode(handoff, nil); spec.Payload != PayloadName(assignment) || strings.Contains(spec.AssignmentJSON, string(payload.Data)) {
		t.Fatalf("handoff spec = %+v", spec)
	}
	// The handoff arrives first: the worker sends nothing and stores
	// nothing.
	f.fed.sync()
	if err := f.work(AssignmentName(assignment)); !errors.Is(err, ErrPayloadPending) {
		t.Fatalf("err = %v", err)
	}
	if _, found, _ := f.results.Get(device, assignment.Operation, assignment.Fence); found {
		t.Fatal("a result was stored without the payload")
	}
	f.fed.syncPayloads()
	if err := f.work(AssignmentName(assignment)); err != nil {
		t.Fatal(err)
	}
	f.observe()
	f.fed.sync()
	held, err := f.hub.Results(f.ctx)
	if err != nil || len(held) != 1 {
		t.Fatalf("results = %+v, %v", held, err)
	}
	if err := f.hub.Forget(f.ctx, held[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.hub.payloads().Get(f.ctx, PayloadName(assignment), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the hub kept the payload: %v", err)
	}
	f.fed.syncPayloads()
	if got, err := payloads.Get(f.ctx, assignment); err != nil || got != nil {
		t.Fatalf("the cell kept its copy: %v, %v", got, err)
	}
}

// TestACellRefusesAHandoffNamingAnotherPayload: the worker would be granted
// get on whatever payload the handoff names.
func TestACellRefusesAHandoffNamingAnotherPayload(t *testing.T) {
	f := newFixture(t)
	assignment, _ := f.sealedWipe(3, "00000000-0000-4000-8000-000000000131")
	data, _ := json.Marshal(assignment)
	for name, spec := range map[string]Spec{
		"another operation": {Cell: cellName, Device: device, AssignmentJSON: string(data), Payload: PayloadName(f.wipe(4, "00000000-0000-4000-8000-000000000132"))},
		"another object":    {Cell: cellName, Device: device, AssignmentJSON: string(data), Payload: "bmc-0123456789abcdef0123"},
		"no payload":        {Cell: cellName, Device: device, AssignmentJSON: string(data)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.deliver(AssignmentName(assignment), RoleAssignment, spec)
			if err := f.work(AssignmentName(assignment)); !errors.Is(err, ErrNotDelivered) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// TestTheHubSweepsPayloadsNoOperationNeeds deletes every payload of its
// cell not in the keep set: an operation that ended without an answered
// result, or a payload written before a crash left it without a handoff.
// It keeps the payloads still needed and touches no other cell's.
func TestTheHubSweepsPayloadsNoOperationNeeds(t *testing.T) {
	f := newFixture(t)
	kept, keptPayload := f.sealedWipe(3, "00000000-0000-4000-8000-000000000141")
	ended, endedPayload := f.sealedWipe(4, "00000000-0000-4000-8000-000000000142")
	for _, pair := range []struct {
		a site.Assignment
		p site.Payload
	}{{kept, keptPayload}, {ended, endedPayload}} {
		if err := f.hub.Deliver(f.ctx, pair.a, &pair.p); err != nil {
			t.Fatal(err)
		}
	}
	other := &Hub{BootstrapPayloads: true, API: f.hub.API, Namespace: namespace, Cell: "cell-example-b"}
	foreign, foreignPayload := f.sealedWipe(5, "00000000-0000-4000-8000-000000000143")
	if err := other.Deliver(f.ctx, foreign, &foreignPayload); err != nil {
		t.Fatal(err)
	}
	if err := f.hub.SweepPayloads(f.ctx, []site.Assignment{kept}); err != nil {
		t.Fatal(err)
	}
	exists := func(a site.Assignment) bool {
		_, err := f.hub.payloads().Get(f.ctx, PayloadName(a), metav1.GetOptions{})
		return err == nil
	}
	if !exists(kept) || exists(ended) || !exists(foreign) {
		t.Fatalf("kept %v, ended %v, other cell %v", exists(kept), exists(ended), exists(foreign))
	}
	// The next delivery writes a swept payload again, so a sweep racing a
	// delivery leaves the worker waiting, not failed.
	if err := f.hub.Deliver(f.ctx, ended, &endedPayload); err != nil || !exists(ended) {
		t.Fatalf("redelivery after a sweep: %v", err)
	}
}

// TestOnlyAMissingPayloadIsPending: a worker retries only while the payload
// has not arrived. A read it may not make is an error, and a payload that
// does not decode, or names another cell, refuses the handoff.
func TestOnlyAMissingPayloadIsPending(t *testing.T) {
	assignment, payload := newFixture(t).sealedWipe(3, "00000000-0000-4000-8000-000000000151")
	cases := map[string]struct {
		mutate func(f *rig)
		want   error
	}{
		"a payload that does not decode": {func(f *rig) {
			object := &MachineAllocationPayload{}
			_ = f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: PayloadName(assignment)}, object)
			object.Spec.Payload = "not base64!"
			_ = f.cell.Client.Update(f.ctx, object)
		}, ErrNotDelivered},
		"a payload for another cell": {func(f *rig) {
			object := &MachineAllocationPayload{}
			_ = f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: PayloadName(assignment)}, object)
			object.Spec.Cell = "cell-example-b"
			_ = f.cell.Client.Update(f.ctx, object)
		}, ErrNotDelivered},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.runner.Payloads = HandoffPayloads{Reader: f.cell.Client, Namespace: namespace, Cell: cellName}
			if err := f.hub.Deliver(f.ctx, assignment, &payload); err != nil {
				t.Fatal(err)
			}
			f.fed.sync()
			f.fed.syncPayloads()
			test.mutate(f)
			if err := f.work(AssignmentName(assignment)); !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
		})
	}
	t.Run("a read the worker may not make", func(t *testing.T) {
		f := newFixture(t)
		f.runner.Payloads = failingPayloads{errors.New("forbidden")}
		if err := f.hub.Deliver(f.ctx, assignment, &payload); err != nil {
			t.Fatal(err)
		}
		f.fed.sync()
		if err := f.work(AssignmentName(assignment)); err == nil || errors.Is(err, ErrPayloadPending) {
			t.Fatalf("err = %v, want the read error", err)
		}
	})
}

type failingPayloads struct{ err error }

func (p failingPayloads) Get(context.Context, site.Assignment) (*site.Payload, error) {
	return nil, p.err
}
func (failingPayloads) Delete(context.Context, site.Assignment) error { return nil }
func (failingPayloads) Prune(context.Context, string) error           { return nil }

// TestASweepDeletesOnlyThePayloadItListed: each delete carries the UID the
// sweep listed, so a payload replaced since the list is never removed.
func TestASweepDeletesOnlyThePayloadItListed(t *testing.T) {
	f := newFixture(t)
	ended, payload := f.sealedWipe(4, "00000000-0000-4000-8000-000000000161")
	if err := f.hub.Deliver(f.ctx, ended, &payload); err != nil {
		t.Fatal(err)
	}
	listed, err := f.hub.payloads().Get(f.ctx, PayloadName(ended), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The fake API server assigns no UIDs; this one does.
	listed.SetUID("payload-uid-1")
	if listed, err = f.hub.payloads().Update(f.ctx, listed, metav1.UpdateOptions{}); err != nil || listed.GetUID() == "" {
		t.Fatalf("set UID: %v", err)
	}
	var preconditions []*metav1.Preconditions
	f.hub.API.(*fake.FakeDynamicClient).PrependReactor("delete", "machineallocationpayloads", func(action k8stesting.Action) (bool, runtime.Object, error) {
		preconditions = append(preconditions, action.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions)
		return false, nil, nil
	})
	if err := f.hub.SweepPayloads(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(preconditions) != 1 || preconditions[0] == nil || preconditions[0].UID == nil || *preconditions[0].UID != listed.GetUID() {
		t.Fatalf("delete preconditions = %+v, want the listed UID %s", preconditions, listed.GetUID())
	}
}

// TestTheHubReadsTheSiteDeliveryDeclaration reads the declaration the
// site's observer publishes on the report handoff, follows its changes, and
// counts a missing or unreadable one as no declaration.
func TestTheHubReadsTheSiteDeliveryDeclaration(t *testing.T) {
	f := newFixture(t)
	if _, _, err := f.hub.DeliveryMethods(f.ctx, device); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	f.observe()
	if _, known, err := f.hub.DeliveryMethods(f.ctx, device); err != nil || known {
		t.Fatalf("a site with no declaration declared one: %v %v", known, err)
	}
	media := custody.OfferedMethod{Method: ops.DeliveryVirtualMedia, Addresses: ops.AddressesDataNetwork, MediaService: "https://192.0.2.10:8443"}
	declared := []custody.OfferedMethod{{Method: ops.DeliveryNetworkBoot}, media}
	var unreadable error
	f.cell.Delivery = func() ([]custody.OfferedMethod, error) { return declared, unreadable }
	f.observe()
	if methods, known, err := f.hub.DeliveryMethods(f.ctx, device); err != nil || !known || len(methods) != 2 || methods[1] != media {
		t.Fatalf("declaration = %+v, %v, %v", methods, known, err)
	}
	// The site removes network boot; the next report carries only media.
	declared = []custody.OfferedMethod{media}
	f.observe()
	if methods, known, _ := f.hub.DeliveryMethods(f.ctx, device); !known || len(methods) != 1 || methods[0] != media {
		t.Fatalf("a removed method is still declared: %+v", methods)
	}
	// A site may offer nothing: that is a declaration, not a missing one.
	declared = []custody.OfferedMethod{}
	f.observe()
	if methods, known, _ := f.hub.DeliveryMethods(f.ctx, device); !known || len(methods) != 0 {
		t.Fatalf("an empty declaration = %+v, %v", methods, known)
	}
	unreadable = errors.New("unreadable")
	f.observe()
	if _, known, _ := f.hub.DeliveryMethods(f.ctx, device); known {
		t.Fatal("an unreadable declaration keeps the last one")
	}
	// A report has no age limit: the site writes it only when it changes.
	unreadable = nil
	f.observe()
	if _, known, _ := f.hub.DeliveryMethods(f.ctx, device); !known {
		t.Fatal("a readable declaration is no declaration")
	}
}

// TestAReportIsValidWhateverTheClocksSay: the cell writes a report or a
// result once, so the hub accepts it however old it is and when the cell's
// clock is ahead of its own.
func TestAReportIsValidWhateverTheClocksSay(t *testing.T) {
	for name, offset := range map[string]time.Duration{"a cell clock ahead": 6 * time.Hour, "an old report": -30 * 24 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.cell.Now = func() time.Time { return time.Now().Add(offset) }
			if _, _, err := f.hub.Fence(f.ctx, device); err != nil {
				t.Fatal(err)
			}
			assignment := f.wipe(3, "00000000-0000-4000-8000-000000000171")
			if err := f.hub.Deliver(f.ctx, assignment, nil); err != nil {
				t.Fatal(err)
			}
			f.fed.sync()
			if err := f.work(AssignmentName(assignment)); err != nil {
				t.Fatal(err)
			}
			f.observe()
			if report, reported, err := f.hub.Fence(f.ctx, device); err != nil || !reported || report.Seen != 3 {
				t.Fatalf("report = %+v, %v, %v", report, reported, err)
			}
			if held, err := f.hub.Results(f.ctx); err != nil || len(held) != 1 || held[0].Result.Fence != 3 {
				t.Fatalf("results = %+v, %v", held, err)
			}
		})
	}
}

// TestARestartedSiteAdoptsTheResultItAlreadyReported is a site process that
// reported a result, then restarted with an empty store before the
// coordinator answered. The new process republishes that result and never
// runs the assignment again.
func TestARestartedSiteAdoptsTheResultItAlreadyReported(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000301")
	if err := f.hub.Deliver(f.ctx, assignment, nil); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	if err := f.work(AssignmentName(assignment)); err != nil {
		t.Fatal(err)
	}
	f.observe()
	reported, err := f.hub.Results(f.ctx)
	if err != nil || len(reported) != 1 {
		t.Fatalf("results = %+v, %v", reported, err)
	}

	store := site.NewStore(nil)
	results := site.NewResults(store)
	runner := &site.Runner{Site: cellName, Store: store, Results: results, Access: f.runner.Access, Kinds: f.runner.Kinds, Poll: 10 * time.Millisecond}
	f.cell = &SiteReconciler{BootstrapPayloads: true, Client: f.cell.Client, Reader: f.cell.Client, Namespace: namespace, Cell: cellName, Runner: runner}
	f.observe()
	f.cell.workers.Wait()
	if starts := f.cell.starts.Load(); starts != 0 {
		t.Fatalf("the restarted site started %d workers for an assignment it had already reported", starts)
	}
	if journal, _ := store.Journal(device); len(journal) != 0 {
		t.Fatalf("the restarted site journaled %v", journal)
	}
	adopted, found, err := results.Get(device, assignment.Operation, 3)
	if err != nil || !found || adopted.Phase != reported[0].Result.Phase {
		t.Fatalf("adopted %+v %v %v", adopted, found, err)
	}
	if again, err := f.hub.Results(f.ctx); err != nil || len(again) != 1 || again[0].Result.Phase != reported[0].Result.Phase {
		t.Fatalf("the hub no longer holds the result: %+v %v", again, err)
	}
}

// staleCache is a cell client whose cache still shows the handoff as it
// was. Its lists and its writes reach the API server.
type staleCache struct {
	ctrlclient.Client
	was *MachineAllocationHandoff
}

func (c staleCache) Get(_ context.Context, _ ctrlclient.ObjectKey, object ctrlclient.Object, _ ...ctrlclient.GetOption) error {
	c.was.DeepCopyInto(object.(*MachineAllocationHandoff))
	return nil
}

// resultTheCacheHasNotShown has the site write a result, and leaves the
// site's cache at the handoff as it was before that write. It returns the
// handoff with the result.
func (f *rig) resultTheCacheHasNotShown() *MachineAllocationHandoff {
	f.t.Helper()
	name := f.deliverWipe(f.wipe(3, "00000000-0000-4000-8000-000000000308"))
	if err := f.work(name); err != nil {
		f.t.Fatal(err)
	}
	was := f.handoff(name)
	f.observe()
	wrote := f.handoff(name)
	if was.Status.Observation.Result != nil || wrote.Status.Observation.Result == nil {
		f.t.Fatalf("the result is not the last write: %+v, then %+v", was.Status.Observation, wrote.Status.Observation)
	}
	f.cell.Client = staleCache{f.fed.cell, was}
	return wrote
}

// TestAResultIsWrittenOnce: a reconcile whose cache is behind the site's own
// write of a result does not write it again.
func TestAResultIsWrittenOnce(t *testing.T) {
	f := newFixture(t)
	wrote := f.resultTheCacheHasNotShown()
	f.observe()
	if after := f.handoff(wrote.Name); after.ResourceVersion != wrote.ResourceVersion {
		t.Fatalf("the site wrote the result again: %+v", after.Status.Observation)
	}
}

// TestAResultAnotherWriterTookIsWrittenAgain: a reconcile whose cache is
// behind writes a result again that another writer cleared, or replaced with
// a result of another fence. Only a result of this assignment's fence stands.
func TestAResultAnotherWriterTookIsWrittenAgain(t *testing.T) {
	for name, take := range map[string]func(*CellStatus){
		"cleared":  func(status *CellStatus) { status.Observation = nil },
		"replaced": func(status *CellStatus) { status.Observation.Result.Fence-- },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			wrote := f.resultTheCacheHasNotShown()
			taken := wrote.DeepCopy()
			take(&taken.Status)
			if err := f.fed.cell.Status().Update(f.ctx, taken); err != nil {
				t.Fatal(err)
			}
			f.observe()
			if after := f.handoff(wrote.Name).Status.Observation; after == nil || !sameObservation(*after, *wrote.Status.Observation) {
				t.Fatalf("the handoff carries %+v, not the site's result", after)
			}
		})
	}
}

// progress stores a progress result of the assignment's running worker, and
// has the site put it on the named handoff.
func (f *rig) progress(name string, assignment site.Assignment) {
	f.t.Helper()
	progress := custody.SiteResult{Site: cellName, Device: "server-example-001", Operation: assignment.Operation, Fence: assignment.Fence, Phase: ops.PhaseDispatched}
	if err := f.results.Progress(device, progress); err != nil {
		f.t.Fatal(err)
	}
	f.observe()
	if f.handoff(name).Status.Observation.Progress == nil {
		f.t.Fatal("the running worker's progress is not on the handoff")
	}
}

// TestAnotherProcessesResultIsKept: two site processes overlap, and the
// other one wrote the assignment's result. A reconcile whose cache shows
// neither that result nor its own last write keeps the result until the
// coordinator has answered it. Its own worker still runs, and the handoff
// carries the worker's progress neither beside that result nor after the
// answer.
func TestAnotherProcessesResultIsKept(t *testing.T) {
	for answered, kept := range map[string]bool{"false": true, "true": false} {
		t.Run("answered "+answered, func(t *testing.T) {
			f, other := newFixture(t), newFixture(t)
			assignment := f.wipe(3, "00000000-0000-4000-8000-000000000311")
			name := f.deliverWipe(assignment)
			was := f.handoff(name)
			f.progress(name, assignment)
			if err := other.work(other.deliverWipe(assignment)); err != nil {
				t.Fatal(err)
			}
			other.observe()
			handoff := f.handoff(name)
			handoff.Labels[AnsweredLabel] = answered
			if err := f.fed.cell.Update(f.ctx, handoff); err != nil {
				t.Fatal(err)
			}
			handoff.Status = other.handoff(name).Status
			if err := f.fed.cell.Status().Update(f.ctx, handoff); err != nil {
				t.Fatal(err)
			}
			f.cell.Client = staleCache{f.fed.cell, was}
			f.observe()
			if after := f.handoff(name).Status.Observation; (after.Result != nil) != kept || after.Began == nil || after.Progress != nil {
				t.Fatalf("the handoff carries %+v", after)
			}
		})
	}
}

// TestFederationCarriesASecretInstallationsPayloadOnlyWhenSet: a payload
// whose reference custody's snapshot derives travels only when the hub and
// the cell both carry bootstrap payloads.
func TestFederationCarriesASecretInstallationsPayloadOnlyWhenSet(t *testing.T) {
	f := newFixture(t)
	f.runner.Payloads = HandoffPayloads{Reader: f.cell.Client, Namespace: namespace, Cell: cellName}
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000141")
	data := []byte(`{"userData":"#cloud-config\n"}`)
	salt := make([]byte, 32)
	digest := sealed.Digest(salt, data)
	var inputs map[string]any
	_ = json.Unmarshal(assignment.Inputs, &inputs)
	inputs["bootstrapSecretRef"] = map[string]string{"name": "edge-worker-cloud-init"}
	assignment.Inputs, _ = json.Marshal(inputs)
	sum := sha256.Sum256(assignment.Inputs)
	assignment.InputDigest = "sha256:" + hex.EncodeToString(sum[:])
	assignment.Snapshot.Extra = map[string]string{sealed.SnapshotDigest: digest}
	payload := site.Payload{Ref: sealed.Name(assignment.Operation.Name, digest), Digest: digest, Salt: salt, Data: data}

	off := &Hub{API: f.fed.hub, Namespace: namespace, Cell: cellName}
	if err := off.Deliver(f.ctx, assignment, &payload); !errors.Is(err, ErrBootstrapUnsupported) {
		t.Fatalf("a hub without the setting: %v", err)
	}
	cellOff := &SiteReconciler{Client: f.cell.Client, Reader: f.cell.Client, Namespace: namespace, Cell: cellName, Runner: f.runner}
	if err := cellOff.work(f.ctx, assignment); !errors.Is(err, ErrBootstrapUnsupported) {
		t.Fatalf("a cell without the setting: %v", err)
	}
	if err := f.hub.Deliver(f.ctx, assignment, &payload); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	f.fed.syncPayloads()
	if err := f.work(AssignmentName(assignment)); err != nil {
		t.Fatal(err)
	}
	if result, found, _ := f.results.Get(device, assignment.Operation, assignment.Fence); !found || result.Phase != ops.PhaseSucceeded {
		t.Fatalf("result %+v, found %v", result, found)
	}
}

// TestTheHubReadsTheSiteRelayEndpoint reads the relay endpoint the site
// publishes on the report handoff, follows its changes, and counts a
// missing, invalid or unreadable one as none.
func TestTheHubReadsTheSiteRelayEndpoint(t *testing.T) {
	f := newFixture(t)
	if _, reported, err := f.hub.RelayEndpoint(f.ctx, device); err != nil || reported {
		t.Fatalf("an unobserved report has an endpoint: %v %v", reported, err)
	}
	f.fed.sync()
	f.observe()
	if _, reported, err := f.hub.RelayEndpoint(f.ctx, device); err != nil || reported {
		t.Fatalf("a site with no relay reported one: %v %v", reported, err)
	}
	endpoint := "https://relay.cell-example-a.example.com"
	var unreadable error
	f.cell.Relay = func() (string, error) { return endpoint, unreadable }
	f.observe()
	if got, reported, err := f.hub.RelayEndpoint(f.ctx, device); err != nil || !reported || got != endpoint {
		t.Fatalf("endpoint = %q, %v, %v", got, reported, err)
	}
	endpoint = "https://relay-2.cell-example-a.example.com:8443"
	f.observe()
	if got, reported, _ := f.hub.RelayEndpoint(f.ctx, device); !reported || got != endpoint {
		t.Fatalf("a changed endpoint = %q, %v", got, reported)
	}
	for _, invalid := range []string{"http://relay.example.com", "https://relay.example.com/path", ""} {
		endpoint = invalid
		f.observe()
		if got, reported, _ := f.hub.RelayEndpoint(f.ctx, device); reported {
			t.Fatalf("%q was published as %q", invalid, got)
		}
	}
	endpoint, unreadable = "https://relay.example.com", errors.New("unreadable")
	f.observe()
	if _, reported, _ := f.hub.RelayEndpoint(f.ctx, device); reported {
		t.Fatal("an unreadable endpoint keeps the last one")
	}
	// The delivery declaration and the relay endpoint are read apart.
	if _, known, _ := f.hub.DeliveryMethods(f.ctx, device); known {
		t.Fatal("a relay endpoint declared delivery methods")
	}
}

// TestAHoldBeforeTheFirstReportSaysWhatTheSiteErases writes a hold on a
// report handoff the site has not observed yet. That first observation
// still says what the site erases.
func TestAHoldBeforeTheFirstReportSaysWhatTheSiteErases(t *testing.T) {
	f := newFixture(t)
	// The hub's first read asks for the report handoff.
	if _, err := f.hub.ReleaseWipe(f.ctx, device); !errors.Is(err, custody.ErrReleaseWipeNotReported) {
		t.Fatal(err)
	}
	f.fed.sync()
	f.cell.ReleaseWipe = func() custody.WipeCapability { return site.OverwriteWipe }
	if err := f.cell.Hold(f.ctx, device, site.Hold{Name: "example"}); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	if erases, err := f.hub.ReleaseWipe(f.ctx, device); err != nil || !erases.Wipes() {
		t.Fatalf("a site that wipes, after a hold = %+v, %v", erases, err)
	}
}

// TestAHoldBeforeTheFirstReportSaysWhichBurnInImageTheSiteServes writes a
// hold on a report handoff the site has not observed yet. That first
// observation still carries the burn-in digest the site last read.
func TestAHoldBeforeTheFirstReportSaysWhichBurnInImageTheSiteServes(t *testing.T) {
	f := newFixture(t)
	// The hub's first read asks for the report handoff.
	if _, err := f.hub.BurnInDigest(f.ctx, device); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	digest := "sha256:" + strings.Repeat("a", 64)
	f.cell.BurnInDigest = func(context.Context) (string, error) { return digest, nil }
	f.cell.burnIn = &digest
	if err := f.cell.Hold(f.ctx, device, site.Hold{Name: "example"}); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	if got, err := f.hub.BurnInDigest(f.ctx, device); err != nil || got != digest {
		t.Fatalf("after a hold = %q, %v, want %q", got, err, digest)
	}
}

// TestTheHubReadsWhatTheSiteErases reads, from the report handoff, what the
// site's release wipe erases, follows a change, and counts a report that
// does not say, or says it erases nothing, as one that does not wipe. A site
// that has not reported yet is told apart, and still counts as one that does
// not wipe where a server is bound.
func TestTheHubReadsWhatTheSiteErases(t *testing.T) {
	f := newFixture(t)
	for _, state := range []string{"unwritten", "unobserved"} {
		if erases, err := f.hub.ReleaseWipe(f.ctx, device); !errors.Is(err, custody.ErrReleaseWipeNotReported) || !errors.Is(err, custody.ErrNoReleaseWipe) || erases.Wipes() {
			t.Fatalf("an %s report = %+v, %v, want not reported", state, erases, err)
		}
		f.fed.sync()
	}
	f.observe()
	if erases, err := f.hub.ReleaseWipe(f.ctx, device); err != nil || erases.Wipes() {
		t.Fatalf("a site that does not say wipes: %+v %v", erases, err)
	}
	reported := custody.WipeCapability{Protocols: []ops.DriveProtocol{ops.ProtocolNVMe}, Methods: []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase}, MaxDrives: 16, Installer: true}
	f.cell.ReleaseWipe = func() custody.WipeCapability { return reported }
	f.observe()
	erases, err := f.hub.ReleaseWipe(f.ctx, device)
	if err != nil || !slices.Equal(erases.Protocols, reported.Protocols) || !slices.Equal(erases.Methods, reported.Methods) || erases.MaxDrives != 16 || !erases.Installer {
		t.Fatalf("a site that wipes = %+v, %v", erases, err)
	}
	reported = custody.WipeCapability{Protocols: reported.Protocols}
	f.observe()
	if erases, _ := f.hub.ReleaseWipe(f.ctx, device); erases.Wipes() {
		t.Fatalf("a site that stopped wiping still wipes: %+v", erases)
	}
}

// TestProgressReachesTheHubUntilTheFinalResult: a running worker's progress
// is reported on its handoff, is never answered, is never adopted as a
// result by a restarted site, and gives way to the final result.
func TestProgressReachesTheHubUntilTheFinalResult(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000309")
	if err := f.hub.Deliver(f.ctx, assignment, nil); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	progress := custody.SiteResult{Site: cellName, Device: "server-example-001", Operation: assignment.Operation, Fence: 3, Phase: ops.PhaseDispatched, Evidence: json.RawMessage(`{"progress":1}`)}
	if err := f.results.Progress(device, progress); err != nil {
		t.Fatal(err)
	}
	f.observe()
	reported, err := f.hub.Results(f.ctx)
	if err != nil || len(reported) != 1 || reported[0].Result.Phase != ops.PhaseDispatched || string(reported[0].Result.Evidence) != `{"progress":1}` {
		t.Fatalf("results = %+v, %v", reported, err)
	}
	if err := f.hub.Forget(f.ctx, reported[0]); err != nil {
		t.Fatal(err)
	}
	if answered := f.handoff(AssignmentName(assignment)).Labels[AnsweredLabel]; answered != "" {
		t.Fatal("progress answered the assignment")
	}

	// A site that lost its store does not take the progress for a result.
	store := site.NewStore(nil)
	results := site.NewResults(store)
	runner := &site.Runner{Site: cellName, Store: store, Results: results, Access: f.runner.Access, Kinds: f.runner.Kinds, Poll: 10 * time.Millisecond}
	restarted := &SiteReconciler{BootstrapPayloads: true, Client: f.cell.Client, Reader: f.cell.Client, Namespace: namespace, Cell: cellName, Runner: runner, Dispatch: func() bool { return false }}
	previous := f.cell
	f.cell = restarted
	f.observe()
	if _, found, _ := results.Get(device, assignment.Operation, 3); found {
		t.Fatal("a restarted site adopted progress as the result")
	}
	f.cell = previous

	final := progress
	final.Phase, final.Evidence = ops.PhaseFailed, nil
	if _, err := f.results.Put(device, final); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.results.Progressed(device, assignment.Operation, 3); found {
		t.Fatal("the final result left the progress behind")
	}
	f.observe()
	reported, err = f.hub.Results(f.ctx)
	if err != nil || len(reported) != 1 || reported[0].Result.Phase != ops.PhaseFailed {
		t.Fatalf("results = %+v, %v", reported, err)
	}
	if observation := f.handoff(AssignmentName(assignment)).Status.Observation; observation == nil || observation.Progress != nil {
		t.Fatalf("observation = %+v", observation)
	}
}

func TestAnAnsweredProgressResultIsNoLongerReported(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000311")
	if err := f.hub.Deliver(f.ctx, assignment, nil); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	name := AssignmentName(assignment)
	f.progress(name, assignment)
	reported, err := f.hub.Results(f.ctx)
	if err != nil || len(reported) != 1 || !site.Progressing(reported[0].Result.Phase) {
		t.Fatalf("results = %+v, %v", reported, err)
	}
	if err := f.hub.Answer(f.ctx, reported[0]); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	if answered := f.handoff(name).Labels[AnsweredLabel]; answered != "true" {
		t.Fatal("the stale progress result was not answered")
	}
	if reported, err := f.hub.Results(f.ctx); err != nil || len(reported) != 0 {
		t.Fatalf("an answered progress result is still reported: %+v, %v", reported, err)
	}
	f.observe()
	if observation := f.handoff(name).Status.Observation; observation != nil && observation.Progress != nil {
		t.Fatalf("the cell still reports progress: %+v", observation.Progress)
	}
}

// TestTheHubReadsTheSitesBurnInDigest reads the digest of the burn-in image
// from the report handoff. The site follows a new image, keeps its last answer
// while the endpoint cannot be asked, and stops reporting an image that the
// endpoint no longer serves.
func TestTheHubReadsTheSitesBurnInDigest(t *testing.T) {
	f := newFixture(t)
	require := func(want, when string) {
		t.Helper()
		if got, err := f.hub.BurnInDigest(f.ctx, device); err != nil || got != want {
			t.Fatalf("%s: %q, %v, want %q", when, got, err, want)
		}
	}
	require("", "an unobserved report")
	f.fed.sync()
	f.observe()
	require("", "a site that runs no burn-in")

	first, second := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	digest, unreadable := first, error(nil)
	f.cell.BurnInDigest = func(context.Context) (string, error) { return digest, unreadable }
	f.cell.init()
	// Reading the endpoint wakes the report through the controller's channel.
	go func() {
		for range f.cell.finished {
		}
	}()
	read := func() error {
		err := f.cell.readBurnIn(f.ctx)
		f.observe()
		return err
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	require(first, "a site that serves an image")
	digest = second
	if err := read(); err != nil {
		t.Fatal(err)
	}
	require(second, "a new image")

	unreadable = errors.New("unreachable")
	if err := read(); err == nil {
		t.Fatal("an endpoint that cannot be asked is not an error")
	}
	require(second, "an endpoint that cannot be asked")
	// A new site process has no answer of its own yet.
	f.cell.burnIn = nil
	f.observe()
	require(second, "a restarted site before its first read")

	unreadable, digest = nil, "sha256:short"
	if err := read(); err == nil {
		t.Fatal("a malformed digest was taken")
	}
	require(second, "a malformed digest")
	digest = ""
	if err := read(); err != nil {
		t.Fatal(err)
	}
	require("", "an endpoint that serves no image")
}
