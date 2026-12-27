package physicalbind

import (
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	providerapi "go.datum.net/fleet/internal/api/provider/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	registered "go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/tenancy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestPhysicalBindRequiresCurrentObject(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := metal.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	machine := &metal.Machine{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "new", ResourceVersion: "2"}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build()
	pin := ObjectPin{ObjectKey: client.ObjectKeyFromObject(machine), UID: "new", ResourceVersion: "2"}
	if err := pin.read(t.Context(), api, &metal.Machine{}); err != nil {
		t.Fatal(err)
	}
	pin.UID = "old"
	if err := pin.read(t.Context(), api, &metal.Machine{}); err == nil {
		t.Fatal("accepted a replacement")
	}
	pin.UID = "new"
	pin.ResourceVersion = "1"
	if err := pin.read(t.Context(), api, &metal.Machine{}); err == nil {
		t.Fatal("accepted changed inputs")
	}
}

func TestPhysicalBindRequiresSelectedReservation(t *testing.T) {
	project := tenancy.Project("customer")
	location := metal.LocalReference{Name: "west"}
	machine := metal.Machine{Spec: metal.MachineSpec{LocationRef: location}}
	capacity := metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: "inventory", Labels: map[string]string{"pool": "west"}}, Spec: metal.MachineCapacitySpec{AllocationPolicy: "Enabled", DeviceClaimRef: metal.LocalReference{Name: "server"}, DeviceRef: &metal.LocalReference{Name: "server"}, ReservedFor: &project, LocationRef: &location}}
	offered := providerapi.MachineOffering{Spec: providerapi.MachineOfferingSpec{Capacity: providerapi.CapacityPolicy{ReservedOnly: true, MachineCapacities: providerapi.MachineSelector{Namespace: "inventory", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "west"}}}}}}
	device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", UID: "first"}}
	check := func() bool { return physicalReservation(&offered, &capacity, &machine, &device, "customer") }
	if !check() {
		t.Fatal("exact reservation refused")
	}
	capacity.Annotations = map[string]string{registered.RegisteredDeviceUID: "first"}
	if !check() {
		t.Fatal("refused capacity registered for the selected Device")
	}
	device.UID = "second"
	if check() {
		t.Fatal("accepted capacity registered for a Device since deleted and recreated under the same name")
	}
	device.UID = "first"
	capacity.Spec.ReservedFor = nil
	if check() {
		t.Fatal("accepted removed reservation")
	}
	capacity.Spec.ReservedFor = &project
	capacity.Labels["pool"] = "east"
	if check() {
		t.Fatal("accepted another pool")
	}
	capacity.Labels["pool"] = "west"
	offered.Spec.Capacity.ReservedOnly = false
	if check() {
		t.Fatal("accepted shared offering")
	}
}
