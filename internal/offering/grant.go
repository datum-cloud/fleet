// Package offering evaluates the access a consumer project has to an
// offering: what its MachineOfferingAssignments give it, and, for a
// reserved-only offering, what its reservations give it. The publisher, the
// status reconcilers and the staging handler's acquisition check share it,
// so catalog delivery and admission always agree on what a project may
// acquire.
package offering

import (
	"context"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
)

// Grant is what a project may acquire through one offering: the provider
// profiles by name, whether consumer-authored custom profiles are allowed,
// the assignments that contribute, and whether a reservation contributes.
type Grant struct {
	Profiles    map[string]bool
	Custom      bool
	Assignments []string
	Reserved    bool
}

// Empty reports whether the grant allows nothing.
func (g Grant) Empty() bool { return len(g.Profiles) == 0 && !g.Custom }

// ProfileNames returns the granted provider profiles, sorted.
func (g Grant) ProfileNames() []string {
	names := make([]string, 0, len(g.Profiles))
	for name := range g.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Contribution is what one assignment adds through its offering, evaluated
// against the offering's current policy. A suspended assignment, one for
// another offering, or one with an unknown mode adds nothing. Selected
// grants only listed profiles the offering still supports, and never custom
// profiles. AllSupported follows the offering, custom profiles included when
// the offering permits them.
func Contribution(offering *providerv1.MachineOffering, assignment *providerv1.MachineOfferingAssignment) Grant {
	grant := Grant{Profiles: map[string]bool{}}
	if offering == nil || assignment == nil || assignment.Spec.State != providerv1.AssignmentActive || assignment.Spec.MachineOfferingRef.Name != offering.Name {
		return grant
	}
	switch assignment.Mode() {
	case providerv1.ProfilesAllSupported:
		if assignment.Spec.Profiles != nil && len(assignment.Spec.Profiles.AllowedProfiles) > 0 {
			return grant
		}
		for _, profile := range offering.Spec.ProfilePolicy.AllowedProfiles {
			if profile.Name != "" {
				grant.Profiles[profile.Name] = true
			}
		}
		grant.Custom = offering.Spec.ProfilePolicy.CustomProfiles.Enabled
	case providerv1.ProfilesSelected:
		for _, profile := range assignment.Spec.Profiles.AllowedProfiles {
			if offering.AllowsProfile(profile.Name) {
				grant.Profiles[profile.Name] = true
			}
		}
	}
	if !grant.Empty() {
		grant.Assignments = []string{assignment.Name}
	}
	return grant
}

// Implied is what a reserved-only offering grants a project holding a
// reservation within its selector: every supported profile, and custom
// profiles when the offering permits them, as an AllSupported assignment
// would. An ordinary offering implies nothing.
func Implied(offering *providerv1.MachineOffering) Grant {
	grant := Grant{Profiles: map[string]bool{}}
	if offering == nil || !offering.Spec.Capacity.ReservedOnly {
		return grant
	}
	for _, profile := range offering.Spec.ProfilePolicy.AllowedProfiles {
		if profile.Name != "" {
			grant.Profiles[profile.Name] = true
		}
	}
	grant.Custom = offering.Spec.ProfilePolicy.CustomProfiles.Enabled
	grant.Reserved = !grant.Empty()
	return grant
}

// For combines every assignment of the offering that applies to project
// and, when reserved says the project holds a reservation within a
// reserved-only offering's selector, the grant that reservation implies.
// Grants are additive: a profile any applicable Active assignment or the
// reservation grants is granted. A suspended assignment adds nothing and
// removes nothing.
func For(offering *providerv1.MachineOffering, assignments []providerv1.MachineOfferingAssignment, project string, reserved bool) Grant {
	combined := Grant{Profiles: map[string]bool{}}
	if reserved {
		combined = Implied(offering)
	}
	for index := range assignments {
		assignment := &assignments[index]
		if !assignment.AppliesTo(project) {
			continue
		}
		contribution := Contribution(offering, assignment)
		for name := range contribution.Profiles {
			combined.Profiles[name] = true
		}
		combined.Custom = combined.Custom || contribution.Custom
		combined.Assignments = append(combined.Assignments, contribution.Assignments...)
	}
	sort.Strings(combined.Assignments)
	return combined
}

// Reservations returns, sorted and without duplicates, the projects a
// reserved-only offering is granted to through reservations: those named by
// the reservedFor of some MachineCapacity within the offering's selector.
// Only a Project reservation counts. An ordinary offering, or one whose
// selector does not parse, has none.
func Reservations(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering) ([]string, error) {
	if offering == nil || !offering.Spec.Capacity.ReservedOnly {
		return nil, nil
	}
	pool := offering.Spec.Capacity.MachineCapacities
	selector, err := metav1.LabelSelectorAsSelector(&pool.Selector)
	if err != nil || pool.Namespace == "" {
		return nil, nil
	}
	var capacities fleetv1.MachineCapacityList
	if err := reader.List(ctx, &capacities, client.InNamespace(pool.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for index := range capacities.Items {
		capacity := &capacities.Items[index]
		if project := ReservedProject(capacity); project != "" && selector.Matches(labels.Set(capacity.Labels)) {
			seen[project] = true
		}
	}
	return sortedNames(seen), nil
}

// Reserved reports whether capacity within a reserved-only offering's
// selector is reserved for project.
func Reserved(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering, project string) (bool, error) {
	projects, err := Reservations(ctx, reader, offering)
	if err != nil {
		return false, err
	}
	index := sort.SearchStrings(projects, project)
	return index < len(projects) && projects[index] == project, nil
}

// ReservedProject is the project a capacity is reserved for, or empty when
// it is unreserved or reserved for a tenant that is not a Project.
func ReservedProject(capacity *fleetv1.MachineCapacity) string {
	reserved := capacity.Spec.ReservedFor
	// Capacity that predates the slot model grants nothing.
	if !capacity.Spec.HasSlot() || reserved == nil || reserved.Name == "" || *reserved != tenancy.Project(reserved.Name) {
		return ""
	}
	return reserved.Name
}

// Offerings names the offerings that Active assignments applying to project
// reference, sorted and without duplicates.
func Offerings(assignments []providerv1.MachineOfferingAssignment, project string) []string {
	seen := map[string]bool{}
	for index := range assignments {
		assignment := &assignments[index]
		if assignment.Spec.State == providerv1.AssignmentActive && assignment.AppliesTo(project) && assignment.Spec.MachineOfferingRef.Name != "" {
			seen[assignment.Spec.MachineOfferingRef.Name] = true
		}
	}
	return sortedNames(seen)
}

func sortedNames(seen map[string]bool) []string {
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
