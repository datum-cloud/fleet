// Package staging contains the deliberately synthetic Fleet integration used
// to exercise cross-project public API flows before production admission and
// provider adapters exist: an assignment-driven catalog publisher, the
// assignment status reconciler, and a handler that serves every engaged
// consumer project except the provider's own. It is never selected by the
// production overlay.
package staging

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/offering"
	"go.datum.net/fleet/internal/tenancy"
)

// Handler is an event-driven synthetic provider and claim coordinator for
// one engaged consumer project. It uses the real durable allocator but
// substitutes an explicit synthetic admission decision and provider
// observation. It never serves an initial installation. Unless ServePower
// is set it accepts only claims whose power is unset, so unmanaged, or Off.
// It accepts network interfaces only when its allocator has a network
// owner. A new allocation is placed only on capacity in the Machine's
// Location, and it also needs current access:
// an Active MachineOfferingAssignment, or for a reserved-only offering a
// reservation, that gives the project the Machine's offering and profile.
type Handler struct {
	Public client.Client
	// Live reads the consumer project past any cache. It confirms that a
	// Machine is gone before what it held is released.
	Live     client.Reader
	Provider client.Client
	// ProviderLive reads the provider project past any cache. It confirms
	// that a session has no operation before the session's finalizer goes.
	ProviderLive client.Reader
	// Allocator allocates and releases in the provider project, on custody.
	Allocator       *allocation.Allocator
	Project         controller.ProjectIdentity
	ProviderProject controller.ProjectIdentity
	Now             func() time.Time
	// Images resolves an Installation's image. Nil leaves every project's
	// Installation handler blocked.
	Images *catalog.Catalog
	// ServePower accepts a Machine that asks for power On and has the power
	// projector request spec.powerState. Unset is the simulator, whose
	// servers are handed over off. A new allocation's authority says which
	// of the two made it.
	ServePower bool
	// ServeSessions admits MachineManagementSessions. The site must run the
	// session gateway. Gateways reads the connection details it reports.
	ServeSessions bool
	Gateways      SessionGateways

	// waits is, by Machine UID, why its adopted server could not be bound
	// when that was last logged. Without it every pass logs.
	waits *sync.Map
	// siteAsks is, by Installation UID, when its site was last asked whether
	// SSH from the internet is tested. Without it every pass asks.
	siteAsks *sync.Map
	// siteWaits is, by Installation UID, when its site was first asked for a
	// finished operation whose result waits for the answer. Without it only
	// the operation's own time counts.
	siteWaits *sync.Map
	// resultHolds is, by Event name, when a result Event first failed, so
	// the status that records the result waits for it no longer than
	// resultHold.
	resultHolds *sync.Map
}

// The authority a new allocation records names the manager that made it, not
// the user who created the Machine: nothing here shows that spec.creator went
// through the admission webhook that verifies it. An allocation keeps the
// authority it was made with, so one on a physical server from before
// physicalAuthority existed says syntheticAuthority, and nothing may treat it
// differently. Neither prefix may grow: the decision also holds the Machine's
// namespace and name, and the CRD limits it to 253 characters.
const (
	syntheticAuthority = "synthetic-staging:"
	physicalAuthority  = "physical-manager:"
)

// authority is what a new allocation for the Machine records.
func (h Handler) authority(claim *fleetv1.Machine) fleetv1.AllocationAuthority {
	prefix := syntheticAuthority
	if h.ServePower {
		prefix = physicalAuthority
	}
	return fleetv1.AllocationAuthority{Principal: prefix + h.Project.RouteName, Decision: prefix + claim.Namespace + "/" + claim.Name}
}

func (h Handler) ReconcileEvent(ctx context.Context, request manager.ProjectRequest) manager.Outcome {
	if h.Public == nil || h.Allocator == nil || !h.Project.Valid() || !request.Valid() || !request.SameProject(h.Project.AuthorityID, h.Project.UID) {
		return manager.Outcome{RetryError: manager.ErrEventWiringUnavailable}
	}
	// The provider project is never served as a consumer.
	if h.Provider == nil || !h.ProviderProject.Valid() || h.ProviderProject.SameLifetime(h.Project) || h.ProviderProject.RouteName == h.Project.RouteName {
		return manager.Outcome{RetryError: manager.ErrEventWiringUnavailable}
	}
	if h.Now == nil {
		h.Now = time.Now
	}
	var claim fleetv1.Machine
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Name}, &claim); apierrors.IsNotFound(err) {
		return h.releaseGone(ctx, request)
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if claim.UID != request.UID {
		return h.releaseGone(ctx, request)
	}
	if claim.DeletionTimestamp != nil {
		return h.release(ctx, &claim)
	}
	// The field is immutable, so this never refuses a Machine already bound.
	if claim.Spec.InitialInstallationRef != nil {
		return h.rejected(ctx, &claim, "InitialInstallationUnsupported", "Fleet does not serve spec.initialInstallationRef. Create the Machine without it, then create an Installation that names the Machine.")
	}
	if !h.ServePower && !poweredOff(claim.Spec.PowerState) {
		return h.rejected(ctx, &claim, "UnsupportedSyntheticRequest", "Synthetic staging accepts Machines whose power is unmanaged or Off.")
	}

	var namespace corev1.Namespace
	if err := h.Public.Get(ctx, client.ObjectKey{Name: claim.Namespace}, &namespace); err != nil {
		return manager.Outcome{RetryError: err}
	}
	authority := h.authority(&claim)
	existing, err := h.Allocator.Get(ctx, h.machine(&claim))
	if err != nil {
		return manager.Outcome{RetryError: err}
	}
	// A reclaimed or recovered allocation is terminal and named for this
	// Machine, so the Machine is never allocated again and keeps saying why.
	if existing != nil && (allocation.Reclaimed(existing) || allocation.Recovered(existing)) {
		return h.reclaimed(ctx, &claim, existing)
	}
	allocate := allocation.Request{Machine: h.machine(&claim), Location: claim.Spec.LocationRef.Name, Authority: authority,
		MachineGeneration: claim.Generation, RestartRequest: claim.Spec.RestartRequest, PowerState: claim.Spec.PowerState}
	// The consumer project read past any cache, for the Installations that
	// name the Machine.
	var live client.Reader = h.Live
	if live == nil {
		live = h.Public
	}
	if existing == nil {
		// A new allocation is a new acquisition: it is checked against the
		// catalog and the project's current grants. An existing allocation
		// keeps its accepted contract and is never checked again, so
		// withdrawing access blocks only new allocations.
		accepted, outcome := h.acquire(ctx, &claim)
		if accepted == nil {
			return outcome
		}
		allocate.Class, allocate.Offering, allocate.Profile = accepted.class, accepted.offering, accepted.profile
		// The pinned request is authoritative for what this Machine asked
		// for. A recreated profile with different CPU or memory must not be
		// allocated silently under the old snapshot.
		if pinned := claim.Status.RequestedHardware; pinned != nil && !controller.SameRequestedHardware(pinned, accepted.profile.Spec) {
			return h.rejected(ctx, &claim, "RequestedHardwareConflict", "The current MachineProfile no longer requests the pinned CPU and memory.")
		}
		// Recorded before anything can withdraw the grant again.
		if claim.Status.AcceptedProfileRef == nil {
			claim.Status.AcceptedProfileRef = &fleetv1.LocalReference{Name: claim.Spec.MachineProfileRef.Name}
			if err := h.Public.Status().Update(ctx, &claim); err != nil {
				return manager.Outcome{RetryError: err}
			}
		}
		// Adopted capacity binds only through a reserved-only offering. Its
		// allocation records the Installations that already name the
		// Machine, and installs none of them.
		if accepted.offering.Spec.Capacity.ReservedOnly {
			var err error
			if allocate.Installations, err = allocation.ListInstallations(ctx, live, claim.Namespace, claim.Name); err != nil {
				return manager.Outcome{RetryError: err}
			}
		}
	}
	if !contains(claim.Finalizers, allocation.MachineFinalizer) {
		updated := claim.DeepCopyObject().(*fleetv1.Machine)
		updated.Finalizers = append(updated.Finalizers, allocation.MachineFinalizer)
		if err := h.Public.Update(ctx, updated); err != nil {
			return manager.Outcome{RetryError: err}
		}
		return manager.Outcome{}
	}
	// Interfaces are checked before any capacity is reserved. A Machine
	// that binds adopted capacity is checked too, though nothing attaches
	// there: the search may still give it an ordinary server.
	if existing == nil {
		if err := h.Allocator.CheckNetwork(ctx, &claim, authority.Principal); err != nil {
			network := allocation.NetworkCondition(&claim, false, err)
			if network.Status == metav1.ConditionUnknown {
				return manager.Outcome{RetryError: err}
			}
			return h.pending(ctx, &claim, network.Reason, network.Message, nil)
		}
	}
	record, err := h.Allocator.Allocate(ctx, allocate)
	if errors.Is(err, allocation.ErrInsufficientCapacity) {
		// A more specific reason when the project's reservation is on a
		// server not yet delivered or on sale. It only explains the wait.
		if reasons := allocation.AdoptionWaits(err); len(reasons) > 0 {
			// The project's adopted server is not ready to bind. The
			// Machine waits for it, not for another server.
			if h.unlogged(claim.UID, err) {
				log.FromContext(ctx).Info("the adopted server cannot be bound yet", "namespace", claim.Namespace, "machine", claim.Name, "error", err.Error())
			}
			return h.pending(ctx, &claim, "InsufficientCapacity", fmt.Sprintf("The server adopted for this project in Location %q cannot be bound yet: %s.", claim.Spec.LocationRef.Name, strings.Join(reasons, "; ")), nil)
		}
		waiting, waitErr := h.Allocator.AwaitingDelivery(ctx, allocate)
		if waitErr != nil {
			return manager.Outcome{RetryError: waitErr}
		}
		if waiting {
			return h.pending(ctx, &claim, fleetv1.ReasonAwaitingDelivery, fmt.Sprintf("A server reserved for this project in Location %q has not been delivered or is not yet available.", claim.Spec.LocationRef.Name), nil)
		}
		if (errors.Is(err, allocation.ErrNoReleaseWipe) || errors.Is(err, allocation.ErrDrivesNotErasable)) && !errors.Is(err, allocation.ErrCleaningUncovered) {
			return h.pending(ctx, &claim, "InsufficientCapacity", fmt.Sprintf("No matching server is currently available in Location %q: the matching servers are at a site that cannot yet wipe a server when it is released.", claim.Spec.LocationRef.Name), nil)
		}
		return h.pending(ctx, &claim, "InsufficientCapacity", fmt.Sprintf("No matching server is currently available in Location %q.", claim.Spec.LocationRef.Name), nil)
	}
	if errors.Is(err, allocation.ErrCustodyLost) {
		return h.pending(ctx, &claim, ReasonCustodyLost, "Device custody no longer names this Machine's allocation; an operator must resolve it.", nil)
	}
	if err != nil {
		// ErrNotAccepted included: an allocation that never held its Device
		// was withdrawn, and the retry checks access again.
		return manager.Outcome{RetryError: err}
	}
	h.forget(claim.UID)
	// An Installation created after the list above and before the
	// allocation existed is in neither record yet. Listing again now that
	// the allocation exists records it, and Install refuses it.
	if err := h.Allocator.RecordInstallationsAfterBind(ctx, record, live); err != nil {
		return manager.Outcome{RetryError: err}
	}
	now := h.Now().UTC()
	if record.Spec.AllocationOnly {
		return h.allocationOnly(ctx, &claim, record, now)
	}
	if record.Spec.Adopted() && !allocation.AttachesAdopted {
		return h.adopted(ctx, &claim, record, now)
	}
	networkStatus, networkReady, networkErr := h.Allocator.Attach(ctx, record, &claim)
	networkCondition := allocation.NetworkCondition(&claim, networkReady, networkErr)
	if networkCondition.Status == metav1.ConditionUnknown {
		// The network owner could not be read: report Unknown, keep the
		// last network status, and retry.
		networkStatus = claim.Status.Network
	}
	if len(claim.Spec.NetworkInterfaces) == 0 {
		networkCondition = condition("NetworkReady", metav1.ConditionTrue, claim.Generation, "NoAttachmentsRequired", "No network interfaces were requested.")
		networkStatus = nil
	}
	ready := condition("Ready", metav1.ConditionTrue, claim.Generation, "PoweredOffHandoff", "The synthetic powered-off handoff is ready.")
	if h.ServePower {
		ready = condition("Ready", metav1.ConditionTrue, claim.Generation, "ServerHandedOver", "The server is bound to this Machine and handed over.")
	}
	phase := "Ready"
	if networkCondition.Status != metav1.ConditionTrue {
		ready = condition("Ready", metav1.ConditionFalse, claim.Generation, networkCondition.Reason, networkCondition.Message)
		phase = "Pending"
	}
	observed := metav1.NewTime(now)
	if claim.Status.AllocatedHardware != nil && claim.Status.AllocatedHardware.ObservedAt != nil {
		observed = *claim.Status.AllocatedHardware.ObservedAt
	}
	addresses, addressErr := h.addresses(ctx, &claim, record)
	status := fleetv1.MachineStatus{
		Phase: phase, Placement: &fleetv1.Placement{LocationRef: fleetv1.LocalReference{Name: claim.Spec.LocationRef.Name}},
		AcceptedProfileRef: &fleetv1.LocalReference{Name: claim.Spec.MachineProfileRef.Name},
		AllocatedHardware:  &fleetv1.AllocatedHardwareStatus{ObservedAt: &observed, Hardware: allocation.MachineHardware(record.Spec)},
		Storage:            allocation.Storage(record.Spec),
		Network:            networkStatus,
		Addresses:          addresses,
		Conditions: []metav1.Condition{
			condition("Accepted", metav1.ConditionTrue, claim.Generation, admissionReason, admissionMessage),
			condition("Bound", metav1.ConditionTrue, claim.Generation, "MachineAllocationActive", "Device custody names this Machine's allocation."),
			condition(networkCondition.Type, networkCondition.Status, claim.Generation, networkCondition.Reason, networkCondition.Message),
			ready,
		},
	}
	status = preserveRequest(claim.Status, status)
	retry := addressErr
	if networkCondition.Status == metav1.ConditionUnknown {
		retry = errors.Join(networkErr, addressErr)
	}
	if sameStatus(claim.Status, status) {
		return manager.Outcome{RetryError: retry}
	}
	claim.Status = status
	if err := h.Public.Status().Update(ctx, &claim); err != nil {
		return manager.Outcome{RetryError: err}
	}
	return manager.Outcome{RetryError: retry}
}

// acceptedRequest is what a new allocation pins: the consumer's class, the
// provider offering it refers to, and the provider profile or the consumer's
// custom profile.
type acceptedRequest struct {
	class    *fleetv1.MachineClass
	offering *providerv1.MachineOffering
	profile  *fleetv1.MachineProfile
}

// acquire checks a new acquisition. The class must be the publisher's view
// of a current provider offering, and the profile either the publisher's
// exact copy of a provider profile or the consumer's own custom profile.
// Then a current Active assignment, or for a reserved-only offering a
// reservation for this project within the offering's selector, must give
// this project that offering and that profile: Selected assignments grant
// only provider profiles they list and the offering still supports; a
// reservation grants every supported profile; a custom profile needs an
// AllSupported assignment or a reservation, of an offering that permits
// custom profiles. It returns nil and the outcome to report when the
// Machine is not accepted now.
func (h Handler) acquire(ctx context.Context, claim *fleetv1.Machine) (*acceptedRequest, manager.Outcome) {
	if acceptedBefore(claim) {
		claim.Status.AcceptedProfileRef = &fleetv1.LocalReference{Name: claim.Spec.MachineProfileRef.Name}
	}
	class := &fleetv1.MachineClass{}
	if err := h.Public.Get(ctx, client.ObjectKey{Name: claim.Spec.MachineClassRef.Name}, class); err != nil {
		if apierrors.IsNotFound(err) && (acceptedBefore(claim) || unbound(claim) == "AccessNotGranted") {
			// The publisher prunes the class once the project's last grant
			// is withdrawn, as when its last reservation is cleared. A
			// Machine already accepted under the class then says what
			// notGranted says before the prune, rather than that the class
			// is pending, and one refused while the class was listed keeps
			// its refusal. A Machine never accepted under it otherwise keeps
			// MachineClassPending, so naming a class the project does not
			// have reveals nothing about the provider's offerings, unless
			// the customer edits their own Machine's status: see
			// acceptedBefore.
			withdrawn, readErr := h.withdrawn(ctx, claim.Spec.MachineClassRef.Name)
			if readErr != nil {
				return nil, manager.Outcome{RetryError: readErr}
			}
			if withdrawn != nil {
				return nil, h.notGranted(ctx, claim, withdrawn, fmt.Sprintf("No Active assignment or reservation gives this project MachineClass %q any longer.", claim.Spec.MachineClassRef.Name))
			}
		}
		return nil, h.dependency(ctx, claim, "MachineClassPending", fmt.Sprintf("MachineClass %q does not exist in this project. Create a Machine that names a class listed in this project, or ask the provider for this one.", claim.Spec.MachineClassRef.Name), err)
	}
	local := &fleetv1.MachineProfile{}
	if err := h.Public.Get(ctx, client.ObjectKey{Name: claim.Spec.MachineProfileRef.Name}, local); err != nil {
		return nil, h.dependency(ctx, claim, "MachineProfilePending", fmt.Sprintf("MachineProfile %q does not exist in this project. Create it if the class allows custom profiles, or create a Machine that names an existing profile.", claim.Spec.MachineProfileRef.Name), err)
	}
	if !publishedBy(class, h.ProviderProject) {
		return nil, h.rejected(ctx, claim, "UnresolvedPublication", "The MachineClass is not one the provider published with a current resolved source.")
	}
	// The class's publisher must be the provider incarnation that
	// published it.
	publisher, err := tenancy.Incarnation(ctx, tenancy.Fixed(manager.ProjectConsumer(h.ProviderProject, h.Provider)), class.Spec.Source.PublisherRef, h.ProviderProject.UID)
	if err != nil {
		return nil, h.rejected(ctx, claim, "UnresolvedPublication", "The class's publisher is not the configured provider project.")
	}
	offered := &providerv1.MachineOffering{}
	if err := publisher.Client.Get(ctx, client.ObjectKey{Name: class.Spec.Source.MachineOfferingRef.Name}, offered); apierrors.IsNotFound(err) {
		return nil, h.rejected(ctx, claim, "AccessNotGranted", "The class's offering is no longer offered.")
	} else if err != nil {
		return nil, manager.Outcome{RetryError: err}
	}
	if !ownedCopy(class, h.ProviderProject, offered) {
		return nil, h.rejected(ctx, claim, "PublicationDrift", "The class was published from another incarnation of its offering.")
	}
	var assignments providerv1.MachineOfferingAssignmentList
	if err := h.Provider.List(ctx, &assignments); err != nil {
		return nil, manager.Outcome{RetryError: err}
	}
	reserved, err := offering.Reserved(ctx, h.Provider, offered, h.Project.RouteName, h.Project.UID)
	if err != nil {
		return nil, manager.Outcome{RetryError: err}
	}
	grant := offering.For(offered, assignments.Items, h.Project.RouteName, reserved)

	profile := local
	if claimsPublication(local) {
		if !publishedBy(local, h.ProviderProject) || !profilePublished(local) {
			return nil, h.rejected(ctx, claim, "UnresolvedPublication", "Published MachineProfile provenance is incomplete.")
		}
		// The publisher names each copy for its source; a copy under another
		// name is not one it wrote.
		if local.Annotations[publicationSourceNameAnnotation] != local.Name {
			return nil, h.rejected(ctx, claim, "PublicationDrift", "A published MachineProfile carries the name of its provider source.")
		}
		profile = &fleetv1.MachineProfile{}
		if err := publisher.Client.Get(ctx, client.ObjectKey{Name: local.Annotations[publicationSourceNameAnnotation]}, profile); err != nil {
			return nil, h.dependency(ctx, claim, "SourceMachineProfilePending", fmt.Sprintf("The provider does not offer MachineProfile %q now. Create a Machine that names another profile, or ask the provider for this one.", claim.Spec.MachineProfileRef.Name), err)
		}
		if !ownedCopy(local, h.ProviderProject, profile) || !reflect.DeepEqual(local.Spec, profile.Spec) {
			return nil, h.rejected(ctx, claim, "PublicationDrift", "Published inputs no longer match the exact provider source lifetimes.")
		}
		if !grant.Profiles[profile.Name] {
			return nil, h.notGranted(ctx, claim, offered, fmt.Sprintf("No Active assignment or reservation gives this project profile %q of offering %q.", profile.Name, offered.Name))
		}
	} else if !grant.Custom {
		// A copy of a published profile under a custom name is a custom
		// profile, so it cannot bypass a Selected assignment.
		return nil, h.notGranted(ctx, claim, offered, fmt.Sprintf("Custom profiles need an Active AllSupported assignment of offering %q, or a reservation when it is reserved-only, and an offering that permits them.", offered.Name))
	}
	// The local catalog must show the pair published for the current
	// offering before it can be allocated.
	if !publishedPair(class, offered, h.ProviderProject, local.Name, profile == local) {
		return nil, h.pending(ctx, claim, "PublicationPending", "The class does not yet list this profile for the current offering.", nil)
	}
	return &acceptedRequest{class: class, offering: offered, profile: profile}, manager.Outcome{}
}

// acceptedBefore reports whether the Machine's status says an earlier pass
// accepted it: the accepted profile Fleet records, or, under a release that
// did not record it before binding, a Bound reason Fleet gives only to an
// accepted Machine. Neither is proof: Milo lets whoever may update a Machine
// write its status. One that forges them can learn whether the provider has
// an offering of the class's name, but is still granted nothing. The
// finalizer says nothing: admission adds it to every Machine.
func acceptedBefore(claim *fleetv1.Machine) bool {
	reason := unbound(claim)
	return claim.Status.AcceptedProfileRef != nil || reason == fleetv1.ReasonAwaitingDelivery || reason == "InsufficientCapacity"
}

// unbound is the reason the Machine was last reported not bound, or empty.
func unbound(claim *fleetv1.Machine) string {
	if bound := apiMeta.FindStatusCondition(claim.Status.Conditions, "Bound"); bound != nil && bound.Status == metav1.ConditionFalse {
		return bound.Reason
	}
	return ""
}

// notGranted reports a Machine whose offering or profile the project is not
// granted now. One accepted before, whose project still has a server off
// sale reserved for it that would grant them, stays accepted and waits for
// that server. Any other is refused with message.
func (h Handler) notGranted(ctx context.Context, claim *fleetv1.Machine, offered *providerv1.MachineOffering, message string) manager.Outcome {
	if acceptedBefore(claim) {
		local := &fleetv1.MachineProfile{}
		err := h.Public.Get(ctx, client.ObjectKey{Name: claim.Spec.MachineProfileRef.Name}, local)
		if client.IgnoreNotFound(err) != nil {
			return manager.Outcome{RetryError: err}
		}
		// The publisher prunes its profile copies with the class, so a
		// missing profile was a published one.
		implied := offering.Implied(offered)
		grants := implied.Profiles[claim.Spec.MachineProfileRef.Name]
		if err == nil && !claimsPublication(local) {
			grants = implied.Custom
		}
		withheld, err := offering.Withheld(ctx, h.Provider, offered, h.Project.RouteName)
		if err != nil {
			return manager.Outcome{RetryError: err}
		}
		if grants && withheld {
			return h.pending(ctx, claim, "InsufficientCapacity", "The server reserved for this project is not available now.", nil)
		}
	}
	return h.rejected(ctx, claim, "AccessNotGranted", message)
}

// withdrawn returns the offering a published class of this name would come
// from, when the provider still offers it and gives this project nothing
// through it now, and otherwise nil. The publisher names each class for its
// offering.
func (h Handler) withdrawn(ctx context.Context, name string) (*providerv1.MachineOffering, error) {
	offered := &providerv1.MachineOffering{}
	if err := h.Provider.Get(ctx, client.ObjectKey{Name: name}, offered); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var assignments providerv1.MachineOfferingAssignmentList
	if err := h.Provider.List(ctx, &assignments); err != nil {
		return nil, err
	}
	reserved, err := offering.Reserved(ctx, h.Provider, offered, h.Project.RouteName, h.Project.UID)
	if err != nil {
		return nil, err
	}
	if !offering.For(offered, assignments.Items, h.Project.RouteName, reserved).Empty() {
		return nil, nil
	}
	return offered, nil
}

// publishedPair reports whether the class status is the publisher's summary
// for the current offering and lists the profile, or allows custom profiles
// for a custom one.
func publishedPair(class *fleetv1.MachineClass, offered *providerv1.MachineOffering, provider controller.ProjectIdentity, profile string, custom bool) bool {
	if !sourceResolved(class) || !reflect.DeepEqual(class.Status.ResolvedClass.Access, offered.Spec.Access) {
		return false
	}
	revision, err := publicationRevision(provider, offered, *class.Status.ResolvedClass)
	if err != nil || revision != class.Status.EvaluatedRevision {
		return false
	}
	if custom {
		return class.Status.ResolvedClass.ProfilePolicy.CustomProfiles.Enabled
	}
	for _, listed := range class.Status.ResolvedClass.ProfilePolicy.AllowedProfiles {
		if listed.Name == profile {
			return true
		}
	}
	return false
}

// allocationOnly reports a Machine bound to a server Fleet does no work on:
// it is Bound, and it is not Ready, because nothing powers, installs or
// attaches it.
func (h Handler) allocationOnly(ctx context.Context, claim *fleetv1.Machine, record *fleetv1.MachineAllocation, now time.Time) manager.Outcome {
	ready := condition("Ready", metav1.ConditionFalse, claim.Generation, "AllocationOnly", "The server is bound. Fleet does not power it, install it or attach its network.")
	return h.boundWithoutNetwork(ctx, claim, record, now, "Pending", nil, ready)
}

// adopted reports a Machine bound to an adopted server. Its owner powers,
// restarts and installs it as any bound Machine's owner does. Fleet did not
// install the workload the server runs and does not vouch for it, so the
// Machine is Ready with reason Adopted only while the latest BMC discovery
// attempt succeeded and matched the server's identity, and Ready is Unknown
// with reason AdoptedUnobserved otherwise. Fleet does not attach an adopted
// server's network, so a Machine that requests interfaces reports
// NetworkReady False, and is not Ready.
func (h Handler) adopted(ctx context.Context, claim *fleetv1.Machine, record *fleetv1.MachineAllocation, now time.Time) manager.Outcome {
	if len(claim.Spec.NetworkInterfaces) > 0 {
		message := "Fleet does not attach the interfaces of an adopted server; another tool owns its switch ports."
		network := condition("NetworkReady", metav1.ConditionFalse, claim.Generation, ReasonAdoptedNetwork, message)
		ready := condition("Ready", metav1.ConditionFalse, claim.Generation, ReasonAdoptedNetwork, message)
		return h.boundWithoutNetwork(ctx, claim, record, now, "Pending", &network, ready)
	}
	observed, err := h.observed(ctx, record)
	if err != nil {
		return manager.Outcome{RetryError: err}
	}
	network := condition("NetworkReady", metav1.ConditionTrue, claim.Generation, "NoAttachmentsRequired", "No network interfaces were requested.")
	if observed {
		ready := condition("Ready", metav1.ConditionTrue, claim.Generation, ReasonAdopted, "The server is bound to this Machine with the workload it already ran. Fleet did not install that workload.")
		return h.boundWithoutNetwork(ctx, claim, record, now, "Ready", &network, ready)
	}
	ready := condition("Ready", metav1.ConditionUnknown, claim.Generation, ReasonAdoptedUnobserved, "The latest BMC discovery attempt failed or did not match this server.")
	// A Device status change, which every discovery attempt makes, wakes
	// this Machine when discovery recovers.
	return h.boundWithoutNetwork(ctx, claim, record, now, "Pending", &network, ready)
}

// observed reports whether the latest BMC discovery attempt of the
// allocation's Device succeeded and matched the Device's recorded identity.
// Every attempt, a failed one included, writes the Device's status, and a
// Device status change wakes the consumer's Machines, so Ready follows the
// result discovery recorded rather than the age of a read.
func (h Handler) observed(ctx context.Context, record *fleetv1.MachineAllocation) (bool, error) {
	device := &inventory.Device{}
	switch err := h.Provider.Get(ctx, client.ObjectKey{Namespace: h.Allocator.Namespace, Name: record.Spec.DeviceRef.Name}, device); {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	if string(device.UID) != record.Labels[fleetv1.LabelDeviceUID] || device.Spec.BMC == nil {
		return false, nil
	}
	// An edit to spec.addresses alone leaves discovery's evidence current.
	current := func(kind string) bool {
		found := inventory.CurrentCondition(device, kind)
		return found != nil && found.Status == metav1.ConditionTrue
	}
	return current(inventory.ConditionDiscovered) && current(inventory.ConditionIdentityMatched), nil
}

// addresses are the host addresses of the Device the allocation binds, read
// from the Device itself on every pass. A Device change wakes the consumer's
// Machines, so a renumbering in the inventory source shows without a Machine
// event. Every Machine that holds a server shows them, an adopted or
// allocation-only one included: they are the provider's record of the
// server, not a network attachment.
func (h Handler) addresses(ctx context.Context, claim *fleetv1.Machine, record *fleetv1.MachineAllocation) ([]fleetv1.MachineAddress, error) {
	addresses, err := allocation.BoundAddresses(ctx, h.Provider, h.Allocator.Namespace, record)
	if err != nil {
		// An unread Device says nothing new: keep what the Machine shows
		// and retry, without holding back the rest of its status.
		return claim.Status.Addresses, err
	}
	return addresses, nil
}

// boundWithoutNetwork writes the status of a bound Machine whose network
// Fleet does not attach.
func (h Handler) boundWithoutNetwork(ctx context.Context, claim *fleetv1.Machine, record *fleetv1.MachineAllocation, now time.Time, phase string, network *metav1.Condition, ready metav1.Condition) manager.Outcome {
	observed := metav1.NewTime(now)
	if claim.Status.AllocatedHardware != nil && claim.Status.AllocatedHardware.ObservedAt != nil {
		observed = *claim.Status.AllocatedHardware.ObservedAt
	}
	conditions := []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, claim.Generation, admissionReason, admissionMessage),
		condition("Bound", metav1.ConditionTrue, claim.Generation, "MachineAllocationActive", "Device custody names this Machine's allocation."),
	}
	if network != nil {
		conditions = append(conditions, *network)
	}
	addresses, addressErr := h.addresses(ctx, claim, record)
	status := fleetv1.MachineStatus{
		Phase: phase, Placement: &fleetv1.Placement{LocationRef: fleetv1.LocalReference{Name: claim.Spec.LocationRef.Name}},
		AcceptedProfileRef: &fleetv1.LocalReference{Name: claim.Spec.MachineProfileRef.Name},
		AllocatedHardware:  &fleetv1.AllocatedHardwareStatus{ObservedAt: &observed, Hardware: allocation.MachineHardware(record.Spec)},
		Storage:            allocation.Storage(record.Spec),
		Addresses:          addresses,
		Conditions:         append(conditions, ready),
	}
	status = preserveRequest(claim.Status, status)
	if sameStatus(claim.Status, status) {
		return manager.Outcome{RetryError: addressErr}
	}
	claim.Status = status
	if err := h.Public.Status().Update(ctx, claim); err != nil {
		return manager.Outcome{RetryError: err}
	}
	return manager.Outcome{RetryError: addressErr}
}

// ReasonCustodyLost is the Bound and Ready reason of a Machine that Fleet bound
// to a server and can no longer confirm holds it. "datumctl metal" reads it.
const ReasonCustodyLost = "CustodyLost"

// ReasonAdopted is the Ready reason of a Machine bound to an adopted server.
const ReasonAdopted = "Adopted"

// ReasonAdoptedUnobserved is the Ready reason of a Machine bound to an
// adopted server whose BMC discovery is not current or did not match the
// server's identity.
const ReasonAdoptedUnobserved = "AdoptedUnobserved"

// ReasonAdoptedNetwork is the NetworkReady and Ready reason of a Machine
// that requests interfaces on an adopted server, which Fleet does not
// attach.
const ReasonAdoptedNetwork = "AdoptedNetworkNotAttached"

// Messages of a Machine whose server the provider reclaimed.
const (
	reclaimingMessage = "The provider is taking this Machine's server back because its reservation was removed; this Machine will not be bound again."
	reclaimedMessage  = "The provider took this Machine's server back when its reservation was removed; this Machine will not be bound again."
	recoveringMessage = "The provider is taking this Machine's server back; this Machine will not be bound again."
	recoveredMessage  = "The provider took this Machine's server back; this Machine will not be bound again."
)

// reclaimed reports a Machine whose allocation the provider reclaimed, or
// staff recovered: it is no longer bound and holds no hardware. The Machine
// itself is left in place for its owner to delete. Its login goes first, so a
// Machine that already says this shows none and is not checked again.
func (h Handler) reclaimed(ctx context.Context, claim *fleetv1.Machine, record *fleetv1.MachineAllocation) manager.Outcome {
	reason, message := allocation.ReasonReclaimedByProvider, reclaimedMessage
	if record.Status.Phase != fleetv1.AllocationReleased {
		message = reclaimingMessage
	}
	// A staff recovery is said without naming why: the customer sees only
	// that the server is gone.
	if !allocation.Reclaimed(record) {
		reason, message = allocation.ReasonRecoveredByStaff, recoveredMessage
		if record.Status.Phase != fleetv1.AllocationReleased {
			message = recoveringMessage
		}
	}
	status := fleetv1.MachineStatus{Phase: "Pending", Placement: &fleetv1.Placement{LocationRef: fleetv1.LocalReference{Name: claim.Spec.LocationRef.Name}}, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, claim.Generation, admissionReason, admissionMessage),
		condition("Bound", metav1.ConditionFalse, claim.Generation, reason, message),
		condition("Ready", metav1.ConditionFalse, claim.Generation, reason, message),
	}}
	status = preserveRequest(claim.Status, status)
	if sameStatus(claim.Status, status) {
		return manager.Outcome{}
	}
	if err := h.clearLogins(ctx, claim.Namespace, claim.UID); err != nil {
		return manager.Outcome{RetryError: err}
	}
	claim.Status = status
	return manager.Outcome{RetryError: h.Public.Status().Update(ctx, claim)}
}

// machine is the claim's exact identity in its consumer project.
func (h Handler) machine(claim *fleetv1.Machine) allocation.Machine {
	return allocation.MachineOf(manager.ProjectConsumer(h.Project, h.Public), claim)
}

// unlogged reports whether err is not what was last logged for the Machine.
func (h Handler) unlogged(machine types.UID, err error) bool {
	if h.waits == nil {
		return true
	}
	last, _ := h.waits.Swap(machine, err.Error())
	return last != err.Error()
}

func (h Handler) forget(machine types.UID) {
	if h.waits != nil {
		h.waits.Delete(machine)
	}
}

func (h Handler) dependency(ctx context.Context, claim *fleetv1.Machine, reason, missing string, err error) manager.Outcome {
	if apierrors.IsNotFound(err) {
		return h.pending(ctx, claim, reason, missing, nil)
	}
	return manager.Outcome{RetryError: err}
}

func (h Handler) pending(ctx context.Context, claim *fleetv1.Machine, reason, message string, retryErr error) manager.Outcome {
	status := fleetv1.MachineStatus{Phase: "Pending", Placement: &fleetv1.Placement{LocationRef: fleetv1.LocalReference{Name: claim.Spec.LocationRef.Name}}, AcceptedProfileRef: claim.Status.AcceptedProfileRef, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, claim.Generation, admissionReason, admissionMessage),
		condition("Bound", metav1.ConditionFalse, claim.Generation, reason, message),
		condition("Ready", metav1.ConditionFalse, claim.Generation, reason, message),
	}}
	status = preserveRequest(claim.Status, status)
	if !sameStatus(claim.Status, status) {
		claim.Status = status
		if err := h.Public.Status().Update(ctx, claim); err != nil {
			return manager.Outcome{RetryError: err}
		}
	}
	return manager.Outcome{RetryError: retryErr}
}

func (h Handler) rejected(ctx context.Context, claim *fleetv1.Machine, reason, message string) manager.Outcome {
	status := fleetv1.MachineStatus{Phase: "Pending", Placement: &fleetv1.Placement{LocationRef: fleetv1.LocalReference{Name: claim.Spec.LocationRef.Name}}, AcceptedProfileRef: claim.Status.AcceptedProfileRef, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionFalse, claim.Generation, reason, message),
		condition("Bound", metav1.ConditionFalse, claim.Generation, reason, message),
		condition("Ready", metav1.ConditionFalse, claim.Generation, reason, message),
	}}
	status = preserveRequest(claim.Status, status)
	if !sameStatus(claim.Status, status) {
		claim.Status = status
		if err := h.Public.Status().Update(ctx, claim); err != nil {
			return manager.Outcome{RetryError: err}
		}
	}
	return manager.Outcome{}
}

// releaseRecheck is how often a stopped release is tried again without an
// event. Changes of custody, the allocation, its capacity, the Device and the
// release controller's DeviceWipes wake a Machine's release at once, and a
// recovery changes custody. This covers what is not watched: which boot
// methods a site offers, a boot address claim that its owner releases, and,
// for a reclaim, the Device and a DeviceWipe that is deleted.
const releaseRecheck = 10 * time.Minute

// errReleasing means the release has not finished; the event is retried.
var errReleasing = manager.InProgressError{Reason: "synthetic release is in progress"}

// releaseGone releases what a Machine that disappeared still holds: its
// allocation, and with it the server and the quota claim, or the quota claim
// alone. A Machine normally disappears only after its release, which leaves
// nothing to do. One removed without it left everything behind. The release
// is the one a deleted Machine gets, and it starts only once a live read
// shows the Machine gone; the cache that reported it missing may lag.
func (h Handler) releaseGone(ctx context.Context, request manager.ProjectRequest) manager.Outcome {
	h.forget(request.UID)
	machine := allocation.Machine{Consumer: tenancy.Project(h.Project.RouteName), ConsumerUID: h.Project.UID, Namespace: request.Namespace, Name: request.Name, UID: request.UID}
	gone, err := machine.Gone(ctx, h.Live)
	if err != nil || !gone {
		// A Machine that is still there has events of its own.
		return manager.Outcome{RetryError: err}
	}
	if err := h.clearLogins(ctx, request.Namespace, request.UID); err != nil {
		return manager.Outcome{RetryError: err}
	}
	released, err := h.Allocator.ReleaseMachine(ctx, machine)
	if allocation.ReleaseStopped(err) {
		// The allocation says why. No provider event reaches a Machine that is
		// gone, except through its allocation and custody, so this keeps the
		// quiet retry, which waits longer each time.
		return manager.Outcome{RetryError: manager.InProgressError{Reason: "the release is stopped: " + err.Error()}}
	}
	if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if !released {
		return manager.Outcome{RetryError: errReleasing}
	}
	return manager.Outcome{}
}

func (h Handler) release(ctx context.Context, claim *fleetv1.Machine) manager.Outcome {
	h.forget(claim.UID)
	if !contains(claim.Finalizers, allocation.MachineFinalizer) {
		// A claim that never reached allocation needs no release. One that
		// did and lost its finalizer is released once it is gone.
		return manager.Outcome{}
	}
	// The addresses go before the release can finish or fail. A failed write
	// does not hold the release back, only the finalizer, so the clear is
	// tried again until it succeeds.
	addressErr := h.clearAddresses(ctx, claim)
	if err := h.clearLogins(ctx, claim.Namespace, claim.UID); err != nil {
		return manager.Outcome{RetryError: errors.Join(err, addressErr)}
	}
	machine := h.machine(claim)
	// Release also covers a Machine deleted before its allocation existed,
	// which may hold a quota claim.
	released, err := h.Allocator.ReleaseMachine(ctx, machine)
	if err != nil || !released {
		if reportErr := h.reportRelease(ctx, claim, machine, err); reportErr != nil {
			return manager.Outcome{RetryError: errors.Join(err, reportErr, addressErr)}
		}
	}
	if addressErr != nil {
		return manager.Outcome{RetryError: errors.Join(err, addressErr)}
	}
	if allocation.ReleaseStopped(err) {
		// The allocation says why.
		return manager.Outcome{WakeAfter: releaseRecheck}
	}
	if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if !released {
		return manager.Outcome{RetryError: errReleasing}
	}
	if err := h.releaseResults(ctx, claim, machine); err != nil {
		return manager.Outcome{RetryError: err}
	}
	// The capacity projector offers the released capacity again from
	// evidence; custody stays the authority.
	return manager.Outcome{RetryError: h.removeFinalizer(ctx, client.ObjectKeyFromObject(claim), claim.UID)}
}

// clearAddresses removes the server's addresses from a Machine whose release
// starts.
func (h Handler) clearAddresses(ctx context.Context, claim *fleetv1.Machine) error {
	if claim.Status.Addresses == nil {
		return nil
	}
	claim.Status.Addresses = nil
	return h.Public.Status().Update(ctx, claim)
}

// releaseResults records, before the finalizer goes, that the Machine's disks
// were erased, when custody accepted the release wipe's evidence, and that
// the release ended. A Machine whose allocation is gone never held a server,
// and records neither. The release can end in the pass that proved the
// erase, so the erase is read here too; its Event name is the same.
func (h Handler) releaseResults(ctx context.Context, claim *fleetv1.Machine, machine allocation.Machine) error {
	record, err := h.Allocator.Get(ctx, machine)
	if err != nil || record == nil {
		return err
	}
	erase, err := h.Allocator.ReleaseErase(ctx, record)
	if err != nil {
		return err
	}
	if erase.Erased {
		if err := h.recordResult(ctx, manager.DisksErasedResult(claim, eraseTime(erase))); err != nil {
			return err
		}
	}
	return h.recordResult(ctx, manager.ReleasedResult(claim, h.Now()))
}

// eraseTime is when the release wipe finished, or now when it says nothing.
func eraseTime(erase allocation.ReleaseErase) time.Time {
	if erase.FinishedAt != nil {
		return erase.FinishedAt.Time
	}
	return time.Now()
}

// ReasonReleasing is the Ready reason of a deleted Machine whose release runs.
const ReasonReleasing = "Releasing"

// ReasonReleaseBlocked is the Ready reason of a deleted Machine whose release
// cannot go on.
const ReasonReleaseBlocked = "ReleaseBlocked"

// ReasonReleaseUnproven is the Ready reason of a deleted Machine whose release
// was refused, because Fleet cannot show that nothing ran on its server.
const ReasonReleaseUnproven = "ReleaseUnproven"

// reportRelease says on a deleted Machine that its release runs, or that it
// cannot go on, and how the erase of its disks stands. Bound stays, because
// the server is still held. The customer reads fixed sentences: why the
// release stopped names servers and wipes, and stays on the allocation. A
// Machine without an allocation has no server to release, so nothing is said.
// When what holds the release cannot be read, the Machine keeps what it says
// and the read is retried. It writes only a change, in one write. cause is
// what the release returned.
func (h Handler) reportRelease(ctx context.Context, claim *fleetv1.Machine, machine allocation.Machine, cause error) error {
	reason, message := ReasonReleasing, "Fleet is releasing this Machine's server."
	// The server, its quota and the finalizer stay; the Machine says why.
	const unproven = "Fleet cannot show that nothing ran on this server while it was bound, so it stays allocated until staff resolve it."
	keep, erased := false, false
	if errors.Is(cause, allocation.ErrEffectsUnproven) {
		reason, message = ReasonReleaseUnproven, unproven
	} else {
		// Read again: the release records on the allocation why it stopped.
		record, err := h.Allocator.Get(ctx, machine)
		if err != nil || record == nil {
			return err
		}
		stopped, err := h.Allocator.ReleaseBlocked(ctx, record)
		if err != nil {
			return err
		}
		erase, err := h.Allocator.ReleaseErase(ctx, record)
		if err != nil {
			return err
		}
		erased = erase.Apply(&claim.Status)
		// The status that shows the drives erased follows the History
		// entry that says so.
		if erased && erase.Erased {
			if err := h.recordResult(ctx, manager.DisksErasedResult(claim, eraseTime(erase))); err != nil {
				return err
			}
		}
		ready := apiMeta.FindStatusCondition(claim.Status.Conditions, "Ready")
		cleaning := apiMeta.FindStatusCondition(record.Status.Conditions, allocation.ConditionCleaning)
		switch {
		case stopped && cleaning != nil && cleaning.Reason == custody.ReasonReleaseUnproven:
			// Another error does not show that the refusal is resolved.
			reason, message = ReasonReleaseUnproven, unproven
		case stopped:
			reason, message = ReasonReleaseBlocked, "The release of this Machine's server is blocked. Contact the provider."
		case cause != nil && ready != nil && ready.Reason == ReasonReleaseUnproven:
			// Another error does not show that the refusal is resolved.
			keep = true
		}
	}
	changed := !keep && apiMeta.SetStatusCondition(&claim.Status.Conditions, condition("Ready", metav1.ConditionFalse, claim.Generation, reason, message))
	if !changed && !erased {
		return nil
	}
	return h.Public.Status().Update(ctx, claim)
}

func profilePublished(profile *fleetv1.MachineProfile) bool {
	condition := apiMeta.FindStatusCondition(profile.Status.Conditions, "Published")
	return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == profile.Generation
}

const (
	admissionReason  = "Admitted"
	admissionMessage = "Fleet admitted this Machine's request."
)

func (h Handler) removeFinalizer(ctx context.Context, key client.ObjectKey, uid types.UID) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current fleetv1.Machine
		if err := h.Public.Get(ctx, key, &current); apierrors.IsNotFound(err) {
			return nil
		} else if err != nil {
			return err
		}
		if current.UID != uid {
			return errors.New("the claim name was recreated before finalizer removal")
		}
		out := current.Finalizers[:0]
		for _, value := range current.Finalizers {
			if value != allocation.MachineFinalizer {
				out = append(out, value)
			}
		}
		current.Finalizers = out
		return h.Public.Update(ctx, &current)
	})
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func condition(kind string, status metav1.ConditionStatus, generation int64, reason, message string) metav1.Condition {
	return metav1.Condition{Type: kind, Status: status, ObservedGeneration: generation, LastTransitionTime: metav1.Now(), Reason: reason, Message: message}
}

// preserveRequest carries forward the fields other writers own: the
// projectors' requested-hardware snapshot with its RequestResolved
// condition, power and the power request's condition, the OS projector's OS
// status, and the installation handler's current installation.
// This handler replaces Machine status wholesale and must never drop or
// rewrite them. It also keeps the transition time of every condition whose
// status is unchanged, so a write caused by any other change does not move
// when the Machine was bound or became ready. An interface condition that
// carries the network owner's transition time keeps that time instead.
func preserveRequest(current, next fleetv1.MachineStatus) fleetv1.MachineStatus {
	next.RequestedHardware = current.RequestedHardware
	next.Power = current.Power
	next.CurrentInstallationRef = current.CurrentInstallationRef
	next.OperatingSystem = current.OperatingSystem
	if resolved := apiMeta.FindStatusCondition(current.Conditions, controller.ConditionRequestResolved); resolved != nil {
		next.Conditions = append(next.Conditions, *resolved)
	}
	if requested := apiMeta.FindStatusCondition(current.Conditions, fleetv1.ConditionPowerRequestFulfilled); requested != nil {
		next.Conditions = append(next.Conditions, *requested)
	}
	keepTransitions(current.Conditions, next.Conditions)
	if next.Network != nil {
		now := metav1.Now()
		for i := range next.Network.Interfaces {
			var prior []metav1.Condition
			if current.Network != nil {
				for _, iface := range current.Network.Interfaces {
					if iface.Name == next.Network.Interfaces[i].Name {
						prior = iface.Conditions
					}
				}
			}
			fillTransitions(prior, next.Network.Interfaces[i].Conditions, now)
		}
	}
	return next
}

// fillTransitions gives each condition in next that carries no
// lastTransitionTime the time of the condition of its type in current when the
// status is the same, else now. A time the network owner reported stays: the
// status may have changed and changed back since the last write.
func fillTransitions(current, next []metav1.Condition, now metav1.Time) {
	for i := range next {
		if !next[i].LastTransitionTime.IsZero() {
			continue
		}
		next[i].LastTransitionTime = now
		if prior := apiMeta.FindStatusCondition(current, next[i].Type); prior != nil && prior.Status == next[i].Status && !prior.LastTransitionTime.IsZero() {
			next[i].LastTransitionTime = prior.LastTransitionTime
		}
	}
}

// keepTransitions gives each condition in next the lastTransitionTime of the
// condition of its type in current when the status is the same. The writers
// build conditions with the current time, and only a status change is a
// transition.
func keepTransitions(current, next []metav1.Condition) {
	for i := range next {
		if prior := apiMeta.FindStatusCondition(current, next[i].Type); prior != nil && prior.Status == next[i].Status {
			next[i].LastTransitionTime = prior.LastTransitionTime
		}
	}
}

// Ignore the Machine conditions' transition timestamps when deciding whether
// another status write is necessary; otherwise a dependency event would create
// a write loop. Interface conditions are compared with their times, so a newer
// time from the network owner is written. preserveRequest keeps the time of one
// that carries none, so those cause no loop.
func sameStatus(left, right fleetv1.MachineStatus) bool {
	if left.Phase != right.Phase || len(left.Conditions) != len(right.Conditions) || (left.Placement == nil) != (right.Placement == nil) || (left.AcceptedProfileRef == nil) != (right.AcceptedProfileRef == nil) || (left.AllocatedHardware == nil) != (right.AllocatedHardware == nil) {
		return false
	}
	left.Conditions = append([]metav1.Condition(nil), left.Conditions...)
	right.Conditions = append([]metav1.Condition(nil), right.Conditions...)
	for i := range left.Conditions {
		left.Conditions[i].LastTransitionTime = metav1.Time{}
		right.Conditions[i].LastTransitionTime = metav1.Time{}
	}
	if !apiequality.Semantic.DeepEqual(left.Network, right.Network) {
		return false
	}
	left.Network, right.Network = nil, nil
	return reflect.DeepEqual(left, right)
}

// ConsumerHandlers installs the synthetic staging handler for every engaged
// consumer project, each bound to its own client and identity, and base
// handlers for the provider project, which is never served as a consumer.
// template supplies the coordinator and provider; its Public
// client and Project are taken from each project's binding.
func ConsumerHandlers(base manager.HandlerFactory, template Handler) manager.HandlerFactory {
	return func(binding manager.ProjectBinding) (manager.Handlers, error) {
		handlers, err := base(binding)
		if err != nil || isProvider(template.ProviderProject, binding.ClusterName, binding.Project) {
			return handlers, err
		}
		if template.Allocator == nil || template.Provider == nil || !template.ProviderProject.Valid() {
			return manager.Handlers{}, fmt.Errorf("%w: synthetic staging has no allocator or provider", manager.ErrEventWiringUnavailable)
		}
		handler := template
		handler.Public, handler.Live, handler.Project = binding.Client, binding.Live, binding.Project
		handler.waits, handler.siteAsks, handler.siteWaits, handler.resultHolds = &sync.Map{}, &sync.Map{}, &sync.Map{}, &sync.Map{}
		handlers.Machine = handler
		if template.Images != nil {
			handlers.Installation = InstallationHandler{Handler: handler, Images: template.Images}
		}
		// The power projector reads the custody of the Machine's allocation
		// in the provider project, and asks for the Machine's power intent
		// where the site serves it.
		power := manager.PowerProjector{Client: binding.Client, Live: binding.Live, Project: binding.Project, Provider: template.Allocator.Provider, Namespace: template.Allocator.Namespace}
		if template.ServePower {
			power.Requests = template.Allocator
		}
		// The OS projector reads the Machine's Installations and the
		// allocation's installation operations, and is the only writer of
		// the Machine's OS status.
		system := manager.OSProjector{Client: binding.Client, Live: binding.Live, Project: binding.Project, Provider: template.Allocator.Provider, Namespace: template.Allocator.Namespace}
		handlers.MachineProjector = manager.Chain(handlers.MachineProjector, power, system)
		if template.ServeSessions {
			handlers.Session = SessionHandler{Handler: handler, Gateways: template.Gateways}
		}
		return handlers, nil
	}
}

// poweredOff reports whether a claim's power intent fits a synthetic server,
// which is always off: unset, so Fleet does not manage its power, or Off.
func poweredOff(state string) bool { return state == "" || state == "Off" }
