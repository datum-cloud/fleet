package custody

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestTheCoordinatorRecordsHowEachOperationEnded runs operations through
// custody against a real API server and checks the outcome and the final
// power reading on custody's result and on the operation's status.
func TestTheCoordinatorRecordsHowEachOperationEnded(t *testing.T) {
	e := startEnv(t)
	n := 1500
	fresh := func(e *env) *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
	}
	admitInstall := func(t *testing.T, e *env) (*inventory.Device, *ops.DeviceInstallation) {
		t.Helper()
		device := fresh(e)
		allocation := "alloc-outcome-" + device.Name
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			t.Fatal(err)
		}
		installation := e.installation(device, allocation, "request-"+device.Name)
		e.settle(device.Name)
		e.requirePhase(installation, ops.PhaseAdmitted, "")
		return device, installation
	}
	endEvents := func(e *env, name string) []corev1.Event {
		t.Helper()
		var list corev1.EventList
		if err := e.admin.List(e.ctx, &list, client.InNamespace("default")); err != nil {
			t.Fatal(err)
		}
		var out []corev1.Event
		for _, event := range list.Items {
			if event.InvolvedObject.Name == name && event.InvolvedObject.Kind != "Device" {
				out = append(out, event)
			}
		}
		return out
	}
	power := &ops.PowerObservation{State: ops.PowerStateOn, ObservedAt: metav1.NewTime(time.Now().UTC().Truncate(time.Second))}

	t.Run("a failed install's cause and proof reach custody and the operation", func(t *testing.T) {
		e := e.sub(t)
		logged := e.logs()
		device, installation := admitInstall(t, e)
		active := e.custody(device.Name).Spec.ActiveOperation
		evidence := []byte(`{"installer":{},"window":{"opened":true,"closed":true}}`)
		result := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: ReasonStepFailed,
			Message: "the fetch window ended before an installer reported", Cause: ops.CauseInstallerNotStarted, StoppedAt: "NotADeclaredStep", Evidence: evidence, FinalPower: power}
		if err := e.coord.AcceptResult(e.ctx, result); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		last := e.custody(device.Name).Spec.LastResult
		want := &ops.Outcome{Result: ops.ResultFailed, Cause: &ops.OutcomeCause{Reason: ops.CauseInstallerNotStarted, Side: ops.SideServer, Message: causeRules[ops.CauseInstallerNotStarted].StaffWords},
			DiskEffect: ops.DiskUnchanged, DiskProof: ops.ProofInstallerConfigNeverTaken, Retry: &ops.OutcomeRetry{Safety: ops.RetrySafe}, Next: ops.NextRetry, NextMessage: "Check boot settings"}
		if last == nil || !reflect.DeepEqual(last.Outcome, want) {
			t.Fatalf("custody outcome = %+v, want %+v", last, want)
		}
		if last.FinalPower == nil || last.FinalPower.State != ops.PowerStateOn {
			t.Fatalf("custody final power = %+v", last.FinalPower)
		}
		status := e.requirePhase(installation, ops.PhaseFailed, ReasonStepFailed)
		if !reflect.DeepEqual(status.Outcome, want) || status.FinalPower == nil || !status.FinalPower.ObservedAt.Equal(&power.ObservedAt) {
			t.Fatalf("status outcome = %+v, final power %+v", status.Outcome, status.FinalPower)
		}
		events := endEvents(e, installation.Name)
		if len(events) != 1 || events[0].Reason != string(ops.ResultFailed) || events[0].Type != corev1.EventTypeWarning || !strings.Contains(events[0].Message, "Check boot settings") {
			t.Fatalf("end Events = %+v", events)
		}
		if strings.Contains(logged.String(), "weaker effect") {
			t.Fatalf("a proven cause logged a weaker effect: %s", logged)
		}

		// A repeated reconcile writes nothing, and a new coordinator
		// decides the same block.
		before := e.status(installation)
		version := installation.ResourceVersion
		e.coord = e.coordinator(e.admin)
		e.settle(device.Name)
		after := e.status(installation)
		if !reflect.DeepEqual(after.Outcome, before.Outcome) || !reflect.DeepEqual(after.FinalPower, before.FinalPower) || installation.ResourceVersion != version {
			t.Fatalf("a new coordinator rewrote the status: %+v at %s, was %s", after.Outcome, installation.ResourceVersion, version)
		}

		// The API server refuses any change to a recorded outcome.
		changed := copyOf(installation)
		changed.Status.Outcome.Result = ops.ResultSucceeded
		if err := e.admin.Status().Update(e.ctx, changed); err == nil || !strings.Contains(err.Error(), "outcome never changes") {
			t.Fatalf("changing the outcome: %v", err)
		}
	})

	t.Run("an undeclared site cause reads Unknown and is logged", func(t *testing.T) {
		e := e.sub(t)
		logged := e.logs()
		device, installation := admitInstall(t, e)
		active := e.custody(device.Name).Spec.ActiveOperation
		result := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Cause: ops.CauseHardwareFailedTest}
		if err := e.coord.AcceptResult(e.ctx, result); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.status(installation)
		if status.Outcome == nil || status.Outcome.Result != ops.ResultUnknown || status.Outcome.Cause.Reason != ops.CauseUnknown || status.Outcome.DiskEffect != ops.DiskMayHaveChanged ||
			status.Outcome.Retry.Safety != ops.RetryUnsafe || status.Outcome.Next != ops.NextReinstall || status.FinalPower != nil {
			t.Fatalf("outcome = %+v, final power %+v", status.Outcome, status.FinalPower)
		}
		if got := strings.Count(logged.String(), "weaker effect"); got != 1 {
			t.Fatalf("logged %d weaker effects: %s", got, logged)
		}
	})

	t.Run("a deadline holds nothing: Unknown, custody freed and the fence raised", func(t *testing.T) {
		e := e.sub(t)
		device, installation := admitInstall(t, e)
		before := e.custody(device.Name).Spec
		e.clock.Advance(InstallationDeadline + time.Hour)
		e.settle(device.Name)
		after := e.custody(device.Name).Spec
		if after.ActiveOperation != nil || after.Fence != before.Fence+1 || after.Holder.Type != ops.HolderAllocation {
			t.Fatalf("custody after the deadline = %+v", after)
		}
		status := e.requirePhase(installation, ops.PhaseFailed, ReasonDeadlineExceeded)
		if status.Outcome == nil || status.Outcome.Result != ops.ResultUnknown || status.Outcome.Cause.Reason != ops.CauseTimedOut || status.Outcome.DiskEffect != ops.DiskMayHaveChanged ||
			status.Outcome.NextMessage != "Customer reinstalls, or the release wipes the server" {
			t.Fatalf("outcome = %+v", status.Outcome)
		}
	})

	t.Run("final power proves no success", func(t *testing.T) {
		e := e.sub(t)
		device, installation := admitInstall(t, e)
		active := e.custody(device.Name).Spec.ActiveOperation
		result := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded, FinalPower: power}
		if err := e.coord.AcceptResult(e.ctx, result); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(installation, ops.PhaseFailed, ReasonInvalidEvidence)
		if status.Outcome.Result != ops.ResultUnknown || status.Outcome.Cause.Reason != ops.CauseFirstBootNotConfirmed || status.FinalPower == nil {
			t.Fatalf("outcome = %+v, final power %+v", status.Outcome, status.FinalPower)
		}
	})

	t.Run("a refusal is recorded with nothing sent", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		allocation := "alloc-outcome-refused"
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			t.Fatal(err)
		}
		other := e.installation(device, "alloc-someone-else", "request-refused")
		e.settle(device.Name)
		status := e.status(other)
		if !status.Phase.Ended() || status.Outcome == nil || status.Outcome.Result != ops.ResultRefused || status.Outcome.DiskEffect != ops.DiskNothingSent ||
			status.Outcome.DiskProof != ops.ProofNotAdmitted || status.Outcome.Cause.Reason != ops.CauseServerNotSetUp {
			t.Fatalf("status = %s %s, outcome %+v", status.Phase, status.Reason, status.Outcome)
		}
		if events := endEvents(e, other.Name); len(events) != 1 || events[0].Reason != string(ops.ResultRefused) {
			t.Fatalf("end Events = %+v", events)
		}
	})

	t.Run("a kind with no outcome records only its final power", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil {
			t.Fatal("the staff operation was not admitted")
		}
		result := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: ReasonStepFailed, FinalPower: power}
		if err := e.coord.AcceptResult(e.ctx, result); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.status(operation)
		if status.Outcome != nil || status.FinalPower == nil || status.FinalPower.State != ops.PowerStateOn {
			t.Fatalf("outcome = %+v, final power %+v", status.Outcome, status.FinalPower)
		}
	})
}
