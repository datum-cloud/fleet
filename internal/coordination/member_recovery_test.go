package coordination

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMemberResolveToNoneRoundTrip(t *testing.T) {
	for _, outcome := range []string{"applied", "superseded", "manager-restart"} {
		t.Run(outcome, func(t *testing.T) { memberResolveRoundTrip(t, outcome) })
	}
}

func memberResolveRoundTrip(t *testing.T, outcome string) {
	fixture := newFixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	binding := site.MemberBinding{Device: device, UID: "incarnation", Project: "provider", Cell: cellName}
	fixture.cell.Member = &binding
	fixture.hub.ProviderProject = binding.Project
	root := t.TempDir()
	must(os.Chmod(root, 0700))
	sum := sha256.Sum256([]byte(device))
	dir := filepath.Join(root, "devices", fmt.Sprintf("%x", sum[:16]))
	must(os.MkdirAll(dir, 0700))
	seed, err := json.Marshal(map[string]any{"device": device, "memberBinding": binding, "fence": 12, "stopped": 11})
	must(err)
	must(os.WriteFile(filepath.Join(dir, "state.json"), seed, 0600))
	restart := func() {
		fixture.store, err = site.OpenRetainedStore(root, binding)
		must(err)
		fixture.results = site.NewResults(fixture.store)
		fixture.runner = &site.Runner{Store: fixture.store, Site: cellName}
	}
	restart()
	_, err = fixture.hub.ensure(ctx, ReportName(device), RoleReport, Spec{Cell: cellName, Device: device})
	must(err)
	fixture.fed.sync()
	fixture.observe()
	scheme := runtime.NewScheme()
	must(inventory.AddToScheme(scheme))
	must(ops.AddToScheme(scheme))
	must(metal.AddToScheme(scheme))
	registry, err := custody.DefaultRegistry()
	must(err)
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme)
	for _, kind := range registry.Kinds() {
		builder.WithStatusSubresource(kind.New())
	}
	api := builder.Build()
	deviceNamespace, deviceName, found := strings.Cut(binding.Device, "/")
	if !found {
		t.Fatal("fixture needs a namespaced device")
	}
	asset := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: deviceNamespace, Name: deviceName, UID: "incarnation"}}
	must(api.Create(ctx, asset))
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: asset.Namespace, Name: asset.Name, UID: "custody-id", Labels: map[string]string{ops.LabelDeviceUID: binding.UID}}, Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: asset.Name}, State: ops.CustodyUnverified, Holder: ops.Holder{Type: ops.HolderNone}, Conflicts: []string{"unverified import"}, Fence: 7}}
	must(api.Create(ctx, state))
	start := func() *delivery.Loop {
		sites := &delivery.Sites{PhysicalCell: cellName, CommissioningDeviceUID: binding.UID, Sites: map[string]delivery.Site{cellName: fixture.hub}, Reader: api, Registry: registry, Resolve: func(context.Context, *inventory.Device) string { return "synthetic-placement" }}
		coordinator := &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: asset.Namespace}}
		return &delivery.Loop{Client: api, Namespace: asset.Namespace, Coordinator: coordinator, Courier: &delivery.Courier{Client: api, Registry: registry, Coordinator: coordinator, Sites: sites, Namespace: asset.Namespace}}
	}
	loop := start()
	pass := func() { must(loop.Pass(ctx)); must(api.Get(ctx, ctrlclient.ObjectKeyFromObject(asset), state)) }
	pass()
	request := &ops.DeviceRecovery{ObjectMeta: metav1.ObjectMeta{Namespace: asset.Namespace, Name: "resolve-example", GenerateName: "resolve-", UID: "operation-id", CreationTimestamp: metav1.Now(), Labels: state.Labels}, Spec: ops.DeviceRecoverySpec{OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "staff", UID: "staff-id"}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "resolve inventory conflict"}}, DeviceRef: state.Spec.DeviceRef}, Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}, Evidence: ops.RecoveryEvidence{ObservedAt: metav1.Now(), Summary: "synthetic inspection"}}}
	must(api.Create(ctx, request))
	pass()
	must(api.Get(ctx, ctrlclient.ObjectKeyFromObject(request), request))
	if state.Spec.ActiveOperation == nil || state.Spec.ActiveOperation.Fence != 13 {
		t.Fatalf("not freshly admitted: %+v / %+v", state.Spec, request.Status)
	}
	assignment, err := delivery.Assignment(state, request)
	must(err)
	fixture.fed.sync()
	name := AssignmentName(assignment)
	for _, key := range []string{custody.PhysicalOperationUIDKey, custody.PhysicalCustodyUIDKey, custody.PhysicalDeviceUIDKey, custody.PhysicalRouteKey} {
		wrong := assignment
		wrong.Snapshot.Extra = maps.Clone(assignment.Snapshot.Extra)
		delete(wrong.Snapshot.Extra, key)
		if binding.Accepts(wrong) {
			t.Fatalf("accepted missing %s", key)
		}
	}
	for _, decision := range []ops.RecoveryDecision{ops.DecisionSettle, ops.DecisionRetire, ops.DecisionRetry, ops.DecisionDisposeDrive} {
		wrong := assignment
		spec := request.Spec
		spec.Decision = decision
		wrong.Inputs, err = json.Marshal(spec)
		must(err)
		wrong.InputDigest, err = custody.SpecDigest(spec)
		must(err)
		if binding.Accepts(wrong) {
			t.Fatalf("accepted %s", decision)
		}
	}
	older, err := os.OpenFile(filepath.Join(dir, "run.lock"), os.O_CREATE|os.O_RDWR, 0600)
	must(err)
	defer older.Close()
	must(unix.Flock(int(older.Fd()), unix.LOCK_EX))
	wait, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	err = fixture.cell.Work(wait, name, fixture.runner)
	cancel()
	if err == nil {
		t.Fatal("acknowledged while an older worker held the run lock")
	}
	must(unix.Flock(int(older.Fd()), unix.LOCK_UN))
	restart()
	retained, err := fixture.store.PeekFence(device)
	must(err)
	if retained.Seen != 13 || retained.Stopped != 11 || retained.RecoveryDigest != "" {
		t.Fatalf("incorrect interrupted admission: %+v", retained)
	}
	fixture.observe()
	pass()
	if state.Spec.State != ops.CustodyUnverified {
		t.Fatal("retaining the fence resolved custody")
	}
	wrong := assignment
	wrong.Snapshot.Extra = maps.Clone(assignment.Snapshot.Extra)
	wrong.Snapshot.Extra[custody.PhysicalOperationUIDKey] = "replacement"
	if err := fixture.runner.Fence(ctx, wrong); err == nil {
		t.Fatal("same fence reused by a different admission")
	}
	must(fixture.cell.Work(ctx, name, fixture.runner))
	restart()
	must(fixture.cell.Work(ctx, name, fixture.runner))
	fixture.observe()
	report, ok, err := fixture.hub.PhysicalFence(ctx, device, "incarnation")
	must(err)
	digest, err := assignment.Digest()
	must(err)
	if !ok || report.Seen != 13 || report.Stopped != 13 || report.RecoveryDigest != digest {
		t.Fatal("wrong durable acknowledgment", report)
	}
	results, err := fixture.hub.Results(ctx)
	must(err)
	journal, err := fixture.store.Journal(device)
	must(err)
	if len(results) != 0 || len(journal) != 0 {
		t.Fatal("recovery produced hardware work or a kind result")
	}
	object, err := fixture.hub.api().Get(ctx, ReportName(device), metav1.GetOptions{})
	must(err)
	fence := object.Object["status"].(map[string]any)["reflected"].([]any)[0].(map[string]any)["observation"].(map[string]any)["fence"].(map[string]any)
	for _, mismatch := range []string{"", "different-assignment"} {
		fence["recoveryDigest"] = mismatch
		_, err = fixture.hub.api().UpdateStatus(ctx, object, metav1.UpdateOptions{})
		must(err)
		pass()
		if state.Spec.State != ops.CustodyUnverified || state.Spec.ActiveOperation == nil {
			t.Fatal("numeric fence credited without exact proof")
		}
	}
	if outcome != "applied" {
		if outcome == "superseded" {
			fence["seen"], fence["stopped"], fence["recoveryDigest"] = int64(14), int64(14), digest
			_, err = fixture.hub.api().UpdateStatus(ctx, object, metav1.UpdateOptions{})
			must(err)
		} else {
			fixture.observe()
			loop = start()
		}
		if err := loop.Pass(ctx); err == nil {
			t.Fatal("obsolete delivery accepted")
		}
		must(api.Get(ctx, ctrlclient.ObjectKeyFromObject(asset), state))
		if state.Spec.ActiveOperation == nil || state.Spec.State != ops.CustodyUnverified {
			t.Fatal("obsolete ack applied")
		}
		return
	}
	fixture.observe()
	pass()
	if state.Spec.State != ops.CustodyVerified || state.Spec.Holder.Type != ops.HolderNone || state.Spec.LastResult == nil || state.Spec.LastResult.Phase != ops.PhaseSucceeded || state.Spec.LastResult.Fence != 13 {
		t.Fatalf("resolve not applied: %+v", state.Spec)
	}
}
