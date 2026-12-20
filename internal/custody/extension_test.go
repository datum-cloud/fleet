package custody

import (
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestExtensionSeams covers what a new kind, such as power, relies on.
func TestExtensionSeams(t *testing.T) {
	e := startEnv(t)
	n := 900
	fresh := func() *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%03d", n), uid(n), fmt.Sprintf("%064x", n))
	}

	t.Run("checks see the Device the snapshot records; a Device change before the update decides again", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		var seen []string
		var intervals []time.Duration
		touched := false
		hook := func(admission *Admission) {
			seen = append(seen, admission.Device.ResourceVersion)
			intervals = append(intervals, admission.DiscoveryInterval)
			if !touched {
				// Discovery writes the Device after the check read it.
				touched = true
				e.discover(device, fmt.Sprintf("%064x", n), e.clock.Now().Add(time.Second))
			}
		}
		checkHook.Store(&hook)
		defer checkHook.Store(nil)
		e.staffOp(device, "ok")
		e.settle(device.Name)
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 2 || seen[0] == seen[1] || seen[1] != device.ResourceVersion {
			t.Fatalf("checks saw Device versions %v; the current version is %s", seen, device.ResourceVersion)
		}
		if intervals[0] != DefaultDiscoveryInterval {
			t.Fatalf("discovery interval = %s", intervals[0])
		}
		if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Snapshot.DeviceGeneration != device.Generation {
			t.Fatalf("active = %+v", active)
		}
	})

	t.Run("a newer pending operation replaces only its own kind under the same authority", func(t *testing.T) {
		e := e.sub(t)
		// Two kinds that supersede share one allocation, as power and a
		// future provider kind would.
		e.coord.Registry.Kind("DeviceInstallation").Supersedes = true
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-scope"); err != nil {
			t.Fatal(err)
		}
		running := e.installation(device, "alloc-scope", "request-running")
		e.settle(device.Name)
		e.requirePhase(running, ops.PhaseAdmitted, "")
		olderInstall := e.installation(device, "alloc-scope", "request-older")
		time.Sleep(1100 * time.Millisecond)
		older := e.providerOp(device, "alloc-scope", "older")
		time.Sleep(1100 * time.Millisecond)
		newerInstall := e.installation(device, "alloc-scope", "request-newer")
		time.Sleep(1100 * time.Millisecond)
		newer := e.providerOp(device, "alloc-scope", "newer")
		e.settle(device.Name)
		// Each kind's newest pending operation replaces only that kind's
		// older one.
		e.requirePhase(olderInstall, ops.PhaseCancelled, ReasonSuperseded)
		e.requirePhase(newerInstall, ops.PhasePending, ReasonOperationInProgress)
		e.requirePhase(older, ops.PhaseCancelled, ReasonSuperseded)
		e.requirePhase(newer, ops.PhasePending, ReasonOperationInProgress)
	})

	t.Run("kinds add bounded snapshot fields", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "extra")
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Snapshot.Extra["resetTypes"] != "On,ForceOff" || active.Snapshot.Extra["discoveryInterval"] != DefaultDiscoveryInterval.String() {
			t.Fatalf("active snapshot = %+v", active)
		}
		if status := e.status(operation); status.Snapshot == nil || status.Snapshot.Extra["resetTypes"] != "On,ForceOff" {
			t.Fatalf("status snapshot = %+v", status.Snapshot)
		}

		bounded := fresh()
		tooMuch := e.staffOp(bounded, "too-much")
		e.settle(bounded.Name)
		e.requirePhase(tooMuch, ops.PhaseFailed, ReasonSnapshotInvalid)
	})

	t.Run("a refusal with a reason the kind never declared is recorded as UndeclaredReason", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "undeclared")
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseFailed, ReasonUndeclared)
		if !strings.Contains(status.Message, "Unlisted") {
			t.Fatalf("message = %s", status.Message)
		}
	})

	t.Run("a check refusal that waits keeps a queue row Pending until it clears, and fails staff at once", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-wait"); err != nil {
			t.Fatal(err)
		}
		before := e.custody(device.Name).Spec
		waiting := e.providerOp(device, "alloc-wait", "wait")
		e.settle(device.Name)
		status := e.requirePhase(waiting, ops.PhasePending, reasonTestRefuse)
		if !strings.Contains(status.Message, "waits for its Device") {
			t.Fatalf("message = %s", status.Message)
		}
		e.requireUntouched(device.Name, before.Fence)
		// A later queued operation waits behind it, and says so. Newer by
		// at least the API server's one-second timestamp.
		time.Sleep(1100 * time.Millisecond)
		behind := e.installation(device, "alloc-wait", "request-behind")
		e.settle(device.Name)
		if status := e.requirePhase(behind, ops.PhasePending, ReasonOperationInProgress); !strings.Contains(status.Message, "older queued operation: a "+testProviderKind+" that waits with "+reasonTestRefuse) {
			t.Fatalf("message = %s", status.Message)
		}
		// The condition clears within the bound, and the operation is
		// admitted on the next pass with nothing else changed.
		e.clock.Advance(testWait - time.Minute)
		ready(e, device)
		e.settle(device.Name)
		e.requirePhase(waiting, ops.PhaseAdmitted, "")
		e.requirePhase(behind, ops.PhasePending, ReasonOperationInProgress)

		// A staff row never waits, even for a refusal that would.
		staff := fresh()
		refused := e.staffOp(staff, "wait")
		e.settle(staff.Name)
		e.requirePhase(refused, ops.PhaseFailed, reasonTestRefuse)
	})

	t.Run("a waiting refusal ends Failed after its bound, counted from when the Device was last free", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-bound"); err != nil {
			t.Fatal(err)
		}
		running := e.providerOp(device, "alloc-bound", "ok")
		e.settle(device.Name)
		e.requirePhase(running, ops.PhaseAdmitted, "")
		waiting := e.providerOp(device, "alloc-bound", "wait")
		e.settle(device.Name)
		e.requirePhase(waiting, ops.PhasePending, ReasonOperationInProgress)
		// Queued behind the running operation for longer than the bound.
		e.clock.Advance(testWait + 3*time.Minute)
		if err := e.result(device.Name, ops.PhaseSucceeded, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(running, ops.PhaseSucceeded, "")
		e.requirePhase(waiting, ops.PhasePending, reasonTestRefuse)
		e.clock.Advance(testWait - time.Second)
		e.settle(device.Name)
		e.requirePhase(waiting, ops.PhasePending, reasonTestRefuse)
		before := e.custody(device.Name).Spec
		e.clock.Advance(2 * time.Second)
		e.settle(device.Name)
		e.requirePhase(waiting, ops.PhaseFailed, reasonTestRefuse)
		e.requireUntouched(device.Name, before.Fence)
	})

	t.Run("a waiting refusal with a reason the kind never declared fails at once", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-undeclared-wait"); err != nil {
			t.Fatal(err)
		}
		operation := e.providerOp(device, "alloc-undeclared-wait", "wait-undeclared")
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonUndeclared)
	})

	t.Run("a worker result with a reason its kind never declared is recorded as UndeclaredReason", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: "InventedAtTheSite"}); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseFailed, ReasonUndeclared)
		if !strings.Contains(status.Message, "InventedAtTheSite") {
			t.Fatalf("message = %s", status.Message)
		}
	})

	t.Run("a worker refusal with nothing sent ends Failed and returns a Service holder to None", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: "PublicKeyMismatch"}); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, "PublicKeyMismatch")
		if custody := e.custody(device.Name); custody.Spec.Holder.Type != ops.HolderNone || custody.Spec.ActiveOperation != nil || custody.Spec.Fence != active.Fence {
			t.Fatalf("custody = %+v", custody.Spec)
		}
	})
}

// ready marks the Device ready for the test kinds' waiting check.
func ready(e *env, device *inventory.Device) {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
		e.t.Fatal(err)
	}
	if device.Annotations == nil {
		device.Annotations = map[string]string{}
	}
	device.Annotations[testReadyAnnotation] = "true"
	if err := e.admin.Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

func TestRegistryRequiresEvidenceForProofOfSuccess(t *testing.T) {
	kind := testKinds()[0]
	kind.ProvesSuccess = func(ops.Operation, []byte) error { return nil }
	if err := NewRegistry().Register(kind); err == nil {
		t.Fatal("registered proof of success without required evidence")
	}
	kind.EvidenceRequired = true
	if err := NewRegistry().Register(kind); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryValidatesDeclaredReasons(t *testing.T) {
	for name, reasons := range map[string][]Reason{
		"not CamelCase": {{Name: "not-camel", RaisedBy: RaisedByCoordinator}},
		"shared":        {{Name: ReasonHolderMismatch, RaisedBy: RaisedByCoordinator}},
		"twice":         {{Name: "Twice", RaisedBy: RaisedByCoordinator}, {Name: "Twice", RaisedBy: RaisedByWorker}},
		"no source":     {{Name: "NoSource"}},
	} {
		kind := testKinds()[0]
		kind.Reasons = reasons
		if err := NewRegistry().Register(kind); err == nil {
			t.Fatalf("%s: registered", name)
		}
	}
	registry := testRegistry(t)
	if !registry.Declared("DeviceInstallation", ReasonBootstrapUnsupported, RaisedByWorker) || !registry.Declared("DeviceInstallation", ReasonBootstrapUnavailable, RaisedByCoordinator) || !registry.Declared("DeviceInstallation", ReasonBootInterfaceUnknown, RaisedByCoordinator) || registry.Declared("DeviceInstallation", ReasonBootInterfaceUnknown, RaisedByWorker) {
		t.Fatal("declared sources are not kept")
	}
}
