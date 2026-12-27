package allocation

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestReleaseBlockedWaitsForADriveUntilTheGraceIsOver reads each kind of
// Cleaning condition.
func TestReleaseBlockedWaitsForADriveUntilTheGraceIsOver(t *testing.T) {
	now := time.Now()
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	a := &Allocator{Provider: fake.NewClientBuilder().WithScheme(scheme).Build(), Now: func() time.Time { return now }}
	for name, c := range map[string]struct {
		reason string
		age    time.Duration
		want   bool
	}{
		"no condition":                  {},
		"wipe failed":                   {custody.ReasonWipeFailed, 0, true},
		"no wipe method":                {custody.ReasonNoWipeMethod, 0, true},
		"custody lost":                  {custody.ReasonCustodyLost, 0, true},
		"drive missing in the grace":    {custody.ReasonDriveMissing, time.Minute, false},
		"drive uncovered in the grace":  {custody.ReasonDriveUncovered, time.Minute, false},
		"drive missing after the grace": {custody.ReasonDriveMissing, DefaultCleaningGrace, true},
	} {
		record := &fleetv1.MachineAllocation{}
		if c.reason != "" {
			record.Status.Conditions = []metav1.Condition{{Type: ConditionCleaning, Status: metav1.ConditionFalse, Reason: c.reason, LastTransitionTime: metav1.NewTime(now.Add(-c.age))}}
		}
		if got, err := a.ReleaseBlocked(context.Background(), record); err != nil || got != c.want {
			t.Errorf("%s: blocked = %v, %v, want %v", name, got, err, c.want)
		}
	}
}

// TestARecoveryDecidesWhetherItsReleaseIsBlocked reads a release that a staff
// recovery holds, while the allocation keeps each stop that a recovery does
// not remove. Only the recovery's outcome counts, a drive's grace included. With
// no recovery the stop counts, until the server is clean.
func TestARecoveryDecidesWhetherItsReleaseIsBlocked(t *testing.T) {
	now := time.Now()
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const server, name = "server-example-001", "alloc-example"
	held := func(gates ...ops.ReleaseGate) ops.Holder {
		return ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: name}, Recovery: &ops.LocalReference{Name: "recovery-example"}, OpenGates: gates}
	}
	cleaning, quota := held(ops.GateCleaning, ops.GateQuota), held(ops.GateQuota)
	recoveries := map[string]struct {
		holder ops.Holder
		phase  ops.RecoveryPhase
		want   bool
	}{
		"running":             {cleaning, ops.RecoveryWiping, false},
		"finished":            {quota, ops.RecoveryReleasing, false},
		"finished, and freed": {ops.Holder{Type: ops.HolderNone}, ops.RecoverySucceeded, false},
		"failed":              {cleaning, ops.RecoveryFailed, true},
		"deleted":             {cleaning, "", true},
		"none, cleaned":       {ops.Holder{Type: ops.HolderRelease, AllocationRef: quota.AllocationRef, OpenGates: quota.OpenGates}, "", false},
		"none, stopped":       {ops.Holder{Type: ops.HolderRelease, AllocationRef: cleaning.AllocationRef, OpenGates: cleaning.OpenGates}, "", true},
	}
	stops := map[string]time.Duration{
		custody.ReasonNoWipeMethod: 0, custody.ReasonNoDriveToWipe: 0, custody.ReasonDeviceRecreated: 0,
		custody.ReasonDriveMissing: DefaultCleaningGrace, custody.ReasonDriveUncovered: DefaultCleaningGrace,
	}
	check := func(t *testing.T, stop string, age time.Duration, holder ops.Holder, phase ops.RecoveryPhase, want bool) {
		objects := []client.Object{&ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: server, Namespace: namespace}, Spec: ops.DeviceCustodySpec{Holder: holder}}}
		if phase != "" {
			objects = append(objects, &ops.DeviceReleaseRecovery{ObjectMeta: metav1.ObjectMeta{Name: "recovery-example", Namespace: namespace}, Status: ops.DeviceReleaseRecoveryStatus{Phase: phase}})
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
		a := &Allocator{Provider: c, Releaser: c, Namespace: namespace, Now: func() time.Time { return now }}
		record := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: server}},
			Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationReleasing, Conditions: []metav1.Condition{{Type: ConditionCleaning, Status: metav1.ConditionFalse, Reason: stop, LastTransitionTime: metav1.NewTime(now.Add(-age))}}}}
		if got, err := a.ReleaseBlocked(context.Background(), record); err != nil || got != want {
			t.Errorf("blocked = %v, %v, want %v", got, err, want)
		}
		// A read that fails decides nothing.
		unread := errors.New("synthetic read failure")
		failing := interceptor.NewClient(c, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unread
		}})
		a.Provider = failing
		if _, err := a.ReleaseBlocked(context.Background(), record); !errors.Is(err, unread) {
			t.Errorf("custody unread: error = %v, want %v", err, unread)
		}
		if a.Provider, a.Releaser = c, failing; holder.Recovery == nil || len(holder.OpenGates) == 1 {
			return
		}
		if _, err := a.ReleaseBlocked(context.Background(), record); !errors.Is(err, unread) {
			t.Errorf("recovery unread: error = %v, want %v", err, unread)
		}
	}
	for stop, age := range stops {
		for state, recovery := range recoveries {
			t.Run(stop+"/"+state, func(t *testing.T) { check(t, stop, age, recovery.holder, recovery.phase, recovery.want) })
		}
	}
	for _, stop := range []string{custody.ReasonDriveMissing, custody.ReasonDriveUncovered} {
		t.Run(stop+" in the grace/failed", func(t *testing.T) { check(t, stop, time.Minute, cleaning, ops.RecoveryFailed, true) })
	}
}
