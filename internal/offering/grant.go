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
	"k8s.io/apimachinery/pkg/types"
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
// reservation that counts within its selector: every supported profile, and
// custom profiles when the offering permits them, as an AllSupported
// assignment would. An ordinary offering implies nothing.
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
// Only a Project reservation counts, and only on capacity for which
// GrantsReservation holds or that a Machine the project made through the
// offering still holds. An ordinary offering, or one whose selector does not
// parse, has none. uid returns a project's current UID, or empty when it is
// unknown, and then none of its Machines is counted.
func Reservations(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering, uid func(project string) types.UID) ([]string, error) {
	granted, withheld, err := reservations(ctx, reader, offering)
	if err != nil {
		return nil, err
	}
	for project := range withheld {
		if granted[project] {
			continue
		}
		held, err := holds(ctx, reader, offering, project, uid(project), withheld[project])
		if err != nil {
			return nil, err
		}
		if held {
			granted[project] = true
		}
	}
	return sortedNames(granted), nil
}

// Reserved reports whether project, with its current uid, is granted a
// reserved-only offering through a reservation, as Reservations lists it.
func Reserved(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering, project string, uid types.UID) (bool, error) {
	granted, withheld, err := reservations(ctx, reader, offering)
	if err != nil || granted[project] {
		return granted[project], err
	}
	return holds(ctx, reader, offering, project, uid, withheld[project])
}

// Withheld reports whether some capacity within a reserved-only offering's
// selector is reserved for project and only off sale: its reservation grants
// nothing by itself, and it is not being deleted.
func Withheld(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering, project string) (bool, error) {
	_, withheld, err := reservations(ctx, reader, offering)
	for _, capacity := range withheld[project] {
		if capacity.DeletionTimestamp.IsZero() {
			return true, nil
		}
	}
	return false, err
}

// reservations returns the projects some reservation within the offering's
// selector grants it to, and, by project and name, the reserved capacities
// that grant nothing by themselves.
func reservations(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering) (map[string]bool, map[string]map[string]*fleetv1.MachineCapacity, error) {
	granted, withheld := map[string]bool{}, map[string]map[string]*fleetv1.MachineCapacity{}
	if offering == nil || !offering.Spec.Capacity.ReservedOnly {
		return granted, withheld, nil
	}
	pool := offering.Spec.Capacity.MachineCapacities
	selector, err := metav1.LabelSelectorAsSelector(&pool.Selector)
	if err != nil || pool.Namespace == "" {
		return granted, withheld, nil
	}
	var capacities fleetv1.MachineCapacityList
	if err := reader.List(ctx, &capacities, client.InNamespace(pool.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, nil, err
	}
	for index := range capacities.Items {
		capacity := &capacities.Items[index]
		project := ReservedProject(capacity)
		switch {
		case project == "" || !selector.Matches(labels.Set(capacity.Labels)):
		case GrantsReservation(capacity):
			granted[project] = true
		default:
			if withheld[project] == nil {
				withheld[project] = map[string]*fleetv1.MachineCapacity{}
			}
			withheld[project][capacity.Name] = capacity
		}
	}
	return granted, withheld, nil
}

// holds reports whether a Machine of exactly this project incarnation, made
// through the offering, holds one of the named capacities. It reads only
// that project's allocations, and none when no capacity is named.
func holds(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering, project string, uid types.UID, capacities map[string]*fleetv1.MachineCapacity) (bool, error) {
	if len(capacities) == 0 || uid == "" {
		return false, nil
	}
	var allocations fleetv1.MachineAllocationList
	if err := reader.List(ctx, &allocations, client.InNamespace(offering.Spec.Capacity.MachineCapacities.Namespace), client.MatchingLabels{fleetv1.LabelConsumerUID: string(uid)}); err != nil {
		return false, err
	}
	for index := range allocations.Items {
		held := &allocations.Items[index]
		if capacities[held.Spec.MachineCapacityRef.Name] != nil && HoldsThrough(held) == offering.Name && held.Spec.ConsumerRef == tenancy.Project(project) {
			return true, nil
		}
	}
	return false, nil
}

// GrantsReservation reports whether a reservation on the capacity counts by
// itself toward what its project sees: the capacity is not being deleted,
// and it is Enabled, adopted, or planned. Adopted capacity always stays
// Disabled, and a reserved-only Machine binds it. Capacity counts as planned
// from before its Device is attached and for as long as it names an expected
// profile, also when it is taken off sale later, because a Machine waits for
// it. The rule reads only the spec: Enabled capacity on a Retired or
// unhealthy Device counts, though the allocator does not offer it. Disabled
// capacity registered with its Device does not count, though
// allocation.AwaitingDelivery lets an accepted Machine wait for it when its
// inspected hardware matches.
func GrantsReservation(capacity *fleetv1.MachineCapacity) bool {
	if !capacity.DeletionTimestamp.IsZero() {
		return false
	}
	spec := capacity.Spec
	return spec.AllocationPolicy == "Enabled" || spec.Adoption != nil || !spec.HasDevice() || spec.ExpectedMachineProfileRef != nil
}

// HoldsThrough is the reserved-only offering a Machine's allocation was made
// through, or empty once the allocation is Released or when it was made
// through an ordinary offering. While it holds capacity reserved for its
// project, the project keeps the offering, so taking the server off sale
// changes nothing for the Machine on it.
func HoldsThrough(allocation *fleetv1.MachineAllocation) string {
	if !allocation.Spec.ReservedOnly || allocation.Status.Phase == fleetv1.AllocationReleased {
		return ""
	}
	return allocation.Spec.Accepted.MachineOfferingRef.Name
}

// ReservedProject is the project a capacity is reserved for, or empty when
// it is unreserved or reserved for a tenant that is not a Project. It does
// not say the reservation counts; see GrantsReservation.
func ReservedProject(capacity *fleetv1.MachineCapacity) string {
	reserved := capacity.Spec.ReservedFor
	// Capacity that predates the slot model grants nothing.
	if !capacity.Spec.HasSlot() || reserved == nil || reserved.Name == "" || *reserved != tenancy.Project(reserved.Name) {
		return ""
	}
	return reserved.Name
}

// MaxLocations is how many Locations a class lists, as the schema allows.
const MaxLocations = 64

// Locations names, sorted and without duplicates, the Locations where the
// offering has a server project could be allocated, reading only capacity
// specs: capacity within the offering's selector that has a slot, names a
// Location and is not being deleted, and is either shared, Enabled, attached
// to a Device and not adopted, for an ordinary offering, or reserved for
// project with a reservation that GrantsReservation counts and, for an
// ordinary offering, not adopted. It says nothing about whether a server is
// free now, and does not know which servers a deployment runs allocation-only,
// which go only to the project they are reserved for. An offering whose
// selector does not parse has none. Past MaxLocations, the first are kept.
func Locations(ctx context.Context, reader client.Reader, offering *providerv1.MachineOffering, project string) ([]fleetv1.LocalReference, error) {
	if offering == nil {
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
		spec := capacity.Spec
		if !capacity.DeletionTimestamp.IsZero() || !spec.HasSlot() || spec.LocationRef == nil || spec.LocationRef.Name == "" || !selector.Matches(labels.Set(capacity.Labels)) {
			continue
		}
		ordinary := !offering.Spec.Capacity.ReservedOnly
		shared := spec.ReservedFor == nil && ordinary && spec.AllocationPolicy == "Enabled" && spec.HasDevice() && spec.Adoption == nil
		// Only a reserved-only Machine binds adopted capacity.
		reserved := spec.ReservedFor != nil && project != "" && ReservedProject(capacity) == project && GrantsReservation(capacity) && !(ordinary && spec.Adoption != nil)
		if shared || reserved {
			seen[spec.LocationRef.Name] = true
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	names := sortedNames(seen)
	if len(names) > MaxLocations {
		names = names[:MaxLocations]
	}
	locations := make([]fleetv1.LocalReference, len(names))
	for i, name := range names {
		locations[i] = fleetv1.LocalReference{Name: name}
	}
	return locations, nil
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
