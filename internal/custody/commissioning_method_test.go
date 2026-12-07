package custody

import (
	"context"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// A commissioning that names the removed RunningHostSSH method is refused
// for that reason before any other check, whatever the Device's state, so
// staff are told the method is gone and not that something else is wrong.
func TestACommissioningNamingTheRemovedMethodIsRefused(t *testing.T) {
	operation := &ops.DeviceCommissioning{}
	operation.Spec.Plan.Content.BurnIn.Method = ops.RunningHostSSH
	retired := &inventory.Device{Spec: inventory.DeviceSpec{Lifecycle: inventory.DeviceRetired}}
	for name, device := range map[string]*inventory.Device{"active": {}, "retired": retired} {
		refusal := checkCommissioning(context.Background(), &Admission{Operation: operation, Device: device})
		if refusal == nil || refusal.Reason != ReasonBurnInMethodRemoved || refusal.Message != ops.RunningHostSSHRemoved {
			t.Fatalf("%s Device: refusal = %+v", name, refusal)
		}
	}
	registry := NewRegistry()
	if err := registry.Register(DeviceCommissioningKind()); err != nil {
		t.Fatal(err)
	}
	for _, source := range []ReasonSource{RaisedByCoordinator, RaisedByWorker} {
		if !registry.Declared("DeviceCommissioning", ReasonBurnInMethodRemoved, source) {
			t.Fatalf("the kind does not declare the reason for the %s", source)
		}
	}
}
