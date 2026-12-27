package serverstatus

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestTheGaugeCountsEachReasonAsItsOwnState counts one server for one reason
// at a time. Every reason a release stops for has a state.
func TestTheGaugeCountsEachReasonAsItsOwnState(t *testing.T) {
	want := map[string]string{"WipeFailed": "wipe_failed", "WipeUnproven": "wipe_unproven", "NoWipeMethod": "no_wipe_method", "DriveMissing": "drive_missing", "DriveUncovered": "drive_uncovered",
		"NoDriveToWipe": "no_drive_to_wipe", "CustodyLost": "custody_lost", "DeviceRecreated": "device_recreated", "ReleaseUnproven": "release_unproven", "HolderEnded": "holder_ended", "NotACustomer": "not_a_customer",
		"WipeProofEnded": "wipe_proof_ended", "WipeRequired": "wipe_required", "NoReleaseWipe": "no_release_wipe", "DrivesNotErasable": "drives_not_erasable",
		"Recovering": "recovering", "RecoveryFailed": "recovery_failed"}
	for reason := range stops {
		if want[reason] == "" {
			t.Errorf("%s has no state", reason)
		}
	}
	for reason, state := range want {
		count(map[string]int{reason: 1, "Releasing": 1}, now)
		for _, other := range want {
			if got := testutil.ToFloat64(stranded.WithLabelValues(other)); got != map[bool]float64{true: 1}[other == state] {
				t.Errorf("%s: %s = %v", reason, other, got)
			}
		}
	}
	if testutil.CollectAndCount(stranded) != len(want) || testutil.ToFloat64(lastPass) != float64(now.Unix()) {
		t.Errorf("%d states, last pass %v", testutil.CollectAndCount(stranded), testutil.ToFloat64(lastPass))
	}
}

// TestAHolderIsReadAgainBeforeItCountsAsOver hides from the list an allocation
// that custody names, as one created between the two lists is.
func TestAHolderIsReadAgainBeforeItCountsAsOver(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	held := func(allocation string) *ops.DeviceCustody {
		state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: "example-uid-1"}}}
		if state.Spec.Holder = (ops.Holder{Type: ops.HolderNone}); allocation != "" {
			state.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: allocation}}
		}
		return state
	}
	live, over, next := newAllocation(metal.AllocationActive), newAllocation(metal.AllocationReleased), newAllocation(metal.AllocationActive)
	next.Name = "example-allocation-2"
	capacity := newCapacity(preparedTrue, healthyTrue, cond(custody.ConditionAvailable, metav1.ConditionFalse, "Held", "the holder is Allocation"))
	for name, test := range map[string]struct {
		allocations []client.Object
		now         *ops.DeviceCustody
		reason      string
	}{
		"created meanwhile":   {[]client.Object{&live}, held("example-allocation"), "InUse"},
		"deleted":             {nil, held("example-allocation"), reasonHolderEnded},
		"Released":            {[]client.Object{&over}, held("example-allocation"), reasonHolderEnded},
		"freed meanwhile":     {nil, held(""), "OperationRunning"},
		"next one holds it":   {[]client.Object{&next}, held("example-allocation-2"), "InUse"},
		"custody is replaced": {nil, nil, "InUse"},
	} {
		objects := append([]client.Object{newDevice(), capacity.DeepCopyObject().(client.Object)}, test.allocations...)
		if test.now != nil {
			objects = append(objects, test.now)
		}
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
				switch list := list.(type) {
				case *metal.MachineAllocationList:
					return nil
				case *ops.DeviceCustodyList:
					list.Items = []ops.DeviceCustody{*held("example-allocation")}
					return nil
				}
				return c.List(ctx, list, options...)
			}}).Build()
		inputs, err := (&Projector{Reader: reader, Namespace: namespace}).Inputs(context.Background())
		if err != nil || len(inputs) != 1 {
			t.Fatalf("%s: %d servers, %v", name, len(inputs), err)
		}
		inputs[0].Now = now
		if got := Derive(inputs[0]); got.Reasons[0].Reason != test.reason {
			t.Errorf("%s: reasons = %+v, want %s", name, got.Reasons, test.reason)
		}
	}
}

// TestAProjectIsGoneOnlyAfterTwoGoodReads never accuses a project that became
// a customer while the customers could not be read, or that one read left out.
func TestAProjectIsGoneOnlyAfterTwoGoodReads(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	capacity := newCapacity(preparedTrue, healthyTrue, cond(custody.ConditionAvailable, metav1.ConditionFalse, "Held", "the holder is Allocation"))
	const project, active = "example-project", metal.AllocationActive
	type pass struct {
		customers string // "-" is a failed read
		after     time.Duration
		held      string
		gone      bool
	}
	for name, passes := range map[string][]pass{
		"gone":                            {{project, 0, active, false}, {"other", 0, active, false}, {"other", 0, active, true}, {"other", 0, active, true}, {project, 0, active, false}},
		"left out of one read":            {{project, 0, active, false}, {"other", 0, active, false}, {project, 0, active, false}, {"other", 0, active, false}},
		"became a customer in an outage":  {{"other", 0, "", false}, {"other", 0, "", false}, {"-", time.Minute, active, false}, {"-", time.Minute, active, false}, {project, 0, active, false}},
		"left out of the read before one": {{"other", 0, active, false}, {"-", time.Minute, active, false}, {"-", time.Minute, active, false}, {"other", 0, active, true}},
		"gone before an outage":           {{"other", 0, active, false}, {"other", 0, active, true}, {"-", customersKept - time.Second, active, true}, {"-", time.Second, active, false}, {"other", 0, active, false}, {"other", 0, active, true}},
		"came back in an outage":          {{"other", 0, metal.AllocationReleased, false}, {"other", 0, metal.AllocationReleased, false}, {"-", time.Minute, active, false}, {project, 0, active, false}},
		"never read":                      {{"-", 0, active, false}, {"-", time.Hour, active, false}},
	} {
		clock := now
		var served pass
		projector := &Projector{Namespace: namespace, Now: func() time.Time { return clock }, Customers: func(context.Context) (map[string]bool, error) {
			if served.customers == "-" {
				return nil, errors.New("not read")
			}
			return map[string]bool{served.customers: true}, nil
		}}
		for step, next := range passes {
			served, clock = next, clock.Add(next.after)
			objects := []client.Object{newDevice(), capacity.DeepCopyObject().(client.Object)}
			if next.held != "" {
				allocation := newAllocation(next.held)
				objects = append(objects, &allocation)
			}
			projector.Reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			inputs, err := projector.Inputs(context.Background())
			if err != nil || len(inputs) != 1 {
				t.Fatalf("%s: %d servers, %v", name, len(inputs), err)
			}
			inputs[0].Custody = nil
			got := Derive(inputs[0])
			if gone := slices.ContainsFunc(got.Reasons, func(r ops.ServerHealthReason) bool { return r.Reason == reasonNotACustomer }); gone != next.gone {
				t.Errorf("%s, pass %d: gone = %v, want %v", name, step+1, gone, next.gone)
			}
		}
	}
}

// TestCustodyThatCannotBeUsedIsNotNoCustody reads custody that is stored under
// the Device's name. Only custody of this incarnation that stays is used.
func TestCustodyThatCannotBeUsedIsNotNoCustody(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(uid string, ending bool) *ops.DeviceCustody {
		state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: uid}}}
		state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
		if ending {
			at := metav1.NewTime(now)
			state.DeletionTimestamp, state.Finalizers = &at, []string{"example.com/finalizer"}
		}
		return state
	}
	for name, test := range map[string]struct {
		state            *ops.DeviceCustody
		noDevice         bool
		usable, unusable bool
	}{
		"none":                {},
		"usable":              {state: stored("example-uid-1", false), usable: true},
		"ending":              {state: stored("example-uid-1", true), unusable: true},
		"another incarnation": {state: stored("example-uid-0", false), unusable: true},
		"no Device":           {state: stored("example-uid-1", false), noDevice: true, unusable: true},
	} {
		capacity := ready()
		objects := []client.Object{&capacity}
		if !test.noDevice {
			objects = append(objects, newDevice())
		}
		if test.state != nil {
			objects = append(objects, test.state)
		}
		inputs, err := (&Projector{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Namespace: namespace}).Inputs(context.Background())
		if err != nil || len(inputs) != 1 {
			t.Fatalf("%s: %d servers, %v", name, len(inputs), err)
		}
		if in := inputs[0]; (in.Custody != nil) != test.usable || (in.UnusableCustody != nil) != test.unusable {
			t.Errorf("%s: custody %v, unusable %v", name, in.Custody, in.UnusableCustody)
		}
	}
}
