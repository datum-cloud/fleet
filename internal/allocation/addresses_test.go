package allocation

import (
	"context"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

func TestMachineAddressesConvertAndSort(t *testing.T) {
	got := MachineAddresses([]inventory.DeviceAddress{
		{Address: "2001:db8::20/64", Family: "IPv6"},
		{Address: "203.0.113.20/24", Family: "IPv4", Interface: "bond0.100"},
		{Address: "2001:db8::10/64", Family: "IPv6", Primary: true},
		{Address: "203.0.113.10/32", Family: "IPv4"},
		{Address: "203.0.113.10/24", Family: "IPv4"},
		{Address: "198.51.100.7/24", Family: "IPv4", Interface: "bond0", Primary: true},
		// Skipped: CRD validation refuses them, so they are never shown.
		{Address: "203.0.113.30", Family: "IPv4"},
		{Address: "not-an-address/24", Family: "IPv4"},
		{Address: "2001:db8::30/64", Family: "IPv4"},
	})
	want := []fleetv1.MachineAddress{
		{Address: "198.51.100.7", PrefixLength: 24, Family: "IPv4", Primary: true},
		{Address: "2001:db8::10", PrefixLength: 64, Family: "IPv6", Primary: true},
		{Address: "203.0.113.10", PrefixLength: 24, Family: "IPv4"},
		{Address: "203.0.113.10", PrefixLength: 32, Family: "IPv4"},
		{Address: "203.0.113.20", PrefixLength: 24, Family: "IPv4"},
		{Address: "2001:db8::20", PrefixLength: 64, Family: "IPv6"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("addresses = %+v, want %+v", got, want)
	}
	if got := MachineAddresses(nil); got != nil {
		t.Fatalf("no addresses = %#v, want nil", got)
	}
	if got := MachineAddresses([]inventory.DeviceAddress{{Address: "bad", Family: "IPv4"}}); got != nil {
		t.Fatalf("only unparsable addresses = %#v, want nil", got)
	}
}

func TestBoundAddressesReadOnlyTheBoundDevice(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	device := &inventory.Device{
		ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: "fleet-provider", UID: "device-a-uid"},
		Spec:       inventory.DeviceSpec{Addresses: []inventory.DeviceAddress{{Address: "203.0.113.10/24", Family: "IPv4", Primary: true}}},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
	record := func(name, uid string) *fleetv1.MachineAllocation {
		return &fleetv1.MachineAllocation{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{fleetv1.LabelDeviceUID: uid}},
			Spec:       fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: name}},
		}
	}
	ctx := context.Background()
	got, err := BoundAddresses(ctx, reader, "fleet-provider", record("device-a", "device-a-uid"))
	if err != nil || !reflect.DeepEqual(got, []fleetv1.MachineAddress{{Address: "203.0.113.10", PrefixLength: 24, Family: "IPv4", Primary: true}}) {
		t.Fatalf("bound addresses = %+v, %v", got, err)
	}
	for name, held := range map[string]*fleetv1.MachineAllocation{
		"replaced Device": record("device-a", "another-uid"),
		"missing Device":  record("device-b", "device-b-uid"),
		"no allocation":   nil,
	} {
		if got, err := BoundAddresses(ctx, reader, "fleet-provider", held); err != nil || got != nil {
			t.Errorf("%s: addresses = %+v, %v; want none", name, got, err)
		}
	}
}
