package capacity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func guardScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

// guardDevice is an Active Device with current discovery.
func guardDevice(name string, n int, labels map[string]string) *inventory.Device {
	const endpoint = "https://192.0.2.10"
	now := metav1.Now()
	return &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid"), Generation: 1, Labels: labels},
		Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: endpoint}, Identity: inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-" + name, SystemUUID: systemUUID(n)}},
		Status: inventory.DeviceStatus{Conditions: []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: now}, TLS: &inventory.ObservedTLS{ObservedAt: now, Endpoint: endpoint, PublicKeySHA256: "key-" + name}}}}
}

func guardPlan(name string, labels map[string]string, supersedes ...string) *ops.DeviceCommissioningPlan {
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid"), Generation: 1},
		Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "operator"}, DeviceSelector: metav1.LabelSelector{MatchLabels: labels}, Supersedes: supersedes}}
	plan.Spec.Content.BurnIn.Method = ops.HTTPSBootBurnIn
	return plan
}

// passedUnder is the Device's passed commissioning under the plan.
func passedUnder(t *testing.T, device *inventory.Device, plan *ops.DeviceCommissioningPlan, finished time.Time) *ops.DeviceCommissioning {
	t.Helper()
	operation, err := custody.NewCommissioning(device, plan, ops.Creator{Username: "operator"}, "intake")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(ops.CommissioningEvidence{Plan: operation.Spec.Plan.ApprovedPlanReference, Result: ops.CommissioningPassed,
		SerialNumber: device.Spec.Identity.Serial, SystemUUID: device.Spec.Identity.SystemUUID, BMCPublicKeySHA256: device.Status.Discovery.TLS.PublicKeySHA256})
	if err != nil {
		t.Fatal(err)
	}
	at := metav1.NewTime(finished)
	operation.Name, operation.GenerateName = device.Name+"-passed", ""
	operation.Status = ops.OperationStatus{Phase: ops.PhaseSucceeded, FinishedAt: &at, Admission: &ops.OperationAdmission{Fence: 1}, Evidence: &runtime.RawExtension{Raw: raw}}
	return operation
}

func deletingPlan(name string) func([]ops.DeviceCommissioningPlan) []ops.DeviceCommissioningPlan {
	return func(plans []ops.DeviceCommissioningPlan) []ops.DeviceCommissioningPlan {
		return slices.DeleteFunc(plans, func(plan ops.DeviceCommissioningPlan) bool { return plan.Name == name })
	}
}

func addingPlan(plan *ops.DeviceCommissioningPlan) func([]ops.DeviceCommissioningPlan) []ops.DeviceCommissioningPlan {
	return func(plans []ops.DeviceCommissioningPlan) []ops.DeviceCommissioningPlan { return append(plans, *plan) }
}

// TestOnlyAQualificationThatCountsIsLost deletes the current plan of one
// server in each state a qualification can be in.
func TestOnlyAQualificationThatCountsIsLost(t *testing.T) {
	scheme := guardScheme(t)
	labels := map[string]string{"example.com/model": "example"}
	start := time.Now().Add(-time.Hour)
	type world struct {
		device *inventory.Device
		plan   *ops.DeviceCommissioningPlan
		passed *ops.DeviceCommissioning
		others []client.Object
	}
	allocation := func(w *world, adopted bool, after time.Duration) *metal.MachineAllocation {
		out := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "allocation-example", Namespace: "default", Labels: map[string]string{metal.LabelDeviceUID: string(w.device.UID)}, CreationTimestamp: metav1.NewTime(start.Add(after))}}
		out.Spec.DeviceRef.Name = w.device.Name
		if adopted {
			out.Spec.Adoption = &metal.MachineAdoption{}
		}
		return out
	}
	for name, test := range map[string]struct {
		change func(*world)
		lost   bool
	}{
		"qualified":          {func(*world) {}, true},
		"held by a customer": {func(w *world) { w.others = append(w.others, allocation(w, false, time.Minute)) }, true},
		"adopted before":     {func(w *world) { w.others = append(w.others, allocation(w, true, -time.Minute)) }, true},
		"stale discovery": {func(w *world) {
			w.device.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(start.Add(-1000 * time.Hour))
		}, true},
		"decommissioning":                {func(w *world) { w.device.Spec.Lifecycle = inventory.DeviceDecommissioning }, true},
		"never commissioned":             {func(w *world) { w.passed.Status = ops.OperationStatus{} }, false},
		"adopted since":                  {func(w *world) { w.others = append(w.others, allocation(w, true, time.Minute)) }, false},
		"another incarnation":            {func(w *world) { w.device.UID = "recreated" }, false},
		"the plan changed":               {func(w *world) { w.plan.UID = "recreated" }, false},
		"the plan is ambiguous":          {func(w *world) { w.others = append(w.others, guardPlan("another", labels)) }, false},
		"the BMC key changed":            {func(w *world) { w.device.Status.Discovery.TLS.PublicKeySHA256 = "another" }, false},
		"the BMC reports another server": {func(w *world) { w.device.Status.Conditions[0].Status = metav1.ConditionFalse }, false},
		"the serial changed":             {func(w *world) { w.device.Spec.Identity.Serial = "another" }, false},
		"a later run failed": {func(w *world) {
			failed := w.passed.DeepCopyObject().(*ops.DeviceCommissioning)
			at := metav1.NewTime(start.Add(time.Minute))
			failed.Name, failed.Status.Phase, failed.Status.Evidence, failed.Status.FinishedAt = "failed", ops.PhaseFailed, nil, &at
			w.others = append(w.others, failed)
		}, false},
		"retired":      {func(w *world) { w.device.Spec.Lifecycle = inventory.DeviceRetired }, false},
		"unidentified": {func(w *world) { w.device.Spec.Identity.Unidentified = true }, false},
		"being deleted": {func(w *world) {
			now := metav1.Now()
			w.device.DeletionTimestamp, w.device.Finalizers = &now, []string{"example.com/held"}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := &world{device: guardDevice("server", 1, labels), plan: guardPlan("current", labels)}
			w.passed = passedUnder(t, w.device, w.plan, start)
			test.change(w)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(w.others, w.device, w.plan, w.passed)...).Build()
			lost, err := Disqualifies(context.Background(), reader, "default", deletingPlan(w.plan.Name))
			if err != nil || (len(lost) == 1) != test.lost {
				t.Fatalf("lost %+v, %v; want lost %v", lost, err, test.lost)
			}
			if test.lost && lost[0] != (Disqualified{Device: "server", Reason: custody.ReasonNoCurrentPlan}) {
				t.Fatalf("lost %+v", lost)
			}
		})
	}
}

// TestDisqualifiesReadsEachListOnceAndFailsOnAny also covers forbidden
// allocations, which the projector itself reads as not Prepared.
func TestDisqualifiesReadsEachListOnceAndFailsOnAny(t *testing.T) {
	labels := map[string]string{"example.com/model": "example"}
	plan := guardPlan("current", labels)
	objects := []client.Object{plan}
	for n := range 3 {
		device := guardDevice(fmt.Sprintf("server-%d", 2-n), n, labels)
		objects = append(objects, device, passedUnder(t, device, plan, time.Now()))
	}
	cause := map[string]error{"unavailable": errors.New("unavailable"), "forbidden": apierrors.NewForbidden(schema.GroupResource{Resource: "example"}, "", nil)}
	lists := map[string]int{}
	var failing string
	var failure error
	reader := fake.NewClientBuilder().WithScheme(guardScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			kind := strings.TrimSuffix(fmt.Sprintf("%T", list)[strings.LastIndex(fmt.Sprintf("%T", list), ".")+1:], "List")
			lists[kind]++
			if kind == failing {
				return failure
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	lost, err := Disqualifies(context.Background(), reader, "default", deletingPlan("current"))
	if err != nil || len(lost) != 3 || lost[0].Device != "server-0" || lost[2].Device != "server-2" {
		t.Fatalf("lost %+v, %v; want all three, sorted", lost, err)
	}
	want := map[string]string{"Device": "devices.fleet.datumapis.com", "DeviceCommissioningPlan": "devicecommissioningplans.fleet.datumapis.com",
		"DeviceCommissioning": "devicecommissionings.fleet.datumapis.com", "MachineAllocation": "machineallocations.metal.datumapis.com"}
	if len(lists) != len(want) {
		t.Fatalf("listed %v", lists)
	}
	for kind, count := range lists {
		if want[kind] == "" || count != 1 {
			t.Fatalf("listed %v; want each kind once", lists)
		}
	}
	for kind, resource := range want {
		for name, err := range cause {
			failing, failure = kind, err
			lost, got := Disqualifies(context.Background(), reader, "default", deletingPlan("current"))
			var unread *UnreadableError
			if lost != nil || !errors.As(got, &unread) || unread.Resource.String() != resource || !errors.Is(got, err) || apierrors.IsForbidden(got) != (name == "forbidden") {
				t.Errorf("%s %s: lost %+v, %v", name, resource, lost, got)
			}
		}
	}
}

// TestTheGuardAgreesWithTheProjector stores every subset of a pool of plans,
// then creates each missing one and deletes each stored one. The guard's
// answer must be what the projector reports before and after the write.
func TestTheGuardAgreesWithTheProjector(t *testing.T) {
	ctx, scheme := context.Background(), guardScheme(t)
	model, one := map[string]string{"example.com/model": "example"}, map[string]string{"example.com/unit": "one"}
	both := map[string]string{"example.com/model": "example", "example.com/unit": "one"}
	pool := []*ops.DeviceCommissioningPlan{guardPlan("plan-a", model), guardPlan("plan-b", one), guardPlan("plan-c", model, "plan-a"), guardPlan("plan-d", model, "plan-c", "plan-b"), guardPlan("plan-e", one, "plan-d")}
	devices := []*inventory.Device{guardDevice("under-a", 1, model), guardDevice("under-b", 2, both), guardDevice("under-c", 3, both), guardDevice("under-d-stale", 4, model), guardDevice("under-a-rekeyed", 5, model)}
	var fixed []client.Object
	var capacities []*metal.MachineCapacity
	for index, plan := range []int{0, 1, 2, 3, 0} {
		device := devices[index]
		fixed = append(fixed, passedUnder(t, device, pool[plan], time.Now()), device)
		capacities = append(capacities, &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: device.Name, Namespace: "default"},
			Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}}})
	}
	devices[3].Status.Discovery.Inventory.ObservedAt = metav1.NewTime(time.Now().Add(-1000 * time.Hour))
	devices[4].Status.Discovery.TLS.PublicKeySHA256 = "another"
	conditions := func(reader client.Reader, capacity *metal.MachineCapacity) (prepared, healthy *metav1.Condition) {
		projection, err := (&Projector{Reader: reader}).Evaluate(ctx, capacity)
		if err != nil {
			t.Fatal(err)
		}
		return apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionPrepared), apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionHealthy)
	}
	reasons := map[string]int{}
	for stored := range 1 << len(pool) {
		for changed, plan := range pool {
			objects := slices.Clone(fixed)
			for index := range pool {
				if stored&(1<<index) != 0 {
					objects = append(objects, pool[index].DeepCopyObject().(client.Object))
				}
			}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			deleting := stored&(1<<changed) != 0
			change := addingPlan(plan)
			if deleting {
				change = deletingPlan(plan.Name)
			}
			got, err := Disqualifies(ctx, api, "default", change)
			if err != nil {
				t.Fatal(err)
			}
			counted := map[string]bool{}
			for _, capacity := range capacities {
				prepared, healthy := conditions(api, capacity)
				counted[capacity.Name] = prepared.Status == metav1.ConditionTrue && healthy.Reason != custody.ReasonIdentityChanged
			}
			if deleting {
				err = api.Delete(ctx, plan.DeepCopyObject().(client.Object))
			} else {
				err = api.Create(ctx, plan.DeepCopyObject().(client.Object))
			}
			if err != nil {
				t.Fatal(err)
			}
			var want []Disqualified
			for _, capacity := range capacities {
				if prepared, _ := conditions(api, capacity); counted[capacity.Name] && prepared.Status != metav1.ConditionTrue {
					want = append(want, Disqualified{Device: capacity.Name, Reason: prepared.Reason})
					reasons[prepared.Reason]++
				}
			}
			slices.SortFunc(want, func(a, b Disqualified) int { return strings.Compare(a.Device, b.Device) })
			if !slices.Equal(got, want) {
				t.Errorf("plans %05b, %s deleted %v: the guard says %+v, the projector %+v", stored, plan.Name, deleting, got, want)
			}
		}
	}
	for _, reason := range []string{custody.ReasonNoCurrentPlan, custody.ReasonPlanAmbiguous, custody.ReasonPlanChanged} {
		if reasons[reason] == 0 {
			t.Errorf("no write left a server %s: %v", reason, reasons)
		}
	}
}
