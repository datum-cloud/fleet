package staging

import (
	"context"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site/fixture"
)

// readyWrites records the Ready status of every Machine status write.
func readyWrites(public client.Client, written *[]metav1.ConditionStatus) client.Client {
	return interceptor.NewClient(public.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if machine, ok := object.(*fleetv1.Machine); ok {
			if ready := apiMeta.FindStatusCondition(machine.Status.Conditions, "Ready"); ready != nil {
				*written = append(*written, ready.Status)
			}
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}})
}

func (s *stack) device(name string) *inventory.Device {
	s.t.Helper()
	device := &inventory.Device{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: name}, device); err != nil {
		s.t.Fatal(err)
	}
	return device
}

// TestAnAddressEditKeepsAnAdoptedMachineReady binds an adopted Machine and
// then edits its server's inventory record with no BMC read in between, as
// the importer does when it first records the addresses and when the source
// renumbers the server. An edit to spec.addresses alone leaves discovery's
// evidence current: no status write turns Ready anything but True, and
// custody's admission rule still finds discovery current. An edit to another
// field, with or without the addresses, makes the evidence stale until
// discovery reads the server again.
func TestAnAddressEditKeepsAnAdoptedMachineReady(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	claim := dedicatedClaim("adopted")
	s.createIn(s.public, claim)
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)

	var written []metav1.ConditionStatus
	handler := s.handlerFor(readyWrites(s.public, &written), consumerProject)
	discoveryCurrent := func() bool {
		return custody.DiscoveryCurrent(s.device(device.Name), time.Now(), custody.DefaultDiscoveryMaxAge)
	}

	// The first import: the record had no addresses and now has them.
	s.number(device.Name, numbered...)
	if !discoveryCurrent() {
		t.Fatal("custody finds discovery stale after the first address import")
	}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	assertCondition(t, got, "Ready", metav1.ConditionTrue, ReasonAdopted)
	assertAddresses(t, got, numberedMachine)

	// A renumbering, again with no BMC read.
	s.number(device.Name, inventory.DeviceAddress{Address: "203.0.113.20/24", Family: inventory.AddressFamilyIPv4, Primary: true})
	if !discoveryCurrent() {
		t.Fatal("custody finds discovery stale after a renumbering")
	}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)
	for i, status := range written {
		if status != metav1.ConditionTrue {
			t.Fatalf("status write %d set Ready %s after an address-only edit; writes %v", i, status, written)
		}
	}

	rediscover := func() {
		t.Helper()
		key := providerNamespace + "/" + device.Name
		if err := fixture.Discover(s.ctx, s.admin, fixture.Enrollment{key: s.servers[key]}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for name, edit := range map[string]func(*inventory.Device){
		"addresses and the asset tag": func(d *inventory.Device) {
			d.Spec.Addresses = numbered
			d.Spec.AssetTag = "asset-0001"
		},
		"only the asset tag": func(d *inventory.Device) { d.Spec.AssetTag = "asset-0002" },
	} {
		s.editDevice(device.Name, edit)
		if discoveryCurrent() {
			t.Fatalf("%s: custody finds discovery current", name)
		}
		drive(t, s.ctx, s.handler(), consumerProject, claim, 1)
		assertCondition(t, s.get(claim), "Ready", metav1.ConditionUnknown, ReasonAdoptedUnobserved)

		// Discovery reads the server again, and the Machine is Ready.
		rediscover()
		if !discoveryCurrent() {
			t.Fatalf("%s: custody finds discovery stale after a read", name)
		}
		drive(t, s.ctx, s.handler(), consumerProject, claim, 1)
		assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)
	}
}
