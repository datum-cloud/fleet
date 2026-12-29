package allocation

import (
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// adoptedPower binds an adopted server that is on to a Machine that carries
// the power state given, and returns a function that asks the allocator for
// the Machine's power as the Machine reads at a generation. The allocation is
// read again for every call, as the power projector does.
func (e *env) adoptedPower(carried string, legacy bool) (ask func(generation int64, state, token string) (*ops.DevicePowerOperation, error), powerOperations func() int) {
	e.t.Helper()
	device := e.inUse(1)
	owner := e.reservedOnly(1)
	owner.PowerState = carried
	e.adopt(device.Name, owner.Machine.Consumer)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil {
		e.t.Fatal(err)
	}
	ask = func(generation int64, state, token string) (*ops.DevicePowerOperation, error) {
		// A current reading, as the projector writes it.
		read := metav1.NewTime(time.Now().Truncate(time.Second))
		allocation := e.read(bound)
		if legacy {
			// An allocation made before the bind-time value was recorded.
			allocation.Spec.MachineGeneration, allocation.Spec.InitialPowerState = 0, ""
		}
		machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: owner.Machine.Namespace, Name: owner.Machine.Name, UID: owner.Machine.UID, Generation: generation},
			Spec:   fleetv1.MachineSpec{PowerState: state, RestartRequest: token},
			Status: fleetv1.MachineStatus{Power: &fleetv1.PowerStatus{State: "On", ObservedAt: &read}}}
		return e.allocator.Power(e.ctx, allocation, owner.Machine, machine)
	}
	return ask, func() int { return e.operations(device.Name)["DevicePowerOperation"] }
}

// ended runs the coordinator until the operation ends, so a later request
// does not replace it as a pending one.
func (e *env) ended(operation *ops.DevicePowerOperation) {
	e.t.Helper()
	e.until("the power operation ends", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			e.t.Fatal(err)
		}
		return operation.Status.Phase.Ended()
	})
}

// TestAnAdoptedServerIsNotPoweredToTheValueCarriedAtTheBind sets a restart
// request on a Machine that carried Off when it bound a server that is on,
// and clears it again. The restart runs once. No later generation turns the
// carried Off into a request, so Fleet never sends the ForceOff nobody asked
// for.
func TestAnAdoptedServerIsNotPoweredToTheValueCarriedAtTheBind(t *testing.T) {
	e := startEnv(t)
	ask, powerOperations := e.adoptedPower("Off", false)

	if operation, err := ask(1, "Off", ""); err != nil || operation != nil {
		t.Fatalf("the bind generation = %v, %v", operation, err)
	}
	operation, err := ask(2, "Off", "restart-1")
	if err != nil || operation == nil || operation.Spec.RestartRequest != "restart-1" || !operation.Spec.Action.Resets() {
		t.Fatalf("the restart = %v, %v", operation, err)
	}
	e.ended(operation)
	if operation, err := ask(3, "Off", ""); err != nil || operation != nil {
		t.Fatalf("after the restart request is cleared = %v, %v", operation, err)
	}
	if operation, err := ask(4, "Off", "restart-1"); err != nil || operation != nil {
		t.Fatalf("the same restart request again = %v, %v", operation, err)
	}
	if count := powerOperations(); count != 1 {
		t.Fatalf("power operations = %d, want only the restart", count)
	}

	// The owner changes powerState, which is a request, and may set the
	// carried value again later, which is a request too.
	if operation, err := ask(5, "On", ""); err != nil || operation != nil {
		t.Fatalf("On for a server that is on = %v, %v", operation, err)
	}
	operation, err = ask(6, "Off", "")
	if err != nil || operation == nil || operation.Spec.Action != ops.PowerForceOff {
		t.Fatalf("Off after the owner changed powerState = %v, %v", operation, err)
	}
	if count := powerOperations(); count != 2 {
		t.Fatalf("power operations = %d, want the restart and the ForceOff", count)
	}
}

// TestAnAdoptedServerOfAnEarlierBuildServesNoPowerUntilTheOwnerChangesIt
// reads an adopted allocation that records no bind-time value, as one made
// before the Machine generation was recorded. The value the Machine carries
// when Fleet first reads it stands in for the bind-time one, whatever the
// generation, and only a change from it is served.
func TestAnAdoptedServerOfAnEarlierBuildServesNoPowerUntilTheOwnerChangesIt(t *testing.T) {
	e := startEnv(t)
	ask, powerOperations := e.adoptedPower("", true)

	for _, generation := range []int64{3, 4} {
		if operation, err := ask(generation, "Off", ""); err != nil || operation != nil {
			t.Fatalf("the carried Off at generation %d = %v, %v", generation, operation, err)
		}
	}
	operation, err := ask(5, "Off", "restart-1")
	if err != nil || operation == nil || operation.Spec.RestartRequest != "restart-1" {
		t.Fatalf("a restart = %v, %v", operation, err)
	}
	e.ended(operation)
	if operation, err := ask(6, "Off", ""); err != nil || operation != nil {
		t.Fatalf("the carried Off after a restart = %v, %v", operation, err)
	}
	if count := powerOperations(); count != 1 {
		t.Fatalf("power operations = %d, want only the restart", count)
	}
	if operation, err := ask(7, "On", ""); err != nil || operation != nil {
		t.Fatalf("On for a server that is on = %v, %v", operation, err)
	}
	if operation, err := ask(8, "Off", ""); err != nil || operation == nil || operation.Spec.Action != ops.PowerForceOff {
		t.Fatalf("Off after the owner changed powerState = %v, %v", operation, err)
	}
}

// TestAnAdoptedServerOfAnEarlierBuildRecordsAnEmptyFirstRead reads an adopted
// allocation of an earlier build while its Machine states no powerState, and
// then reads the owner's Off for a server that is on. The empty first read
// is recorded, so the Off is a change from it and is served exactly once.
func TestAnAdoptedServerOfAnEarlierBuildRecordsAnEmptyFirstRead(t *testing.T) {
	e := startEnv(t)
	ask, powerOperations := e.adoptedPower("", true)

	if operation, err := ask(1, "", ""); err != nil || operation != nil {
		t.Fatalf("the empty first read = %v, %v", operation, err)
	}
	operation, err := ask(2, "Off", "")
	if err != nil || operation == nil || operation.Spec.Action != ops.PowerForceOff {
		t.Fatalf("Off after an empty first read = %v, %v", operation, err)
	}
	if again, err := ask(2, "Off", ""); err != nil || again == nil || again.Name != operation.Name {
		t.Fatalf("the same generation again = %v, %v", again, err)
	}
	if count := powerOperations(); count != 1 {
		t.Fatalf("power operations = %d, want exactly one ForceOff", count)
	}
}
