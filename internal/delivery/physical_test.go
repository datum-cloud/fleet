package delivery

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type physicalProbe struct {
	Site
	confirmed   bool
	assignments []site.Assignment
	failRead    int
	failure     error
	report      custody.SiteFence
	results     []site.Stored
}

func TestCommissioningRouteOptIn(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{UID: "asset"}}
	meta := metav1.ObjectMeta{Labels: map[string]string{ops.LabelDeviceUID: "asset"}}
	for _, test := range []struct {
		op      ops.Operation
		allowed bool
	}{
		{&ops.DeviceRecovery{ObjectMeta: meta, Spec: ops.DeviceRecoverySpec{Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}}}, true},
		{&ops.DeviceCommissioning{ObjectMeta: meta}, true},
		{&ops.DeviceCommissioning{}, false},
		{&ops.DeviceRecovery{ObjectMeta: meta, Spec: ops.DeviceRecoverySpec{Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderAllocation}}}, false},
		{&ops.DeviceWipe{ObjectMeta: meta}, false},
	} {
		for _, pin := range []string{"", "replacement", "asset"} {
			device.UID = types.UID(pin)
			sites := &Sites{Commissioning: true}
			if sites.physicalOperation(device, test.op) != (pin == "asset" && test.allowed) {
				t.Fatalf("pin %q operation %#v", pin, test.op)
			}
		}
	}
}

func (*physicalProbe) DeliveryMethods(context.Context, string) ([]custody.OfferedMethod, bool, error) {
	return nil, true, nil
}

func (probe *physicalProbe) PhysicalFence(context.Context, string, types.UID) (custody.SiteFence, bool, error) {
	if probe.failRead > 0 {
		probe.failRead--
		if probe.failRead == 0 {
			return custody.SiteFence{}, false, probe.failure
		}
	}
	return probe.report, probe.confirmed, nil
}
func (probe *physicalProbe) Deliver(_ context.Context, assignment site.Assignment, _ *site.Payload) error {
	probe.assignments = append(probe.assignments, assignment)
	return nil
}
func (probe *physicalProbe) Results(context.Context) ([]site.Stored, error) {
	return probe.results, nil
}
func (probe *physicalProbe) Forget(context.Context, site.Stored) error {
	probe.results = nil
	return nil
}

func TestRegistrationRequiresFreshPhysicalWork(t *testing.T) {
	for _, scenario := range []string{"restart-recover", "delivery-missing", "admission-error", "result-binding", "boot-evidence-refresh"} {
		t.Run(scenario, func(t *testing.T) { exercisePhysical(t, scenario) })
	}
}

func exercisePhysical(t *testing.T, scenario string) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{ops.AddToScheme, inventory.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, kind := range registry.Kinds() {
		builder.WithStatusSubresource(kind.New())
	}
	store := builder.Build()
	remote := &physicalProbe{report: custody.SiteFence{Seen: 12, Stopped: 11}}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "registered", Namespace: "inventory", UID: "asset", Generation: 1}, Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: "https://bmc.example"}, Identity: inventory.DeviceIdentity{SystemUUID: "00000000-0000-4000-8000-000000000001"}}}
	observed := metav1.Now()
	device.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{ObservedAt: observed, Endpoint: device.Spec.BMC.Endpoint, PublicKeySHA256: strings.Repeat("a", 64)}, Inventory: &inventory.ObservedInventory{ObservedAt: observed, Endpoint: device.Spec.BMC.Endpoint, Systems: []inventory.ObservedSystem{{ID: "A", UUID: device.Spec.Identity.SystemUUID}}}}
	device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	if err := store.Create(ctx, device); err != nil {
		t.Fatal(err)
	}
	start := func() *Loop {
		sites := &Sites{PhysicalCell: "member", Sites: map[string]Site{"member": remote}, Reader: store, Registry: registry, Resolve: func(context.Context, *inventory.Device) string { return "placement" }}
		coordinator := &custody.Coordinator{Client: store, Registry: registry, Sites: sites, Config: custody.Config{Namespace: "inventory"}}
		return &Loop{Client: store, Namespace: "inventory", Coordinator: coordinator, Courier: &Courier{Client: store, Registry: registry, Coordinator: coordinator, Sites: sites, Namespace: "inventory"}}
	}
	loop := start()
	if scenario == "boot-evidence-refresh" {
		sites := loop.Courier.Sites
		sites.Commissioning = true
		request := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{UID: "new-request", Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}}
		request.Namespace = device.Namespace
		request.Spec.DeviceRef.Name = device.Name
		remote.confirmed = true
		var originalToken string
		for index, want := range []bool{true, false, true} {
			remote.report.CommissioningUUID, remote.report.CommissioningKey = "", ""
			if want {
				remote.report.CommissioningUUID, remote.report.CommissioningKey = device.Spec.Identity.SystemUUID, device.Status.Discovery.TLS.PublicKeySHA256
			}
			token, allowed := sites.AdmissionRoute(ctx, device, request)
			if index == 0 {
				originalToken = token
			}
			if token == "" || token != originalToken || allowed != want {
				t.Fatalf("observation %d: route unchanged=%t, admitted=%t, want %t", index, token == originalToken, allowed, want)
			}
		}
		return
	}
	pass := func() {
		t.Helper()
		if err := loop.Pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	inert := func() {
		t.Helper()
		pass()
		for _, kind := range registry.Kinds() {
			list := kind.NewList()
			if err := store.List(ctx, list); err != nil || len(kind.Items(list)) != 0 {
				t.Fatalf("unexpected %s: %v", kind.GVK.Kind, err)
			}
		}
		var capacities metal.MachineCapacityList
		if err := store.List(ctx, &capacities); err != nil || len(capacities.Items) != 0 {
			t.Fatal("registration published capacity", err)
		}
		projection, err := (&capacity.Projector{Reader: store}).Evaluate(ctx, &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: device.Namespace}, Spec: metal.MachineCapacitySpec{DeviceRef: metal.LocalReference{Name: device.Name}, AllocationPolicy: "Enabled"}})
		if err != nil || projection.Available() {
			t.Fatal("registration made Device available", err)
		}
		if len(remote.assignments) != 0 {
			t.Fatal("registration dispatched work")
		}
	}
	inert()
	state := &ops.DeviceCustody{}
	load := func() {
		t.Helper()
		if err := store.Get(ctx, client.ObjectKeyFromObject(device), state); err != nil {
			t.Fatal(err)
		}
	}
	load()
	state.UID = "custody-original"
	if err := store.Update(ctx, state); err != nil {
		t.Fatal(err)
	}
	device.Spec.DisplayName = "updated inventory record"
	if err := store.Update(ctx, device); err != nil {
		t.Fatal(err)
	}
	inert()
	loop = start()
	inert()
	request := func(name string) *ops.DevicePowerOperation {
		op := &ops.DevicePowerOperation{ObjectMeta: metav1.ObjectMeta{Name: name, GenerateName: "power-", Namespace: device.Namespace, UID: types.UID(name), CreationTimestamp: metav1.NewTime(time.Now()), Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}, Spec: ops.DevicePowerOperationSpec{OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "staff", UID: "staff-id"}, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "requested power on"}}}, ExpectedSystemUUID: device.Spec.Identity.SystemUUID, Action: "On"}}
		if err := store.Create(ctx, op); err != nil {
			t.Fatal(err)
		}
		return op
	}
	stale := request("power-stale")
	remote.confirmed = true
	pass()
	if err := store.Get(ctx, client.ObjectKeyFromObject(stale), stale); err != nil || stale.Status.Phase != ops.PhaseFailed || stale.Status.Reason != custody.ReasonSiteNotConfirmed || len(remote.assignments) != 0 {
		t.Fatalf("stale operation: %+v, %v", stale.Status, err)
	}
	fresh := request("power-fresh")
	if scenario == "admission-error" {
		remote.failRead, remote.failure = 2, errors.New("lost report")
		if err := loop.Settle(ctx, device.Name); !errors.Is(err, remote.failure) {
			t.Fatal("admission did not observe second-read error", err)
		}
		pass()
		load()
		if state.Spec.ActiveOperation != nil || len(remote.assignments) != 0 {
			t.Fatal("readmission after evidence returned")
		}
		return
	}
	if _, allowed := loop.Courier.Sites.AdmissionRoute(ctx, device, &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{UID: "fresh-wipe"}}); allowed {
		t.Fatal("non-power operation accepted on confirmed route")
	}
	pass()
	if len(remote.assignments) != 1 {
		store.Get(ctx, client.ObjectKeyFromObject(fresh), fresh)
		t.Fatalf("fresh operation: %+v", fresh.Status)
	}
	assignment := remote.assignments[0]
	legacy := assignment.Snapshot
	legacy.Extra = maps.Clone(legacy.Extra)
	delete(legacy.Extra, custody.PhysicalDeviceUIDKey)
	sites := loop.Courier.Sites
	if !sites.Current(ctx, device, legacy) {
		t.Fatal("matching legacy physical route rejected")
	}
	sites.Commissioning = true
	if sites.Current(ctx, device, legacy) {
		t.Fatal("commissioning accepted missing device identity")
	}
	sites.Commissioning = false
	legacy.Extra[custody.PhysicalDeviceUIDKey] = ""
	if sites.Current(ctx, device, legacy) {
		t.Fatal("explicitly empty device identity accepted")
	}
	delete(legacy.Extra, custody.PhysicalDeviceUIDKey)
	legacy.Extra[custody.PhysicalRouteKey] = "obsolete-route-token"
	if sites.Current(ctx, device, legacy) {
		t.Fatal("legacy snapshot accepted on changed route")
	}
	if loop.Courier.Sites.Current(ctx, device, ops.DeviceSnapshot{}) {
		t.Fatal("legacy admission acquired physical route")
	}
	if assignment.Operation.Name != fresh.Name || assignment.Fence <= 12 || assignment.Snapshot.Extra[custody.PhysicalRouteKey] == "" || assignment.Snapshot.Extra[custody.PhysicalOperationUIDKey] != string(fresh.UID) || assignment.Snapshot.Extra[custody.PhysicalDeviceUIDKey] != string(device.UID) {
		t.Fatal("not a fresh routed admission", assignment)
	}
	if scenario == "delivery-missing" {
		remote.failRead = 2
		for range 2 {
			if err := loop.Courier.Deliver(ctx, device.Name); err == nil {
				t.Fatal("old admission delivered")
			}
		}
		if len(remote.assignments) != 1 {
			t.Fatal("old admission revived")
		}
		return
	}
	if scenario == "result-binding" {
		offer := func(origin site.Assignment, want bool) {
			t.Helper()
			digest, err := origin.Digest()
			if err != nil {
				t.Fatal(err)
			}
			remote.results = []site.Stored{{Device: origin.Device, Result: custody.SiteResult{Device: device.Name, Operation: origin.Operation, Fence: origin.Fence, Phase: ops.PhaseFailed, AssignmentDigest: digest}}}
			if err := loop.Courier.Collect(ctx); err != nil {
				t.Fatal(err)
			}
			load()
			if (state.Spec.ActiveOperation == nil) != want {
				t.Fatalf("result credited=%t want %t", state.Spec.ActiveOperation == nil, want)
			}
		}
		for _, key := range []string{custody.PhysicalCustodyUIDKey, custody.PhysicalOperationUIDKey, custody.PhysicalDeviceUIDKey, custody.PhysicalRouteKey} {
			old := assignment
			old.Snapshot.Extra = maps.Clone(assignment.Snapshot.Extra)
			old.Snapshot.Extra[key] = "predecessor"
			offer(old, false)
		}
		load()
		state.UID = "recreated"
		if err := store.Update(ctx, state); err != nil {
			t.Fatal(err)
		}
		offer(assignment, false)
		state.UID = "custody-original"
		if err := store.Update(ctx, state); err != nil {
			t.Fatal(err)
		}
		offer(assignment, true)
		return
	}
	loop = start()
	if err := loop.Pass(ctx); err == nil || len(remote.assignments) != 1 {
		t.Fatal("restart redelivered old work", err)
	}
	now := assignment.Deadline.Add(custody.DefaultSkewMargin)
	loop.Coordinator.Now = func() time.Time { return now }
	pass()
	load()
	hold := state.Spec.RecoveryHold
	if hold == nil {
		t.Fatal("deadline did not hold power")
	}
	now = now.Add(time.Minute)
	stamp := metav1.NewTime(now.Truncate(time.Second))
	device.Status.Discovery.Inventory.ObservedAt = stamp
	device.Status.Discovery.TLS.ObservedAt = stamp
	device.Status.Discovery.Inventory.Systems[0].PowerState = "Off"
	if err := store.Update(ctx, device); err != nil {
		t.Fatal(err)
	}
	recovery := &ops.DeviceRecovery{ObjectMeta: metav1.ObjectMeta{Namespace: device.Namespace, Name: "settle-power", GenerateName: "settle-", UID: "settle-uid", CreationTimestamp: stamp, Labels: fresh.Labels}, Spec: ops.DeviceRecoverySpec{OperationEnvelope: fresh.Spec.OperationEnvelope, Decision: ops.DecisionSettle, Hold: &ops.HeldOperationReference{Kind: hold.Kind, Name: hold.Name, Fence: hold.Fence}, Evidence: ops.RecoveryEvidence{ObservedAt: stamp, Summary: "observed settled state", Data: map[string]string{custody.SettlePowerState: "Off"}}}}
	if err := store.Create(ctx, recovery); err != nil {
		t.Fatal(err)
	}
	pass()
	load()
	if len(remote.assignments) != 2 || remote.assignments[1].Operation.Kind != "DeviceRecovery" || state.Spec.RecoveryHold == nil {
		store.Get(ctx, client.ObjectKeyFromObject(recovery), recovery)
		t.Fatalf("expected fence-only recovery: %+v", recovery.Status)
	}
	fence := remote.assignments[1].Fence
	remote.report = custody.SiteFence{Seen: fence, Stopped: fence}
	pass()
	load()
	if state.Spec.RecoveryHold != nil || state.Spec.LastResult.Phase != ops.PhaseSucceeded || len(remote.assignments) != 2 {
		t.Fatal("settlement did not require and consume confirmed stop fence")
	}
}
