package custody

import (
	"errors"
	"fmt"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// No spec holds an object UID, so custody names an operation by kind and
// name with the fence it admitted it at. These tests pin the guards that
// keep a same-name recreation from inheriting anything.

// recreate deletes an operation and creates another with the same name and
// spec, as a client that lost the first might. The new object has no
// admission record.
func (e *env) recreate(operation ops.Operation) {
	e.t.Helper()
	if err := e.admin.Delete(e.ctx, operation); err != nil {
		e.t.Fatal(err)
	}
	fresh := operation.DeepCopyObject().(ops.Operation)
	fresh.SetResourceVersion("")
	fresh.SetUID("")
	*fresh.OperationStatus() = ops.OperationStatus{}
	e.create(fresh)
}

// statusOf reads an operation's current status by name.
func (e *env) statusOf(operation ops.Operation) ops.OperationStatus {
	e.t.Helper()
	current := operation.DeepCopyObject().(ops.Operation)
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), current); err != nil {
		e.t.Fatal(err)
	}
	return *current.OperationStatus()
}

// TestARecreatedActiveOperationNeverGetsItsResult recreates the active
// operation after admission, and the coordinator passes over it before the
// site's result arrives. The recreated object never takes the admission, so
// the result for it is never applied to that object.
func TestARecreatedActiveOperationNeverGetsItsResult(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-842", uid(842), fmt.Sprintf("%064x", 842))
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-a"); err != nil {
		t.Fatal(err)
	}
	first := e.providerOp(device, "alloc-a", "again")
	e.settle(device.Name)
	active := *e.custody(device.Name).Spec.ActiveOperation
	e.recreate(first)
	e.settle(device.Name)
	_ = e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded})
	e.settle(device.Name)
	if status := e.statusOf(first); status.Fence == active.Fence || status.Phase == ops.PhaseSucceeded || admittedAtStatus(status, active.Fence) {
		t.Fatalf("the recreated operation got the admission's result: %+v", status)
	}
}

// TestARecreatedOperationNeverInheritsItsLastResult recreates an operation
// after it ended. Custody's last result names the first at its fence, and is
// never copied to the second.
func TestARecreatedOperationNeverInheritsItsLastResult(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-840", uid(840), fmt.Sprintf("%064x", 840))
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-r"); err != nil {
		t.Fatal(err)
	}
	first := e.providerOp(device, "alloc-r", "again")
	e.settle(device.Name)
	if err := e.result(device.Name, ops.PhaseSucceeded, ""); err != nil {
		t.Fatal(err)
	}
	e.settle(device.Name)
	ended := e.requirePhase(first, ops.PhaseSucceeded, "")
	e.recreate(first)
	e.settle(device.Name)
	if last := e.custody(device.Name).Spec.LastResult; last == nil || last.Name != first.Name || last.Fence != ended.Fence {
		t.Fatalf("custody's last result = %+v", last)
	}
	if status := e.statusOf(first); status.Fence == ended.Fence || status.Phase == ops.PhaseSucceeded {
		t.Fatalf("the recreated operation inherited the result: %+v", status)
	}
}

func admittedAtStatus(status ops.OperationStatus, fence int64) bool {
	return status.Admission != nil && status.Admission.Fence == fence
}

// TestCustodyFollowsARecreatedDevice recreates a Device under the same name.
// With no operation running, custody takes the new Device's incarnation.
func TestCustodyFollowsARecreatedDevice(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-841", uid(841), fmt.Sprintf("%064x", 841))
	before := e.custody(device.Name)
	if before.Labels[ops.LabelDeviceUID] != string(device.UID) {
		t.Fatalf("custody label = %q, want the Device UID", before.Labels[ops.LabelDeviceUID])
	}
	if err := e.admin.Delete(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	recreated := e.device(device.Name, uid(841), fmt.Sprintf("%064x", 841))
	e.settle(device.Name)
	if after := e.custody(device.Name); after.Labels[ops.LabelDeviceUID] != string(recreated.UID) {
		t.Fatalf("custody label for a recreated Device = %q", after.Labels[ops.LabelDeviceUID])
	}
}

// TestCustodyForAnotherDeviceIncarnationIsNeverClaimed covers custody still
// recorded for an earlier Device under the same name, before the coordinator
// has relabelled it: no allocation claims it for the new Device.
func TestCustodyForAnotherDeviceIncarnationIsNeverClaimed(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-846", uid(846), fmt.Sprintf("%064x", 846))
	custody := e.custody(device.Name)
	custody.Labels[ops.LabelDeviceUID] = uid(847)
	if err := e.admin.Update(e.ctx, custody); err != nil {
		t.Fatal(err)
	}
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-earlier-incarnation"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("claim of custody for another Device incarnation = %v", err)
	}
	if after := e.custody(device.Name); after.Spec.Holder.Type != ops.HolderNone {
		t.Fatalf("holder = %+v", after.Spec.Holder)
	}
}

// TestARecreatedDeviceIsNeverClaimedUnderItsStaleLabel covers custody still
// labelled for the earlier Device, recreated under the same name before
// the coordinator relabels custody. The allocation names that earlier incarnation,
// so custody's label matches it, and only the live Device shows the claim is
// stale.
func TestARecreatedDeviceIsNeverClaimedUnderItsStaleLabel(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-849", uid(849), fmt.Sprintf("%064x", 849))
	old := device.UID
	if err := e.admin.Delete(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	recreated := e.device(device.Name, uid(849), fmt.Sprintf("%064x", 849))
	if recreated.UID == old {
		t.Fatal("the Device was not recreated")
	}
	if label := e.custody(device.Name).Labels[ops.LabelDeviceUID]; label != string(old) {
		t.Fatalf("custody label = %q, want the earlier Device's", label)
	}
	if err := e.coord.Claim(e.ctx, device.Name, old, "alloc-stale-label"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("claim for the earlier Device incarnation = %v", err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("holder = %+v", holder)
	}
}
