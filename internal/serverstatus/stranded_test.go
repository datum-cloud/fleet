package serverstatus

import (
	"context"
	"testing"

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
		"NoDriveToWipe": "no_drive_to_wipe", "CustodyLost": "custody_lost", "DeviceRecreated": "device_recreated", "HolderEnded": "holder_ended", "NotACustomer": "not_a_customer",
		"WipeProofEnded": "wipe_proof_ended", "WipeRequired": "wipe_required"}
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
