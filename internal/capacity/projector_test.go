package capacity

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRunningHostEvidencePinsPlanIncarnationWithoutApprovalObject(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	labels := map[string]string{"fleet.datumapis.com/burnin-target": "device-one"}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "device-one", Labels: labels}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}}}
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "host-test", Namespace: device.Namespace, Generation: 1}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "operator"}, DeviceSelector: metav1.LabelSelector{MatchLabels: labels}}}
	plan.Spec.Content.BurnIn.Method = ops.RunningHostSSH
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: device.Namespace, Annotations: map[string]string{RegisteredDeviceUID: string(device.UID)}}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}}}
	inputs := func(uid types.UID) custody.CapacityInputs {
		t.Helper()
		stored := plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
		stored.UID = uid
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, stored).Build()
		in, err := (&Projector{Reader: reader}).inputs(context.Background(), capacity)
		if err != nil || in.CurrentPlan.Plan == nil {
			t.Fatalf("current plan: %v, %v", in.CurrentPlan, err)
		}
		return in
	}
	original := inputs("original-plan")
	if custody.ProjectCapacity(original).Available() {
		t.Fatal("a current plan alone offered capacity")
	}
	evidence := &custody.LatestCommissioning{DeviceUID: string(device.UID), FinishedAt: time.Now(), Evidence: ops.CommissioningEvidence{Plan: original.CurrentPlan.Reference, Result: ops.CommissioningPassed}}
	for _, test := range []struct {
		uid  types.UID
		want string
	}{{"original-plan", "Commissioned"}, {"replacement-plan", "PlanChanged"}} {
		in := inputs(test.uid)
		in.Commissioning = evidence
		projected := custody.ProjectCapacity(in)
		prepared := apiMeta.FindStatusCondition(projected.Conditions, custody.ConditionPrepared)
		if prepared == nil || prepared.Reason != test.want || projected.Available() {
			t.Fatalf("%s: %+v", test.uid, projected.Conditions)
		}
	}
}

// A Prepared server stays Prepared after a later commissioning was admitted
// and a site reported, with no evidence, that it runs no worker for it, as
// a hardware site does. Every other admitted failure removes it, including
// one an upgraded site ends for the removed method, which an earlier build
// may have started, and an UnsupportedKind that carries evidence.
func TestACommissioningNoWorkerRanLeavesAServerPrepared(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	labels := map[string]string{"example.com/model": "example"}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "device-one", Labels: labels}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}}}
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "network-boot", Namespace: device.Namespace, Generation: 1, UID: "plan-one"}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "operator"}, DeviceSelector: metav1.LabelSelector{MatchLabels: labels}}}
	approval := &ops.DeviceCommissioningPlanApproval{ObjectMeta: metav1.ObjectMeta{Name: custody.ApprovalName(plan), Namespace: device.Namespace}, Spec: ops.DeviceCommissioningPlanApprovalSpec{Creator: ops.Creator{Username: "approver"}}}
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: device.Namespace, Annotations: map[string]string{RegisteredDeviceUID: string(device.UID)}}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}}}
	current, err := (&Projector{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, plan, approval).Build()}).inputs(context.Background(), capacity)
	if err != nil || current.CurrentPlan.Plan == nil {
		t.Fatalf("current plan: %+v, %v", current.CurrentPlan, err)
	}
	now := time.Now()
	finished := func(name string, phase ops.Phase, reason, method string, at time.Time, evidence *ops.CommissioningEvidence) *ops.DeviceCommissioning {
		operation := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: device.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}}
		operation.Spec.DeviceRef.Name = device.Name
		operation.Spec.Plan.Content.BurnIn.Method = method
		finishedAt := metav1.NewTime(at)
		operation.Status = ops.OperationStatus{Phase: phase, Reason: reason, FinishedAt: &finishedAt, Admission: &ops.OperationAdmission{Fence: 2}}
		if evidence != nil {
			raw, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			operation.Status.Evidence = &runtime.RawExtension{Raw: raw}
		}
		return operation
	}
	passed := finished("passed", ops.PhaseSucceeded, "", "", now, &ops.CommissioningEvidence{Plan: current.CurrentPlan.Reference, Result: ops.CommissioningPassed})
	for name, test := range map[string]struct {
		later *ops.DeviceCommissioning
		want  string
	}{
		"a hardware site runs no commissioning": {finished("refused", ops.PhaseFailed, custody.ReasonUnsupportedKind, "", now.Add(time.Hour), nil), "Commissioned"},
		"the site no longer runs the method":    {finished("refused", ops.PhaseFailed, custody.ReasonBurnInMethodRemoved, ops.RunningHostSSH, now.Add(time.Hour), nil), "CommissioningFailed"},
		"no worker, but evidence":               {finished("refused", ops.PhaseFailed, custody.ReasonUnsupportedKind, "", now.Add(time.Hour), &ops.CommissioningEvidence{Steps: []ops.StepEvidence{{Name: "power-off"}}}), "CommissioningFailed"},
		"a step failed":                         {finished("refused", ops.PhaseFailed, custody.ReasonStepFailed, "", now.Add(time.Hour), nil), "CommissioningFailed"},
	} {
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, plan, approval, passed.DeepCopyObject().(*ops.DeviceCommissioning), test.later).Build()
		in, err := (&Projector{Reader: reader}).inputs(context.Background(), capacity)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		prepared := apiMeta.FindStatusCondition(custody.ProjectCapacity(in).Conditions, custody.ConditionPrepared)
		if prepared == nil || prepared.Reason != test.want {
			t.Errorf("%s: Prepared = %+v, want %s", name, prepared, test.want)
		}
	}
}

// TestADuplicateInAnotherNamespaceCounts records the same serial number in
// two namespaces of one provider project.
func TestADuplicateInAnotherNamespaceCounts(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "one"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}}}
	other := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "elsewhere", UID: "two"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: " serial-1", SystemUUID: "00000000-0000-4000-8000-000000000002"}}}
	alone := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
	if duplicate, err := Duplicate(context.Background(), alone, device); err != nil || duplicate {
		t.Fatalf("a lone Device has a duplicate: %v", err)
	}
	both := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, other).Build()
	if duplicate, err := Duplicate(context.Background(), both, device); err != nil || !duplicate {
		t.Fatalf("a duplicate in another namespace was missed: %v", err)
	}
}

// TestARecreatedDeviceInheritsNoRegisteredCapacity recreates the Device behind
// capacity registered and enabled for its old incarnation.
func TestARecreatedDeviceInheritsNoRegisteredCapacity(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "device-old", Namespace: "default", Generation: 2,
		Annotations: map[string]string{RegisteredDeviceUID: "old"}},
		Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "server"}, DeviceRef: &metal.LocalReference{Name: "server"}, AllocationPolicy: "Enabled", CleaningPolicyRef: metal.LocalReference{Name: "tenant-reuse"}}}
	for name, test := range map[string]struct {
		uid      string
		replaced bool
	}{"the registered incarnation": {"old", false}, "a recreated Device": {"new", true}} {
		t.Run(name, func(t *testing.T) {
			device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: types.UID(test.uid)},
				Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}}}
			projector := &Projector{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build(), Namespace: "default",
				Cleaning: Fixed(map[string]string{"tenant-reuse": "sha256:policy"})}
			in, err := projector.inputs(context.Background(), capacity)
			if err != nil {
				t.Fatal(err)
			}
			if in.DeviceReplaced != test.replaced || (in.DeviceUID != "") == test.replaced {
				t.Fatalf("inputs for %s: replaced %v, Device UID %q", name, in.DeviceReplaced, in.DeviceUID)
			}
			if !test.replaced {
				return
			}
			projection, err := projector.Evaluate(context.Background(), capacity)
			if err != nil {
				t.Fatal(err)
			}
			if prepared := apiMeta.FindStatusCondition(projection.Conditions, "Prepared"); projection.Available() || prepared.Reason != "DeviceReplaced" {
				t.Fatalf("a recreated Device inherited the capacity: %+v", projection.Conditions)
			}
			if offered, _, err := projector.Offer(context.Background(), capacity); err != nil || offered {
				t.Fatalf("the allocator was offered capacity of a recreated Device: %v %v", offered, err)
			}
		})
	}
}

// TestAServerWithoutAHardwareIDIsNeverOffered points enabled capacity at a
// Device recorded without a hardware ID, and at one whose identity is
// missing altogether, and checks that neither is ever offered (#131).
func TestAServerWithoutAHardwareIDIsNeverOffered(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-panel", Namespace: "default", Generation: 1},
		Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "panel"}, DeviceRef: &metal.LocalReference{Name: "panel"}, AllocationPolicy: "Enabled", CleaningPolicyRef: metal.LocalReference{Name: "tenant-reuse"}}}
	for name, identity := range map[string]inventory.DeviceIdentity{
		"recorded without a hardware ID": {Model: "patch-panel", Unidentified: true, UnidentifiedReason: "the equipment has no serial"},
		"with no serial or system UUID":  {Model: "patch-panel"},
	} {
		t.Run(name, func(t *testing.T) {
			device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "panel", Namespace: "default", UID: "panel-uid"}, Spec: inventory.DeviceSpec{Identity: identity}}
			// Free custody for the same incarnation, so only the identity
			// check can withhold the offer.
			state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: "panel", Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: "panel-uid"}},
				Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: "panel"}, Holder: ops.Holder{Type: ops.HolderNone}}}
			projector := &Projector{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, state).Build(), Namespace: "default",
				Cleaning: Fixed(map[string]string{"tenant-reuse": "sha256:policy"})}
			in, err := projector.inputs(context.Background(), capacity)
			if err != nil {
				t.Fatal(err)
			}
			if !in.DeviceUnidentified || in.DeviceUID != "" || in.Custody != nil {
				t.Fatalf("inputs read a Device without a hardware ID: %+v", in)
			}
			projection, err := projector.Evaluate(context.Background(), capacity)
			if err != nil {
				t.Fatal(err)
			}
			if prepared := apiMeta.FindStatusCondition(projection.Conditions, "Prepared"); projection.Available() || prepared.Reason != "DeviceUnidentified" {
				t.Fatalf("a Device without a hardware ID was projected: %+v", projection.Conditions)
			}
			if offered, _, err := projector.Offer(context.Background(), capacity); err != nil || offered {
				t.Fatalf("the allocator was offered a Device without a hardware ID: %v %v", offered, err)
			}
		})
	}
}

// TestAFailedCommissioningTakesTheServerOutOfThePool follows a passed run
// with one that was admitted and missed its deadline. Its effects may have
// run, so the earlier pass no longer shows the server's state: the server
// is not Prepared until a newer commissioning passes. A request refused at
// admission sent nothing and changes nothing.
func TestAFailedCommissioningTakesTheServerOutOfThePool(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "device-one"}}
	start := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	run := func(name string, after time.Duration, phase ops.Phase, reason string, admitted bool) *ops.DeviceCommissioning {
		finished := metav1.NewTime(start.Add(after))
		operation := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: device.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}}
		operation.Spec.DeviceRef.Name = device.Name
		operation.Status = ops.OperationStatus{Phase: phase, Reason: reason, FinishedAt: &finished}
		if admitted {
			operation.Status.Admission, operation.Status.AdmittedAt = &ops.OperationAdmission{Fence: 1}, &finished
		}
		if phase == ops.PhaseSucceeded {
			raw, err := json.Marshal(ops.CommissioningEvidence{Result: ops.CommissioningPassed})
			if err != nil {
				t.Fatal(err)
			}
			operation.Status.Evidence = &runtime.RawExtension{Raw: raw}
		}
		return operation
	}
	passed := run("first", 0, ops.PhaseSucceeded, "", true)
	late := run("second", time.Hour, ops.PhaseFailed, "DeadlineExceeded", true)
	refused := run("third", 2*time.Hour, ops.PhaseFailed, "PlanMismatch", false)
	again := run("fourth", 3*time.Hour, ops.PhaseSucceeded, "", true)
	latest := func(operations ...client.Object) *custody.LatestCommissioning {
		t.Helper()
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(operations, device)...).Build()
		found, err := latestCommissioning(context.Background(), reader, device)
		if err != nil || found == nil {
			t.Fatalf("latest commissioning: %+v, %v", found, err)
		}
		return found
	}
	prepared := func(found *custody.LatestCommissioning) *metav1.Condition {
		projected := custody.ProjectCapacity(custody.CapacityInputs{DeviceUID: string(device.UID), Commissioning: found})
		if projected.Available() {
			t.Fatalf("offered with %+v", projected.Conditions)
		}
		return apiMeta.FindStatusCondition(projected.Conditions, custody.ConditionPrepared)
	}
	if found := latest(passed); found.Failed != "" || found.Evidence.Result != ops.CommissioningPassed {
		t.Fatalf("a passed run reads %+v", found)
	}
	for name, operations := range map[string][]client.Object{"deadline": {passed, late}, "deadline then a refusal": {passed, late, refused}} {
		found := latest(operations...)
		if condition := prepared(found); found.Failed != "DeadlineExceeded" || condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "CommissioningFailed" {
			t.Fatalf("%s: %+v, %+v", name, found, condition)
		}
	}
	if found := latest(passed, late, refused, again); found.Failed != "" || found.Evidence.Result != ops.CommissioningPassed || !found.FinishedAt.Equal(start.Add(3*time.Hour)) {
		t.Fatalf("a newer passed run did not replace the failure: %+v", found)
	}
}

// forbidAllocations answers every MachineAllocation list as forbidden, as a
// projector role that does not grant it yet does.
type forbidAllocations struct{ client.Client }

func (c forbidAllocations) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*metal.MachineAllocationList); ok {
		return apierrors.NewForbidden(schema.GroupResource{Group: metal.GroupVersion.Group, Resource: "machineallocations"}, "", errors.New("example: not granted"))
	}
	return c.Client.List(ctx, list, opts...)
}

// TestAnUnreadableAllocationListNeverPreparesCapacity projects capacity
// through a reader that may not list MachineAllocations. Whether an
// allocation adopted the server is then unknown, so no capacity is Prepared
// or offered, whether or not it carries the marker. A released adopted server
// whose marker staff cleared must not re-pool on an earlier passing
// commissioning because the role lags.
func TestAnUnreadableAllocationListNeverPreparesCapacity(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "device-one"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}}}
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: device.Namespace, Annotations: map[string]string{RegisteredDeviceUID: string(device.UID)}}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}}}
	finished := metav1.NewTime(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
	raw, err := json.Marshal(ops.CommissioningEvidence{Result: ops.CommissioningPassed})
	if err != nil {
		t.Fatal(err)
	}
	passed := &ops.DeviceCommissioning{ObjectMeta: metav1.ObjectMeta{Name: "before-adoption", Namespace: device.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}}
	passed.Spec.DeviceRef.Name = device.Name
	passed.Status = ops.OperationStatus{Phase: ops.PhaseSucceeded, FinishedAt: &finished, Admission: &ops.OperationAdmission{Fence: 1}, AdmittedAt: &finished, Evidence: &runtime.RawExtension{Raw: raw}}
	projector := &Projector{Reader: forbidAllocations{fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, passed).Build()}}

	adopted := capacity.DeepCopyObject().(*metal.MachineCapacity)
	adopted.Spec.Adoption = &metal.MachineAdoption{Hardware: metal.Hardware{CPU: metal.HardwareCPU{Architecture: "amd64", Cores: 2}, Memory: metal.HardwareMemory{Capacity: "2Gi"}}}
	cleared := adopted.DeepCopyObject().(*metal.MachineCapacity)
	cleared.Spec.Adoption = nil
	for name, subject := range map[string]*metal.MachineCapacity{"adopted": adopted, "marker cleared after release": cleared, "never adopted": capacity} {
		projection, err := projector.Evaluate(context.Background(), subject)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		prepared := apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionPrepared)
		if prepared == nil || prepared.Status == metav1.ConditionTrue || prepared.Reason != custody.ReasonAllocationsUnreadable || projection.Available() {
			t.Fatalf("%s: projected %+v", name, projection.Conditions)
		}
		if offered, _, err := projector.Offer(context.Background(), subject); err != nil || offered {
			t.Fatalf("%s: offered %v, %v", name, offered, err)
		}
	}
}
