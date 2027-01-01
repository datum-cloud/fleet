package allocation

import (
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestReleaseProgressAfterCustodyIsLost reads a release whose wipe reported
// success. Custody that no longer names the allocation says that it returned the
// Device after every gate closed, unless the release recorded that it was lost.
func TestReleaseProgressAfterCustodyIsLost(t *testing.T) {
	for reason, erased := range map[string]bool{"": true, custody.ReasonCustodyLost: false} {
		wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: "alloc-wipe-1", Namespace: namespace}, Status: ops.OperationStatus{Phase: ops.PhaseSucceeded}}
		state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: "node7", Namespace: namespace}, Spec: ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderNone}}}
		api := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(wipe, state).Build()
		allocation := &fleetv1.MachineAllocation{}
		allocation.Spec.DeviceRef.Name = state.Name
		allocation.Status.Phase, allocation.Status.Wipe = fleetv1.AllocationReleased, &fleetv1.WipeReference{Name: wipe.Name, Step: 1}
		if reason != "" {
			allocation.Status.Conditions = []metav1.Condition{{Type: ConditionCleaning, Status: metav1.ConditionFalse, Reason: reason}}
		}
		found, err := (&Allocator{Provider: api, Releaser: api, Namespace: namespace}).ReleaseErase(t.Context(), allocation)
		if err != nil || found.Erased != erased {
			t.Errorf("reason %q: erase = %+v, %v, want erased %v", reason, found, err, erased)
		}
	}
}
