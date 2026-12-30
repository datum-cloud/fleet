package custody

import (
	"context"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
)

const provenWipe = "wipe-proven"

// proveClean records a verified wipe as the server's latest result.
func (e *env) proveClean(device *inventory.Device) {
	e.t.Helper()
	custody := e.custody(device.Name)
	custody.Spec.Fence++
	custody.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: provenWipe}, Fence: custody.Spec.Fence, Phase: ops.PhaseSucceeded,
		FinishedAt: metav1.NewTime(e.clock.Now()), Evidence: &runtime.RawExtension{Raw: []byte(`{"drives":[{"serialNumber":"EXAMPLE-SN-` + device.Name + `"}]}`)}}
	if err := e.admin.Update(e.ctx, custody); err != nil {
		e.t.Fatal(err)
	}
	e.requireWipe(device, true)
}

// requireWipe checks whether the verified wipe still shows the server clean.
func (e *env) requireWipe(device *inventory.Device, valid bool) {
	e.t.Helper()
	spec := e.custody(device.Name).Spec
	err := error(fmt.Errorf("custody records no result"))
	if spec.LastResult != nil {
		err = CurrentProof(&spec, provenWipe, 1)
	}
	if (err == nil) != valid {
		e.t.Fatalf("the verified wipe counts: %v (%v), want %v; custody = %+v", err == nil, err, valid, spec)
	}
}

// admissionLands runs named once, after an operation recorded its admission
// and just before custody names it.
type admissionLands struct {
	client.Client
	named func()
}

func (c *admissionLands) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	if state, ok := object.(*ops.DeviceCustody); ok && state.Spec.ActiveOperation != nil && c.named != nil {
		named := c.named
		c.named = nil
		named()
	}
	return c.Client.Update(ctx, object, options...)
}

// TestAVerifiedWipeOutlivesOnlyAnOperationCustodyNeverAdmitted ends an
// operation in every way it can end. Before the admission custody records
// nothing, so nothing can have been delivered and the wipe stays valid. After
// it custody holds no record that shows an operation was not delivered, so
// every end voids the wipe, whatever the site says.
func TestAVerifiedWipeOutlivesOnlyAnOperationCustodyNeverAdmitted(t *testing.T) {
	e := startEnv(t)
	n := 9470
	clean := func(e *env) *inventory.Device {
		n++
		device := e.verified(fmt.Sprintf("server-clean-%d", n), uid(n), fmt.Sprintf("%064x", n))
		e.proveClean(device)
		return device
	}
	held := func(e *env, device *inventory.Device) string {
		allocation := "alloc-" + device.Name
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			e.t.Fatal(err)
		}
		return allocation
	}
	undiscovered := func(e *env, device *inventory.Device) {
		e.discover(device, device.Status.Discovery.TLS.PublicKeySHA256, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
	}
	// later moves the clock for one step, so the next case starts at the API
	// server's time again.
	later := func(e *env, by time.Duration, step func()) {
		e.clock.Advance(by)
		step()
		e.clock.Advance(-by)
	}
	// atDeadline ends the operation that custody still holds active although
	// its object or its admission's record is gone.
	atDeadline := func(e *env, device *inventory.Device, name string) {
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Name != name {
			e.t.Fatalf("active operation = %+v, want %s until its deadline", active, name)
		}
		later(e, active.Deadline.Sub(e.clock.Now())+DefaultSkewMargin+time.Second, func() { e.settle(device.Name) })
		if last := e.custody(device.Name).Spec.LastResult; last.Name != name || last.Reason != ReasonDeadlineExceeded {
			e.t.Fatalf("last result = %+v, want %s ended by its deadline", last, name)
		}
	}
	admitted := func(e *env, device *inventory.Device) *DeviceTestStaffOperation {
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		return operation
	}
	failed := func(reason, message string) func(*env, *inventory.Device) {
		return func(e *env, device *inventory.Device) {
			operation := admitted(e, device)
			active := e.custody(device.Name).Spec.ActiveOperation
			if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: reason, Message: message}); err != nil {
				e.t.Fatal(err)
			}
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseFailed, reason)
		}
	}

	for _, test := range []struct {
		name  string
		valid bool
		end   func(e *env, device *inventory.Device)
	}{
		{"refused at admission", true, func(e *env, device *inventory.Device) {
			operation := e.staffOp(device, "refuse")
			e.settle(device.Name)
			if status := e.status(operation); status.Phase != ops.PhaseFailed || status.Admission != nil {
				e.t.Fatalf("status = %+v, want a refusal", status)
			}
		}},
		{"expired before admission", true, func(e *env, device *inventory.Device) {
			undiscovered(e, device)
			operation := e.staffOp(device, "ok")
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhasePending, ReasonDiscoveryNotCurrent)
			later(e, DefaultStaffExpiry+time.Minute, func() { e.settle(device.Name) })
			e.requirePhase(operation, ops.PhaseCancelled, ReasonExpired)
		}},
		{"deleted before admission", true, func(e *env, device *inventory.Device) {
			undiscovered(e, device)
			operation := e.staffOp(device, "ok")
			e.settle(device.Name)
			e.delete(operation)
			e.settle(device.Name)
		}},
		{"superseded before admission", true, func(e *env, device *inventory.Device) {
			allocation := held(e, device)
			undiscovered(e, device)
			older := e.providerOp(device, allocation, "older")
			time.Sleep(1100 * time.Millisecond)
			e.providerOp(device, allocation, "newer")
			e.settle(device.Name)
			e.requirePhase(older, ops.PhaseCancelled, ReasonSuperseded)
		}},
		{"stopped before admission", true, func(e *env, device *inventory.Device) {
			allocation := held(e, device)
			undiscovered(e, device)
			session := e.session(device, allocation, 1, ops.ProfileObserve, time.Hour)
			e.settle(device.Name)
			e.requestStop(session)
			e.settle(device.Name)
			e.requirePhase(session, ops.PhaseCancelled, ReasonStopped)
		}},
		{"refused after its admission was recorded and custody did not take it", true, func(e *env, device *inventory.Device) {
			held(e, device)
			operation := e.staffOp(device, "ok")
			e.markAdmitted(operation, 2)
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseFailed, ReasonHolderMismatch)
		}},

		{"withdrawn, because it ended before its admission was shown", false, func(e *env, device *inventory.Device) {
			operation := e.staffOp(device, "ok")
			for range 10 {
				if e.custody(device.Name).Spec.ActiveOperation != nil {
					break
				}
				if _, err := e.coord.Reconcile(e.ctx, device.Name); err != nil {
					e.t.Fatal(err)
				}
			}
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
				e.t.Fatal(err)
			}
			finished := metav1.NewTime(e.clock.Now())
			operation.Status.Phase, operation.Status.Reason, operation.Status.FinishedAt = ops.PhaseCancelled, ReasonExpired, &finished
			if err := e.admin.Status().Update(e.ctx, operation); err != nil {
				e.t.Fatal(err)
			}
			e.settle(device.Name)
			if last := e.custody(device.Name).Spec.LastResult; last.Name != operation.Name || last.Reason != ReasonWithdrawn {
				e.t.Fatalf("last result = %+v, want the operation withdrawn", last)
			}
		}},
		{"ended while custody took it, with no record of its admission", false, func(e *env, device *inventory.Device) {
			operation := e.staffOp(device, "ok")
			e.coord.Client = &admissionLands{Client: e.admin, named: func() {
				later(e, DefaultStaffExpiry+time.Minute, func() {
					if _, err := e.coordinator(e.admin).Reconcile(e.ctx, device.Name); err != nil {
						e.t.Fatal(err)
					}
				})
			}}
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseCancelled, ReasonExpired)
			atDeadline(e, device, operation.Name)
		}},
		{"deleted after admission", false, func(e *env, device *inventory.Device) {
			operation := admitted(e, device)
			e.delete(operation)
			e.settle(device.Name)
			atDeadline(e, device, operation.Name)
		}},
		{"succeeded", false, func(e *env, device *inventory.Device) {
			admitted(e, device)
			if err := e.result(device.Name, ops.PhaseSucceeded, `{"before":"Off","after":"On"}`); err != nil {
				e.t.Fatal(err)
			}
			e.settle(device.Name)
		}},
		{"failed at a step", false, failed(ReasonStepFailed, "the outcome is unknown")},
		{"failed at the site, which says that no process began it", false, failed(ReasonStale, "nothing was sent")},
		{"failed at the site, which says that it runs no such worker", false, failed(ReasonUnsupportedKind, "nothing was sent")},
		{"failed at the site, which says that its BMC does not answer", false, failed(ReasonBMCUnavailable, "nothing was sent")},
		{"ended for evidence custody cannot accept", false, func(e *env, device *inventory.Device) {
			operation := admitted(e, device)
			if err := e.result(device.Name, ops.PhaseSucceeded, `{"before":"On","password":"secret"}`); err != nil {
				e.t.Fatal(err)
			}
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseFailed, ReasonInvalidEvidence)
		}},
		{"passed its deadline with no word from the site", false, func(e *env, device *inventory.Device) {
			operation := admitted(e, device)
			later(e, testDeadline+DefaultSkewMargin+time.Second, func() { e.settle(device.Name) })
			e.requirePhase(operation, ops.PhaseFailed, ReasonDeadlineExceeded)
		}},
		{"stopped after admission", false, func(e *env, device *inventory.Device) {
			session := e.session(device, held(e, device), 1, ops.ProfileObserve, time.Hour)
			e.settle(device.Name)
			e.requirePhase(session, ops.PhaseAdmitted, "")
			e.requestStop(session)
			e.settle(device.Name)
			if err := e.siteResult(device.Name, session, e.custody(device.Name).Spec.Fence, ops.PhaseSucceeded, `{}`); err != nil {
				e.t.Fatal(err)
			}
			e.settle(device.Name)
			e.requirePhase(session, ops.PhaseSucceeded, ReasonStopped)
		}},
		{"refused after custody was lost while it ran", false, func(e *env, device *inventory.Device) {
			operation := admitted(e, device)
			e.allocation(device, "alloc-lost-"+device.Name, metal.AllocationActive)
			e.lose(device.Name)
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseFailed, ReasonHolderMismatch)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := e.sub(t)
			device := clean(e)
			test.end(e, device)
			if active := e.custody(device.Name).Spec.ActiveOperation; active != nil {
				t.Fatalf("%s %s has not ended", active.Kind, active.Name)
			}
			e.requireWipe(device, test.valid)
		})
	}
}
