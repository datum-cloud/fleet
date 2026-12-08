package custody

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// The server status projector names what holds a server from this message
// when it has not read the server's custody (internal/serverstatus,
// heldMessage), as the staff UI once did. Changing the wording breaks that
// reading, so it is pinned here.
func TestCapacityHeldMessageNamesHolder(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "plan", UID: "plan-uid", Generation: 1}}
	pinned := ops.ApprovedPlanReference{PlanReference: ops.PlanReference{Name: "plan", Generation: 1, Digest: "sha256:plan"}, Approval: ApprovalName(plan)}
	inputs := func(holder ops.HolderType) CapacityInputs {
		return CapacityInputs{Generation: 1, DeviceUID: "device-uid", DeviceSerial: "serial-1", DeviceSystemUUID: "uuid-1", DeviceActive: true,
			Commissioning: &LatestCommissioning{DeviceUID: "device-uid", FinishedAt: now, Evidence: ops.CommissioningEvidence{
				Plan: pinned, Result: ops.CommissioningPassed, SerialNumber: "serial-1", SystemUUID: "uuid-1", BMCPublicKeySHA256: "key"}},
			CurrentPlan: CurrentPlanInput{Plan: plan, Reference: pinned}, Discovery: DiscoveryInput{Current: true, KeyDigest: "key"},
			Custody: &ops.DeviceCustodySpec{Holder: ops.Holder{Type: holder}}, AllocationPolicyEnabled: true, Cleaning: CleaningResolved}
	}
	for _, holder := range []ops.HolderType{ops.HolderAllocation, ops.HolderRelease, ops.HolderService, ops.HolderRetired} {
		available := ProjectCapacity(inputs(holder)).Conditions[2]
		if available.Type != ConditionAvailable || available.Reason != "Held" || available.Message != "the holder is "+string(holder) {
			t.Fatalf("%s: %+v", holder, available)
		}
	}
}
