package staging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/offering"
	"go.datum.net/fleet/internal/tenancy"
)

const (
	publicationManagedByAnnotation   = "fleet.datumapis.com/publication-managed-by"
	publicationProviderUIDAnnotation = "fleet.datumapis.com/publication-provider-project-uid"
	publicationSourceUIDAnnotation   = "fleet.datumapis.com/publication-source-uid"
	publicationSourceNameAnnotation  = "fleet.datumapis.com/publication-source-name"
	publicationManager               = "synthetic-staging-publisher"

	// catalogRequest is the one request per engaged consumer project: the
	// publisher reconciles a project's whole catalog at once.
	catalogRequest = "catalog"
)

var errPublicationConflict = errors.New("synthetic publication conflicts with an existing consumer object")

// PublisherOptions is the staging publication contract. What is
// published comes from the provider's MachineOfferingAssignments, never from
// configuration. Production publication remains disabled until
// caller-preserving IAM and durable catalog event adapters are available.
type PublisherOptions struct {
	ProviderProject  controller.ProjectIdentity
	ProviderVerifier manager.ProjectVerifier
}

func verifiedPublication[Request comparable](options PublisherOptions, next reconcile.TypedReconciler[Request]) reconcile.TypedFunc[Request] {
	return func(ctx context.Context, request Request) (reconcile.Result, error) {
		if err := options.ProviderVerifier.VerifyProject(ctx, options.ProviderProject); err != nil {
			return reconcile.Result{}, err
		}
		return next.Reconcile(ctx, request)
	}
}

// SetupPublisher wires the publisher and the assignment and offering status
// reconcilers. All run only on watch events: consumer catalog objects and
// Namespaces (which engagement replays, so a project that engages later gets
// its catalog), the provider's offerings, assignments and profiles, the
// reservations and Locations of its MachineCapacities, and the
// MachineAllocations made through its reserved-only offerings. There is no
// polling resync. The provider project is never written as a consumer.
func SetupPublisher(mgr mcmanager.Manager, projects *manager.Projects, provider ctrlcluster.Cluster, options PublisherOptions) error {
	if mgr == nil || projects == nil || provider == nil || !options.ProviderProject.Valid() || options.ProviderVerifier == nil {
		return fmt.Errorf("catalog publisher requires a verified provider project")
	}
	consumerEvents := func(name multicluster.ClusterName, _ ctrlcluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
		return handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []mcreconcile.Request {
			return consumerPublicationRequests(options.ProviderProject, name, object)
		})
	}
	providerEvents := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []mcreconcile.Request {
		return providerPublicationRequests(projects, options.ProviderProject, object)
	})
	// An update maps both the old and the new capacity, so moving or
	// clearing a reservation requests the catalog of the project that lost
	// it and of the one that gained it, and sharing a reserved server
	// requests every catalog.
	capacityEvents := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []mcreconcile.Request {
		return capacityPublicationRequests(projects, options.ProviderProject, object)
	})
	holdingEvents := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []mcreconcile.Request {
		return holdingPublicationRequests(projects, options.ProviderProject, object)
	})
	engage := []mcbuilder.WatchesOption{mcbuilder.WithEngageWithLocalCluster(false), mcbuilder.WithEngageWithProviderClusters(true)}
	publication := mcbuilder.TypedControllerManagedBy[mcreconcile.Request](mgr).
		Named("fleet-synthetic-publication").
		Watches(&fleetv1.MachineClass{}, consumerEvents, engage...).
		Watches(&fleetv1.MachineProfile{}, consumerEvents, engage...).
		Watches(&corev1.Namespace{}, consumerEvents, append(engage, mcbuilder.WithPredicates(namespaceReplay))...).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&providerv1.MachineOffering{}), providerEvents)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&providerv1.MachineOfferingAssignment{}), providerEvents)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineProfile{}), providerEvents)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineCapacity{}), capacityEvents, capacityChange)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineAllocation{}), holdingEvents, holdingChange))
	if err := publication.Complete(verifiedPublication(options, EngagedPublisher{Projects: projects, Provider: provider.GetClient(), Options: options})); err != nil {
		return err
	}
	if err := setupAssignmentStatus(mgr, projects, provider, options); err != nil {
		return err
	}
	return setupOfferingStatus(mgr, projects, provider, options)
}

// reservationChange admits the MachineCapacity events that can change what
// a reservation grants: a reserved capacity created or deleted, and an
// update of the reservation, of whether it counts, or of the labels an
// offering selects by. The projector's frequent status writes change none of
// them and are dropped.
var reservationChange = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return reservedCapacity(e.Object) },
	DeleteFunc: func(e event.DeleteEvent) bool { return reservedCapacity(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		old, oldOK := e.ObjectOld.(*fleetv1.MachineCapacity)
		updated, newOK := e.ObjectNew.(*fleetv1.MachineCapacity)
		if !oldOK || !newOK {
			return false
		}
		if !reflect.DeepEqual(old.Spec.ReservedFor, updated.Spec.ReservedFor) {
			return true
		}
		return updated.Spec.ReservedFor != nil && (!reflect.DeepEqual(old.Labels, updated.Labels) || offering.GrantsReservation(old) != offering.GrantsReservation(updated))
	},
	GenericFunc: func(e event.GenericEvent) bool { return reservedCapacity(e.Object) },
}

func reservedCapacity(object client.Object) bool {
	capacity, ok := object.(*fleetv1.MachineCapacity)
	return ok && capacity.Spec.ReservedFor != nil
}

// reservationPublicationRequests maps a provider MachineCapacity to the
// catalog of the engaged consumer project it is reserved for, if any. The
// provider project is never requested.
func reservationPublicationRequests(projects ProjectLookup, provider controller.ProjectIdentity, object client.Object) []mcreconcile.Request {
	capacity, ok := object.(*fleetv1.MachineCapacity)
	if !ok || projects == nil {
		return nil
	}
	return projectPublicationRequests(projects, provider, offering.ReservedProject(capacity))
}

// capacityChange admits what reservationChange admits, and the events that
// can change which Locations a class lists: a capacity that names a
// Location created or deleted, a changed Location, and, for a capacity that
// names one, a change of the labels an offering selects by, the sale
// policy, adoption, the slot, the Device or deletion.
var capacityChange = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return reservationChange.Create(e) || locatedCapacity(e.Object) },
	DeleteFunc: func(e event.DeleteEvent) bool { return reservationChange.Delete(e) || locatedCapacity(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		if reservationChange.Update(e) {
			return true
		}
		old, oldOK := e.ObjectOld.(*fleetv1.MachineCapacity)
		updated, newOK := e.ObjectNew.(*fleetv1.MachineCapacity)
		if !oldOK || !newOK {
			return false
		}
		if !reflect.DeepEqual(old.Spec.LocationRef, updated.Spec.LocationRef) {
			return true
		}
		return updated.Spec.LocationRef != nil && (!reflect.DeepEqual(old.Labels, updated.Labels) ||
			old.Spec.AllocationPolicy != updated.Spec.AllocationPolicy || (old.Spec.Adoption == nil) != (updated.Spec.Adoption == nil) ||
			old.Spec.HasSlot() != updated.Spec.HasSlot() || old.Spec.HasDevice() != updated.Spec.HasDevice() || old.DeletionTimestamp.IsZero() != updated.DeletionTimestamp.IsZero())
	},
	GenericFunc: func(e event.GenericEvent) bool { return reservationChange.Generic(e) || locatedCapacity(e.Object) },
}

func locatedCapacity(object client.Object) bool {
	capacity, ok := object.(*fleetv1.MachineCapacity)
	return ok && capacity.Spec.LocationRef != nil
}

// capacityPublicationRequests maps a provider MachineCapacity to the
// catalogs it can change: the engaged consumer project it is reserved for,
// or, when it is shared and names a Location, every engaged consumer
// project. The provider project is never requested.
func capacityPublicationRequests(projects ProjectLookup, provider controller.ProjectIdentity, object client.Object) []mcreconcile.Request {
	capacity, ok := object.(*fleetv1.MachineCapacity)
	if !ok || projects == nil {
		return nil
	}
	if capacity.Spec.ReservedFor != nil || capacity.Spec.LocationRef == nil {
		return reservationPublicationRequests(projects, provider, object)
	}
	var requests []mcreconcile.Request
	for _, runtime := range projects.List() {
		if runtime == nil || isProvider(provider, runtime.Binding.ClusterName, runtime.Binding.Project) {
			continue
		}
		requests = append(requests, catalogRequestFor(runtime.Binding.ClusterName))
	}
	return requests
}

// holdingChange admits the MachineAllocation events that can change which
// Machines hold a server through a reserved-only offering: one created or
// deleted, and one that is Released.
var holdingChange = predicate.Funcs{
	CreateFunc:  func(e event.CreateEvent) bool { return holdsThrough(e.Object) != "" },
	DeleteFunc:  func(e event.DeleteEvent) bool { return holdsThrough(e.Object) != "" },
	UpdateFunc:  func(e event.UpdateEvent) bool { return holdsThrough(e.ObjectOld) != holdsThrough(e.ObjectNew) },
	GenericFunc: func(e event.GenericEvent) bool { return holdsThrough(e.Object) != "" },
}

func holdsThrough(object client.Object) string {
	held, ok := object.(*fleetv1.MachineAllocation)
	if !ok {
		return ""
	}
	return offering.HoldsThrough(held)
}

// holdingPublicationRequests maps a MachineAllocation to the catalog of the
// engaged consumer project whose Machine holds it.
func holdingPublicationRequests(projects ProjectLookup, provider controller.ProjectIdentity, object client.Object) []mcreconcile.Request {
	held, ok := object.(*fleetv1.MachineAllocation)
	if !ok || projects == nil || held.Spec.ConsumerRef != tenancy.Project(held.Spec.ConsumerRef.Name) {
		return nil
	}
	return projectPublicationRequests(projects, provider, held.Spec.ConsumerRef.Name)
}

// projectPublicationRequests is the catalog request of an engaged consumer
// project, or none. The provider project is never requested.
func projectPublicationRequests(projects ProjectLookup, provider controller.ProjectIdentity, project string) []mcreconcile.Request {
	if project == "" {
		return nil
	}
	runtime := projects.Get(multicluster.ClusterName(project))
	if runtime == nil || isProvider(provider, runtime.Binding.ClusterName, runtime.Binding.Project) {
		return nil
	}
	return []mcreconcile.Request{catalogRequestFor(runtime.Binding.ClusterName)}
}

// namespaceReplay admits only Namespace creations. The Namespace watches exist
// so that engaging a project replays its Namespaces and requests its catalog;
// Namespace updates and deletions change nothing published.
var namespaceReplay = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return true },
	UpdateFunc:  func(event.UpdateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// isProvider reports whether an engaged project is the provider project.
func isProvider(provider controller.ProjectIdentity, cluster multicluster.ClusterName, project controller.ProjectIdentity) bool {
	return string(cluster) == provider.RouteName || project.SameLifetime(provider)
}

// consumerPublicationRequests maps a catalog object or Namespace event in an
// engaged project to that project's catalog request. The provider project's
// own events never request publication into it.
func consumerPublicationRequests(provider controller.ProjectIdentity, cluster multicluster.ClusterName, object client.Object) []mcreconcile.Request {
	if object == nil || cluster == "" || string(cluster) == provider.RouteName {
		return nil
	}
	switch object.(type) {
	case *corev1.Namespace, *fleetv1.MachineClass, *fleetv1.MachineProfile:
	default:
		return nil
	}
	return []mcreconcile.Request{catalogRequestFor(cluster)}
}

// providerPublicationRequests maps a provider offering, assignment or
// profile event to the catalogs it can change: a projectRef assignment's one
// project, or every engaged consumer project.
func providerPublicationRequests(projects ProjectLookup, provider controller.ProjectIdentity, object client.Object) []mcreconcile.Request {
	if object == nil || projects == nil {
		return nil
	}
	switch object.(type) {
	case *providerv1.MachineOffering, *providerv1.MachineOfferingAssignment, *fleetv1.MachineProfile:
	default:
		return nil
	}
	var requests []mcreconcile.Request
	for _, runtime := range projects.List() {
		if runtime == nil || isProvider(provider, runtime.Binding.ClusterName, runtime.Binding.Project) {
			continue
		}
		if assignment, ok := object.(*providerv1.MachineOfferingAssignment); ok && assignment.Spec.Audience.ProjectRef != nil && assignment.Spec.Audience.ProjectRef.Name != string(runtime.Binding.ClusterName) {
			continue
		}
		requests = append(requests, catalogRequestFor(runtime.Binding.ClusterName))
	}
	return requests
}

func catalogRequestFor(cluster multicluster.ClusterName) mcreconcile.Request {
	return mcreconcile.Request{ClusterName: cluster, Request: reconcile.Request{NamespacedName: types.NamespacedName{Name: catalogRequest}}}
}

// ProjectLookup finds engaged project runtimes; manager.Projects implements
// it.
type ProjectLookup interface {
	Get(multicluster.ClusterName) *manager.ProjectRuntime
	List() []*manager.ProjectRuntime
}

// EngagedPublisher runs Publisher against one engaged consumer project.
type EngagedPublisher struct {
	Projects ProjectLookup
	Provider client.Client
	Options  PublisherOptions
}

func (p EngagedPublisher) Reconcile(ctx context.Context, request mcreconcile.Request) (reconcile.Result, error) {
	if p.Projects == nil {
		return reconcile.Result{}, manager.ErrEventWiringUnavailable
	}
	runtime := p.Projects.Get(request.ClusterName)
	if runtime == nil {
		// Not engaged: its engagement replays its Namespaces.
		return reconcile.Result{}, nil
	}
	release, ok := runtime.Acquire()
	if !ok {
		// Departing: its next engagement replays its Namespaces.
		return reconcile.Result{}, nil
	}
	defer release()
	if isProvider(p.Options.ProviderProject, runtime.Binding.ClusterName, runtime.Binding.Project) {
		// The provider project is never a publication consumer.
		return reconcile.Result{}, nil
	}
	if runtime.Verifier == nil {
		return reconcile.Result{}, manager.ErrEventWiringUnavailable
	}
	// Write only into the project lifetime that engaged under this name.
	if err := runtime.Verifier.VerifyProject(ctx, runtime.Binding.Project); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, (&Publisher{Consumer: runtime.Binding.Client, Provider: p.Provider, ProviderProject: p.Options.ProviderProject, Project: runtime.Binding.Project}).Reconcile(ctx)
}

// Publisher keeps one consumer project's catalog equal to what the
// provider's Active assignments and, for reserved-only offerings, its
// reservations grant it: one MachineClass per granted offering, named for
// the offering, and one protected copy of each granted provider profile.
// Copies no remaining grant needs are deleted. It never adopts, overwrites
// or deletes an object it does not own.
type Publisher struct {
	Consumer        client.Client
	Provider        client.Client
	ProviderProject controller.ProjectIdentity
	// Project is the consumer project the catalog belongs to.
	Project controller.ProjectIdentity
}

// grantPlan is one offering the project is granted, with what it grants
// and the Locations it has servers in for the project.
type grantPlan struct {
	offering  *providerv1.MachineOffering
	grant     offering.Grant
	locations []fleetv1.LocalReference
}

func (p *Publisher) Reconcile(ctx context.Context) error {
	if p == nil || p.Consumer == nil || p.Provider == nil || !p.ProviderProject.Valid() || !p.Project.Valid() || p.Project.SameLifetime(p.ProviderProject) || p.Project.RouteName == p.ProviderProject.RouteName {
		return fmt.Errorf("synthetic publisher is not configured")
	}
	plans, sources, err := p.plan(ctx)
	if err != nil {
		return err
	}
	unpublished := map[string]bool{}
	for _, name := range sortedKeys(sources) {
		if err := p.ensureProfile(ctx, sources[name]); errors.Is(err, errPublicationConflict) {
			// A customer object holds the name. It is left alone, and no
			// class lists the profile, so nothing can acquire through it.
			unpublished[name] = true
		} else if err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(plans) {
		if err := p.ensureClass(ctx, plans[name], unpublished); err != nil && !errors.Is(err, errPublicationConflict) {
			return err
		}
	}
	return p.prune(ctx, plans, sources)
}

// plan reads the provider's offerings, assignments and reservations and
// returns the offerings granted to the project and the provider profiles
// those grants need copied: those Active assignments give it, and each
// reserved-only offering with capacity reserved for it within the
// offering's selector. A profile whose source does not exist is granted by
// nothing.
func (p *Publisher) plan(ctx context.Context) (map[string]grantPlan, map[string]*fleetv1.MachineProfile, error) {
	var assignments providerv1.MachineOfferingAssignmentList
	if err := p.Provider.List(ctx, &assignments); err != nil {
		return nil, nil, err
	}
	var offerings providerv1.MachineOfferingList
	if err := p.Provider.List(ctx, &offerings); err != nil {
		return nil, nil, err
	}
	assigned := map[string]bool{}
	for _, name := range offering.Offerings(assignments.Items, p.Project.RouteName) {
		assigned[name] = true
	}
	plans := map[string]grantPlan{}
	sources := map[string]*fleetv1.MachineProfile{}
	for index := range offerings.Items {
		offered := &offerings.Items[index]
		reserved, err := offering.Reserved(ctx, p.Provider, offered, p.Project.RouteName, p.Project.UID)
		if err != nil {
			return nil, nil, err
		}
		if !assigned[offered.Name] && !reserved {
			continue
		}
		grant := offering.For(offered, assignments.Items, p.Project.RouteName, reserved)
		for _, profile := range grant.ProfileNames() {
			if _, found := sources[profile]; found {
				continue
			}
			source := &fleetv1.MachineProfile{}
			if err := p.Provider.Get(ctx, client.ObjectKey{Name: profile}, source); apierrors.IsNotFound(err) {
				delete(grant.Profiles, profile)
				continue
			} else if err != nil {
				return nil, nil, err
			}
			sources[profile] = source
		}
		for profile := range grant.Profiles {
			if sources[profile] == nil {
				delete(grant.Profiles, profile)
			}
		}
		if grant.Empty() {
			continue
		}
		locations, err := offering.Locations(ctx, p.Provider, offered, p.Project.RouteName)
		if err != nil {
			return nil, nil, err
		}
		plans[offered.Name] = grantPlan{offering: offered, grant: grant, locations: locations}
	}
	return plans, sources, nil
}

func (p *Publisher) annotations(source client.Object) map[string]string {
	return map[string]string{
		publicationManagedByAnnotation:   publicationManager,
		publicationProviderUIDAnnotation: string(p.ProviderProject.UID),
		publicationSourceUIDAnnotation:   string(source.GetUID()),
		publicationSourceNameAnnotation:  source.GetName(),
	}
}

func (p *Publisher) ensureProfile(ctx context.Context, sourceProfile *fleetv1.MachineProfile) error {
	var local fleetv1.MachineProfile
	err := p.Consumer.Get(ctx, client.ObjectKey{Name: sourceProfile.Name}, &local)
	if apierrors.IsNotFound(err) {
		local = fleetv1.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: sourceProfile.Name, Annotations: p.annotations(sourceProfile)}, Spec: sourceProfile.Spec}
		if err := p.Consumer.Create(ctx, &local); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		if !ownedCopy(&local, p.ProviderProject, sourceProfile) {
			return fmt.Errorf("%w: MachineProfile %q has different ownership or source lifetime", errPublicationConflict, local.Name)
		}
		// Published requirements are immutable. A changed source must use a new
		// profile name instead of silently changing an admitted hardware contract.
		if !reflect.DeepEqual(local.Spec, sourceProfile.Spec) {
			return fmt.Errorf("%w: published MachineProfile %q differs from its source; publish a new versioned profile", errPublicationConflict, local.Name)
		}
	}
	want := []metav1.Condition{publicationCondition("Published", metav1.ConditionTrue, local.Generation, "SourceCopied", "Requirements are an exact publisher-owned copy of the provider profile.")}
	if conditionsEqual(local.Status.Conditions, want) {
		return nil
	}
	local.Status.Conditions = want
	return p.Consumer.Status().Update(ctx, &local)
}

func (p *Publisher) classSpec(offered *providerv1.MachineOffering) fleetv1.MachineClassSpec {
	return fleetv1.MachineClassSpec{Source: fleetv1.ClassSource{PublisherRef: tenancy.Project(p.ProviderProject.RouteName), MachineOfferingRef: fleetv1.LocalReference{Name: offered.Name}}}
}

func (p *Publisher) ensureClass(ctx context.Context, plan grantPlan, unpublished map[string]bool) error {
	var local fleetv1.MachineClass
	err := p.Consumer.Get(ctx, client.ObjectKey{Name: plan.offering.Name}, &local)
	wantSpec := p.classSpec(plan.offering)
	if err == nil && publishedBy(&local, p.ProviderProject) && local.Annotations[publicationSourceUIDAnnotation] != string(plan.offering.UID) {
		// The publisher's own class for an earlier offering of the same name,
		// deleted and recreated. It is replaced, never left to block the new
		// offering. Its admitted allocations keep their accepted contract.
		if err := p.remove(ctx, &local); err != nil {
			return err
		}
		local = fleetv1.MachineClass{}
		err = apierrors.NewNotFound(fleetv1.GroupVersion.WithResource("machineclasses").GroupResource(), plan.offering.Name)
	}
	if apierrors.IsNotFound(err) {
		local = fleetv1.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: plan.offering.Name, Annotations: p.annotations(plan.offering)}, Spec: wantSpec}
		if err := p.Consumer.Create(ctx, &local); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !ownedCopy(&local, p.ProviderProject, plan.offering) || !reflect.DeepEqual(local.Spec, wantSpec) {
		return fmt.Errorf("%w: MachineClass %q has different ownership, source lifetime, or spec", errPublicationConflict, local.Name)
	}
	resolved := permittedSummary(plan.offering, plan.grant, unpublished, plan.locations)
	revision, err := publicationRevision(p.ProviderProject, plan.offering, resolved)
	if err != nil {
		return err
	}
	message := "The publisher resolved the exact provider offering lifetime and this project's grants."
	if held := sortedKeys(unpublished); len(held) > 0 {
		var listed []string
		for _, name := range held {
			if plan.grant.Profiles[name] {
				listed = append(listed, name)
			}
		}
		if len(listed) > 0 {
			message += " Not published because a project object holds the name: " + strings.Join(listed, ", ") + "."
		}
	}
	want := fleetv1.MachineClassStatus{
		EvaluatedRevision: revision,
		ResolvedClass:     &resolved,
		Conditions:        []metav1.Condition{publicationCondition("SourceResolved", metav1.ConditionTrue, local.Generation, "AuthorizedSource", message)},
	}
	if classStatusEqual(local.Status, want) {
		return nil
	}
	local.Status = want
	return p.Consumer.Status().Update(ctx, &local)
}

// prune deletes the publisher's own classes and profile copies that no
// remaining grant needs, each only as the incarnation it read.
func (p *Publisher) prune(ctx context.Context, plans map[string]grantPlan, sources map[string]*fleetv1.MachineProfile) error {
	var classes fleetv1.MachineClassList
	if err := p.Consumer.List(ctx, &classes); err != nil {
		return err
	}
	var failed error
	for index := range classes.Items {
		class := &classes.Items[index]
		if _, granted := plans[class.Name]; granted || !publishedBy(class, p.ProviderProject) {
			continue
		}
		failed = errors.Join(failed, p.remove(ctx, class))
	}
	var profiles fleetv1.MachineProfileList
	if err := p.Consumer.List(ctx, &profiles); err != nil {
		return errors.Join(failed, err)
	}
	for index := range profiles.Items {
		profile := &profiles.Items[index]
		if _, granted := sources[profile.Name]; granted || !publishedBy(profile, p.ProviderProject) {
			continue
		}
		failed = errors.Join(failed, p.remove(ctx, profile))
	}
	return failed
}

func (p *Publisher) remove(ctx context.Context, object client.Object) error {
	uid, version := object.GetUID(), object.GetResourceVersion()
	if err := p.Consumer.Delete(ctx, object, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// permittedSummary is the class status a consumer sees: the granted profiles
// that have a valid local copy, by their local names, whether custom
// profiles are allowed, the offering's management access, and the Locations
// it has servers in for the consumer. Capacity selection stays private: no
// server, count or selector is published.
func permittedSummary(offered *providerv1.MachineOffering, grant offering.Grant, unpublished map[string]bool, locations []fleetv1.LocalReference) fleetv1.ResolvedClass {
	summary := fleetv1.ResolvedClass{Access: offered.Spec.Access, Locations: locations}
	for _, name := range grant.ProfileNames() {
		if !unpublished[name] {
			summary.ProfilePolicy.AllowedProfiles = append(summary.ProfilePolicy.AllowedProfiles, fleetv1.LocalReference{Name: name})
		}
	}
	summary.ProfilePolicy.CustomProfiles.Enabled = grant.Custom
	return summary
}

// publicationRevision identifies a class status: the provider and offering
// lifetimes, the offering generation, and the permitted summary.
func publicationRevision(provider controller.ProjectIdentity, offered *providerv1.MachineOffering, resolved fleetv1.ResolvedClass) (string, error) {
	content := struct {
		ProviderUID types.UID             `json:"providerUID"`
		OfferingUID types.UID             `json:"offeringUID"`
		Generation  int64                 `json:"generation"`
		Resolved    fleetv1.ResolvedClass `json:"resolved"`
	}{provider.UID, offered.UID, offered.Generation, resolved}
	b, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ownedCopy reports whether a consumer object is this publisher's copy of
// exactly this provider source incarnation.
func ownedCopy(local client.Object, provider controller.ProjectIdentity, source client.Object) bool {
	a := local.GetAnnotations()
	return a[publicationManagedByAnnotation] == publicationManager && a[publicationProviderUIDAnnotation] == string(provider.UID) && a[publicationSourceUIDAnnotation] == string(source.GetUID()) && a[publicationSourceNameAnnotation] == source.GetName()
}

// publishedBy reports whether a consumer object is a copy this publisher
// made for the provider, whatever its source.
func publishedBy(object client.Object, provider controller.ProjectIdentity) bool {
	annotations := object.GetAnnotations()
	return annotations[publicationManagedByAnnotation] == publicationManager && annotations[publicationProviderUIDAnnotation] == string(provider.UID) && annotations[publicationSourceUIDAnnotation] != "" && annotations[publicationSourceNameAnnotation] != ""
}

// claimsPublication reports whether an object carries any publication
// provenance. A consumer's custom profile carries none.
func claimsPublication(object client.Object) bool {
	for _, key := range []string{publicationManagedByAnnotation, publicationProviderUIDAnnotation, publicationSourceUIDAnnotation, publicationSourceNameAnnotation} {
		if _, ok := object.GetAnnotations()[key]; ok {
			return true
		}
	}
	return false
}

func publicationCondition(kind string, status metav1.ConditionStatus, generation int64, reason, message string) metav1.Condition {
	return metav1.Condition{Type: kind, Status: status, ObservedGeneration: generation, LastTransitionTime: metav1.Now(), Reason: reason, Message: message}
}

func conditionsEqual(left, right []metav1.Condition) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]metav1.Condition(nil), left...)
	right = append([]metav1.Condition(nil), right...)
	for i := range left {
		left[i].LastTransitionTime = metav1.Time{}
		right[i].LastTransitionTime = metav1.Time{}
	}
	return reflect.DeepEqual(left, right)
}

func classStatusEqual(left, right fleetv1.MachineClassStatus) bool {
	left.Conditions = append([]metav1.Condition(nil), left.Conditions...)
	right.Conditions = append([]metav1.Condition(nil), right.Conditions...)
	for i := range left.Conditions {
		left.Conditions[i].LastTransitionTime = metav1.Time{}
	}
	for i := range right.Conditions {
		right.Conditions[i].LastTransitionTime = metav1.Time{}
	}
	return reflect.DeepEqual(left, right)
}

func sourceResolved(class *fleetv1.MachineClass) bool {
	condition := apiMeta.FindStatusCondition(class.Status.Conditions, "SourceResolved")
	return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == class.Generation && class.Status.ResolvedClass != nil && class.Status.EvaluatedRevision != ""
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
