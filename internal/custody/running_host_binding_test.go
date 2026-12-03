package custody

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type pinnedPhysicalSites struct {
	*fakeSites
	authority *RunningHostAuthority
}

func (sites pinnedPhysicalSites) Fence(ctx context.Context, cell string, device *inventory.Device) (SiteFence, bool, error) {
	report, ok, err := sites.fakeSites.Fence(ctx, cell, device)
	report.RunningHost = sites.authority
	return report, ok, err
}

func (pinnedPhysicalSites) RequiresFence(*inventory.Device) bool { return true }
func (pinnedPhysicalSites) AdmissionRoute(context.Context, *inventory.Device, ops.Operation) (string, bool) {
	return "route", true
}
func (pinnedPhysicalSites) Current(context.Context, *inventory.Device, ops.DeviceSnapshot) bool {
	return true
}

func TestRunningHostSnapshotSurvivesPackagedAPI(t *testing.T) {
	h := startEnv(t)
	device := h.verified("physical-host", uid(301), testKeyA)
	device.Labels = map[string]string{runningHostTargetLabel: string(device.UID)}
	device.Spec.BMC.Endpoint = "https://192.0.2.1:443"
	if err := h.admin.Update(h.ctx, device); err != nil {
		t.Fatal(err)
	}
	h.discover(device, testKeyA, h.clock.Now())
	plan := &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "host-plan", Namespace: "default"}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: staffUser, UID: "staff"}, DeviceSelector: metav1.LabelSelector{MatchLabels: device.Labels}, Content: planContent(time.Minute), EvidenceLifetime: metav1.Duration{Duration: time.Hour}}}
	plan.Spec.Content.BurnIn.Method = ops.RunningHostSSH
	h.create(plan)
	operation, err := NewCommissioning(device, plan, plan.Spec.Creator, "commission")
	if err != nil {
		t.Fatal(err)
	}
	h.create(operation)
	binding := ops.RunningHostBinding{Cell: testSite, DeviceName: device.Name, DeviceUID: string(device.UID), JournalUID: uid(303), JournalBindingID: testKeyA, BMCEndpoint: device.Spec.BMC.Endpoint, SystemID: "System-1", SystemUUID: device.Spec.Identity.SystemUUID, BMCPin: testKeyA, BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "host", UID: uid(304)}, Endpoint: "192.0.2.2:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), KeyFingerprint: "SHA256:" + strings.Repeat("B", 42) + "A", SSHSecret: ops.PinnedSecretReference{Namespace: "fleet-running-host-ssh", Name: "host", UID: uid(305)}}
	h.coord.Sites = pinnedPhysicalSites{h.sites, &RunningHostAuthority{UID: uid(306), Binding: binding}}
	h.settle(device.Name)
	state := h.custody(device.Name)
	status := h.requirePhase(operation, ops.PhaseAdmitted, "")
	encoded, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	check := func(snapshot *ops.DeviceSnapshot) {
		t.Helper()
		if snapshot == nil || snapshot.Extra[RunningHostBindingKey] != string(encoded) {
			t.Fatal("missing or altered persisted host binding")
		}
	}
	check(&state.Spec.ActiveOperation.Snapshot)
	check(status.Snapshot)
	h.coord.holdUnknown(state, *state.Spec.ActiveOperation, "Unknown", "no shutdown evidence", nil)
	if err := h.admin.Update(h.ctx, state); err != nil {
		t.Fatal(err)
	}
	state = h.custody(device.Name)
	check(state.Spec.RecoveryHold.Snapshot)
	state.Spec.RecoveryHold.Snapshot.Extra["unrelated"] = strings.Repeat("x", 257)
	if err := h.admin.Update(h.ctx, state); !apierrors.IsInvalid(err) {
		t.Fatalf("unrelated long value should be rejected: %v", err)
	}
}

func TestAdmissionPinsObservedRunningHostAuthority(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	scheme := runtime.NewScheme()
	must(ops.AddToScheme(scheme))
	must(inventory.AddToScheme(scheme))
	provider := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&ops.DeviceCommissioning{}).Build()
	binding := ops.RunningHostBinding{Cell: "west", DeviceName: "machine", DeviceUID: "device-uid", JournalUID: "journal-uid", JournalBindingID: strings.Repeat("a", 64), BMCEndpoint: "https://192.0.2.1:443", SystemID: "System.1", SystemUUID: "00000000-0000-4000-8000-000000000001", BMCPin: strings.Repeat("b", 64), BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "key", UID: "bmc-uid"}, Endpoint: "192.0.2.2:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), KeyFingerprint: "SHA256:" + strings.Repeat("B", 42) + "A", SSHSecret: ops.PinnedSecretReference{Namespace: "fleet-running-host-ssh", Name: "identity", UID: "ssh-uid"}}
	device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "assets", Name: "machine", UID: "device-uid", Labels: map[string]string{runningHostTargetLabel: "device-uid"}}, Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: binding.BMCEndpoint}, Identity: inventory.DeviceIdentity{SystemUUID: binding.SystemUUID}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{Endpoint: binding.BMCEndpoint, PublicKeySHA256: binding.BMCPin}}
	plan := ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Namespace: "assets", Name: "load", UID: "plan-uid", Generation: 1}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "author"}, DeviceSelector: metav1.LabelSelector{MatchLabels: device.Labels}, Content: planContent(2 * time.Minute)}}
	plan.Spec.Content.BurnIn.Method = ops.RunningHostSSH
	for _, obj := range []client.Object{&device, &plan} {
		must(provider.Create(t.Context(), obj))
	}
	op, err := NewCommissioning(&device, &plan, ops.Creator{Username: "operator"}, "synthetic")
	must(err)
	op.Name = "machine-commission-test"
	op.UID = "op-uid"
	must(provider.Create(t.Context(), op))
	state := ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: device.Name, Namespace: device.Namespace, UID: "custody-uid"}}
	must(provider.Create(t.Context(), &state))
	sites := newFakeSites()
	sites.serving[device.Name] = []string{"west"}
	sites.fences["west/"+device.Name] = 1
	coord := Coordinator{Client: provider, Sites: pinnedPhysicalSites{sites, &RunningHostAuthority{UID: "authority", Binding: binding}}}
	kind := DeviceCommissioningKind()
	_, err = coord.admitOne(t.Context(), &state, &device, &kind, op, decision{})
	must(err)
	must(provider.Get(t.Context(), client.ObjectKeyFromObject(&state), &state))
	if state.Spec.ActiveOperation == nil || state.Spec.ActiveOperation.Snapshot.Extra[RunningHostAuthorityUIDKey] != "authority" {
		t.Fatal("missing site authority pin")
	}
	var retained ops.RunningHostBinding
	if err := json.Unmarshal([]byte(state.Spec.ActiveOperation.Snapshot.Extra[RunningHostBindingKey]), &retained); err != nil || retained != binding {
		t.Fatal("incomplete retained binding", err)
	}
	stale := op.Spec.Plan
	stale.PlanUID = "replacement"
	if CheckRunningHostPlan(t.Context(), provider, &device, "west", binding, stale) == nil {
		t.Fatal("accepted another plan incarnation")
	}
}
