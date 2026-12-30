package offering

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
)

func located(name, location string, edit ...func(*fleetv1.MachineCapacity)) *fleetv1.MachineCapacity {
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: "fleet-provider", Name: name, Labels: map[string]string{"pool": "general"}}, Spec: fleetv1.MachineCapacitySpec{
		DeviceClaimRef: fleetv1.LocalReference{Name: name}, DeviceRef: &fleetv1.LocalReference{Name: name}, AllocationPolicy: "Enabled",
	}}
	if location != "" {
		capacity.Spec.LocationRef = &fleetv1.LocalReference{Name: location}
	}
	for _, e := range edit {
		e(capacity)
	}
	return capacity
}

func reservedTo(project string) func(*fleetv1.MachineCapacity) {
	return func(c *fleetv1.MachineCapacity) {
		reference := tenancy.Project(project)
		c.Spec.ReservedFor = &reference
	}
}

func locationsOf(t *testing.T, offered *providerv1.MachineOffering, project string, capacities ...client.Object) []string {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(capacities...).Build()
	locations, err := Locations(context.Background(), reader, offered, project)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, l := range locations {
		names = append(names, l.Name)
	}
	return names
}

func pooled(reservedOnly bool) *providerv1.MachineOffering {
	o := offer("general", false, "small")
	o.Spec.Capacity = providerv1.CapacityPolicy{ReservedOnly: reservedOnly, MachineCapacities: providerv1.MachineSelector{
		Namespace: "fleet-provider", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "general"}},
	}}
	return o
}

// A class lists each Location where the offering has a server the project
// could get, once and sorted, and none where it has only servers the
// project could not get.
func TestLocationsListWhereTheProjectCouldGetAServer(t *testing.T) {
	now := metav1.Now()
	deleting := func(c *fleetv1.MachineCapacity) {
		c.DeletionTimestamp = &now
		c.Finalizers = []string{"example.test/hold"}
	}
	offSale := func(c *fleetv1.MachineCapacity) { c.Spec.AllocationPolicy = "Disabled" }
	adopted := func(c *fleetv1.MachineCapacity) { c.Spec.Adoption = &fleetv1.MachineAdoption{} }
	otherPool := func(c *fleetv1.MachineCapacity) { c.Labels["pool"] = "other" }
	noSlot := func(c *fleetv1.MachineCapacity) { c.Spec.DeviceClaimRef.Name = "" }
	unattached := func(c *fleetv1.MachineCapacity) { c.Spec.DeviceRef = nil }
	planned := func(c *fleetv1.MachineCapacity) {
		c.Spec.DeviceRef = nil
		c.Spec.AllocationPolicy = "Disabled"
		c.Spec.ExpectedMachineProfileRef = &fleetv1.LocalReference{Name: "small"}
	}
	capacities := []client.Object{
		located("shared-1", "ex-west-1"),
		located("shared-2", "ex-west-1"),
		located("shared-3", "ex-central-1"),
		located("unplaced", ""),
		located("off-sale", "ex-off-1", offSale),
		located("adopted", "ex-adopted-1", adopted),
		located("deleting", "ex-deleting-1", deleting),
		located("other-pool", "ex-other-1", otherPool),
		located("no-slot", "ex-noslot-1", noSlot),
		located("unattached", "ex-unattached-1", unattached),
		located("for-a", "ex-a-1", reservedTo("project-a")),
		located("adopted-for-a", "ex-a-4", reservedTo("project-a"), offSale, adopted),
		located("planned-for-a", "ex-a-2", reservedTo("project-a"), planned),
		located("for-a-off-sale", "ex-a-3", reservedTo("project-a"), offSale),
		located("for-b", "ex-b-1", reservedTo("project-b")),
	}
	for _, tc := range []struct {
		name         string
		reservedOnly bool
		project      string
		want         []string
	}{
		{"ordinary, project a", false, "project-a", []string{"ex-a-1", "ex-a-2", "ex-central-1", "ex-west-1"}},
		{"ordinary, project b", false, "project-b", []string{"ex-b-1", "ex-central-1", "ex-west-1"}},
		{"ordinary, another project", false, "project-c", []string{"ex-central-1", "ex-west-1"}},
		{"reserved-only, project a", true, "project-a", []string{"ex-a-1", "ex-a-2", "ex-a-4"}},
		{"reserved-only, another project", true, "project-c", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := locationsOf(t, pooled(tc.reservedOnly), tc.project, capacities...); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("locations = %v, want %v", got, tc.want)
			}
		})
	}
}

// An offering whose selector does not parse, or names no namespace, lists
// no Location.
func TestLocationsOfAnUnusableSelectorAreNone(t *testing.T) {
	broken := pooled(false)
	broken.Spec.Capacity.MachineCapacities.Selector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "pool", Operator: "Bogus"}}}
	unscoped := pooled(false)
	unscoped.Spec.Capacity.MachineCapacities.Namespace = ""
	for _, o := range []*providerv1.MachineOffering{broken, unscoped, nil} {
		if got := locationsOf(t, o, "project-a", located("shared-1", "ex-west-1")); got != nil {
			t.Fatalf("locations = %v, want none", got)
		}
	}
}

// A class lists at most MaxLocations Locations, the first in name order.
func TestLocationsStopAtTheSchemaLimit(t *testing.T) {
	var capacities []client.Object
	for i := range MaxLocations + 2 {
		capacities = append(capacities, located(fmt.Sprintf("shared-%03d", i), fmt.Sprintf("ex-%03d", i)))
	}
	got := locationsOf(t, pooled(false), "project-a", capacities...)
	if len(got) != MaxLocations || got[0] != "ex-000" || got[MaxLocations-1] != fmt.Sprintf("ex-%03d", MaxLocations-1) {
		t.Fatalf("locations = %d, from %s to %s", len(got), got[0], got[len(got)-1])
	}
}
