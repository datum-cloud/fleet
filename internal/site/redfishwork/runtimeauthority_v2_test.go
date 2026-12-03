package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRuntimeV2CurrentUsesProviderCustodyWithFixedSourceApproval(t *testing.T) {
	for _, scenario := range []string{"current", "no provider", "no source authority", "wrong authority", "wrong project", "replaced device", "wrong incarnation", "changed generation", "changed MAC", "unverified custody", "changed fence", "changed snapshot", "terminal operation", "cancelled operation", "terminal custody", "changed inputs", "source revoked", "cancelled", "expired", "recreated operation", "recreated operation without status", "missing operation UID", "changed status fence", "changed status digest", "changed status snapshot", "changed status admission time", "changed status deadline", "missing status snapshot", "missing status deadline"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := installerFixtureV2(t)
			device, operation, held := runtimeProviderObjectsV2(t, &fixture)
			switch scenario {
			case "recreated operation":
				operation.UID = "replacement-uid"
				operation.CreationTimestamp = metav1.NewTime(fixture.assignment.AdmittedAt.Add(time.Second))
			case "recreated operation without status":
				operation.UID = "replacement-uid"
				operation.Status = ops.OperationStatus{}
			case "missing operation UID":
				operation.UID = ""
			case "changed status fence":
				operation.Status.Fence++
			case "changed status digest":
				operation.Status.InputDigest = "changed"
			case "changed status snapshot":
				operation.Status.Snapshot.SystemUUID = "changed"
			case "changed status admission time":
				operation.Status.AdmittedAt = &metav1.Time{Time: fixture.assignment.AdmittedAt.Add(time.Second)}
			case "changed status deadline":
				operation.Status.Deadline = &metav1.Time{Time: fixture.assignment.Deadline.Add(time.Second)}
			case "missing status snapshot":
				operation.Status.Snapshot = nil
			case "missing status deadline":
				operation.Status.Deadline = nil
			case "replaced device":
				device.UID = "replaced-uid"
			case "wrong incarnation":
				operation.Labels[ops.LabelInstallationUID] = "other"
			case "changed generation":
				device.Generation++
			case "changed MAC":
				device.Spec.Interfaces[0].MACAddress = "02:00:00:00:00:ff"
			case "unverified custody":
				held.Spec.State = ops.CustodyUnverified
			case "changed fence":
				held.Spec.Fence++
			case "changed snapshot":
				held.Spec.ActiveOperation.Snapshot.SystemUUID = "other-system"
			case "cancelled operation":
				operation.Status.Phase = ops.PhaseCancelled
			case "terminal operation":
				operation.Status.Phase = ops.PhaseSucceeded
			case "terminal custody":
				held.Spec.ActiveOperation.Phase = ops.PhaseSucceeded
			case "changed inputs":
				operation.Spec.Image.Name = "other-image"
			}
			scheme := runtime.NewScheme()
			if err := inventory.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := ops.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, operation, held).Build()
			authority := RuntimeAuthorityV2{Provider: api, Authority: "https://provider.example", Project: "provider", CheckSources: func(context.Context, *custody.Admission, ops.RuntimeInstallationV2Input) error { return nil }}
			switch scenario {
			case "no provider":
				authority.Provider = nil
			case "no source authority":
				authority.CheckSources = nil
			case "wrong authority":
				authority.Authority = "other"
			case "wrong project":
				authority.Project = "other"
			case "source revoked":
				authority.CheckSources = func(context.Context, *custody.Admission, ops.RuntimeInstallationV2Input) error {
					return errors.New("revoked")
				}
			case "expired":
				authority.Now = func() time.Time { return fixture.assignment.Deadline }
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if scenario == "cancelled" {
				cancel()
			}
			if err := authority.Current(ctx, fixture.assignment); (err == nil) != (scenario == "current" || scenario == "source revoked" || scenario == "no source authority") {
				t.Fatalf("current authority result: %v", err)
			}
		})
	}
}

func TestRuntimeV2ContractRejectsUnpinnedOrMixedInputs(t *testing.T) {
	for _, scenario := range []string{"mixed v1", "unknown config", "duplicate config", "source changed", "config digest", "proof target", "boot interface", "bootstrap", "media", "multiple disks", "no network input"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := installerFixtureV2(t)
			var spec ops.DeviceInstallationSpec
			if err := json.Unmarshal(fixture.assignment.Inputs, &spec); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "mixed v1":
				spec.RuntimeNetwork = &ops.RuntimeNetworkInput{}
			case "unknown config":
				spec.RuntimeV2.Config = `{"unknown":true,` + spec.RuntimeV2.Config[1:]
			case "duplicate config":
				spec.RuntimeV2.Config = `{"schema":"fleet-runtime-config/v3",` + spec.RuntimeV2.Config[1:]
			case "source changed":
				spec.RuntimeV2.NetworkInput = strings.ReplaceAll(spec.RuntimeV2.NetworkInput, "protected-grant", "other-grant")
			case "config digest":
				spec.RuntimeV2.ConfigDigest = "sha256:" + strings.Repeat("0", 64)
			case "proof target":
				spec.RuntimeV2.ProofAddress = "192.0.2.11"
			case "boot interface":
				spec.BootInterface = "port1"
			case "bootstrap":
				spec.Bootstrap = &ops.SealedInput{Ref: "seed"}
			case "media":
				spec.Delivery.Method = ops.DeliveryVirtualMedia
			case "multiple disks":
				spec.TargetDisks = append(spec.TargetDisks, "disk1")
			case "no network input":
				spec.RuntimeV2.NetworkInput = ""
			}
			var err error
			fixture.assignment.Inputs, err = json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			fixture.assignment.InputDigest, err = custody.SpecDigest(spec)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := RuntimeExpectedV2(fixture.assignment); err == nil {
				t.Fatal("invalid contract accepted")
			}
		})
	}
}

func TestRuntimeV2AdmissionRequiresSourceChecker(t *testing.T) {
	fixture := installerFixtureV2(t)
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(fixture.assignment.Inputs, &spec); err != nil {
		t.Fatal(err)
	}
	admission := &custody.Admission{Operation: &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: "install-v2"}, Spec: spec}, Device: &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "device", Namespace: "provider", UID: "device-uid"}}, Registry: custody.NewRegistry()}
	if refusal := custody.DeviceInstallationKind().Check(context.Background(), admission); refusal == nil || refusal.Reason != custody.ReasonBootNetworkUnsupported {
		t.Fatalf("missing source checker accepted: %v", refusal)
	}
	called := false
	admission.Registry.RuntimeV2Check = func(context.Context, *custody.Admission, ops.RuntimeInstallationV2Input) error {
		called = true
		return errors.New("source authority absent")
	}
	if refusal := custody.DeviceInstallationKind().Check(context.Background(), admission); refusal == nil || !called {
		t.Fatalf("source rejection ignored: %v", refusal)
	}
}

func runtimeProviderObjectsV2(t *testing.T, fixture *runtimeFixtureV2) (*inventory.Device, *ops.DeviceInstallation, *ops.DeviceCustody) {
	t.Helper()
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(fixture.assignment.Inputs, &spec); err != nil {
		t.Fatal(err)
	}
	spec.DeviceRef.Name = "device"
	var err error
	fixture.assignment.Inputs, err = json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	fixture.assignment.InputDigest, err = custody.SpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	expected, _, err := RuntimeExpectedV2(fixture.assignment)
	if err != nil {
		t.Fatal(err)
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "provider", Name: "device", UID: "device-uid"}, Spec: inventory.DeviceSpec{Lifecycle: inventory.DeviceActive, Interfaces: []inventory.Interface{{Name: "port0", MACAddress: expected.BootPermanentMAC}}}}
	operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Namespace: "provider", Name: fixture.assignment.Operation.Name, Labels: map[string]string{ops.LabelDeviceUID: "device-uid", ops.LabelInstallationUID: expected.InstallationIncarnation}}, Spec: spec, Status: ops.OperationStatus{Admission: &ops.OperationAdmission{Fence: fixture.assignment.Fence}, Phase: ops.PhaseAdmitted}}
	operation.UID = "operation-uid"
	operation.CreationTimestamp = metav1.NewTime(fixture.assignment.AdmittedAt.Add(-time.Minute))
	operation.Status.Fence = fixture.assignment.Fence
	operation.Status.InputDigest = fixture.assignment.InputDigest
	snapshot := fixture.assignment.Snapshot
	operation.Status.Snapshot = &snapshot
	admittedAt, deadline := metav1.NewTime(fixture.assignment.AdmittedAt), metav1.NewTime(fixture.assignment.Deadline)
	operation.Status.AdmittedAt, operation.Status.Deadline = &admittedAt, &deadline
	held := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "provider", Name: "device", Labels: map[string]string{ops.LabelDeviceUID: "device-uid"}}, Spec: ops.DeviceCustodySpec{State: ops.CustodyVerified, Fence: fixture.assignment.Fence, ActiveOperation: &ops.ActiveOperation{OperationReference: fixture.assignment.Operation, Fence: fixture.assignment.Fence, Phase: ops.PhaseAdmitted, AdmittedAt: metav1.NewTime(fixture.assignment.AdmittedAt), Deadline: metav1.NewTime(fixture.assignment.Deadline), InputDigest: fixture.assignment.InputDigest, Snapshot: fixture.assignment.Snapshot}}}
	return device, operation, held
}
