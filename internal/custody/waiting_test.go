package custody

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

func (e *env) requireWaiting(operation ops.Operation, reason string, since time.Time) ops.OperationStatus {
	e.t.Helper()
	status := e.requirePhase(operation, ops.PhasePending, reason)
	waiting := meta.FindStatusCondition(status.Conditions, ops.ConditionWaiting)
	if waiting == nil || waiting.Status != metav1.ConditionTrue || waiting.Reason != reason || waiting.Message != status.Message || !waiting.LastTransitionTime.Time.Equal(since) {
		e.t.Fatalf("status = %+v, want a Waiting condition with reason %s since %s", status, reason, since)
	}
	return status
}

func TestAWaitingOperationSaysWhyAndSinceWhen(t *testing.T) {
	e := startEnv(t)
	waitingInstall := func(e *env, number int) (*inventory.Device, *ops.DeviceInstallation, string) {
		e.t.Helper()
		key := fmt.Sprintf("%064x", number)
		device := e.verified(fmt.Sprintf("server-waits-%d", number), uid(number), key)
		allocation := "alloc-" + device.Name
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			e.t.Fatal(err)
		}
		e.discover(device, key, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		return device, e.installation(device, allocation, "request"), key
	}

	t.Run("a provider installation that waits past every staff bound, and the work behind it", func(t *testing.T) {
		e := e.sub(t)
		device, install, key := waitingInstall(e, 4770)
		since := e.clock.Now()
		e.settle(device.Name)
		first := e.requireWaiting(install, ReasonDiscoveryNotCurrent, since)
		time.Sleep(1100 * time.Millisecond)
		behind := e.providerOp(device, "alloc-"+device.Name, "ok")

		e.clock.Advance(30 * 24 * time.Hour)
		meta.SetStatusCondition(&device.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: metav1.ConditionFalse, Reason: "Unreachable", Message: "the BMC does not answer", ObservedGeneration: device.Generation})
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if later := e.requireWaiting(install, ReasonDiscoveryNotCurrent, since); later.Message == first.Message || !strings.Contains(later.Message, "the BMC does not answer") {
			t.Fatalf("message = %q, want it to follow the latest reason to wait", later.Message)
		}
		if status := e.requireWaiting(behind, ReasonOperationInProgress, e.clock.Now()); !strings.Contains(status.Message, "a DeviceInstallation that waits with "+ReasonDiscoveryNotCurrent) {
			t.Fatalf("message = %q, want it to name what it waits for", status.Message)
		}

		version := install.ResourceVersion
		e.settle(device.Name)
		e.status(install)
		if install.ResourceVersion != version {
			t.Fatal("a wait that did not change was written again")
		}

		e.discover(device, key, e.clock.Now())
		e.settle(device.Name)
		if status := e.requirePhase(install, ops.PhaseAdmitted, ""); len(status.Conditions) != 0 {
			t.Fatalf("conditions after admission = %+v, want none", status.Conditions)
		}
		e.requireWaiting(behind, ReasonOperationInProgress, e.clock.Now())
	})

	t.Run("a definition without the condition asks for no extra reconcile", func(t *testing.T) {
		e := e.sub(t)
		device, install, _ := waitingInstall(e, 4771)
		e.coord.Client = conditionsDropped{Client: e.admin}
		e.settle(device.Name)
		if status := e.requirePhase(install, ops.PhasePending, ReasonDiscoveryNotCurrent); len(status.Conditions) != 0 {
			t.Fatalf("conditions = %+v, want the definition to drop them", status.Conditions)
		}
	})
}

type conditionsDropped struct{ client.Client }

func (c conditionsDropped) Status() client.SubResourceWriter {
	return conditionsDroppedWriter{SubResourceWriter: c.Client.Status()}
}

type conditionsDroppedWriter struct{ client.SubResourceWriter }

func (w conditionsDroppedWriter) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	if operation, ok := object.(ops.Operation); ok {
		operation.OperationStatus().Conditions = nil
	}
	return w.SubResourceWriter.Update(ctx, object, options...)
}
