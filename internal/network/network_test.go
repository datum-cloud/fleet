package network

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

// An interface cabled to a breakout lane has no recorded switch interface:
// the switch's configuration decides which interface carries the strand.
// Locate reports it unknown rather than naming the whole cage.
func TestLocateBreakoutLaneIsUnknown(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "inventory"},
		Spec: inventory.DeviceSpec{Interfaces: []inventory.Interface{{Name: "primary", MACAddress: "02:00:00:00:00:01"}}}}
	cable := func(lane *int32) *inventory.Cable {
		return &inventory.Cable{ObjectMeta: metav1.ObjectMeta{Name: "cable-example", Namespace: "inventory"}, Spec: inventory.CableSpec{Medium: "Copper", Lanes: []inventory.CableLane{{ID: "one",
			A: inventory.CableEndpoint{DeviceRef: &inventory.LocalReference{Name: "switch-example-a"}, ComponentID: "ethernet1", Position: 1, BreakoutLane: lane},
			B: inventory.CableEndpoint{DeviceRef: &inventory.LocalReference{Name: device.Name}, ComponentID: "primary", Position: 1}}}}}
	}
	whole := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device.DeepCopyObject().(*inventory.Device), cable(nil)).Build()
	if point, err := Locate(context.Background(), whole, device, "primary"); err != nil || point.Switch != "switch-example-a" || point.Port != "ethernet1" {
		t.Fatalf("whole port: %+v, %v", point, err)
	}
	lane := int32(3)
	broken := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device.DeepCopyObject().(*inventory.Device), cable(&lane)).Build()
	if point, err := Locate(context.Background(), broken, device, "primary"); !errors.Is(err, ErrAttachmentUnknown) {
		t.Fatalf("breakout lane: %+v, %v", point, err)
	}
}
