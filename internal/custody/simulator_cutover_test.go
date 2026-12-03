package custody

import (
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSimulatorCutoverAdmissionScope(t *testing.T) {
	review := SimulatorCutover{CustodyUID: "custody", Revision: "9", JournalUID: "journal", AuthorityUID: "owner", Fence: 3, Transfer: strings.Repeat("d", 64)}
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{UID: "custody", ResourceVersion: "9"}, Spec: ops.DeviceCustodySpec{State: ops.CustodyUnverified, Fence: 3, Holder: ops.Holder{Type: ops.HolderNone}}}
	request := &ops.DeviceRecovery{Spec: ops.DeviceRecoverySpec{Decision: ops.DecisionResolve, Resolve: &ops.ResolveInput{Holder: ops.HolderNone}}}
	if !review.admits(state, request) {
		t.Fatal("expected scoped recovery")
	}
	for _, alter := range []func(*ops.DeviceCustody){func(obj *ops.DeviceCustody) { obj.UID = "new" }, func(obj *ops.DeviceCustody) { obj.ResourceVersion = "10" }, func(obj *ops.DeviceCustody) { obj.Spec.Fence++ }, func(obj *ops.DeviceCustody) { obj.Spec.RecoveryHold = &ops.RecoveryHold{} }, func(obj *ops.DeviceCustody) { obj.Spec.Holder.Type = ops.HolderAllocation }, func(obj *ops.DeviceCustody) { obj.Spec.State = ops.CustodyVerified }} {
		changed := state.DeepCopy()
		alter(changed)
		if review.admits(changed, request) {
			t.Fatal("review reused", changed)
		}
	}
	if review.admits(state, &ops.DeviceCommissioning{}) {
		t.Fatal("recovery evidence authorized physical work")
	}
}
