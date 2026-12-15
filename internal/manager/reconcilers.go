package manager

import (
	"context"
	"errors"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.datum.net/fleet/internal/controller"
)

var ErrEventWiringUnavailable = errors.New("required event-driven integration is unavailable")

// Outcome makes retry authority explicit. Waiting for a dependency event is not
// an error and never schedules a time-based reconcile. The one time-based
// reconcile is RequeueAfter, for a status that goes stale with the clock and
// that no event announces: a read that stops being current. requeue.go is
// the only place the delay reaches a reconcile result.
type Outcome struct {
	RetryError   error
	RequeueAfter time.Duration
}

type InProgressError struct {
	Reason string
}

func (e InProgressError) Error() string { return e.Reason }

func inProgress(err error) bool {
	switch e := err.(type) {
	case InProgressError:
		return true
	case interface{ Unwrap() []error }:
		errs := e.Unwrap()
		for _, each := range errs {
			if !inProgress(each) {
				return false
			}
		}
		return len(errs) > 0
	case interface{ Unwrap() error }:
		return inProgress(e.Unwrap())
	}
	return false
}

func settle(ctx context.Context, err error) (reconcile.Result, error) {
	if err == nil || !inProgress(err) {
		return reconcile.Result{}, err
	}
	log.FromContext(ctx).V(1).Info("retrying work that is still in progress", "reason", err.Error())
	return reconcile.Result{Requeue: true}, nil
}

type Handler interface {
	ReconcileEvent(context.Context, ProjectRequest) Outcome
}

type HandlerFunc func(context.Context, ProjectRequest) Outcome

func (f HandlerFunc) ReconcileEvent(ctx context.Context, request ProjectRequest) Outcome {
	return f(ctx, request)
}

type ProjectVerifier interface {
	VerifyProject(context.Context, controller.ProjectIdentity) error
}

type ProjectVerifierFunc func(context.Context, controller.ProjectIdentity) error

func (f ProjectVerifierFunc) VerifyProject(ctx context.Context, project controller.ProjectIdentity) error {
	return f(ctx, project)
}

type ProjectReconciler struct {
	Project  controller.ProjectIdentity
	Handler  Handler
	Verifier ProjectVerifier
}

func (r ProjectReconciler) Reconcile(ctx context.Context, request ProjectRequest) (reconcile.Result, error) {
	if !r.Project.Valid() || r.Handler == nil || r.Verifier == nil {
		return reconcile.Result{}, ErrEventWiringUnavailable
	}
	if !request.Valid() || !request.SameProject(r.Project.AuthorityID, r.Project.UID) {
		return reconcile.Result{}, nil
	}
	if err := r.Verifier.VerifyProject(ctx, r.Project); err != nil {
		return reconcile.Result{}, err
	}
	outcome := r.Handler.ReconcileEvent(ctx, request)
	result, err := settle(ctx, outcome.RetryError)
	if err == nil && !result.Requeue {
		result = requeueResult(result, outcome.RequeueAfter)
	}
	return result, err
}

// ClusterProjectReconciler reconciles a ProjectRequest only through the
// runtime engaged under its cluster name, and only when that runtime's
// identity matches the request. A request for a project that is not engaged,
// or whose cluster now holds another project lifetime, is dropped with no
// effect: no handler runs, no custody or status is written.
type ClusterProjectReconciler struct {
	Projects *Projects
	Owner    func(*ProjectRuntime) *LifecycleOwner
}

func (r ClusterProjectReconciler) Reconcile(ctx context.Context, request ProjectRequest) (reconcile.Result, error) {
	if r.Projects == nil || r.Owner == nil {
		return reconcile.Result{}, ErrEventWiringUnavailable
	}
	runtime := r.Projects.For(request)
	if runtime == nil || !runtime.acquire() {
		return reconcile.Result{}, nil
	}
	defer runtime.reconcileMu.RUnlock()
	return ProjectReconciler{Project: runtime.Binding.Project, Handler: r.Owner(runtime), Verifier: runtime.Verifier}.Reconcile(ctx, request)
}

// ClusterRouteReconciler resolves a dependency event through the engaged
// project's own mappers and reader.
type ClusterRouteReconciler struct {
	Projects *Projects
	Owner    func(*ProjectRuntime) *LifecycleOwner
}

func (r ClusterRouteReconciler) Reconcile(ctx context.Context, request RouteRequest) (reconcile.Result, error) {
	if r.Projects == nil || r.Owner == nil {
		return reconcile.Result{}, ErrEventWiringUnavailable
	}
	runtime := r.Projects.Get(request.ClusterName)
	if runtime == nil || !runtime.acquire() {
		return reconcile.Result{}, nil
	}
	defer runtime.reconcileMu.RUnlock()
	return RouteReconciler{Project: runtime.Binding.Project, Verifier: runtime.Verifier, Mappers: runtime.Mappers, Handler: r.Owner(runtime)}.Reconcile(ctx, request)
}
