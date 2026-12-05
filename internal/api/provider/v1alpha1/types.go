// Package v1alpha1 holds the provider side of the Metal catalog in
// provider.metal.datumapis.com: the provider's product definitions
// (MachineOffering) and the grants that let consumer projects acquire them
// (MachineOfferingAssignment). Both live only in the provider project.
// Consumers never read or write this group; they see a publisher-managed
// MachineClass and MachineProfile copies in metal.datumapis.com instead.
package v1alpha1

import (
	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

var GroupVersion = schema.GroupVersion{Group: "provider.metal.datumapis.com", Version: "v1alpha1"}

// MachineOffering is one product a provider sells: which Metal profiles it
// supports, whether consumers may bring custom profiles, the management
// access it includes, and the capacity that fulfills it.
type MachineOffering struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineOfferingSpec   `json:"spec"`
	Status            MachineOfferingStatus `json:"status,omitempty"`
}

type MachineOfferingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineOffering `json:"items"`
}

type MachineOfferingSpec struct {
	// ProfilePolicy names the provider MachineProfiles the offering supports
	// and whether it accepts consumer-authored custom profiles.
	ProfilePolicy fleetv1.ProfilePolicy `json:"profilePolicy"`
	// Access is the management access an allocation of this offering gets.
	Access fleetv1.AccessPolicy `json:"access,omitempty"`
	// Capacity selects the provider MachineCapacity that fulfills the
	// offering. It is Fleet's supply selection and is never published to a
	// consumer.
	Capacity CapacityPolicy `json:"capacity"`
}

// CapacityPolicy selects MachineCapacity in one provider namespace.
type CapacityPolicy struct {
	MachineCapacities MachineSelector `json:"machineCapacities"`
	// ReservedOnly makes the offering sell only reserved servers. A project
	// acquires through it only capacity within the selector reserved for
	// that project, never shared capacity or another project's. A project
	// with at least one such reservation is granted the offering, with every
	// supported profile, without an assignment.
	ReservedOnly bool `json:"reservedOnly,omitempty"`
}

// MachineOfferingStatus is written only by the offering status reconciler.
type MachineOfferingStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Reservations lists, by project name, the consumer projects a
	// reserved-only offering is granted to because capacity within its
	// selector is reserved for them, and whether each project's catalog
	// holds the offering. It is empty for an ordinary offering.
	Reservations []ReservationGrant `json:"reservations,omitempty"`
}

// ReservationGrant is one project a reserved-only offering is granted to
// through its reservations.
type ReservationGrant struct {
	Project string `json:"project"`
	// Published is True when the project's catalog holds the offering's
	// class and every granted profile, False when it does not yet, and
	// Unknown when the catalog could not be read.
	Published metav1.ConditionStatus `json:"published"`
	// Reason is one word for Published: Published, PublicationPending,
	// PublicationConflict, NotEngaged or DeliveryUnknown.
	Reason string `json:"reason"`
}

type MachineSelector struct {
	Namespace string               `json:"namespace"`
	Selector  metav1.LabelSelector `json:"selector,omitempty"`
}

// AllowsProfile reports whether the offering supports the named provider
// profile.
func (o *MachineOffering) AllowsProfile(name string) bool {
	for _, profile := range o.Spec.ProfilePolicy.AllowedProfiles {
		if profile.Name == name {
			return true
		}
	}
	return false
}

// Profile restriction modes.
const (
	// ProfilesAllSupported follows the offering's current profile policy,
	// custom profiles included when the offering permits them.
	ProfilesAllSupported = "AllSupported"
	// ProfilesSelected grants only the listed provider profiles, and never
	// custom profiles.
	ProfilesSelected = "Selected"
)

// Assignment states.
const (
	AssignmentActive    = "Active"
	AssignmentSuspended = "Suspended"
)

// MachineOfferingAssignment grants one offering, or some of its profiles, to
// an audience of consumer projects. Grants are additive. An assignment gives
// the right to request; it never reserves a server.
type MachineOfferingAssignment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineOfferingAssignmentSpec   `json:"spec"`
	Status            MachineOfferingAssignmentStatus `json:"status,omitempty"`
}

type MachineOfferingAssignmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineOfferingAssignment `json:"items"`
}

type MachineOfferingAssignmentSpec struct {
	// MachineOfferingRef names the offering in this provider project. It is
	// immutable.
	MachineOfferingRef fleetv1.LocalReference `json:"machineOfferingRef"`
	// Profiles restricts which of the offering's profiles the audience may
	// acquire. Omitted means AllSupported.
	Profiles *ProfileRestriction `json:"profiles,omitempty"`
	// Audience is who the grant applies to. It is immutable.
	Audience Audience `json:"audience"`
	// State is Active or Suspended. A suspended assignment grants nothing
	// new; allocations it already admitted are unaffected.
	State string `json:"state"`
}

type ProfileRestriction struct {
	Mode            string                   `json:"mode"`
	AllowedProfiles []fleetv1.LocalReference `json:"allowedProfiles,omitempty"`
}

// Audience is exactly one of every engaged consumer of the service, or one
// named consumer project.
type Audience struct {
	EntitledProjects *EntitledProjects `json:"entitledProjects,omitempty"`
	// ProjectRef names one consumer project by name. It applies only while
	// that project is an engaged consumer of the service.
	ProjectRef *ProjectReference `json:"projectRef,omitempty"`
}

type EntitledProjects struct {
	Enabled bool `json:"enabled"`
}

type ProjectReference struct {
	Name string `json:"name"`
}

// Mode is the assignment's profile restriction mode, AllSupported when
// omitted.
func (a *MachineOfferingAssignment) Mode() string {
	if a.Spec.Profiles == nil || a.Spec.Profiles.Mode == "" {
		return ProfilesAllSupported
	}
	return a.Spec.Profiles.Mode
}

// AppliesTo reports whether the assignment's audience includes the engaged
// consumer project named project.
func (a *MachineOfferingAssignment) AppliesTo(project string) bool {
	switch audience := a.Spec.Audience; {
	case audience.EntitledProjects != nil && audience.ProjectRef == nil:
		return audience.EntitledProjects.Enabled
	case audience.ProjectRef != nil && audience.EntitledProjects == nil:
		return audience.ProjectRef.Name != "" && audience.ProjectRef.Name == project
	}
	return false
}

// MachineOfferingAssignmentStatus is written only by the assignment status
// reconciler.
type MachineOfferingAssignmentStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Delivery counts the engaged consumer projects the assignment applies
	// to and those whose catalog holds every class and profile it grants.
	Delivery   *DeliveryCounts    `json:"delivery,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type DeliveryCounts struct {
	EligibleProjects  int32 `json:"eligibleProjects"`
	PublishedProjects int32 `json:"publishedProjects"`
}

// Assignment condition types and reasons.
const (
	ConditionAccepted  = "Accepted"
	ConditionPublished = "Published"
	ConditionRevoked   = "Revoked"

	ReasonNoEligibleProjects = "NoEligibleProjects"
)

func addKnown(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &MachineOffering{}, &MachineOfferingList{}, &MachineOfferingAssignment{}, &MachineOfferingAssignmentList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

var AddToScheme = addKnown

func deepCopy[T any](in *T, out *T) { b, _ := json.Marshal(in); _ = json.Unmarshal(b, out) }

func (in *MachineOffering) DeepCopyObject() runtime.Object {
	out := new(MachineOffering)
	deepCopy(in, out)
	return out
}
func (in *MachineOfferingList) DeepCopyObject() runtime.Object {
	out := new(MachineOfferingList)
	deepCopy(in, out)
	return out
}
func (in *MachineOfferingAssignment) DeepCopyObject() runtime.Object {
	out := new(MachineOfferingAssignment)
	deepCopy(in, out)
	return out
}
func (in *MachineOfferingAssignmentList) DeepCopyObject() runtime.Object {
	out := new(MachineOfferingAssignmentList)
	deepCopy(in, out)
	return out
}
