package custody

import (
	"context"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
	"time"
)

type pinnedPhysicalSites struct{ *fakeSites }

func (pinnedPhysicalSites) RequiresFence(*inventory.Device) bool { return true }
func (pinnedPhysicalSites) AdmissionRoute(context.Context, *inventory.Device, ops.Operation) (string, bool) {
	return "route", true
}
func (pinnedPhysicalSites) Current(context.Context, *inventory.Device, ops.DeviceSnapshot) bool {
	return true
}

func TestReadRunningHostBinding(t *testing.T) {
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
	other := fake.NewClientBuilder().WithScheme(scheme).Build()
	providers := map[string]client.Reader{"provider": provider, "other": other}
	binding := ops.RunningHostBinding{Cell: "west", DeviceName: "machine", DeviceUID: "device-uid", JournalUID: "journal-uid", JournalBindingID: strings.Repeat("a", 64), BMCEndpoint: "https://192.0.2.1:443", SystemID: "System.1", SystemUUID: "00000000-0000-4000-8000-000000000001", BMCPin: strings.Repeat("b", 64), BMCSecret: ops.PinnedSecretReference{Namespace: "bmc", Name: "key", UID: "bmc-uid"}, Endpoint: "192.0.2.2:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), KeyFingerprint: "SHA256:" + strings.Repeat("B", 42) + "A", SSHSecret: ops.PinnedSecretReference{Namespace: "fleet-running-host-ssh", Name: "identity", UID: "ssh-uid"}}
	device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "assets", Name: "machine", UID: "device-uid", Labels: map[string]string{runningHostTargetLabel: "device-uid"}}, Spec: inventory.DeviceSpec{BMC: &inventory.BMC{Endpoint: binding.BMCEndpoint}, Identity: inventory.DeviceIdentity{SystemUUID: binding.SystemUUID}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{Endpoint: binding.BMCEndpoint, PublicKeySHA256: binding.BMCPin}}
	plan := ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Namespace: "assets", Name: "load", UID: "plan-uid", Generation: 1}, Spec: ops.DeviceCommissioningPlanSpec{Creator: ops.Creator{Username: "author"}, DeviceSelector: metav1.LabelSelector{MatchLabels: device.Labels}, Content: planContent(2 * time.Minute)}}
	plan.Spec.Content.BurnIn.Method = ops.RunningHostSSH
	approval, err := NewApproval(&plan, ops.Creator{Username: "owner"})
	must(err)
	approval.UID = "approval-uid"
	approval.Spec.RunningHostSSH = &binding
	for _, obj := range []client.Object{&device, &plan, approval} {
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
	coord := Coordinator{Client: provider, Sites: pinnedPhysicalSites{sites}}
	kind := DeviceCommissioningKind()
	_, err = coord.admitOne(t.Context(), &state, &device, &kind, op, decision{})
	must(err)
	must(provider.Get(t.Context(), client.ObjectKeyFromObject(&state), &state))
	if state.Spec.ActiveOperation == nil || state.Spec.ActiveOperation.Snapshot.Extra[RunningHostApprovalUIDKey] != string(approval.UID) {
		t.Fatal("committed custody has no approval pin")
	}
	pins, err := pinRunningHostApproval(t.Context(), provider, &device, []string{"west"}, op.Spec.Plan)
	must(err)
	if pins[RunningHostApprovalUIDKey] != string(approval.UID) || pins[RunningHostJournalUIDKey] != binding.JournalUID || pins[RunningHostJournalBindingKey] != binding.JournalBindingID {
		t.Fatal("admission did not pin the owner decision and existing history")
	}
	if _, err := pinRunningHostApproval(t.Context(), provider, &device, []string{"east"}, op.Spec.Plan); err == nil {
		t.Fatal("admitted in the wrong cell")
	}
	read := func() error {
		got, err := ReadRunningHostBinding(t.Context(), providers, "provider", client.ObjectKeyFromObject(&device), string(device.UID), "west", pins[RunningHostApprovalUIDKey], op.Spec.Plan)
		if err == nil && got != binding {
			t.Fatal("incorrect binding")
		}
		return err
	}
	must(read())
	clone := approval.DeepCopyObject().(*ops.DeviceCommissioningPlanApproval)
	clone.ResourceVersion = ""
	clone.UID = "another-approval"
	clone.Spec.RunningHostSSH = &ops.RunningHostBinding{HostFingerprint: binding.HostFingerprint}
	must(other.Create(t.Context(), clone))
	if read() == nil {
		t.Fatal("cloned host pin accepted")
	}
	must(other.Delete(t.Context(), clone))
	clone.ResourceVersion = ""
	clone.Spec.RunningHostSSH = &ops.RunningHostBinding{BMCSecret: ops.PinnedSecretReference{Namespace: binding.BMCSecret.Namespace, Name: binding.BMCSecret.Name, UID: "replacement"}}
	must(other.Create(t.Context(), clone))
	if read() == nil {
		t.Fatal("duplicate BMC Secret namespace/name accepted with a different UID")
	}
	must(other.Delete(t.Context(), clone))
	must(read())
	must(provider.Delete(t.Context(), approval))
	if read() == nil {
		t.Fatal("revoked authority retained")
	}
	approval.ResourceVersion = ""
	approval.UID = "replacement"
	must(provider.Create(t.Context(), approval))
	if read() == nil {
		t.Fatal("replacement approval reused")
	}
}
