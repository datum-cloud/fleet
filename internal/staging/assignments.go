package staging

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/offering"
)

// AssignmentRequest names one MachineOfferingAssignment in the provider
// project. It carries no consumer cluster: the status describes every
// engaged project the assignment applies to.
type AssignmentRequest struct {
	ClusterName multicluster.ClusterName
	Name        string
	// Fanout asks the reconciler to list the assignments itself, those of
	// Offering or every one when Offering is empty. An event handler enqueues
	// it when it cannot list them, so a list failure is retried through the
	// workqueue instead of dropping the event.
	Fanout   bool
	Offering string
}

func (r AssignmentRequest) Cluster() multicluster.ClusterName { return r.ClusterName }

func (r AssignmentRequest) WithCluster(name multicluster.ClusterName) AssignmentRequest {
	r.ClusterName = name
	return r
}

func (r AssignmentRequest) String() string {
	if r.Fanout {
		return "assignments://" + r.Offering
	}
	return "assignment://" + r.Name
}

// assignmentRequests maps an event to the assignments of one offering, or to
// every assignment when offeringName is empty. When the list fails it
// returns one Fanout request, which the reconciler resolves by listing again
// and retries with backoff until the list succeeds.
func assignmentRequests(ctx context.Context, reader client.Reader, offeringName string) []AssignmentRequest {
	var assignments providerv1.MachineOfferingAssignmentList
	if err := reader.List(ctx, &assignments); err != nil {
		return []AssignmentRequest{{Fanout: true, Offering: offeringName}}
	}
	var requests []AssignmentRequest
	for index := range assignments.Items {
		if offeringName == "" || assignments.Items[index].Spec.MachineOfferingRef.Name == offeringName {
			requests = append(requests, AssignmentRequest{Name: assignments.Items[index].Name})
		}
	}
	return requests
}

// setupAssignmentStatus wires the assignment status reconciler, the only
// writer of MachineOfferingAssignment status. It runs on events alone: the
// assignment itself, its offering, provider profiles, and the consumer
// catalog objects and Namespaces whose delivery it reports.
func setupAssignmentStatus(mgr mcmanager.Manager, projects *manager.Projects, provider ctrlcluster.Cluster, options PublisherOptions) error {
	providerProject := options.ProviderProject
	reader := provider.GetClient()
	every := func(ctx context.Context, offeringName string) []AssignmentRequest {
		return assignmentRequests(ctx, reader, offeringName)
	}
	consumerEvents := func(name multicluster.ClusterName, _ ctrlcluster.Cluster) handler.TypedEventHandler[client.Object, AssignmentRequest] {
		return assignmentEvents(func(ctx context.Context, _ client.Object) []AssignmentRequest {
			if string(name) == providerProject.RouteName {
				return nil
			}
			return every(ctx, "")
		})
	}
	providerEvents := assignmentEvents(func(ctx context.Context, object client.Object) []AssignmentRequest {
		switch typed := object.(type) {
		case *providerv1.MachineOfferingAssignment:
			return []AssignmentRequest{{Name: typed.Name}}
		case *providerv1.MachineOffering:
			return every(ctx, typed.Name)
		default:
			return every(ctx, "")
		}
	})
	engage := []mcbuilder.WatchesOption{mcbuilder.WithEngageWithLocalCluster(false), mcbuilder.WithEngageWithProviderClusters(true)}
	return mcbuilder.TypedControllerManagedBy[AssignmentRequest](mgr).
		Named("fleet-synthetic-assignment-status").
		Watches(&fleetv1.MachineClass{}, consumerEvents, engage...).
		Watches(&fleetv1.MachineProfile{}, consumerEvents, engage...).
		Watches(&corev1.Namespace{}, consumerEvents, append(engage, mcbuilder.WithPredicates(namespaceReplay))...).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&providerv1.MachineOfferingAssignment{}), providerEvents)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&providerv1.MachineOffering{}), providerEvents)).
		WatchesRawSource(source.TypedKind(provider.GetCache(), client.Object(&fleetv1.MachineProfile{}), providerEvents)).
		Complete(verifiedPublication(options, AssignmentStatus{Projects: projects, Provider: reader, ProviderProject: providerProject}))
}

func assignmentEvents(fn func(context.Context, client.Object) []AssignmentRequest) handler.TypedEventHandler[client.Object, AssignmentRequest] {
	enqueue := func(ctx context.Context, object client.Object, queue workqueue.TypedRateLimitingInterface[AssignmentRequest]) {
		for _, request := range fn(ctx, object) {
			queue.Add(request)
		}
	}
	return handler.TypedFuncs[client.Object, AssignmentRequest]{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[AssignmentRequest]) {
			enqueue(ctx, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[AssignmentRequest]) {
			enqueue(ctx, e.ObjectNew, q)
		},
		DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[AssignmentRequest]) {
			enqueue(ctx, e.Object, q)
		},
		GenericFunc: func(ctx context.Context, e event.TypedGenericEvent[client.Object], q workqueue.TypedRateLimitingInterface[AssignmentRequest]) {
			enqueue(ctx, e.Object, q)
		},
	}
}

// AssignmentStatus reports, for one assignment, whether its spec is valid
// against its offering (Accepted), whether it contributes no access
// (Revoked), and whether every engaged project it applies to holds the class
// and profile copies it grants (Published). Unreadable evidence is Unknown.
type AssignmentStatus struct {
	Projects        ProjectLookup
	Provider        client.Client
	ProviderProject controller.ProjectIdentity
}

func (r AssignmentStatus) Reconcile(ctx context.Context, request AssignmentRequest) (reconcile.Result, error) {
	if r.Projects == nil || r.Provider == nil || !r.ProviderProject.Valid() {
		return reconcile.Result{}, manager.ErrEventWiringUnavailable
	}
	if request.Fanout {
		var assignments providerv1.MachineOfferingAssignmentList
		if err := r.Provider.List(ctx, &assignments); err != nil {
			return reconcile.Result{}, err
		}
		var failed error
		for index := range assignments.Items {
			if request.Offering == "" || assignments.Items[index].Spec.MachineOfferingRef.Name == request.Offering {
				_, err := r.Reconcile(ctx, AssignmentRequest{ClusterName: request.ClusterName, Name: assignments.Items[index].Name})
				failed = errors.Join(failed, err)
			}
		}
		return reconcile.Result{}, failed
	}
	assignment := &providerv1.MachineOfferingAssignment{}
	if err := r.Provider.Get(ctx, client.ObjectKey{Name: request.Name}, assignment); apierrors.IsNotFound(err) {
		return reconcile.Result{}, nil
	} else if err != nil {
		return reconcile.Result{}, err
	}
	status, err := r.evaluate(ctx, assignment)
	if assignmentStatusEqual(assignment.Status, status) {
		return reconcile.Result{}, err
	}
	assignment.Status = status
	return reconcile.Result{}, errors.Join(err, r.Provider.Status().Update(ctx, assignment))
}

func (r AssignmentStatus) evaluate(ctx context.Context, assignment *providerv1.MachineOfferingAssignment) (providerv1.MachineOfferingAssignmentStatus, error) {
	status := providerv1.MachineOfferingAssignmentStatus{ObservedGeneration: assignment.Generation, Conditions: append([]metav1.Condition(nil), assignment.Status.Conditions...)}
	set := func(kind string, value metav1.ConditionStatus, reason, message string) {
		apiMeta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: kind, Status: value, ObservedGeneration: assignment.Generation, Reason: reason, Message: message})
	}
	offered := &providerv1.MachineOffering{}
	if err := r.Provider.Get(ctx, client.ObjectKey{Name: assignment.Spec.MachineOfferingRef.Name}, offered); apierrors.IsNotFound(err) {
		offered = nil
	} else if err != nil {
		message := "The offering could not be read: " + err.Error()
		set(providerv1.ConditionAccepted, metav1.ConditionUnknown, "OfferingUnreadable", message)
		set(providerv1.ConditionRevoked, metav1.ConditionUnknown, "OfferingUnreadable", message)
		set(providerv1.ConditionPublished, metav1.ConditionUnknown, "OfferingUnreadable", message)
		status.Delivery = assignment.Status.Delivery
		return status, err
	}

	switch missing := unofferedProfiles(offered, assignment); {
	case offered == nil:
		set(providerv1.ConditionAccepted, metav1.ConditionFalse, "OfferingNotFound", fmt.Sprintf("The provider has no MachineOffering %q.", assignment.Spec.MachineOfferingRef.Name))
	case assignment.Mode() != providerv1.ProfilesAllSupported && assignment.Mode() != providerv1.ProfilesSelected:
		set(providerv1.ConditionAccepted, metav1.ConditionFalse, "InvalidMode", "The profile mode is neither AllSupported nor Selected.")
	case len(missing) > 0:
		set(providerv1.ConditionAccepted, metav1.ConditionFalse, "ProfileNotOffered", "The offering does not support: "+strings.Join(missing, ", ")+". Those profiles grant nothing.")
	default:
		set(providerv1.ConditionAccepted, metav1.ConditionTrue, "Valid", "The assignment is valid against its offering.")
	}

	contribution := offering.Contribution(offered, assignment)
	revoked := true
	switch {
	case assignment.Spec.State == providerv1.AssignmentSuspended:
		set(providerv1.ConditionRevoked, metav1.ConditionTrue, "Suspended", "The assignment is suspended and grants no new acquisition. Existing allocations are unaffected.")
	case offered == nil:
		set(providerv1.ConditionRevoked, metav1.ConditionTrue, "OfferingNotFound", "The offering does not exist, so the assignment grants nothing.")
	case contribution.Empty():
		set(providerv1.ConditionRevoked, metav1.ConditionTrue, "NoPermittedProfiles", "No profile the assignment names is supported by the offering.")
	default:
		revoked = false
		set(providerv1.ConditionRevoked, metav1.ConditionFalse, "Active", "The assignment grants acquisition to its audience.")
	}

	var audience []*manager.ProjectRuntime
	for _, runtime := range r.Projects.List() {
		if runtime != nil && !isProvider(r.ProviderProject, runtime.Binding.ClusterName, runtime.Binding.Project) && assignment.AppliesTo(string(runtime.Binding.ClusterName)) {
			audience = append(audience, runtime)
		}
	}
	delivery := &providerv1.DeliveryCounts{EligibleProjects: int32(len(audience))}
	status.Delivery = delivery
	switch {
	case revoked:
		set(providerv1.ConditionPublished, metav1.ConditionFalse, "Revoked", "The assignment contributes no access, so it publishes nothing.")
		return status, nil
	case len(audience) == 0:
		set(providerv1.ConditionPublished, metav1.ConditionFalse, providerv1.ReasonNoEligibleProjects, "No engaged consumer project is in the assignment's audience.")
		return status, nil
	}
	var unknown, conflicted, pending []string
	var retry error
	for _, runtime := range audience {
		result, err := delivered(ctx, r.Provider, r.ProviderProject, runtime, offered, contribution)
		name := string(runtime.Binding.ClusterName)
		switch {
		case err != nil:
			unknown = append(unknown, name)
			retry = errors.Join(retry, err)
		case result == deliveryConflict:
			conflicted = append(conflicted, name)
		case result == deliveryPending:
			pending = append(pending, name)
		default:
			delivery.PublishedProjects++
		}
	}
	switch {
	case len(conflicted) > 0:
		set(providerv1.ConditionPublished, metav1.ConditionFalse, "PublicationConflict", "A project object the publisher does not own holds a published name in: "+strings.Join(conflicted, ", ")+".")
	case len(unknown) > 0:
		set(providerv1.ConditionPublished, metav1.ConditionUnknown, "DeliveryUnknown", "The catalog could not be read in: "+strings.Join(unknown, ", ")+".")
	case len(pending) > 0:
		set(providerv1.ConditionPublished, metav1.ConditionFalse, "PublicationPending", "The catalog is not yet published in: "+strings.Join(pending, ", ")+".")
	default:
		set(providerv1.ConditionPublished, metav1.ConditionTrue, "Published", "Every eligible project holds the granted class and profiles.")
	}
	return status, retry
}

type deliveryResult int

const (
	deliveryPublished deliveryResult = iota
	deliveryPending
	deliveryConflict
)

// delivered checks one consumer project's catalog for what a grant
// contributes: the offering's class, owned by the publisher for this
// offering incarnation, resolved and listing every contributed profile, and
// each contributed profile's protected copy.
func delivered(ctx context.Context, provider client.Client, providerProject controller.ProjectIdentity, runtime *manager.ProjectRuntime, offered *providerv1.MachineOffering, contribution offering.Grant) (deliveryResult, error) {
	if runtime == nil || runtime.Binding.Client == nil || runtime.Verifier == nil {
		return deliveryPending, manager.ErrEventWiringUnavailable
	}
	if err := runtime.Verifier.VerifyProject(ctx, runtime.Binding.Project); err != nil {
		return deliveryPending, err
	}
	consumer := runtime.Binding.Client
	class := &fleetv1.MachineClass{}
	if err := consumer.Get(ctx, client.ObjectKey{Name: offered.Name}, class); apierrors.IsNotFound(err) {
		return deliveryPending, nil
	} else if err != nil {
		return deliveryPending, err
	}
	if !ownedCopy(class, providerProject, offered) {
		return deliveryConflict, nil
	}
	if !sourceResolved(class) || (contribution.Custom && !class.Status.ResolvedClass.ProfilePolicy.CustomProfiles.Enabled) {
		return deliveryPending, nil
	}
	resolved := class.Status.ResolvedClass
	revision, err := publicationRevision(providerProject, offered, *resolved)
	if err != nil {
		return deliveryPending, err
	}
	if revision != class.Status.EvaluatedRevision || !reflect.DeepEqual(resolved.Access, offered.Spec.Access) {
		return deliveryPending, nil
	}
	listed := map[string]bool{}
	for _, profile := range class.Status.ResolvedClass.ProfilePolicy.AllowedProfiles {
		listed[profile.Name] = true
	}
	result := deliveryPublished
	for _, name := range contribution.ProfileNames() {
		source := &fleetv1.MachineProfile{}
		if err := provider.Get(ctx, client.ObjectKey{Name: name}, source); apierrors.IsNotFound(err) {
			result = max(result, deliveryPending)
			continue
		} else if err != nil {
			return deliveryPending, err
		}
		local := &fleetv1.MachineProfile{}
		if err := consumer.Get(ctx, client.ObjectKey{Name: name}, local); apierrors.IsNotFound(err) {
			result = max(result, deliveryPending)
			continue
		} else if err != nil {
			return deliveryPending, err
		}
		switch {
		case !ownedCopy(local, providerProject, source):
			result = deliveryConflict
		case !profilePublished(local) || !listed[name]:
			result = max(result, deliveryPending)
		}
	}
	return result, nil
}

// unofferedProfiles lists a Selected assignment's profiles the offering
// does not support.
func unofferedProfiles(offered *providerv1.MachineOffering, assignment *providerv1.MachineOfferingAssignment) []string {
	if offered == nil || assignment.Mode() != providerv1.ProfilesSelected || assignment.Spec.Profiles == nil {
		return nil
	}
	var missing []string
	for _, profile := range assignment.Spec.Profiles.AllowedProfiles {
		if !offered.AllowsProfile(profile.Name) {
			missing = append(missing, profile.Name)
		}
	}
	return missing
}

func assignmentStatusEqual(left, right providerv1.MachineOfferingAssignmentStatus) bool {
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
