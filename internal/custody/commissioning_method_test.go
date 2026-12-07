package custody

import (
	"context"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// A refusal in which the site sent nothing to the server says nothing about
// the server, so it never replaces the Device's latest commissioning: a
// site that runs no commissioning worker, a worker that no longer runs the
// plan's method, and a refusal at admission. Any other admitted failure may
// have reached the server and does replace it.
func TestARefusalThatSentNothingIsNotTheLatestCommissioning(t *testing.T) {
	now := time.Now()
	finished := func(name string, phase ops.Phase, reason string, admitted bool, at time.Time) ops.Operation {
		operation := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{ops.LabelDeviceUID: "uid"}}}
		operation.Spec.DeviceRef.Name = "device"
		finishedAt := metav1.NewTime(at)
		operation.Status.Phase, operation.Status.Reason, operation.Status.FinishedAt = phase, reason, &finishedAt
		if admitted {
			operation.Status.Admission = &ops.OperationAdmission{Fence: 2}
		}
		return operation
	}
	passed := finished("passed", ops.PhaseSucceeded, "", true, now)
	device := DeviceIncarnation{Name: "device", UID: "uid"}
	for name, test := range map[string]struct {
		reason   string
		admitted bool
		latest   string
	}{
		"no worker for the kind":       {ReasonUnsupportedKind, true, "passed"},
		"removed method at the site":   {ReasonBurnInMethodRemoved, true, "passed"},
		"removed method at admission":  {ReasonBurnInMethodRemoved, false, "passed"},
		"a step failed":                {ReasonStepFailed, true, "refused"},
		"the deadline passed":          {ReasonDeadlineExceeded, true, "refused"},
		"an admitted identity refusal": {ReasonDeviceIdentityMismatch, true, "refused"},
	} {
		refused := finished("refused", ops.PhaseFailed, test.reason, test.admitted, now.Add(time.Hour))
		if got := LatestFinished([]ops.Operation{passed, refused})[device]; got == nil || got.GetName() != test.latest {
			t.Errorf("%s: latest = %v, want %s", name, got, test.latest)
		}
		if got, counted := LatestFinished([]ops.Operation{refused})[device]; counted != (test.latest == "refused") {
			t.Errorf("%s alone: latest = %v", name, got)
		}
	}
}
