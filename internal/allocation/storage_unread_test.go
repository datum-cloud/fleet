package allocation

import (
	"context"
	"errors"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestAnAllocationOutlastsStorageDiscoveryCouldNotRead(t *testing.T) {
	for name, tc := range map[string]struct {
		reason string
		waits  bool
	}{
		"a drive could not be read":    {inventory.ReasonStorageUnread, true},
		"the server reports no drives": {"DocumentsRead", false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			provider, _ := candidates(t)
			key := func(name string) client.ObjectKey { return client.ObjectKey{Namespace: namespace, Name: name} }
			target := &fleetv1.HTTPSInstallTarget{BootInterface: "primary", TargetDiskSerial: "SN-A"}
			machine := &fleetv1.MachineCapacity{}
			if err := provider.Get(ctx, key("capacity-a"), machine); err != nil {
				t.Fatal(err)
			}
			machine.Spec.HTTPSInstall = target
			if err := provider.Update(ctx, machine); err != nil {
				t.Fatal(err)
			}
			device := &inventory.Device{}
			if err := provider.Get(ctx, key("server-a"), device); err != nil {
				t.Fatal(err)
			}
			status := metav1.ConditionFalse
			if !tc.waits {
				status = metav1.ConditionTrue
			}
			device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionDocumentsRead, Status: status, Reason: tc.reason, Message: "System 1 storage left out, Drive 0: redfish: HTTP 500"}}
			device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{ID: "1", UUID: device.Spec.Identity.SystemUUID}}}}
			if err := provider.Update(ctx, device); err != nil {
				t.Fatal(err)
			}
			allocation := &fleetv1.MachineAllocation{
				ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: namespace, Labels: map[string]string{fleetv1.LabelDeviceUID: string(device.UID)}},
				Spec: fleetv1.MachineAllocationSpec{
					MachineCapacityRef: fleetv1.NamespacedReference{Namespace: namespace, Name: machine.Name}, DeviceRef: fleetv1.AllocatedDeviceReference{Name: device.Name},
					BootInterface: target.BootInterface, TargetDisks: []string{httpsboot.TargetDisk(target.TargetDiskSerial)}, HTTPSInstall: &ops.HTTPSInstallInput{},
				},
			}
			allocation.Spec.CleaningPolicy.Name = machine.Spec.CleaningPolicyRef.Name
			if err := provider.Create(ctx, allocation); err != nil {
				t.Fatal(err)
			}
			held, err := (&Allocator{Provider: provider, Namespace: namespace}).claim(ctx, allocation)
			if held || errors.Is(err, errStorageUnread) != tc.waits || !tc.waits && err != nil {
				t.Fatalf("held = %t, err = %v", held, err)
			}
			err = provider.Get(ctx, key(allocation.Name), &fleetv1.MachineAllocation{})
			if tc.waits && err != nil || !tc.waits && !apierrors.IsNotFound(err) {
				t.Fatalf("allocation after the claim: %v", err)
			}
		})
	}
}
