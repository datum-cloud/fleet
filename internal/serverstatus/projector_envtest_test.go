package serverstatus

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/envteststart"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestProjectorOnTheAPIServer runs the projector against a real API server
// with Fleet's CRDs: it writes one summary per server, keeps StageSince while
// the stage holds, skips unchanged writes, serves the selectable fields and
// printer columns, and deletes only the summaries it wrote.
func TestProjectorOnTheAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	root := filepath.Join("..", "..")
	environment := &envtest.Environment{CRDDirectoryPaths: []string{
		filepath.Join(root, "config", "base", "crd"),
		filepath.Join(root, "config", "components", "inventory", "crds"),
		filepath.Join(root, "config", "components", "device-operations", "crds"),
	}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme, apiextensionsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	clock := time.Now().UTC().Truncate(time.Second)
	burnIn := "sha256:" + strings.Repeat("a", 64)
	projector := &Projector{Reader: api, Writer: api, Namespace: namespace, Now: func() time.Time { return clock },
		BurnInDigest: func(context.Context, *inventory.Device) (string, error) { return burnIn, nil }}

	// A racked, discovered server registered for sale; a discovered server
	// not registered; a switch with no BMC; and a sale record whose Device
	// does not exist.
	device := func(name, serial string, bmc bool) *inventory.Device {
		d := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		d.Spec.ClaimRef = inventory.LocalReference{Name: name + "-slot"}
		d.Spec.DisplayName = name + ".rk01.example"
		d.Spec.Identity = inventory.DeviceIdentity{Model: "example-model", Serial: serial, SystemUUID: "00000000-0000-4000-8000-0000000000" + serial[len(serial)-2:]}
		if bmc {
			d.Spec.BMC = &inventory.BMC{Endpoint: endpoint}
			d.Spec.Function = inventory.DeviceFunctionServer
		}
		if err := api.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	discover := func(d *inventory.Device) {
		for _, kind := range discoveryOrder {
			d.Status.Conditions = append(d.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, Reason: "Observed", ObservedGeneration: d.Generation, LastTransitionTime: metav1.NewTime(clock)})
		}
		d.Status.Discovery = &inventory.DeviceDiscovery{
			Inventory: &inventory.ObservedInventory{ObservedAt: metav1.NewTime(clock.Add(-time.Minute)), Endpoint: endpoint},
			TLS:       &inventory.ObservedTLS{ObservedAt: metav1.NewTime(clock.Add(-time.Minute)), Endpoint: endpoint, PublicKeySHA256: "0000000000000000000000000000000000000000000000000000000000000001"},
		}
		if err := api.Status().Update(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	offered := device("example-server-a", "EXAMPLE-SERIAL-01", true)
	discover(offered)
	unregistered := device("example-server-b", "EXAMPLE-SERIAL-02", true)
	discover(unregistered)
	device("example-switch", "EXAMPLE-SERIAL-03", false)
	// What a Device does decides whether it is a server (inventory.IsServer),
	// not whether it has a BMC endpoint: a PDU with one is not a server, and a
	// server of a model classed server is one before its BMC is recorded.
	pdu := device("example-pdu", "EXAMPLE-SERIAL-04", true)
	pdu.Spec.Function = inventory.DeviceFunctionPower
	if err := api.Update(ctx, pdu); err != nil {
		t.Fatal(err)
	}
	model := &inventory.DeviceType{ObjectMeta: metav1.ObjectMeta{Name: "example-server-model", Namespace: namespace}}
	model.Spec.ManufacturerRef = inventory.LocalReference{Name: "example-maker"}
	model.Spec.DisplayName = "Example server model"
	model.Spec.Model = "example-model"
	model.Spec.Class = inventory.DeviceFunctionServer
	if err := api.Create(ctx, model); err != nil {
		t.Fatal(err)
	}
	typed := device("example-server-typed", "EXAMPLE-SERIAL-05", false)
	typed.Spec.DeviceTypeRef = &inventory.LocalReference{Name: model.Name}
	if err := api.Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	sale := func(name, deviceName string) *metal.MachineCapacity {
		c := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{PoolLabel: "example-pool"}}}
		c.Spec = metal.MachineCapacitySpec{DeviceRef: &metal.LocalReference{Name: deviceName}, DeviceClaimRef: metal.LocalReference{Name: deviceName + "-slot"}, AllocationPolicy: "Enabled", CleaningPolicyRef: metal.LocalReference{Name: "example-cleaning"}, ReclaimPolicy: "Retain", LocationRef: &metal.LocalReference{Name: "example-location"}}
		if err := api.Create(ctx, c); err != nil {
			t.Fatal(err)
		}
		at := metav1.NewTime(clock)
		c.Status.Conditions = []metav1.Condition{
			{Type: custody.ConditionPrepared, Status: metav1.ConditionTrue, Reason: "Commissioned", LastTransitionTime: at},
			{Type: custody.ConditionHealthy, Status: metav1.ConditionTrue, Reason: "EvidenceCurrent", LastTransitionTime: at},
			{Type: custody.ConditionAvailable, Status: metav1.ConditionTrue, Reason: "Available", LastTransitionTime: at},
		}
		if err := api.Status().Update(ctx, c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	capacity := sale("example-capacity-a", "example-server-a")
	// Planned capacity names a slot and no Device: it stands for no server.
	planned := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "example-capacity-planned", Namespace: namespace, Labels: map[string]string{PoolLabel: "example-pool"}}}
	planned.Spec = metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "example-slot"}, ExpectedMachineProfileRef: &metal.LocalReference{Name: "example-profile"}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}
	if err := api.Create(ctx, planned); err != nil {
		t.Fatal(err)
	}
	sale("example-capacity-ghost", "example-server-ghost")
	// A summary someone made by hand is never deleted.
	manual := &ops.ServerStatus{ObjectMeta: metav1.ObjectMeta{Name: "example-manual", Namespace: namespace}, Status: ops.ServerStatusStatus{Stage: ops.StagePlanned, Health: ops.HealthUnknown, HeldBy: ops.ServerHolder{Type: ops.HeldByNoOne}, ComputedAt: metav1.NewTime(clock)}}
	if err := api.Create(ctx, manual); err != nil {
		t.Fatal(err)
	}

	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	get := func(name string) *ops.ServerStatus {
		t.Helper()
		status := &ops.ServerStatus{}
		if err := api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, status); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return status
	}
	expect := func(name string, stage ops.ServerStage, health ops.ServerHealth, reason string) *ops.ServerStatus {
		t.Helper()
		status := get(name)
		if status.Status.Stage != stage || status.Status.Health != health || len(status.Status.Reasons) == 0 || status.Status.Reasons[0].Reason != reason {
			t.Fatalf("%s = %s/%s %+v, want %s/%s %s", name, status.Status.Stage, status.Status.Health, status.Status.Reasons, stage, health, reason)
		}
		if status.Labels[ManagedByLabel] != ManagedByValue {
			t.Fatalf("%s labels = %v", name, status.Labels)
		}
		return status
	}
	first := expect("example-server-a", ops.StageOffered, ops.HealthOK, "Available")
	if first.Status.DisplayName != "example-server-a.rk01.example" || first.Status.DeviceRef.UID != string(offered.UID) || first.Status.StageSince == nil || !first.Status.StageSince.Time.Equal(clock) || !first.Status.ForSale {
		t.Fatalf("offered summary = %+v", first.Status)
	}
	if first.Status.BurnInImageDigest != burnIn {
		t.Fatalf("the API server kept burn-in digest %q", first.Status.BurnInImageDigest)
	}
	expect("example-server-b", ops.StageReachable, ops.HealthOK, "NotRegistered")
	ghost := expect("example-server-ghost", ops.StagePlanned, ops.HealthNeedsAction, "Available")
	if ghost.Status.DeviceRef != nil || ghost.Status.MachineCapacityRef.Name != "example-capacity-ghost" {
		t.Fatalf("ghost = %+v", ghost.Status)
	}
	if err := api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "example-switch"}, &ops.ServerStatus{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a Device with no BMC and no sale record is not a server: %v", err)
	}
	for _, name := range []string{"example-pdu", "example-capacity-planned", "example-slot"} {
		if err := api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &ops.ServerStatus{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%s is not a server, so it has no summary: %v", name, err)
		}
	}
	expect("example-server-typed", ops.StageReceived, ops.HealthOK, "DiscoveryPending")

	// The selectable fields and printer columns are served.
	var listed ops.ServerStatusList
	if err := api.List(ctx, &listed, client.InNamespace(namespace), client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("status.stage", "Offered")}); err != nil {
		t.Fatal(err)
	}
	if len(listed.Items) != 1 || listed.Items[0].Name != "example-server-a" {
		t.Fatalf("stage=Offered lists %d", len(listed.Items))
	}
	if err := api.List(ctx, &listed, client.InNamespace(namespace), client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("status.displayName", "example-server-b.rk01.example")}); err != nil || len(listed.Items) != 1 {
		t.Fatalf("displayName selects %d: %v", len(listed.Items), err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := api.Get(ctx, client.ObjectKey{Name: "serverstatuses.fleet.datumapis.com"}, crd); err != nil {
		t.Fatal(err)
	}
	columns := map[string]string{}
	for _, column := range crd.Spec.Versions[0].AdditionalPrinterColumns {
		columns[column.Name] = column.JSONPath
	}
	for name, path := range map[string]string{"Stage": ".status.stage", "Health": ".status.health", "Next": ".status.next", "Held By": ".status.heldBy.summary", "Display Name": ".status.displayName"} {
		if columns[name] != path {
			t.Errorf("printer column %s = %q, want %q", name, columns[name], path)
		}
	}

	// An unchanged pass writes nothing.
	clock = clock.Add(10 * time.Second)
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	if again := get("example-server-a"); again.ResourceVersion != first.ResourceVersion {
		t.Fatal("an unchanged summary was rewritten")
	}

	// A reservation keeps the stage and its StageSince; taking the server
	// off sale moves it to Qualified from now.
	capacity.Spec.ReservedFor = &metal.TypedReference{APIGroup: ProjectGroup, Kind: "Project", Name: "example-project"}
	if err := api.Update(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(10 * time.Second)
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	reserved := expect("example-server-a", ops.StageOffered, ops.HealthOK, "Reserved")
	if !reserved.Status.StageSince.Time.Equal(first.Status.StageSince.Time) || reserved.Status.ReservedFor.Name != "example-project" || reserved.Status.ReservationSource != "MachineCapacity" {
		t.Fatalf("reserved = %+v", reserved.Status)
	}
	capacity.Spec.AllocationPolicy = "Disabled"
	if err := api.Update(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(10 * time.Second)
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	disabled := expect("example-server-a", ops.StageQualified, ops.HealthOK, "AllocationDisabled")
	if !disabled.Status.StageSince.Time.Equal(clock) || disabled.Status.Next != "Put up for sale" {
		t.Fatalf("disabled = %+v", disabled.Status)
	}

	// The gauge counts each state of the last pass, and reads zero again once
	// the cause is gone.
	counted := func(state string) float64 { return testutil.ToFloat64(stranded.WithLabelValues(state)) }
	capacity.Status.Conditions[2] = metav1.Condition{Type: custody.ConditionAvailable, Status: metav1.ConditionFalse, Reason: "WipeRequired", LastTransitionTime: metav1.NewTime(clock)}
	if err := api.Status().Update(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	expect("example-server-a", ops.StageQualified, ops.HealthNeedsAction, "WipeRequired")
	if states := testutil.CollectAndCount(stranded); counted("wipe_required") != 1 || counted("wipe_failed") != 0 || states != len(strandedStates) {
		t.Fatalf("%v servers need a wipe, %v failed one, in %d states", counted("wipe_required"), counted("wipe_failed"), states)
	}
	capacity.Status.Conditions[2] = metav1.Condition{Type: custody.ConditionAvailable, Status: metav1.ConditionFalse, Reason: "AllocationDisabled", LastTransitionTime: metav1.NewTime(clock)}
	if err := api.Status().Update(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	if counted("wipe_required") != 0 {
		t.Fatal("the gauge kept a server that is no longer stranded")
	}

	// A server that leaves is forgotten; the hand-made summary stays.
	if err := api.Delete(ctx, unregistered); err != nil {
		t.Fatal(err)
	}
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "example-server-b"}, &ops.ServerStatus{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the departed server's summary remains: %v", err)
	}
	get("example-manual")
}
