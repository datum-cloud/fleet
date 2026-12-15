package registration

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// claim records a planned slot, expecting the model api.device records. It
// is written in the provider project, as staff write it, so the DeviceClaim
// model check admits it once the webhook is installed.
func (api *liveAPI) claim(name string) *inventory.DeviceClaim {
	api.t.Helper()
	api.model("test", "default")
	claim := &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: inventory.DeviceClaimSpec{Lifecycle: inventory.ClaimInstallation,
		DeviceTypeRef: inventory.LocalReference{Name: "test"}, Placement: inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-example"}}}}
	if err := api.actor("operator", "system:masters").Create(context.Background(), claim); err != nil {
		api.t.Fatal(err)
	}
	return claim
}

// planned builds the create staff send to mark a slot as capacity before its
// server arrives.
func (api *liveAPI) planned(claim string) *metal.MachineCapacity {
	return &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: CapacityName(claim), Namespace: "default", Labels: map[string]string{PoolLabel: "gpu-reserved"}, Annotations: map[string]string{OperationAnnotation: "operation-" + claim}},
		Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: claim}, ExpectedMachineProfileRef: &metal.LocalReference{Name: "gpu"}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
}

// TestPlannedCapacityThroughTheWebhook runs the planned-capacity rules behind
// the packaged webhooks against a real API server: a planned create, a
// reservation, attaching the arrived Device, the Device staying fixed, the
// DeviceClaim kept while capacity names it, and two attaches racing.
func TestPlannedCapacityThroughTheWebhook(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	if err := api.admin.Create(ctx, &metal.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Spec: metal.MachineProfileSpec{CPU: metal.CPURequirement{Architecture: "amd64", Cores: 2}, Memory: metal.MemoryRequirement{Capacity: "2Gi"}}}); err != nil {
		t.Fatal(err)
	}
	api.installHandler(&Handler{Projects: []string{"datum-cloud"}, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "datum-cloud", UID: "project-1"}, Client: api.admin}, nil
	}, Authorize: Authorize, Projectors: []string{"capacity-projector"}})
	operator := api.actor("operator", "system:masters")
	current := func(capacity *metal.MachineCapacity) *metal.MachineCapacity {
		t.Helper()
		out := &metal.MachineCapacity{}
		if err := api.admin.Get(ctx, client.ObjectKeyFromObject(capacity), out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// attach sets the Device on the stored capacity and pins its current
	// incarnation and version.
	attach := func(capacity *metal.MachineCapacity, device *inventory.Device) *metal.MachineCapacity {
		t.Helper()
		if err := api.admin.Get(ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		next := current(capacity)
		next.Spec.DeviceRef = &metal.LocalReference{Name: device.Name}
		next.Annotations[DeviceUIDAnnotation], next.Annotations[DeviceVersionAnnotation] = string(device.UID), device.ResourceVersion
		return next
	}

	t.Run("a planned slot is marked, reserved and attached", func(t *testing.T) {
		api.claim("slot-arrives")
		capacity := api.planned("slot-arrives")
		missing := capacity.DeepCopyObject().(*metal.MachineCapacity)
		missing.Spec.ExpectedMachineProfileRef.Name = "absent"
		requireDenied(t, operator.Create(ctx, missing, client.DryRunAll), "expected MachineProfile absent does not exist")
		if err := operator.Create(ctx, capacity); err != nil {
			t.Fatalf("planned create: %v", err)
		}
		reserved := current(capacity)
		reserved.Spec.ReservedFor = &metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"}
		if err := operator.Update(ctx, reserved); err != nil {
			t.Fatalf("reserving planned capacity: %v", err)
		}
		// The CRD's tenant-kind check applies as on installed capacity.
		unsupported := current(capacity)
		unsupported.Spec.ReservedFor = &metal.TypedReference{APIGroup: "example.com", Kind: "Team", Name: "consumer-example"}
		if err := operator.Update(ctx, unsupported); !apierrors.IsInvalid(err) {
			t.Fatalf("reserving for an unsupported tenant kind: %v", err)
		}
		enabled := current(capacity)
		enable(enabled)
		if err := operator.Update(ctx, enabled); err == nil {
			t.Fatal("planned capacity was enabled")
		}

		device := api.device("arrives", "default", "arrives-serial", "a5555555-5555-5555-5555-555555555555")
		widened := attach(capacity, device)
		widened.Labels[PoolLabel] = "general"
		requireDenied(t, operator.Update(ctx, widened), "change nothing else in the same write")
		if err := operator.Update(ctx, attach(capacity, device)); err != nil {
			t.Fatalf("attach: %v", err)
		}
		attached := current(capacity)
		if attached.Spec.DeviceName() != device.Name || attached.Spec.ReservedFor == nil || attached.Spec.ReservedFor.Name != "consumer-example" || attached.Labels[PoolLabel] != "gpu-reserved" {
			t.Fatalf("attach rewrote the capacity: %+v", attached)
		}

		changed := current(capacity)
		changed.Spec.DeviceRef = &metal.LocalReference{Name: "another-device"}
		if err := operator.Update(ctx, changed); err == nil {
			t.Fatal("an attached Device was changed")
		}
		cleared := current(capacity)
		cleared.Spec.DeviceRef = nil
		if err := operator.Update(ctx, cleared); err == nil {
			t.Fatal("an attached Device was cleared")
		}
	})

	t.Run("a mismatched or ambiguous slot is not attached", func(t *testing.T) {
		claim := api.claim("slot-mismatch")
		capacity := api.planned(claim.Name)
		if err := operator.Create(ctx, capacity); err != nil {
			t.Fatal(err)
		}
		device := api.device("mismatch", "default", "mismatch-serial", "a6666666-6666-6666-6666-666666666666")
		api.model("planned-model", "default")
		claim.Spec.DeviceTypeRef.Name = "planned-model"
		if err := operator.Update(ctx, claim); err != nil {
			t.Fatal(err)
		}
		requireDenied(t, operator.Update(ctx, attach(capacity, device)), "its DeviceClaim expects")
		// Staff correct the claim to accept the substitute; then a second
		// identified Device recorded at the slot makes it ambiguous.
		claim.Spec.DeviceTypeRef.Name = "test"
		if err := operator.Update(ctx, claim); err != nil {
			t.Fatal(err)
		}
		second := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "mismatch-second", Namespace: "default"}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: claim.Name}, Identity: inventory.DeviceIdentity{Model: "test", Serial: "second-serial", SystemUUID: "a7777777-7777-7777-7777-777777777777"}}}
		if err := api.admin.Create(ctx, second); err != nil {
			t.Fatal(err)
		}
		requireDenied(t, operator.Update(ctx, attach(capacity, device)), "another identified Device (mismatch-second)")
		api.retire(second)
		if err := operator.Update(ctx, attach(capacity, device)); err != nil {
			t.Fatalf("attach once the slot is resolved: %v", err)
		}
	})

	t.Run("a planned capacity blocks no other registration", func(t *testing.T) {
		api.claim("slot-waiting")
		if err := operator.Create(ctx, api.planned("slot-waiting")); err != nil {
			t.Fatal(err)
		}
		if err := operator.Create(ctx, api.registration(api.device("unrelated", "default", "unrelated-serial", "a8888888-8888-8888-8888-888888888888"))); err != nil {
			t.Fatalf("registration beside planned capacity: %v", err)
		}
	})

	t.Run("a DeviceClaim is kept while capacity names it", func(t *testing.T) {
		claim := api.claim("slot-removed")
		capacity := api.planned(claim.Name)
		capacity.Spec.ReservedFor = &metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"}
		if err := operator.Create(ctx, capacity); err != nil {
			t.Fatal(err)
		}
		requireDenied(t, operator.Delete(ctx, claim), "capacity slot-removed names the DeviceClaim")
		// Reserved planned capacity is deleted freely; then the claim goes.
		if err := operator.Delete(ctx, current(capacity)); err != nil {
			t.Fatalf("deleting reserved planned capacity: %v", err)
		}
		if err := operator.Delete(ctx, claim); err != nil {
			t.Fatalf("deleting a claim no capacity names: %v", err)
		}
		if api.exists(claim) {
			t.Fatal("the claim survived")
		}
		requireDenied(t, operator.Create(ctx, api.planned(claim.Name)), "DeviceClaim slot-removed does not exist")
	})

	// The slot the staging suite's planned-delivery test drives, as staff
	// would write it through the webhook: that suite writes the capacity as
	// an administrator, so this checks that the same slot passes admitted
	// create, configuration, attach and enable. Only what registration
	// requires differs: the default namespace, the operation annotation, the
	// pool label key, and the cleaning policy set after the create.
	t.Run("the staging slot is attached and enabled through admission", func(t *testing.T) {
		if err := api.admin.Create(ctx, &metal.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "general-purpose-24c-128g"}, Spec: metal.MachineProfileSpec{CPU: metal.CPURequirement{Architecture: "amd64", Cores: 48}, Memory: metal.MemoryRequirement{Capacity: "128Gi"}}}); err != nil {
			t.Fatal(err)
		}
		if err := api.admin.Create(ctx, &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "example-cleaning", Namespace: InventoryNamespace}, Spec: ops.CleaningPolicySpec{Assurance: ops.AssuranceClear,
			Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD}, Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}}}}); err != nil {
			t.Fatal(err)
		}
		const name = "slot-example-01"
		api.model("example", InventoryNamespace)
		if err := operator.Create(ctx, &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: InventoryNamespace}, Spec: inventory.DeviceClaimSpec{
			Lifecycle:     inventory.ClaimInstallation,
			DeviceTypeRef: inventory.LocalReference{Name: "example"},
			Placement:     inventory.Placement{Scope: "RackUnits", RackRef: &inventory.LocalReference{Name: "rack-example-01"}, Position: 12, Height: 1, Face: "front"},
		}}); err != nil {
			t.Fatal(err)
		}
		reserved := metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"}
		capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: CapacityName(name), Namespace: InventoryNamespace, Labels: map[string]string{PoolLabel: "example"}, Annotations: map[string]string{OperationAnnotation: "operation-" + name}},
			Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: name}, ExpectedMachineProfileRef: &metal.LocalReference{Name: "general-purpose-24c-128g"},
				LocationRef: &metal.LocalReference{Name: "us-central-1"}, ReservedFor: &reserved, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
		if err := operator.Create(ctx, capacity); err != nil {
			t.Fatalf("planned create: %v", err)
		}
		configured := current(capacity)
		configured.Spec.CleaningPolicyRef.Name = "example-cleaning"
		if err := operator.Update(ctx, configured); err != nil {
			t.Fatalf("setting the cleaning policy of planned capacity: %v", err)
		}
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: InventoryNamespace, Labels: map[string]string{"fleet.datumapis.com/hardware-model": "example"}}, Spec: inventory.DeviceSpec{
			ClaimRef:      inventory.LocalReference{Name: name},
			DeviceTypeRef: &inventory.LocalReference{Name: "example"},
			Identity:      inventory.DeviceIdentity{Model: "example", Serial: "serial-server-example-001", SystemUUID: "00000000-0000-4000-8000-000000000101"},
			BMC:           &inventory.BMC{Endpoint: "https://192.0.2.1:443"},
			Interfaces:    []inventory.Interface{{Name: "primary", MACAddress: "02:00:00:00:00:01"}},
		}}
		if err := api.admin.Create(ctx, device); err != nil {
			t.Fatal(err)
		}
		if err := operator.Update(ctx, attach(capacity, device)); err != nil {
			t.Fatalf("admitted attach: %v", err)
		}
		enabled := current(capacity)
		enabled.Spec.AllocationPolicy = "Enabled"
		if err := operator.Update(ctx, enabled); err != nil {
			t.Fatalf("admitted enable: %v", err)
		}
		final := current(capacity)
		if final.Spec.AllocationPolicy != "Enabled" || final.Spec.DeviceName() != device.Name || final.Spec.ReservedFor == nil || *final.Spec.ReservedFor != reserved || final.Spec.LocationRef.Name != "us-central-1" || final.Spec.ExpectedMachineProfileRef.Name != "general-purpose-24c-128g" {
			t.Fatalf("the slot after attach and enable: %+v", final.Spec)
		}
	})

	t.Run("two attaches of one capacity persist once", func(t *testing.T) {
		api.claim("slot-race")
		capacity := api.planned("slot-race")
		if err := operator.Create(ctx, capacity); err != nil {
			t.Fatal(err)
		}
		device := api.device("race", "default", "race-serial", "a9999999-9999-9999-9999-999999999999")
		// Both writers read the same version of the planned capacity.
		writes := []*metal.MachineCapacity{attach(capacity, device), attach(capacity, device)}
		var workers sync.WaitGroup
		results := make(chan error, len(writes))
		for _, write := range writes {
			workers.Add(1)
			go func() {
				defer workers.Done()
				results <- operator.Update(ctx, write)
			}()
		}
		workers.Wait()
		close(results)
		wins := 0
		for err := range results {
			switch {
			case err == nil:
				wins++
			case apierrors.IsConflict(err):
			default:
				t.Fatalf("unexpected attach failure: %v", err)
			}
		}
		if wins != 1 {
			t.Fatalf("wanted exactly one attach, got %d", wins)
		}
		// The loser retries on the new version and is refused: the Device is
		// already attached.
		retry := current(capacity)
		retry.Spec.DeviceRef = &metal.LocalReference{Name: "race-other"}
		if err := operator.Update(ctx, retry); err == nil || !strings.Contains(err.Error(), "set once") {
			t.Fatalf("a second attach on the attached capacity: %v", err)
		}
	})
}

// TestDeviceClaimDeletionInADeletingNamespace checks the guard's one teardown
// exemption against a real API server: a claim that capacity names is kept
// while its namespace lives and deleted once the namespace is being deleted.
func TestDeviceClaimDeletionInADeletingNamespace(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	// Registration admits capacity only in the default namespace, so the
	// capacity in another namespace is written before the webhook exists.
	namespace := api.namespace("teardown")
	claim := &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: "slot-teardown", Namespace: namespace.Name}, Spec: inventory.DeviceClaimSpec{Lifecycle: inventory.ClaimInstallation,
		DeviceTypeRef: inventory.LocalReference{Name: "test"}, Placement: inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-example"}}}}
	if err := api.admin.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	capacity := api.planned(claim.Name)
	capacity.Namespace = namespace.Name
	if err := api.admin.Create(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	api.installWebhook()
	operator := api.actor("operator", "system:masters")
	requireDenied(t, operator.Delete(ctx, claim), "capacity slot-teardown names the DeviceClaim")
	// No namespace controller runs here, so the namespace stays Terminating.
	if err := api.admin.Delete(ctx, namespace); err != nil {
		t.Fatal(err)
	}
	if err := operator.Delete(ctx, claim); err != nil {
		t.Fatalf("deleting a claim in a deleting namespace: %v", err)
	}
	if api.exists(claim) {
		t.Fatal("the claim survived")
	}
}

// TestClaimModelThroughTheWebhook runs the DeviceClaim model check behind the
// packaged webhook against a real API server: a claim must name a catalog
// model that fits its rack span, and an update that keeps the model is not
// routed to the service at all.
func TestClaimModelThroughTheWebhook(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	api.model("test", "default")
	server := api.installWebhook()
	operator := api.actor("operator", "system:masters")
	slot := func(name, model string, height int32) *inventory.DeviceClaim {
		return &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: inventory.DeviceClaimSpec{Lifecycle: inventory.ClaimInstallation,
			DeviceTypeRef: inventory.LocalReference{Name: model}, Placement: inventory.Placement{Scope: "RackUnits", RackRef: &inventory.LocalReference{Name: "rack9"}, Position: 12, Height: height, Face: "front"}}}
	}
	requireDenied(t, operator.Create(ctx, slot("slot-absent", "absent", 1)), "hardware model absent is not in the catalog")
	requireDenied(t, operator.Create(ctx, slot("slot-tall", "test", 2)), "placement height 2U does not match the 1U height of hardware model test")
	claim := slot("slot-fits", "test", 1)
	if err := operator.Create(ctx, claim); err != nil {
		t.Fatalf("a claim for a catalog model that fits: %v", err)
	}
	moved := claim.DeepCopyObject().(*inventory.DeviceClaim)
	moved.Spec.DeviceTypeRef.Name = "absent"
	requireDenied(t, operator.Update(ctx, moved), "hardware model absent is not in the catalog")

	// With the service gone, a write that keeps the model is still admitted;
	// one that sets it fails closed.
	server.Close()
	renamed := claim.DeepCopyObject().(*inventory.DeviceClaim)
	renamed.Spec.DisplayName = "Rack 9 U12"
	if err := api.admin.Update(ctx, renamed); err != nil {
		t.Fatalf("an update that keeps the model was routed to the service: %v", err)
	}
	if err := operator.Create(ctx, slot("slot-outage", "test", 1)); err == nil {
		t.Fatal("a claim was created while the model check was unavailable")
	}
}
