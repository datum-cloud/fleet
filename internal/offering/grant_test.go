package offering

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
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
	a := For(standard, assignments, "consumer-a")
	if !reflect.DeepEqual(a.ProfileNames(), []string{"gpu", "small"}) || a.Custom || !reflect.DeepEqual(a.Assignments, []string{"default", "extra"}) {
		t.Fatalf("consumer-a grant = %+v", a)
	}
	b := For(standard, assignments, "consumer-b")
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
