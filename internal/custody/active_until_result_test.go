package custody

import (
	"fmt"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// activeUnder starts an operation from each holder that admits one, and
// returns it once its status shows the admission, which is what the courier
// waits for before it delivers.
var activeUnder = map[ops.HolderType]func(e *env, n int) ops.Operation{
	ops.HolderNone: func(e *env, n int) ops.Operation {
		device, _ := e.powered(n)
		return e.staffPower(device, "ForceOff", device.Spec.Identity.SystemUUID)
	},
	ops.HolderAllocation: func(e *env, n int) ops.Operation {
		device := e.claimed(n, fmt.Sprintf("alloc-ended-%d", n))
		return e.providerOp(device, fmt.Sprintf("alloc-ended-%d", n), "example")
	},
	ops.HolderRelease: func(e *env, n int) ops.Operation {
		allocation := fmt.Sprintf("alloc-ended-%d", n)
		device := e.claimed(n, allocation)
		if err := e.coord.BeginRelease(e.ctx, device.Name, allocation); err != nil {
			e.t.Fatal(err)
		}
		return e.wipe(device, allocation, 1)
	},
}

// TestAnActiveOperationEndsByItsResultOrDeadline changes the active operation's
// object after its status showed the admission: it is deleted, created again, or
// its status is ended. Custody keeps the operation active until the site reports
// its result or its deadline passes.
func TestAnActiveOperationEndsByItsResultOrDeadline(t *testing.T) {
	e := startEnv(t)
	n := 870
	for holder, start := range activeUnder {
		for _, change := range []string{"deleted", "deleted and created again", "ended", "ended without its admission"} {
			for _, end := range []string{"the site's result", "the deadline"} {
				n++
				t.Run(string(holder)+"/"+change+"/"+end, func(t *testing.T) {
					e := e.sub(t)
					operation := start(e, n)
					device := operation.Envelope().DeviceRef.Name
					e.settle(device)
					if status := e.status(operation); status.Phase != ops.PhaseAdmitted || status.AdmittedAt == nil {
						t.Fatalf("status = %+v, want its admission", status)
					}
					before := e.custody(device).Spec
					finished := metav1.NewTime(e.clock.Now())
					ended := ops.OperationStatus{Phase: ops.PhaseFailed, Reason: ReasonHolderMismatch, FinishedAt: &finished}
					switch change {
					case "deleted":
						e.delete(operation)
					case "deleted and created again":
						e.recreate(operation)
					case "ended":
						kept := *operation.OperationStatus()
						kept.Phase, kept.Reason, kept.FinishedAt = ended.Phase, ended.Reason, ended.FinishedAt
						*operation.OperationStatus() = kept
						if err := e.admin.Status().Update(e.ctx, operation); err != nil {
							t.Fatal(err)
						}
					default:
						*operation.OperationStatus() = ended
						if err := e.admin.Status().Update(e.ctx, operation); err != nil {
							t.Fatal(err)
						}
					}
					e.settle(device)
					state := e.custody(device).Spec
					if active := state.ActiveOperation; active == nil || active.OperationReference != before.ActiveOperation.OperationReference || active.Fence != before.ActiveOperation.Fence || state.Holder.Type != before.Holder.Type {
						t.Fatalf("custody = %+v, want the operation still active for %s", state, before.Holder.Type)
					}
					if end == "the deadline" {
						e.clock.Advance(before.ActiveOperation.Deadline.Sub(e.clock.Now()) + DefaultSkewMargin - time.Second)
						e.settle(device)
						if e.custody(device).Spec.ActiveOperation == nil {
							t.Fatal("the operation ended before its deadline")
						}
						e.clock.Advance(2 * time.Second)
					} else if err := e.result(device, ops.PhaseFailed, ""); err != nil {
						t.Fatal(err)
					}
					e.settle(device)
					state = e.custody(device).Spec
					last := state.LastResult
					if last == nil || last.OperationReference != before.ActiveOperation.OperationReference || last.Phase != ops.PhaseFailed || last.Reason == ReasonWithdrawn {
						t.Fatalf("last result = %+v, want the operation Failed", last)
					}
					if active := state.ActiveOperation; active != nil && active.Fence <= last.Fence {
						t.Fatalf("active = %+v after %+v", active, last)
					}
				})
			}
		}
	}
}

// TestAnOperationEndedBeforeItsAdmissionWasShownIsWithdrawn ends the status of
// an operation that custody just named, before the status showed the admission.
// The courier delivers nothing before that, so custody withdraws the operation.
func TestAnOperationEndedBeforeItsAdmissionWasShownIsWithdrawn(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-example-869", uid(869), fmt.Sprintf("%064x", 869))
	operation := e.staffOp(device, "example")
	for range 10 {
		if e.custody(device.Name).Spec.ActiveOperation != nil {
			break
		}
		if _, err := e.coord.Reconcile(e.ctx, device.Name); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
		t.Fatal(err)
	}
	if operation.Status.Admission == nil || operation.Status.AdmittedAt != nil {
		t.Fatalf("status = %+v, want an admission that is not shown yet", operation.Status)
	}
	finished := metav1.NewTime(e.clock.Now())
	operation.Status.Phase, operation.Status.Reason, operation.Status.FinishedAt = ops.PhaseCancelled, ReasonExpired, &finished
	if err := e.admin.Status().Update(e.ctx, operation); err != nil {
		t.Fatal(err)
	}
	e.settle(device.Name)
	if state := e.custody(device.Name).Spec; state.ActiveOperation != nil || state.Holder.Type != ops.HolderNone || state.LastResult == nil || state.LastResult.Reason != ReasonWithdrawn {
		t.Fatalf("custody = %+v, want the operation withdrawn", state)
	}
}
