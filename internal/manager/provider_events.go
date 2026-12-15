package manager

import (
	"context"
	"errors"
	"fmt"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
)

// ProviderEventRequest retains the exact provider MachineCapacity lifetime so a
// provider-side availability transition can wake consumer Machines without a
// polling resync.
type ProviderEventRequest struct {
	ClusterName multicluster.ClusterName
	AuthorityID string
	ProjectUID  types.UID
	Namespace   string
	Name        string
	UID         types.UID
}

func (r ProviderEventRequest) Cluster() multicluster.ClusterName { return r.ClusterName }

func (r ProviderEventRequest) WithCluster(name multicluster.ClusterName) ProviderEventRequest {
	r.ClusterName = name
	return r
}

func (r ProviderEventRequest) String() string {
	return fmt.Sprintf("provider://%s/%s/%s/%s", r.ProjectUID, r.Namespace, r.Name, r.UID)
}

// valid accepts namespaced and cluster-scoped provider objects alike.
func (r ProviderEventRequest) valid() bool {
	return r.AuthorityID != "" && r.ProjectUID != "" && r.Name != "" && r.UID != ""
}

// ProviderEventHandler is the event handler that wakes a consumer's Machines
// when a provider-project object changes, for wiring a controller to the
// provider cluster's cache.
func ProviderEventHandler(project controller.ProjectIdentity) handler.TypedEventHandler[client.Object, ProviderEventRequest] {
	return typedProviderEventMap(project)
}

func typedProviderEventMap(project controller.ProjectIdentity) handler.TypedEventHandler[client.Object, ProviderEventRequest] {
	mapObject := func(object client.Object) []ProviderEventRequest {
		if object == nil || !project.Valid() || object.GetName() == "" || object.GetUID() == "" {
			return nil
		}
		return []ProviderEventRequest{{AuthorityID: project.AuthorityID, ProjectUID: project.UID, Namespace: object.GetNamespace(), Name: object.GetName(), UID: object.GetUID()}}
	}
	enqueue := func(requests []ProviderEventRequest, queue workqueue.TypedRateLimitingInterface[ProviderEventRequest]) {
		for _, request := range requests {
			queue.Add(request)
		}
	}
	return handler.TypedFuncs[client.Object, ProviderEventRequest]{
		CreateFunc: func(_ context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[ProviderEventRequest]) {
			enqueue(mapObject(e.Object), q)
		},
		UpdateFunc: func(_ context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[ProviderEventRequest]) {
			seen := map[ProviderEventRequest]struct{}{}
			for _, request := range append(mapObject(e.ObjectOld), mapObject(e.ObjectNew)...) {
				seen[request] = struct{}{}
			}
			for request := range seen {
				q.Add(request)
			}
		},
		DeleteFunc: func(_ context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[ProviderEventRequest]) {
			enqueue(mapObject(e.Object), q)
		},
		GenericFunc: func(_ context.Context, e event.TypedGenericEvent[client.Object], q workqueue.TypedRateLimitingInterface[ProviderEventRequest]) {
			enqueue(mapObject(e.Object), q)
		},
	}
}

type ProviderEventReconciler struct {
	// ConsumerCluster is the engaged consumer project cluster stamped on the
	// requests this reconciler produces.
	ConsumerCluster  multicluster.ClusterName
	Consumer         controller.ProjectIdentity
	Provider         controller.ProjectIdentity
	ConsumerVerifier ProjectVerifier
	ProviderVerifier ProjectVerifier
	Reader           client.Reader
	Handler          Handler
	// Installation handles each of the consumer's Installations after its
	// Machines. Nil wakes none.
	Installation Handler
	// Session handles each of the consumer's MachineManagementSessions
	// after its Installations. Nil wakes none.
	Session Handler
}

func (r ProviderEventReconciler) Reconcile(ctx context.Context, request ProviderEventRequest) (reconcile.Result, error) {
	if !request.valid() || request.AuthorityID != r.Provider.AuthorityID || request.ProjectUID != r.Provider.UID {
		return reconcile.Result{}, nil
	}
	if r.Reader == nil || r.Handler == nil || r.ConsumerVerifier == nil || r.ProviderVerifier == nil || !r.Consumer.Valid() || !r.Provider.Valid() {
		return reconcile.Result{}, ErrEventWiringUnavailable
	}
	if err := r.ConsumerVerifier.VerifyProject(ctx, r.Consumer); err != nil {
		return reconcile.Result{}, err
	}
	if err := r.ProviderVerifier.VerifyProject(ctx, r.Provider); err != nil {
		return reconcile.Result{}, err
	}
	var machines fleetv1.MachineList
	if err := r.Reader.List(ctx, &machines); err != nil {
		return reconcile.Result{}, err
	}
	var retryErrors []error
	for i := range machines.Items {
		if err := ctx.Err(); err != nil {
			retryErrors = append(retryErrors, err)
			break
		}
		machine := &machines.Items[i]
		if machine.UID == "" {
			continue
		}
		outcome := r.Handler.ReconcileEvent(ctx, ProjectRequest{ClusterName: r.ConsumerCluster, AuthorityID: r.Consumer.AuthorityID, ProjectUID: r.Consumer.UID, Namespace: machine.Namespace, Name: machine.Name, UID: machine.UID})
		if outcome.RetryError != nil {
			retryErrors = append(retryErrors, outcome.RetryError)
		}
	}
	if r.Installation != nil {
		retryErrors = append(retryErrors, r.wakeInstallations(ctx)...)
	}
	if r.Session != nil {
		retryErrors = append(retryErrors, r.wakeSessions(ctx)...)
	}
	return reconcile.Result{}, errors.Join(retryErrors...)
}

// wakeInstallations hands each of the consumer's Installations to its
// handler. One that cannot be reported does not hold back the others.
func (r ProviderEventReconciler) wakeInstallations(ctx context.Context) []error {
	// An installation's result arrives as a provider event: the operation
	// and the custody that names it change in the provider project.
	var installations fleetv1.InstallationList
	if err := r.Reader.List(ctx, &installations); err != nil {
		return []error{err}
	}
	var retryErrors []error
	for i := range installations.Items {
		installation := &installations.Items[i]
		if installation.UID == "" {
			continue
		}
		// One Installation that cannot be reported does not hold back the
		// others.
		outcome := r.Installation.ReconcileEvent(ctx, ProjectRequest{ClusterName: r.ConsumerCluster, AuthorityID: r.Consumer.AuthorityID, ProjectUID: r.Consumer.UID, Namespace: installation.Namespace, Name: installation.Name, UID: installation.UID})
		if outcome.RetryError != nil {
			retryErrors = append(retryErrors, outcome.RetryError)
		}
	}
	return retryErrors
}

// wakeSessions hands each of the consumer's MachineManagementSessions to
// its handler: a session's operation changes only in the provider project.
func (r ProviderEventReconciler) wakeSessions(ctx context.Context) []error {
	var sessions fleetv1.MachineManagementSessionList
	if err := r.Reader.List(ctx, &sessions); apiMeta.IsNoMatchError(err) {
		return nil
	} else if err != nil {
		return []error{err}
	}
	var retryErrors []error
	for i := range sessions.Items {
		session := &sessions.Items[i]
		if session.UID == "" {
			continue
		}
		outcome := r.Session.ReconcileEvent(ctx, ProjectRequest{ClusterName: r.ConsumerCluster, AuthorityID: r.Consumer.AuthorityID, ProjectUID: r.Consumer.UID, Namespace: session.Namespace, Name: session.Name, UID: session.UID})
		if outcome.RetryError != nil {
			retryErrors = append(retryErrors, outcome.RetryError)
		}
	}
	return retryErrors
}

// providerEventKey marks the context of a wake that a provider event fanned
// out, so tests can tell it from a project's own replay.
type providerEventKey struct{}

// fromProviderEvent reports whether ctx is a provider-event fan-out.
func fromProviderEvent(ctx context.Context) bool {
	marked, _ := ctx.Value(providerEventKey{}).(bool)
	return marked
}

// ClusterProviderEventReconciler wakes the Machines of every engaged
// consumer project on a provider event, each through its own runtime. The
// provider project is never woken as a consumer: it is not served. A project
// that is not engaged when the event arrives replays its Machines when it
// engages. One project's failure does not stop the others; the event is
// retried with every error.
type ClusterProviderEventReconciler struct {
	Projects         *Projects
	Provider         controller.ProjectIdentity
	ProviderVerifier ProjectVerifier
}

func (r ClusterProviderEventReconciler) Reconcile(ctx context.Context, request ProviderEventRequest) (reconcile.Result, error) {
	if r.Projects == nil {
		return reconcile.Result{}, ErrEventWiringUnavailable
	}
	ctx = context.WithValue(ctx, providerEventKey{}, true)
	var failed error
	for _, runtime := range r.Projects.List() {
		if runtime == nil || string(runtime.Binding.ClusterName) == r.Provider.RouteName || runtime.Binding.Project.SameLifetime(r.Provider) {
			continue
		}
		failed = errors.Join(failed, r.wake(ctx, runtime, request))
	}
	return settle(ctx, failed)
}

// wake runs one engaged project's fan-out while holding its reconcile lease,
// so departure and re-engagement drain it. A project that is departing is
// skipped: it replays its Machines when it engages again.
func (r ClusterProviderEventReconciler) wake(ctx context.Context, runtime *ProjectRuntime, request ProviderEventRequest) error {
	if !runtime.acquire() {
		return nil
	}
	defer runtime.reconcileMu.RUnlock()
	_, err := ProviderEventReconciler{ConsumerCluster: runtime.Binding.ClusterName, Consumer: runtime.Binding.Project, Provider: r.Provider, ConsumerVerifier: runtime.Verifier, ProviderVerifier: r.ProviderVerifier, Reader: runtime.Reader, Handler: runtime.Machine, Installation: runtime.Installation, Session: runtime.Session}.Reconcile(ctx, request)
	return err
}
