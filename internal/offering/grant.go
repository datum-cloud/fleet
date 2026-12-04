// Package offering evaluates the access MachineOfferingAssignments give a
// consumer project. The publisher, the assignment status reconciler and the
// staging handler's acquisition check share it, so catalog delivery and
// admission always agree on what a project may acquire.
package offering

import (
	"sort"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
)

// Grant is what a project may acquire through one offering: the provider
// profiles by name, whether consumer-authored custom profiles are allowed,
// and the assignments that contribute.
type Grant struct {
	Profiles    map[string]bool
	Custom      bool
	Assignments []string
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

// For combines every assignment of the offering that applies to project.
// Grants are additive: a profile any applicable Active assignment grants is
// granted.
func For(offering *providerv1.MachineOffering, assignments []providerv1.MachineOfferingAssignment, project string) Grant {
	combined := Grant{Profiles: map[string]bool{}}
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
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
