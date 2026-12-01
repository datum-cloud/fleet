package main

import (
	"context"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleet "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/multiplane"
	"go.datum.net/fleet/internal/network/nso"
	"go.datum.net/fleet/internal/runtimeproof"
	networking "go.datum.net/network-services-operator/api/v1alpha"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func runtimePolicyFixture(t *testing.T) (runtimePolicy, client.Client) {
	t.Helper()
	binding := runtimeBinding{Namespace: "provider", Allocation: "allocation-example", AllocationUID: "allocation-uid", Device: "device", DeviceUID: "device-uid", MachineUID: "machine-uid", Network: fleet.NamespacedReference{Namespace: "tenant", Name: "network"}, NetworkUID: "network-uid", Interface: "primary", ClaimUID: "claim-uid", Attachment: fleet.AttachmentPoint{MACAddress: "02:00:00:00:00:01", Switch: "switch-example", Port: "port-example"}, Scope: "runtime", SubnetID: 2, Installation: fleet.NamespacedReference{Namespace: "tenant", Name: "installation"}, InstallationUID: "installation-uid", TargetDisk: "disk-0", Disk: "/dev/disk/by-id/example", Firmware: "uefi", ImageDigest: runtimeproof.Hash([]byte("image")), ConfigDigest: runtimeproof.Hash([]byte("config"))}
	policy := runtimePolicy{ProviderKubeconfig: "/private/provider", NetworkKubeconfig: "/private/network", ReceiptDirectory: "/private/receipts", VerifierKeyFile: "/private/verifier", BootScope: "boot", BootSubnetID: 1, BaseRevision: strings.Repeat("a", 64), Bindings: []runtimeBinding{binding}}
	allocation := &fleet.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Allocation, UID: "allocation-uid", Labels: map[string]string{fleet.LabelDeviceUID: binding.DeviceUID, fleet.LabelMachineUID: binding.MachineUID}, Annotations: map[string]string{ops.RetainNetworkClaimsAnnotation: "true"}}}
	allocation.Spec.DeviceRef.Name = binding.Device
	allocation.Spec.MachineRef = fleet.AllocatedMachineReference{Namespace: "tenant", Name: "machine"}
	allocation.Spec.TargetDisks = []string{"disk-0"}
	allocation.Spec.BootInterface = "primary"
	allocation.Status.Phase = fleet.AllocationActive
	allocation.Status.Network = &fleet.AllocationNetwork{Interfaces: []fleet.AllocatedInterface{{Name: binding.Interface, Network: binding.Network, Attachment: binding.Attachment, Claim: fleet.ClaimReference{Namespace: "tenant", Name: nso.ClaimName(binding.Allocation, binding.Interface), UID: binding.ClaimUID}}}}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Device, UID: "device-uid"}, Spec: inventory.DeviceSpec{Lifecycle: inventory.DeviceActive, Interfaces: []inventory.Interface{{Name: "primary", MACAddress: binding.Attachment.MACAddress}}}}
	held := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Device, Labels: map[string]string{ops.LabelDeviceUID: binding.DeviceUID}}, Spec: ops.DeviceCustodySpec{State: ops.CustodyVerified, Holder: ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: binding.Allocation}}}}
	claim := &networking.NetworkInterfaceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: nso.ClaimName(binding.Allocation, binding.Interface), UID: "claim-uid", Generation: 1, Labels: map[string]string{nso.AllocationLabel: binding.Allocation, nso.MachineUIDLabel: binding.MachineUID}}}
	claim.Spec.Network.Name = binding.Network.Name
	claim.Spec.InterfaceName = binding.Interface
	claim.Spec.AttachmentMode = nso.PhysicalMode
	claim.Status.Conditions = []metav1.Condition{{Type: networking.NetworkInterfaceClaimAllocated, Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	claim.Status.Addresses = []networking.NetworkInterfaceAddress{{Family: networking.IPv4Protocol, Address: "192.0.2.10"}}
	network := &networking.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "network", UID: "network-uid"}}
	machine := &fleet.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "machine", UID: "machine-uid"}}
	scheme := multiplane.Scheme()
	if err := networking.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(allocation, device, held, claim, network, machine).Build()
	return policy, api
}

func TestRuntimeFeedUsesAPIAssignmentAndRetainsOnAmbiguity(t *testing.T) {
	for _, scenario := range []string{"current", "allocation missing", "release", "device replaced", "custody unverified", "claim missing", "claim stale", "attachment changed", "network replaced"} {
		t.Run(scenario, func(t *testing.T) {
			policy, api := runtimePolicyFixture(t)
			ctx := context.Background()
			binding := policy.Bindings[0]
			var target client.Object
			switch scenario {
			case "allocation missing", "release", "attachment changed":
				target = &fleet.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Allocation}}
			case "device replaced":
				target = &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Device}}
			case "custody unverified":
				target = &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Device}}
			case "claim missing", "claim stale":
				target = &networking.NetworkInterfaceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: nso.ClaimName(binding.Allocation, binding.Interface)}}
			case "network replaced":
				target = &networking.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "network"}}
			}
			if target != nil {
				if err := api.Get(ctx, client.ObjectKeyFromObject(target), target); err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "allocation missing", "claim missing":
					if err := api.Delete(ctx, target); err != nil {
						t.Fatal(err)
					}
				case "release":
					target.(*fleet.MachineAllocation).Status.Phase = "Releasing"
				case "device replaced", "network replaced":
					target.SetUID("replacement")
				case "custody unverified":
					target.(*ops.DeviceCustody).Spec.State = ops.CustodyUnverified
				case "claim stale":
					target.(*networking.NetworkInterfaceClaim).Status.Conditions[0].ObservedGeneration = 0
				case "attachment changed":
					target.(*fleet.MachineAllocation).Status.Network.Interfaces[0].Attachment.Port = "other"
				}
				if scenario != "allocation missing" && scenario != "claim missing" {
					if err := api.Update(ctx, target); err != nil {
						t.Fatal(err)
					}
				}
			}
			reservations, err := policy.reservations(ctx, api, api)
			if scenario == "current" {
				if err != nil || len(reservations) != 1 || reservations[0].Address != "192.0.2.10" || reservations[0].OwnerUID != binding.ClaimUID {
					t.Fatalf("reservation=%+v error=%v", reservations, err)
				}
			} else if err == nil {
				t.Fatalf("ambiguity became desired state: %+v", reservations)
			}
		})
	}
}

func TestRuntimePolicyIsExplicitAndRejectsCustomerScope(t *testing.T) {
	policy, _ := runtimePolicyFixture(t)
	if err := policy.validate(); err != nil {
		t.Fatal(err)
	}
	policy.Bindings[0].Scope = policy.BootScope
	if policy.validate() == nil {
		t.Fatal("runtime scope overlaps boot")
	}
	t.Setenv("FLEET_RUNTIME_POLICY", "")
	if policy, err := readRuntimePolicy(); err != nil || policy != nil {
		t.Fatal("changed default behavior")
	}
	t.Setenv("FLEET_RUNTIME_POLICY", "/private/example")
	t.Setenv("FLEET_SITE_PROVIDER", "libvirt")
	if _, err := readRuntimePolicy(); err == nil {
		t.Fatal("runtime mode enabled on emulator")
	}
}

func TestRuntimeAdmissionRequiresPinnedInstallationAndPhysicalMapping(t *testing.T) {
	policy, api := runtimePolicyFixture(t)
	ctx := context.Background()
	binding := policy.Bindings[0]
	installation := &fleet.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "installation", UID: "installation-uid"}, Spec: fleet.InstallationSpec{MachineRef: fleet.MachineReference{Name: "machine"}}}
	if err := api.Create(ctx, installation); err != nil {
		t.Fatal(err)
	}
	var device inventory.Device
	if err := api.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: binding.Device}, &device); err != nil {
		t.Fatal(err)
	}
	operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: "install", Labels: map[string]string{ops.LabelInstallationUID: binding.InstallationUID}}, Spec: ops.DeviceInstallationSpec{OperationEnvelope: ops.OperationEnvelope{DeviceRef: ops.DeviceReference{Name: binding.Device}, Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: binding.Allocation}}}, BootInterface: binding.Interface, TargetDisks: []string{binding.TargetDisk}, Image: ops.ImageInput{Digest: binding.ImageDigest}}}
	input := ops.RuntimeNetworkInput{Scope: binding.Scope, SubnetID: binding.SubnetID, Interface: binding.Interface, Claim: ops.RuntimeClaimReference{Namespace: "tenant", Name: nso.ClaimName(binding.Allocation, binding.Interface), UID: binding.ClaimUID}, Address: "192.0.2.10", ConfigDigest: binding.ConfigDigest, InstallationIncarnation: binding.InstallationUID, Disk: binding.Disk, Firmware: binding.Firmware}
	admission := &custody.Admission{Operation: operation, Device: &device, Reader: api}
	check := policy.checker(api, api)
	if err := check(ctx, admission, input); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*ops.RuntimeNetworkInput){func(value *ops.RuntimeNetworkInput) { value.Scope = "customer-chosen" }, func(value *ops.RuntimeNetworkInput) { value.SubnetID = 99 }, func(value *ops.RuntimeNetworkInput) { value.InstallationIncarnation = "other" }, func(value *ops.RuntimeNetworkInput) { value.Disk = "/dev/disk/by-id/other" }, func(value *ops.RuntimeNetworkInput) { value.ConfigDigest = runtimeproof.Hash([]byte("other")) }, func(value *ops.RuntimeNetworkInput) { value.Claim.UID = "other" }} {
		changed := input
		change(&changed)
		if err := check(ctx, admission, changed); err == nil {
			t.Fatal("accepted caller override of trusted policy")
		}
	}
	installation.Spec.MachineRef.Name = "other-machine"
	if err := api.Update(ctx, installation); err != nil {
		t.Fatal(err)
	}
	if err := check(ctx, admission, input); err == nil {
		t.Fatal("accepted installation for unrelated machine")
	}
}
