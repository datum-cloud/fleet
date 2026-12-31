package serverstatus

import (
	"context"
	"testing"
	"time"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestTheStaffAndMachineStatusAgreeOnAStoppedRelease reads each state through
// both callers of custody.StandingOf: releaseStop, for the staff status, and
// Allocator.ReleaseBlocked, for a deleted Machine. The impossible states are ones
// that custody's CRD refuses to store (TestCustodyStoresNoContradictoryHolder).
func TestTheStaffAndMachineStatusAgreeOnAStoppedRelease(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const (
		active, releasing = metal.AllocationActive, metal.AllocationReleasing
		failed, missing   = custody.ReasonWipeFailed, custody.ReasonDriveMissing
		grace             = custody.DefaultCleaningGrace
	)
	ours, other := &ops.LocalReference{Name: "example-allocation"}, &ops.LocalReference{Name: "example-allocation-2"}
	recovery := &ops.LocalReference{Name: "example-recovery"}
	open, clean := []ops.ReleaseGate{ops.GateCleaning, ops.GateQuota}, []ops.ReleaseGate{ops.GateQuota}
	for name, test := range map[string]struct {
		holder   *ops.Holder // nil is no custody
		phase    string
		reason   string // the Cleaning condition's, "" for none
		age      time.Duration
		recovery ops.RecoveryPhase // "" is one that is gone
		want     bool
	}{
		"nothing stopped it":                 {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open}, phase: releasing},
		"its last wipe failed":               {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open}, phase: releasing, reason: failed, want: true},
		"a drive is missing, in the grace":   {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open}, phase: releasing, reason: missing, age: grace - time.Second},
		"a drive is missing, after it":       {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open}, phase: releasing, reason: missing, age: grace, want: true},
		"a drive is uncovered, in the grace": {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open}, phase: releasing, reason: custody.ReasonDriveUncovered},
		"clean":                              {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: clean}, phase: releasing, reason: failed},
		"claimed, and stopped":               {holder: &ops.Holder{Type: ops.HolderAllocation, AllocationRef: ours}, phase: active, reason: custody.ReasonReleaseUnproven, want: true},
		"returned":                           {holder: &ops.Holder{Type: ops.HolderNone}, phase: releasing, reason: failed},
		"another allocation has it":          {holder: &ops.Holder{Type: ops.HolderAllocation, AllocationRef: other}, phase: releasing, reason: failed},
		"custody lost while Active":          {holder: &ops.Holder{Type: ops.HolderNone}, phase: active, reason: custody.ReasonCustodyLost, want: true},
		"no custody":                         {phase: releasing, reason: failed},
		"no custody while Active":            {phase: active, reason: custody.ReasonCustodyLost, want: true},
		"a recovery runs":                    {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open, Recovery: recovery}, phase: releasing, reason: failed, recovery: ops.RecoveryWiping},
		"a recovery failed":                  {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open, Recovery: recovery}, phase: releasing, recovery: ops.RecoveryFailed, want: true},
		"a recovery is gone":                 {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: open, Recovery: recovery}, phase: releasing, want: true},
		"a recovery failed, and it is clean": {holder: &ops.Holder{Type: ops.HolderRelease, AllocationRef: ours, OpenGates: clean, Recovery: recovery}, phase: releasing, reason: failed, recovery: ops.RecoveryFailed},

		// A holder that names no allocation, or that is neither Allocation nor
		// Release, does not hold the server for this one.
		"impossible: a release names no allocation":           {holder: &ops.Holder{Type: ops.HolderRelease, OpenGates: open}, phase: releasing, reason: failed},
		"impossible: an allocation holder names none":         {holder: &ops.Holder{Type: ops.HolderAllocation}, phase: releasing, reason: failed},
		"impossible: a clean release names none, Active":      {holder: &ops.Holder{Type: ops.HolderRelease, OpenGates: clean}, phase: active, reason: failed, want: true},
		"impossible: a recovery of a release that names none": {holder: &ops.Holder{Type: ops.HolderRelease, OpenGates: open, Recovery: recovery}, phase: releasing, recovery: ops.RecoveryFailed},
		"impossible: nobody holds it for the allocation":      {holder: &ops.Holder{Type: ops.HolderNone, AllocationRef: ours}, phase: releasing, reason: failed},
		"impossible: a service holds it for the allocation":   {holder: &ops.Holder{Type: ops.HolderService, AllocationRef: ours}, phase: releasing, reason: failed},
		"impossible: a retired server names the allocation":   {holder: &ops.Holder{Type: ops.HolderRetired, AllocationRef: ours}, phase: releasing, reason: failed},
		// With no open Cleaning gate, a recovery has nothing left to clean.
		"impossible: a recovery failed under an allocation": {holder: &ops.Holder{Type: ops.HolderAllocation, AllocationRef: ours, Recovery: recovery}, phase: active, reason: failed, recovery: ops.RecoveryFailed},
		"impossible: the same, with the Cleaning gate open": {holder: &ops.Holder{Type: ops.HolderAllocation, AllocationRef: ours, OpenGates: open, Recovery: recovery}, phase: active, recovery: ops.RecoveryFailed, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			record := newAllocation(test.phase)
			if test.reason != "" {
				record.Status.Conditions = []metav1.Condition{{Type: custody.ConditionCleaning, Status: metav1.ConditionFalse, Reason: test.reason, LastTransitionTime: metav1.NewTime(now.Add(-test.age))}}
			}
			in := inputs(newDevice())
			in.Custody = nil
			var objects []client.Object
			if test.holder != nil {
				state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespace}, Spec: ops.DeviceCustodySpec{Holder: *test.holder}}
				in.Custody, objects = &state.Spec, append(objects, state)
			}
			if test.recovery != "" {
				made := ops.DeviceReleaseRecovery{ObjectMeta: metav1.ObjectMeta{Name: recovery.Name, Namespace: namespace}, Status: ops.DeviceReleaseRecoveryStatus{Phase: test.recovery}}
				in.Recoveries, objects = []ops.DeviceReleaseRecovery{made}, append(objects, &made)
			}
			if _, stopped, _ := releaseStop(&record, "its Machine", in); stopped != test.want {
				t.Errorf("the staff status says stopped = %v, want %v", stopped, test.want)
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			allocator := &allocation.Allocator{Provider: reader, Releaser: reader, Namespace: namespace, Now: func() time.Time { return now }}
			if blocked, err := allocator.ReleaseBlocked(context.Background(), &record); err != nil || blocked != test.want {
				t.Errorf("the Machine's status says stopped = %v, %v, want %v", blocked, err, test.want)
			}
		})
	}
}
