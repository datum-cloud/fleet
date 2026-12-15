package offering

import (
	"context"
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

func offer(name string, custom bool, profiles ...string) *providerv1.MachineOffering {
	o := &providerv1.MachineOffering{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, p := range profiles {
		o.Spec.ProfilePolicy.AllowedProfiles = append(o.Spec.ProfilePolicy.AllowedProfiles, fleetv1.LocalReference{Name: p})
	}
	o.Spec.ProfilePolicy.CustomProfiles.Enabled = custom
	return o
}

type option func(*providerv1.MachineOfferingAssignment)

func selected(profiles ...string) option {
	return func(a *providerv1.MachineOfferingAssignment) {
		a.Spec.Profiles = &providerv1.ProfileRestriction{Mode: providerv1.ProfilesSelected}
		for _, p := range profiles {
			a.Spec.Profiles.AllowedProfiles = append(a.Spec.Profiles.AllowedProfiles, fleetv1.LocalReference{Name: p})
		}
	}
}

func forProject(project string) option {
	return func(a *providerv1.MachineOfferingAssignment) {
		a.Spec.Audience = providerv1.Audience{ProjectRef: &providerv1.ProjectReference{Name: project}}
	}
}

func suspended(a *providerv1.MachineOfferingAssignment) {
	a.Spec.State = providerv1.AssignmentSuspended
}

func assignment(name, offering string, options ...option) providerv1.MachineOfferingAssignment {
	a := providerv1.MachineOfferingAssignment{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: providerv1.MachineOfferingAssignmentSpec{
		MachineOfferingRef: fleetv1.LocalReference{Name: offering},
		Audience:           providerv1.Audience{EntitledProjects: &providerv1.EntitledProjects{Enabled: true}},
		State:              providerv1.AssignmentActive,
	}}
	for _, o := range options {
		o(&a)
	}
	return a
}

func TestContributionFollowsModeStateAndOffering(t *testing.T) {
	standard := offer("standard", true, "small", "large")
	cases := []struct {
		name     string
		a        providerv1.MachineOfferingAssignment
		profiles []string
		custom   bool
	}{
		{"all supported follows the offering, custom included", assignment("all", "standard"), []string{"large", "small"}, true},
		{"selected grants listed supported profiles and never custom", assignment("sel", "standard", selected("small", "retired")), []string{"small"}, false},
		{"selected with nothing supported grants nothing", assignment("none", "standard", selected("retired")), []string{}, false},
		{"suspended grants nothing", assignment("off", "standard", suspended), []string{}, false},
		{"another offering grants nothing", assignment("other", "premium"), []string{}, false},
		{"all supported with a list grants nothing", func() providerv1.MachineOfferingAssignment {
			a := assignment("bad", "standard")
			a.Spec.Profiles = &providerv1.ProfileRestriction{Mode: providerv1.ProfilesAllSupported, AllowedProfiles: []fleetv1.LocalReference{{Name: "small"}}}
			return a
		}(), []string{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Contribution(standard, &tc.a)
			if !reflect.DeepEqual(got.ProfileNames(), tc.profiles) || got.Custom != tc.custom {
				t.Fatalf("contribution = %v custom=%v, want %v custom=%v", got.ProfileNames(), got.Custom, tc.profiles, tc.custom)
			}
			if got.Empty() != (len(tc.profiles) == 0 && !tc.custom) || (got.Empty() && len(got.Assignments) != 0) {
				t.Fatalf("empty/assignments = %v/%v", got.Empty(), got.Assignments)
			}
		})
	}
	if got := Contribution(offer("standard", false, "small"), ptr(assignment("all", "standard"))); got.Custom {
		t.Fatal("custom granted by an offering that does not permit it")
	}
}

func ptr[T any](v T) *T { return &v }

// Grants are additive: an entitled default and an extra-profile grant for one
// project combine for that project only.
func TestForCombinesOverlappingGrantsPerProject(t *testing.T) {
	standard := offer("standard", true, "small", "large", "gpu")
	assignments := []providerv1.MachineOfferingAssignment{
		assignment("default", "standard", selected("small")),
		assignment("extra", "standard", selected("gpu", "small"), forProject("consumer-a")),
		assignment("paused", "standard", forProject("consumer-b"), suspended),
	}
	a := For(standard, assignments, "consumer-a", false)
	if !reflect.DeepEqual(a.ProfileNames(), []string{"gpu", "small"}) || a.Custom || !reflect.DeepEqual(a.Assignments, []string{"default", "extra"}) {
		t.Fatalf("consumer-a grant = %+v", a)
	}
	b := For(standard, assignments, "consumer-b", false)
	if !reflect.DeepEqual(b.ProfileNames(), []string{"small"}) || b.Custom || !reflect.DeepEqual(b.Assignments, []string{"default"}) {
		t.Fatalf("consumer-b grant = %+v", b)
	}
	if got := Offerings(assignments, "consumer-b"); !reflect.DeepEqual(got, []string{"standard"}) {
		t.Fatalf("offerings = %v", got)
	}
	if got := Offerings([]providerv1.MachineOfferingAssignment{assignment("paused", "standard", suspended), assignment("x", "premium", forProject("consumer-a"))}, "consumer-b"); len(got) != 0 {
		t.Fatalf("offerings from suspended or other-project assignments = %v", got)
	}
}

func reservedOffer(name string, custom bool, profiles ...string) *providerv1.MachineOffering {
	o := offer(name, custom, profiles...)
	o.Spec.Capacity = providerv1.CapacityPolicy{ReservedOnly: true, MachineCapacities: providerv1.MachineSelector{Namespace: "fleet-provider",
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "dedicated"}}}}
	return o
}

// capacityIn is a capacity in a namespace, labelled with a pool and
// reserved for reserved, unreserved when it is nil.
func capacityIn(namespace, name, pool string, reserved *fleetv1.TypedReference) *fleetv1.MachineCapacity {
	return &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"pool": pool}}, Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: name}, ReservedFor: reserved}}
}

func reader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func reservedFor(t *testing.T, r client.Reader, o *providerv1.MachineOffering, project string) bool {
	t.Helper()
	reserved, err := Reserved(context.Background(), r, o, project)
	if err != nil {
		t.Fatal(err)
	}
	return reserved
}

// A reservation within a reserved-only offering's selector grants the
// offering to its project with every supported profile, custom ones when
// the offering permits them, and with no assignment.
func TestAReservationImpliesTheReservedOnlyOffering(t *testing.T) {
	dedicated := reservedOffer("dedicated", true, "small", "large")
	r := reader(t, capacityIn("fleet-provider", "capacity-1", "dedicated", ptr(tenancy.Project("consumer-a"))), capacityIn("fleet-provider", "capacity-2", "dedicated", nil))
	if !reservedFor(t, r, dedicated, "consumer-a") || reservedFor(t, r, dedicated, "consumer-b") {
		t.Fatal("only consumer-a holds a reservation")
	}
	got := For(dedicated, nil, "consumer-a", true)
	if !reflect.DeepEqual(got.ProfileNames(), []string{"large", "small"}) || !got.Custom || !got.Reserved || len(got.Assignments) != 0 {
		t.Fatalf("implied grant = %+v", got)
	}
	if got := For(dedicated, nil, "consumer-b", false); !got.Empty() || got.Reserved {
		t.Fatalf("a project without a reservation is granted %+v", got)
	}
	if projects, err := Reservations(context.Background(), r, dedicated); err != nil || !reflect.DeepEqual(projects, []string{"consumer-a"}) {
		t.Fatalf("reservations = %v, %v", projects, err)
	}
}

// The implied grant adds to explicit assignments; an assignment adds only
// what it grants, and a suspended one neither adds nor removes anything.
func TestTheImpliedGrantIsAdditiveWithAssignments(t *testing.T) {
	dedicated := reservedOffer("dedicated", false, "small", "large")
	assignments := []providerv1.MachineOfferingAssignment{
		assignment("early", "dedicated", selected("small"), forProject("consumer-a")),
		assignment("paused", "dedicated", forProject("consumer-a"), suspended),
	}
	both := For(dedicated, assignments, "consumer-a", true)
	if !reflect.DeepEqual(both.ProfileNames(), []string{"large", "small"}) || !both.Reserved || !reflect.DeepEqual(both.Assignments, []string{"early"}) {
		t.Fatalf("combined grant = %+v", both)
	}
	alone := For(dedicated, assignments, "consumer-a", false)
	if !reflect.DeepEqual(alone.ProfileNames(), []string{"small"}) || alone.Reserved {
		t.Fatalf("assignment-only grant = %+v", alone)
	}
	onlySuspended := For(dedicated, assignments[1:], "consumer-a", true)
	if !reflect.DeepEqual(onlySuspended.ProfileNames(), []string{"large", "small"}) || !onlySuspended.Reserved || len(onlySuspended.Assignments) != 0 {
		t.Fatalf("a suspended assignment changed the implied grant: %+v", onlySuspended)
	}
}

// Only a Project reservation within the offering's namespace and selector
// counts, and an ordinary offering implies nothing whatever is reserved.
func TestOnlyAReservationWithinTheSelectorGrants(t *testing.T) {
	dedicated := reservedOffer("dedicated", false, "small")
	r := reader(t,
		capacityIn("fleet-provider", "other-pool", "shared", ptr(tenancy.Project("consumer-a"))),
		capacityIn("fleet-elsewhere", "other-namespace", "dedicated", ptr(tenancy.Project("consumer-a"))),
		capacityIn("fleet-provider", "a-namespace", "dedicated", ptr(tenancy.Namespace("consumer-a"))),
	)
	if reservedFor(t, r, dedicated, "consumer-a") {
		t.Fatal("a reservation outside the selector, the namespace or the Project kind granted the offering")
	}
	ordinary := offer("ordinary", false, "small")
	ordinary.Spec.Capacity = dedicated.Spec.Capacity
	ordinary.Spec.Capacity.ReservedOnly = false
	inside := reader(t, capacityIn("fleet-provider", "inside", "dedicated", ptr(tenancy.Project("consumer-a"))))
	if !reservedFor(t, inside, dedicated, "consumer-a") || reservedFor(t, inside, ordinary, "consumer-a") {
		t.Fatal("only a reserved-only offering is granted through a reservation")
	}
	if got := For(ordinary, nil, "consumer-a", true); !got.Empty() || got.Reserved {
		t.Fatalf("an ordinary offering implied %+v", got)
	}
}

// A planned capacity, with no Device attached, is a capacity: its
// reservation alone grants the reserved-only offering, and clearing it
// withdraws the grant.
func TestAPlannedReservationGrantsTheReservedOnlyOffering(t *testing.T) {
	dedicated := reservedOffer("dedicated", false, "gpu")
	planned := capacityIn("fleet-provider", "slot-a01", "dedicated", ptr(tenancy.Project("consumer-a")))
	planned.Spec.DeviceClaimRef = fleetv1.LocalReference{Name: "slot-a01"}
	planned.Spec.ExpectedMachineProfileRef = &fleetv1.LocalReference{Name: "gpu"}
	planned.Spec.AllocationPolicy = "Disabled"
	if !reservedFor(t, reader(t, planned), dedicated, "consumer-a") {
		t.Fatal("a planned reservation did not grant the offering")
	}
	planned.Spec.ReservedFor = nil
	if reservedFor(t, reader(t, planned), dedicated, "consumer-a") {
		t.Fatal("a cleared planned reservation still grants the offering")
	}
}

// TestCapacityWithoutASlotGrantsNothing: capacity stored before the slot model
// names no DeviceClaim, and a reservation on it grants no offering.
func TestCapacityWithoutASlotGrantsNothing(t *testing.T) {
	reserved := tenancy.Project("consumer-a")
	capacity := capacityIn("fleet-provider", "old", "gpu", &reserved)
	if ReservedProject(capacity) != "consumer-a" {
		t.Fatal("capacity with a slot grants its reservation")
	}
	capacity.Spec.DeviceClaimRef = fleetv1.LocalReference{}
	if project := ReservedProject(capacity); project != "" {
		t.Fatalf("capacity without a slot grants %q", project)
	}
}
