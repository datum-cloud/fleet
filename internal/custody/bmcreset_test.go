package custody

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const bmcResetKind = "DeviceBMCReset"

func bmcResetSpec(device *inventory.Device) ops.DeviceBMCResetSpec {
	return ops.DeviceBMCResetSpec{OperationEnvelope: envelope(device, staffUser, service("the BMC stopped answering")), ExpectedSystemUUID: device.Spec.Identity.SystemUUID}
}

func (e *env) bmcReset(spec ops.DeviceBMCResetSpec) *ops.DeviceBMCReset {
	e.t.Helper()
	operation := &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{GenerateName: spec.DeviceRef.Name + "-bmcreset-", Namespace: "default"}, Spec: spec}
	e.create(operation)
	return operation
}

func (e *env) bmcFault(device *inventory.Device, status metav1.ConditionStatus, reason string) {
	e.t.Helper()
	meta.SetStatusCondition(&device.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: status, Reason: reason, Message: "example", ObservedGeneration: device.Generation})
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

func bmcResetEvidence(at time.Time) string {
	sent, answered := metav1.NewTime(at.Add(-3*time.Minute)), metav1.NewTime(at)
	data, _ := json.Marshal(ops.BMCResetEvidence{Method: ops.BMCResetRedfish, SystemBefore: ops.BMCSystemUnanswered, ResetType: ops.ManagerForceRestart, RequestSentAt: &sent, SystemAnsweredAt: &answered, Proof: ops.BMCResetSystemRecovered})
	return string(data)
}

func TestBMCResets(t *testing.T) {
	e := startEnv(t)
	n := 1700
	fresh := func(e *env) *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-bmcreset-%03d", n), uid(n), fmt.Sprintf("%064x", n))
	}

	t.Run("a hung BMC is reset on identity discovery read long ago", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.discover(device, device.Status.Discovery.TLS.PublicKeySHA256, e.clock.Now().Add(-48*time.Hour))
		stale := e.staffOp(device, "stale")
		e.settle(device.Name)
		e.requirePhase(stale, ops.PhasePending, ReasonDiscoveryNotCurrent)
		operation := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		state := e.custody(device.Name).Spec
		if state.Holder.Type != ops.HolderService || state.ActiveOperation.Kind != bmcResetKind || state.ActiveOperation.Snapshot.Extra[SnapshotSystemID] != "System-1" || state.ActiveOperation.Snapshot.BMCPublicKeySHA256 == "" {
			t.Fatalf("custody = %+v", state)
		}
	})

	t.Run("a reset records its result apart from the server's last operation", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		before := e.staffOp(device, "before")
		e.settle(device.Name)
		if err := e.result(device.Name, ops.PhaseSucceeded, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		operation := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		result := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseSucceeded, Evidence: []byte(bmcResetEvidence(e.clock.Now()))}
		for range 2 {
			if err := e.coord.AcceptResult(e.ctx, result); err != nil {
				t.Fatal(err)
			}
		}
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseSucceeded, "")
		if status.Evidence == nil {
			t.Fatal("the reset's evidence was not copied")
		}
		state := e.custody(device.Name).Spec
		if state.Holder.Type != ops.HolderNone || state.LastResult == nil || state.LastResult.Name != before.Name || state.LastBMCResult == nil || state.LastBMCResult.Name != operation.Name {
			t.Fatalf("custody = %+v", state)
		}
		if current := CurrentResult(&state); current == nil || current.Name != before.Name {
			t.Fatalf("current result = %+v", current)
		}
	})

	t.Run("a customer's server keeps its holder through a reset", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.allocation(device, "alloc-bmcreset", metal.AllocationActive)
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-bmcreset"); err != nil {
			t.Fatal(err)
		}
		operation := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		if err := e.result(device.Name, ops.PhaseSucceeded, bmcResetEvidence(e.clock.Now())); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef.Name != "alloc-bmcreset" {
			t.Fatalf("holder = %+v", holder)
		}
	})

	// The server summary tells staff to reset the BMC in this state
	// (internal/serverstatus, checkStep): the wipe never starts without it.
	t.Run("a release wipe behind an old read waits until staff reset the BMC", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		key := device.Status.Discovery.TLS.PublicKeySHA256
		e.allocation(device, "alloc-queued", metal.AllocationActive)
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-queued"); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.BeginRelease(e.ctx, device.Name, "alloc-queued"); err != nil {
			t.Fatal(err)
		}
		e.discover(device, key, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		e.bmcFault(device, metav1.ConditionUnknown, ReasonBMCSystemUnanswered)
		wipe := e.wipe(device, "alloc-queued", 1)
		stillQueued := func() {
			t.Helper()
			e.settle(device.Name)
			e.requirePhase(wipe, ops.PhasePending, ReasonDiscoveryNotCurrent)
			if state := e.custody(device.Name).Spec; state.ActiveOperation != nil || state.Holder.Type != ops.HolderRelease {
				t.Fatalf("custody = %+v", state)
			}
		}
		stillQueued()
		// It does not expire. The clock goes back for the staff reset, which
		// expires five minutes after the API server created it.
		e.clock.Advance(7 * 24 * time.Hour)
		stillQueued()
		e.clock.Advance(-7 * 24 * time.Hour)
		reset := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		e.requirePhase(reset, ops.PhaseAdmitted, "")
		e.requirePhase(wipe, ops.PhasePending, "")
		if err := e.result(device.Name, ops.PhaseSucceeded, bmcResetEvidence(e.clock.Now())); err != nil {
			t.Fatal(err)
		}
		e.discover(device, key, e.clock.Now())
		e.settle(device.Name)
		e.requirePhase(wipe, ops.PhaseAdmitted, "")
	})

	// A site gives up on a silent BMC only once discovery's last read is too
	// old for the release's next wipe, so that one waits and is not used up.
	t.Run("staff reset the BMC once a wipe gave up on it", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		key := device.Status.Discovery.TLS.PublicKeySHA256
		e.allocation(device, "alloc-gaveup", metal.AllocationActive)
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-gaveup"); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.BeginRelease(e.ctx, device.Name, "alloc-gaveup"); err != nil {
			t.Fatal(err)
		}
		wipe := e.wipe(device, "alloc-gaveup", 1)
		e.settle(device.Name)
		e.requirePhase(wipe, ops.PhaseAdmitted, "")
		early := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		e.requirePhase(early, ops.PhaseFailed, ReasonOperationInProgress)

		e.discover(device, key, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		e.bmcFault(device, metav1.ConditionUnknown, ReasonBMCSystemUnanswered)
		active := e.custody(device.Name).Spec.ActiveOperation
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Message: "the BMC does not answer"}); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(wipe, ops.PhaseFailed, ReasonStepFailed)
		next := e.wipe(device, "alloc-gaveup", 2)
		e.settle(device.Name)
		e.requirePhase(next, ops.PhasePending, ReasonDiscoveryNotCurrent)
		reset := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		e.requirePhase(reset, ops.PhaseAdmitted, "")
		if state := e.custody(device.Name).Spec; state.Holder.Type != ops.HolderRelease {
			t.Fatalf("holder = %+v", state.Holder)
		}
	})

	t.Run("a reset never overlaps another operation", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.staffOp(device, "running")
		e.settle(device.Name)
		operation := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonOperationInProgress)
	})

	t.Run("an adopted server's BMC may be reset", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.create(&metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-" + device.Name, Namespace: "default"}, Spec: metal.MachineCapacitySpec{
			DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain",
			Adoption: &metal.MachineAdoption{Hardware: metal.Hardware{CPU: metal.HardwareCPU{Architecture: "amd64", Cores: 2}, Memory: metal.HardwareMemory{Capacity: "2Gi"}}}}})
		refused := e.staffOp(device, "adopted")
		e.settle(device.Name)
		e.requirePhase(refused, ops.PhaseFailed, ReasonAdoptedDevice)
		operation := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("Fleet's reset passes an installation that waits for discovery", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.allocation(device, "alloc-waiting", metal.AllocationActive)
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-waiting"); err != nil {
			t.Fatal(err)
		}
		e.discover(device, device.Status.Discovery.TLS.PublicKeySHA256, e.clock.Now().Add(-48*time.Hour))
		waiting := e.providerOp(device, "alloc-waiting", "a")
		e.settle(device.Name)
		e.requirePhase(waiting, ops.PhasePending, ReasonDiscoveryNotCurrent)
		e.bmcFault(device, metav1.ConditionUnknown, ReasonBMCSystemUnanswered)
		spec := bmcResetSpec(device)
		spec.Creator, spec.OnlyIfHung = ops.Creator{Username: releaseUser, UID: releaseUser + "-uid"}, true
		operation := e.bmcReset(spec)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		e.requirePhase(waiting, ops.PhasePending, "")
	})

	t.Run("Fleet may reset only a BMC that discovery reports hung", func(t *testing.T) {
		e := e.sub(t)
		for name, c := range map[string]struct {
			status     metav1.ConditionStatus
			fault      string
			onlyIfHung bool
			method     ops.BMCResetMethod
			reason     string
		}{
			"hung":                    {metav1.ConditionUnknown, ReasonBMCSystemUnanswered, true, "", ""},
			"hung without onlyIfHung": {metav1.ConditionUnknown, ReasonBMCSystemUnanswered, false, "", ReasonCreatorNotPermitted},
			"healthy":                 {metav1.ConditionTrue, "Discovered", true, ops.BMCResetIPMI, ReasonBMCNotHung},
			"stuck, over Redfish":     {metav1.ConditionFalse, ReasonBMCRedfishStuck, true, ops.BMCResetRedfish, ReasonBMCNotHung},
			"stuck, over IPMI":        {metav1.ConditionFalse, ReasonBMCRedfishStuck, true, ops.BMCResetIPMI, ""},
		} {
			device := fresh(e)
			allocationName := "alloc-" + device.Name
			e.allocation(device, allocationName, metal.AllocationActive)
			if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocationName); err != nil {
				t.Fatal(err)
			}
			e.bmcFault(device, c.status, c.fault)
			spec := bmcResetSpec(device)
			spec.Creator, spec.OnlyIfHung, spec.Method = ops.Creator{Username: releaseUser, UID: releaseUser + "-uid"}, c.onlyIfHung, c.method
			operation := e.bmcReset(spec)
			e.settle(device.Name)
			phase := ops.PhaseAdmitted
			if c.reason != "" {
				phase = ops.PhaseFailed
			}
			t.Log(name)
			e.requirePhase(operation, phase, c.reason)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		other := bmcResetSpec(device)
		other.ExpectedSystemUUID = uid(1)
		wrong := e.bmcReset(other)
		e.settle(device.Name)
		e.requirePhase(wrong, ops.PhaseFailed, ReasonSystemUUIDMismatch)
		success := e.bmcReset(bmcResetSpec(device))
		e.settle(device.Name)
		if err := e.result(device.Name, ops.PhaseSucceeded, `{"method":"Redfish","systemBefore":"Answered","resetType":"ForceRestart","requestSentAt":"2026-01-01T00:00:00Z"}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(success, ops.PhaseFailed, ReasonInvalidEvidence)
	})

	t.Run("the CRD", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		for name, mutate := range map[string]func(*ops.DeviceBMCResetSpec){
			"no expected UUID":       func(s *ops.DeviceBMCResetSpec) { s.ExpectedSystemUUID = "" },
			"allocation's authority": func(s *ops.DeviceBMCResetSpec) { s.Authority = allocated("alloc-a") },
		} {
			spec := bmcResetSpec(device)
			mutate(&spec)
			if err := e.admin.Create(e.ctx, &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{GenerateName: "r-", Namespace: "default"}, Spec: spec}); !apierrors.IsInvalid(err) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		operation := e.bmcReset(bmcResetSpec(device))
		operation.Spec.Authority.ServiceRequest.Reason = "another"
		if err := e.admin.Update(e.ctx, operation); !apierrors.IsInvalid(err) {
			t.Fatalf("a changed spec: %v", err)
		}
	})
}

func TestABMCFaultIsReadForTheDeviceAsItStands(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
	if fault := BMCFault(device); fault != "" {
		t.Fatalf("a Device nothing has read: %q", fault)
	}
	for generation, want := range map[int64]string{1: "", 2: ReasonBMCSystemUnanswered} {
		device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionDiscovered, Status: metav1.ConditionUnknown, Reason: ReasonBMCSystemUnanswered, ObservedGeneration: generation}}
		if fault := BMCFault(device); fault != want {
			t.Fatalf("a fault seen at generation %d: %q, want %q", generation, fault, want)
		}
	}
}

func TestABMCResetNeedsTheServerDiscoveryLastRead(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}, Spec: inventory.DeviceSpec{
		Identity: inventory.DeviceIdentity{SystemUUID: uid(1)}, BMC: &inventory.BMC{Endpoint: "https://192.0.2.10:443"}}}
	read := &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Endpoint: "https://192.0.2.10:443", Systems: []inventory.ObservedSystem{{ID: "A", UUID: uid(1)}}}}
	for name, c := range map[string]struct {
		change func(*inventory.Device)
		reason string
	}{
		"read at this endpoint": {func(*inventory.Device) {}, ""},
		"never read":            {func(d *inventory.Device) { d.Status.Discovery = nil }, ReasonDiscoveryNotCurrent},
		"read at another endpoint": {func(d *inventory.Device) {
			d.Spec.BMC = &inventory.BMC{Endpoint: "https://192.0.2.11:443"}
		}, ReasonDiscoveryNotCurrent},
		"no UUID on record": {func(d *inventory.Device) { d.Spec.Identity.SystemUUID = "" }, ReasonSystemUUIDNotRecorded},
	} {
		t.Run(name, func(t *testing.T) {
			changed := device.DeepCopyObject().(*inventory.Device)
			changed.Status.Discovery = read
			c.change(changed)
			refusal := checkBMCReset(context.Background(), &Admission{Device: changed, Operation: &ops.DeviceBMCReset{Spec: ops.DeviceBMCResetSpec{ExpectedSystemUUID: uid(1)}}})
			if (refusal == nil) != (c.reason == "") || (refusal != nil && refusal.Reason != c.reason) {
				t.Fatalf("refusal = %+v, want %q", refusal, c.reason)
			}
		})
	}
}

func TestBMCResetEvidence(t *testing.T) {
	kind := DeviceBMCResetKind()
	for name, c := range map[string]struct {
		evidence    string
		valid, done bool
	}{
		"recovered":                   {`{"method":"Redfish","systemBefore":"Unanswered","resetType":"ForceRestart","requestSentAt":"2026-01-01T00:00:00Z","systemAnsweredAt":"2026-01-01T00:03:00Z","proof":"SystemRecovered"}`, true, true},
		"restarted":                   {`{"method":"Redfish","systemBefore":"Answered","resetType":"GracefulRestart","requestSentAt":"2026-01-01T00:00:00Z","systemAnsweredAt":"2026-01-01T00:03:00Z","proof":"ObservedOutage"}`, true, true},
		"a failure with no answer":    {`{"method":"Redfish","systemBefore":"Unanswered","resetType":"ForceRestart","requestSentAt":"2026-01-01T00:00:00Z"}`, true, false},
		"recovered but answered":      {`{"method":"Redfish","systemBefore":"Answered","resetType":"ForceRestart","requestSentAt":"2026-01-01T00:00:00Z","systemAnsweredAt":"2026-01-01T00:03:00Z","proof":"SystemRecovered"}`, false, false},
		"proof with no answer":        {`{"method":"Redfish","systemBefore":"Answered","resetType":"ForceRestart","requestSentAt":"2026-01-01T00:00:00Z","proof":"ObservedOutage"}`, false, false},
		"answered before it was sent": {`{"method":"Redfish","systemBefore":"Unanswered","resetType":"ForceRestart","requestSentAt":"2026-01-01T00:03:00Z","systemAnsweredAt":"2026-01-01T00:00:00Z","proof":"SystemRecovered"}`, false, false},
		"never sent":                  {`{"method":"Redfish","systemBefore":"Unanswered","resetType":"ForceRestart"}`, false, false},
		"another reset type":          {`{"method":"Redfish","systemBefore":"Unanswered","resetType":"ResetAll","requestSentAt":"2026-01-01T00:00:00Z"}`, false, false},
		"a field it does not define":  {`{"method":"Redfish","systemBefore":"Unanswered","resetType":"ForceRestart","requestSentAt":"2026-01-01T00:00:00Z","body":"x"}`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			canonical, err := kind.Evidence(&ops.DeviceBMCReset{}, []byte(c.evidence))
			if (err == nil) != c.valid {
				t.Fatalf("evidence: %v", err)
			}
			if err == nil && (kind.ProvesSuccess(&ops.DeviceBMCReset{}, canonical) == nil) != c.done {
				t.Fatalf("proves success != %v", c.done)
			}
		})
	}
}
