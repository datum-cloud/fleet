package staging

import (
	"context"
	"reflect"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

func placed(capacity *fleetv1.MachineCapacity, location string) *fleetv1.MachineCapacity {
	capacity.Spec.LocationRef = &fleetv1.LocalReference{Name: location}
	return capacity
}

func classLocations(t *testing.T, consumer client.Client, name string) (fleetv1.MachineClassStatus, []string) {
	t.Helper()
	class := &fleetv1.MachineClass{}
	if err := consumer.Get(context.Background(), client.ObjectKey{Name: name}, class); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, l := range class.Status.ResolvedClass.Locations {
		names = append(names, l.Name)
	}
	return class.Status, names
}

// A class lists the Locations its offering has servers in for the project:
// shared ones for every project, reserved ones only for the project they
// are reserved for. A new or moved server changes the list and the
// publication revision.
func TestClassListsTheLocationsItHasServersIn(t *testing.T) {
	ctx := context.Background()
	provider := providerCatalog(t, entitled("standard-all", "standard", nil))
	for _, capacity := range []*fleetv1.MachineCapacity{
		placed(poolCapacity("shared-1", "general", ""), "ex-west-1"),
		placed(poolCapacity("for-b", "general", consumerB.RouteName), "ex-east-1"),
	} {
		if err := provider.Create(ctx, capacity); err != nil {
			t.Fatal(err)
		}
	}
	consumerAClient, consumerBClient := consumerCatalog(t), consumerCatalog(t)
	publishFor(t, provider, consumerAClient, consumerA)
	publishFor(t, provider, consumerBClient, consumerB)
	before, got := classLocations(t, consumerAClient, "standard")
	if want := []string{"ex-west-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("consumer-a locations = %v, want %v", got, want)
	}
	if _, got := classLocations(t, consumerBClient, "standard"); !reflect.DeepEqual(got, []string{"ex-east-1", "ex-west-1"}) {
		t.Fatalf("consumer-b locations = %v", got)
	}

	if err := provider.Create(ctx, placed(poolCapacity("shared-2", "general", ""), "ex-central-1")); err != nil {
		t.Fatal(err)
	}
	publishFor(t, provider, consumerAClient, consumerA)
	after, got := classLocations(t, consumerAClient, "standard")
	if want := []string{"ex-central-1", "ex-west-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after a new server, locations = %v, want %v", got, want)
	}
	if after.EvaluatedRevision == before.EvaluatedRevision {
		t.Fatal("the publication revision did not change with the Locations")
	}

	for _, name := range []string{"shared-1", "shared-2"} {
		capacity := &fleetv1.MachineCapacity{}
		if err := provider.Get(ctx, client.ObjectKey{Namespace: "fleet-provider", Name: name}, capacity); err != nil {
			t.Fatal(err)
		}
		capacity.Spec.AllocationPolicy = "Disabled"
		if err := provider.Update(ctx, capacity); err != nil {
			t.Fatal(err)
		}
	}
	publishFor(t, provider, consumerAClient, consumerA)
	if _, got := classLocations(t, consumerAClient, "standard"); got != nil {
		t.Fatalf("with every shared server off sale, locations = %v, want none", got)
	}
}

// A shared capacity that names a Location requests every engaged consumer's
// catalog when its Location, sale policy, labels, slot, Device, adoption or deletion
// change; a reserved one requests its project's; status writes request
// nothing.
func TestLocationChangesRequestTheCatalogsTheyChange(t *testing.T) {
	a, _ := engaged(t, consumerA)
	b, _ := engaged(t, consumerB)
	p, _ := engaged(t, catalogProvider)
	projects := lookup{"consumer-a": a, "consumer-b": b, multicluster.ClusterName(catalogProvider.RouteName): p}
	unplaced := poolCapacity("capacity-1", "general", "")
	west := placed(poolCapacity("capacity-1", "general", ""), "ex-west-1")
	east := placed(poolCapacity("capacity-1", "general", ""), "ex-east-1")
	forA := placed(poolCapacity("capacity-1", "general", consumerA.RouteName), "ex-west-1")
	edited := func(edit func(*fleetv1.MachineCapacity)) *fleetv1.MachineCapacity {
		c := west.DeepCopyObject().(*fleetv1.MachineCapacity)
		edit(c)
		return c
	}
	now := metav1.Now()
	everyone := []string{"consumer-a", "consumer-b"}
	for _, tc := range []struct {
		name     string
		old, new *fleetv1.MachineCapacity
		admitted bool
		want     []string
	}{
		{"placed", unplaced, west, true, everyone},
		{"moved", west, east, true, everyone},
		{"unplaced", west, unplaced, true, everyone},
		{"taken off sale", west, edited(func(c *fleetv1.MachineCapacity) { c.Spec.AllocationPolicy = "Disabled" }), true, everyone},
		{"relabelled", west, edited(func(c *fleetv1.MachineCapacity) { c.Labels["pool"] = "other" }), true, everyone},
		{"adopted", west, edited(func(c *fleetv1.MachineCapacity) { c.Spec.Adoption = &fleetv1.MachineAdoption{} }), true, everyone},
		{"being deleted", west, edited(func(c *fleetv1.MachineCapacity) { c.DeletionTimestamp = &now }), true, everyone},
		{"Device detached", west, edited(func(c *fleetv1.MachineCapacity) { c.Spec.DeviceRef = nil }), true, everyone},
		{"reserved", west, forA, true, everyone},
		{"status only", west, edited(func(c *fleetv1.MachineCapacity) {
			c.Status.Conditions = []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue}}
		}), false, nil},
		{"unplaced and taken off sale", unplaced, func() *fleetv1.MachineCapacity {
			c := unplaced.DeepCopyObject().(*fleetv1.MachineCapacity)
			c.Spec.AllocationPolicy = "Disabled"
			return c
		}(), false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := capacityChange.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.admitted {
				t.Fatalf("admitted = %v, want %v", got, tc.admitted)
			}
			if !tc.admitted {
				return
			}
			requests := append(capacityPublicationRequests(projects, catalogProvider, tc.old), capacityPublicationRequests(projects, catalogProvider, tc.new)...)
			if got := slices.Compact(clusters(requests)); !equalStrings(got, tc.want) {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
		})
	}
	if !capacityChange.Create(event.CreateEvent{Object: west}) || capacityChange.Create(event.CreateEvent{Object: unplaced}) || !capacityChange.Delete(event.DeleteEvent{Object: west}) || capacityChange.Delete(event.DeleteEvent{Object: unplaced}) {
		t.Fatal("only a placed or reserved capacity's creation or deletion is admitted")
	}
	if got := clusters(capacityPublicationRequests(projects, catalogProvider, forA)); !equalStrings(got, []string{"consumer-a"}) {
		t.Fatalf("a reserved, placed capacity requested %v", got)
	}
}
