package capacity

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func deliveryScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

// slot is a planned slot: its DeviceClaim and a planned capacity for it.
func slot() (*inventory.DeviceClaim, *metal.MachineCapacity) {
	claim := &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: "rack-01-u12", Namespace: "default"}, Spec: inventory.DeviceClaimSpec{Lifecycle: inventory.ClaimInstallation,
		DeviceTypeRef: inventory.LocalReference{Name: "example-1u"}}}
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "rack-01-u12", Namespace: "default", Generation: 1}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: claim.Name},
		ExpectedMachineProfileRef: &metal.LocalReference{Name: "gpu"}, AllocationPolicy: "Disabled", CleaningPolicyRef: metal.LocalReference{Name: "tenant-reuse"}, ReclaimPolicy: "Retain"}}
	return claim, capacity
}

// recorded is a Device recorded at a claim, naming the DeviceType of its
// model: "Example 1U" is DeviceType example-1u.
func recorded(name, claim, model string, n int) *inventory.Device {
	return &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name)}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: claim},
		DeviceTypeRef: &inventory.LocalReference{Name: strings.ReplaceAll(strings.ToLower(strings.TrimSpace(model)), " ", "-")},
		Identity:      inventory.DeviceIdentity{Manufacturer: "Example Vendor", Model: model, Serial: name, SystemUUID: systemUUID(n)}}}
}

func systemUUID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// TestDeliveredFollowsTheSlot derives every Delivered state from the claim,
// the Devices recorded at it and the capacity spec.
func TestDeliveredFollowsTheSlot(t *testing.T) {
	claim, planned := slot()
	attached := planned.DeepCopyObject().(*metal.MachineCapacity)
	attached.Spec.DeviceRef = &metal.LocalReference{Name: "server-1"}
	retired := recorded("server-retired", claim.Name, "Example 1U", 7)
	retired.Spec.Lifecycle = inventory.DeviceRetired
	unidentified := recorded("panel", claim.Name, "Example 1U", 8)
	unidentified.Spec.Identity = inventory.DeviceIdentity{Model: "Example 1U", Unidentified: true, UnidentifiedReason: "no serial"}
	elsewhere := recorded("server-elsewhere", "rack-01-u14", "Example 1U", 9)
	other := recorded("server-1", claim.Name, "Example 2U", 1)
	// The model text is evidence, not the match: the DeviceType is.
	untyped := recorded("server-1", claim.Name, "Example 1U", 1)
	untyped.Spec.DeviceTypeRef = nil
	retyped := recorded("server-1", claim.Name, "Example 1U", 1)
	retyped.Spec.DeviceTypeRef.Name = "example-1u-rev-b"
	incomplete := func(change func(*inventory.DeviceSpec)) []client.Object {
		device := recorded("server-1", claim.Name, "Example 1U", 1)
		change(&device.Spec)
		return []client.Object{claim, device}
	}
	for name, test := range map[string]struct {
		capacity *metal.MachineCapacity
		objects  []client.Object
		status   metav1.ConditionStatus
		reason   string
	}{
		"nothing recorded":              {planned, []client.Object{claim, elsewhere}, metav1.ConditionFalse, metal.ReasonAwaitingDelivery},
		"only retired or unidentified":  {planned, []client.Object{claim, retired, unidentified}, metav1.ConditionFalse, metal.ReasonAwaitingDelivery},
		"the expected model":            {planned, []client.Object{claim, recorded("server-1", claim.Name, "Example 1U", 1), retired}, metav1.ConditionFalse, metal.ReasonArrived},
		"another model":                 {planned, []client.Object{claim, other}, metav1.ConditionFalse, metal.ReasonMismatch},
		"no hardware model":             {planned, []client.Object{claim, untyped}, metav1.ConditionFalse, metal.ReasonMismatch},
		"same model text, another type": {planned, []client.Object{claim, retyped}, metav1.ConditionFalse, metal.ReasonMismatch},
		"two candidates":                {planned, []client.Object{claim, recorded("server-1", claim.Name, "Example 1U", 1), recorded("server-2", claim.Name, "Example 1U", 2)}, metav1.ConditionFalse, metal.ReasonMismatch},
		"no system UUID":                {planned, incomplete(func(s *inventory.DeviceSpec) { s.Identity.SystemUUID = "" }), metav1.ConditionFalse, metal.ReasonIdentityIncomplete},
		"no serial":                     {planned, incomplete(func(s *inventory.DeviceSpec) { s.Identity.Serial = "" }), metav1.ConditionFalse, metal.ReasonIdentityIncomplete},
		"placeholders": {planned, incomplete(func(s *inventory.DeviceSpec) {
			s.Identity.Serial, s.Identity.SystemUUID = "None", "ffffffff-ffff-ffff-ffff-ffffffffffff"
		}), metav1.ConditionFalse, metal.ReasonIdentityIncomplete},
		"half a provider reference": {planned, incomplete(func(s *inventory.DeviceSpec) { s.ProviderHostRef = &inventory.ExternalReference{System: "example"} }), metav1.ConditionFalse, metal.ReasonIdentityIncomplete},
		"no claim":                  {planned, nil, metav1.ConditionUnknown, metal.ReasonDeviceClaimMissing},
		"attached":                  {attached, nil, metav1.ConditionTrue, metal.ReasonAttached},
	} {
		t.Run(name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(test.objects...).Build()
			got, err := (&Projector{Reader: reader}).Delivery(context.Background(), test.capacity)
			if err != nil || got.Type != metal.ConditionDelivered || got.Status != test.status || got.Reason != test.reason || got.ObservedGeneration != test.capacity.Generation {
				t.Fatalf("Delivered = %+v, %v; want %s %s", got, err, test.status, test.reason)
			}
			if missing, ok := map[string]string{"no system UUID": "a system UUID", "no serial": "a serial", "placeholders": "a serial that is not a placeholder and a valid system UUID",
				"half a provider reference": "a complete provider host reference"}[name]; ok && got.Message != "Device server-1 is recorded at the slot, but cannot be attached until it records "+missing+"." {
				t.Fatalf("message %q does not name %s", got.Message, missing)
			}
			if name == "two candidates" && got.Message != "More than one candidate Device is recorded at the slot: server-1, server-2." {
				t.Fatalf("message %q does not name both candidates", got.Message)
			}
			if name == "another model" && got.Message != "Device server-1 is hardware model example-2u, but the slot expects example-1u." {
				t.Fatalf("message %q does not say which model", got.Message)
			}
			if name == "no hardware model" && got.Message != "Device server-1 names no hardware model, but the slot expects example-1u." {
				t.Fatalf("message %q does not say the model is missing", got.Message)
			}
		})
	}
}

// TestDeliveredIsUnknownWhenUnread: a claim or Device read that fails is
// written Unknown, replacing an earlier Arrived, and the error is returned.
// Attached capacity reads the Devices at its slot too.
func TestDeliveredIsUnknownWhenUnread(t *testing.T) {
	claim, capacity := slot()
	capacity.Status.Conditions = []metav1.Condition{{Type: metal.ConditionDelivered, Status: metav1.ConditionFalse, Reason: metal.ReasonArrived, LastTransitionTime: metav1.Now()}}
	failure := errors.New("the API server is unavailable")
	for name, funcs := range map[string]interceptor.Funcs{
		"the claim": {Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if _, ok := object.(*inventory.DeviceClaim); ok {
				return failure
			}
			return c.Get(ctx, key, object, opts...)
		}},
		"the Devices": {List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*inventory.DeviceList); ok {
				return failure
			}
			return c.List(ctx, list, opts...)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			stored := capacity.DeepCopyObject().(*metal.MachineCapacity)
			c := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(claim, stored, recorded("server-1", claim.Name, "Example 1U", 1)).WithStatusSubresource(stored).WithInterceptorFuncs(funcs).Build()
			projector := &Projector{Reader: c, Writer: c, Namespace: "default"}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(stored), stored); err != nil {
				t.Fatal(err)
			}
			if _, err := projector.Project(context.Background(), stored); !errors.Is(err, failure) {
				t.Fatalf("project = %v; want the read error", err)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(stored), stored); err != nil {
				t.Fatal(err)
			}
			if delivered := apiMeta.FindStatusCondition(stored.Status.Conditions, metal.ConditionDelivered); delivered == nil || delivered.Status != metav1.ConditionUnknown || delivered.Reason != metal.ReasonInventoryUnreadable {
				t.Fatalf("Delivered = %+v; want Unknown", delivered)
			}
		})
	}
	attached := capacity.DeepCopyObject().(*metal.MachineCapacity)
	attached.Spec.DeviceRef = &metal.LocalReference{Name: "server-1"}
	unreadable := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return failure
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return failure },
	}).Build()
	if got, err := (&Projector{Reader: unreadable}).Delivery(context.Background(), attached); !errors.Is(err, failure) || got.Status != metav1.ConditionUnknown || got.Reason != metal.ReasonInventoryUnreadable {
		t.Fatalf("attached Delivered = %+v, %v; an unreadable inventory is never Attached", got, err)
	}
}

// TestADeviceRecordedAtTheSlotReportsArrived records a Device at a planned
// slot. The next projection pass reports Arrived; nothing but the
// projector's status write touches the capacity. A projector started afresh
// over the same records derives the same status and writes nothing.
func TestADeviceRecordedAtTheSlotReportsArrived(t *testing.T) {
	ctx := context.Background()
	claim, capacity := slot()
	c := fake.NewClientBuilder().WithScheme(deliveryScheme(t)).WithObjects(claim, capacity).WithStatusSubresource(capacity).Build()
	projector := &Projector{Reader: c, Writer: c, Namespace: "default", Cleaning: Fixed(map[string]string{"tenant-reuse": "digest"})}
	delivered := func() (*metal.MachineCapacity, *metav1.Condition) {
		t.Helper()
		stored := &metal.MachineCapacity{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(capacity), stored); err != nil {
			t.Fatal(err)
		}
		return stored, apiMeta.FindStatusCondition(stored.Status.Conditions, metal.ConditionDelivered)
	}
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	before, condition := delivered()
	if condition == nil || condition.Reason != metal.ReasonAwaitingDelivery {
		t.Fatalf("Delivered = %+v; want AwaitingDelivery", condition)
	}
	if err := c.Create(ctx, recorded("server-1", claim.Name, "Example 1U", 1)); err != nil {
		t.Fatal(err)
	}
	if err := projector.ProjectAll(ctx); err != nil {
		t.Fatal(err)
	}
	after, condition := delivered()
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != metal.ReasonArrived {
		t.Fatalf("Delivered = %+v; want Arrived", condition)
	}
	if !reflect.DeepEqual(before.Spec, after.Spec) || !reflect.DeepEqual(before.Labels, after.Labels) || !reflect.DeepEqual(before.Annotations, after.Annotations) {
		t.Fatalf("the capacity changed beyond its status: %+v -> %+v", before.Spec, after.Spec)
	}
	for _, kind := range []string{"Prepared", "Healthy", "Available"} {
		if condition := apiMeta.FindStatusCondition(after.Status.Conditions, kind); condition == nil || condition.Status != metav1.ConditionFalse {
			t.Fatalf("%s = %+v; an arrived Device does not make planned capacity a machine", kind, condition)
		}
	}

	// A restart: a new projector over the same records.
	restarted := &Projector{Reader: c, Writer: c, Namespace: "default", Cleaning: Fixed(map[string]string{"tenant-reuse": "digest"})}
	if changed, err := restarted.Project(ctx, after); err != nil || changed {
		t.Fatalf("a restarted projector rewrote status: %v, %v", changed, err)
	}
	blank := after.DeepCopyObject().(*metal.MachineCapacity)
	blank.Status = metal.MachineCapacityStatus{}
	recomputed, err := restarted.Delivery(ctx, blank)
	if err != nil {
		t.Fatal(err)
	}
	if recomputed.Status != condition.Status || recomputed.Reason != condition.Reason || recomputed.Message != condition.Message {
		t.Fatalf("recomputed %+v; stored %+v", recomputed, condition)
	}
}
