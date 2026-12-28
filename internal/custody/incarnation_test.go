package custody

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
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

// recordAgain deletes the Device and records it again with the same identity.
func (e *env) recordAgain(device *inventory.Device) *inventory.Device {
	e.t.Helper()
	if err := e.admin.Delete(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	return e.device(device.Name, device.Spec.Identity.SystemUUID, device.Status.Discovery.TLS.PublicKeySHA256)
}

// admitOnly reconciles until custody names an operation, and stops before the
// next reconcile copies the admission to the operation's status.
func (e *env) admitOnly(device string) ops.ActiveOperation {
	e.t.Helper()
	for range 10 {
		if active := e.custody(device).Spec.ActiveOperation; active != nil {
			return *active
		}
		if _, err := e.coord.Reconcile(e.ctx, device); err != nil {
			e.t.Fatal(err)
		}
	}
	e.t.Fatal("nothing was admitted")
	return ops.ActiveOperation{}
}

// TestAnUndeliveredOperationIsWithdrawnWithItsDevice records the Device again
// after custody named an operation and before its status said so. Delivery
// waits for that status, so nothing ran: the operation is withdrawn, says why,
// and the server is free for the new Device.
func TestAnUndeliveredOperationIsWithdrawnWithItsDevice(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-861", uid(861), fmt.Sprintf("%064x", 861))
	operation := e.staffOp(device, "example")
	e.admitOnly(device.Name)
	again := e.recordAgain(device)
	e.settle(device.Name)
	status := e.statusOf(operation)
	if status.Phase != ops.PhaseCancelled || status.Reason != ReasonWithdrawn || status.Message != withdrawnForAnother || MayHaveRun(status) {
		t.Fatalf("status = %+v, want it withdrawn", status)
	}
	custody := e.custody(device.Name)
	if custody.Spec.ActiveOperation != nil || custody.Spec.Holder.Type != ops.HolderNone || custody.Labels[ops.LabelDeviceUID] != string(again.UID) {
		t.Fatalf("custody = %+v, want it free for the new Device", custody)
	}
	if last := custody.Spec.LastResult; last == nil || last.Reason != ReasonWithdrawn || last.Message != withdrawnForAnother {
		t.Fatalf("last result = %+v", last)
	}
}

// TestAnOperationAdmittedAgainIsNotWithdrawn loses custody after an operation's
// status showed its admission, and admits it again at a higher fence. The
// Device is then recorded again, or the status ends, before the second
// admission is copied. The first may have been delivered, so the operation
// stays active until its deadline, and its end says that it may have run.
func TestAnOperationAdmittedAgainIsNotWithdrawn(t *testing.T) {
	e := startEnv(t)
	for n, name := range []string{"the Device is recorded again", "the status ends"} {
		t.Run(name, func(t *testing.T) {
			e := e.sub(t)
			device := e.verified(fmt.Sprintf("server-example-%d", 863+n), uid(863+n), fmt.Sprintf("%064x", 863+n))
			operation := e.staffOp(device, "example")
			e.settle(device.Name)
			first := e.statusOf(operation)
			if first.Phase != ops.PhaseAdmitted || first.AdmittedAt == nil {
				t.Fatalf("status = %+v, want its admission", first)
			}
			e.sites.report(device.Name, first.Fence)
			e.lose(device.Name)
			// The first reconcile makes custody again.
			if _, err := e.coord.Reconcile(e.ctx, device.Name); err != nil {
				t.Fatal(err)
			}
			again := e.admitOnly(device.Name)
			if status := e.statusOf(operation); again.Fence <= first.Fence || status.Fence != first.Fence {
				t.Fatalf("admitted again at fence %d, status = %+v", again.Fence, status)
			}
			if n == 0 {
				e.recordAgain(device)
			} else {
				// As a refusal by another coordinator ends it.
				if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
					t.Fatal(err)
				}
				finished := metav1.NewTime(e.clock.Now())
				operation.Status = ops.OperationStatus{Phase: ops.PhaseCancelled, Reason: ReasonExpired, FinishedAt: &finished, Admission: operation.Status.Admission, AdmittedAt: operation.Status.AdmittedAt}
				if err := e.admin.Status().Update(e.ctx, operation); err != nil {
					t.Fatal(err)
				}
			}
			e.settle(device.Name)
			if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Fence != again.Fence {
				t.Fatalf("active = %+v, status = %+v, want the operation still active", active, e.statusOf(operation))
			}
			e.clock.Advance(24 * time.Hour)
			e.settle(device.Name)
			if last := e.custody(device.Name).Spec.LastResult; last == nil || last.Fence != again.Fence || last.Reason != ReasonDeadlineExceeded {
				t.Fatalf("last result = %+v, want its deadline", last)
			}
			if status := e.statusOf(operation); !status.Phase.Ended() || !MayHaveRun(status) {
				t.Fatalf("status = %+v, want one that may have run", status)
			}
		})
	}
}

// racingStatus runs before ahead of the first status write.
type racingStatus struct {
	client.Client
	before func()
}

type racingWriter struct {
	client.SubResourceWriter
	from *racingStatus
}

func (c *racingStatus) Status() client.SubResourceWriter {
	return racingWriter{SubResourceWriter: c.Client.Status(), from: c}
}

func (w racingWriter) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	if before := w.from.before; before != nil {
		w.from.before = nil
		before()
	}
	return w.SubResourceWriter.Update(ctx, object, options...)
}

// TestAnOperationAnotherCoordinatorCopiedIsNotWithdrawn has another
// coordinator copy the admission, after which it may deliver the operation,
// just before this one withdraws it. The operation stays active and its end
// at the deadline says that it may have run.
func TestAnOperationAnotherCoordinatorCopiedIsNotWithdrawn(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-862", uid(862), fmt.Sprintf("%064x", 862))
	operation := e.staffOp(device, "example")
	active := e.admitOnly(device.Name)
	e.recordAgain(device)
	raced := false
	e.coord = e.coordinator(&racingStatus{Client: e.admin, before: func() {
		raced = true
		current := &DeviceTestStaffOperation{}
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), current); err != nil {
			t.Fatal(err)
		}
		current.Status = activeStatus(active)
		if err := e.admin.Status().Update(e.ctx, current); err != nil {
			t.Fatal(err)
		}
	}})
	e.settle(device.Name)
	if status := e.statusOf(operation); !raced || status.Phase != ops.PhaseAdmitted || status.Reason != ReasonDeviceIdentityMismatch || e.custody(device.Name).Spec.ActiveOperation == nil {
		t.Fatalf("raced %v, status = %+v, want the operation still active", raced, status)
	}
	e.clock.Advance(24 * time.Hour)
	e.settle(device.Name)
	if status := e.statusOf(operation); status.Phase != ops.PhaseFailed || !MayHaveRun(status) || !Unproven(status) {
		t.Fatalf("status = %+v, want one that may have run", status)
	}
}
