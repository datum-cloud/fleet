package manager

import (
	"context"
	"testing"
	"time"

	"go.datum.net/fleet/internal/controller"
	"k8s.io/apimachinery/pkg/types"
)

type verified struct{}

func (verified) VerifyProject(context.Context, controller.ProjectIdentity) error { return nil }

// TestAHandlersRequeueDelayReachesTheReconcileResult carries a delay a
// handler asks for, the shortest one when several ask, through a chain, the
// lifecycle owner and the project reconciler, which is how a status that goes
// stale with the clock is looked at again.
func TestAHandlersRequeueDelayReachesTheReconcileResult(t *testing.T) {
	after := func(d time.Duration) Handler {
		return HandlerFunc(func(context.Context, ProjectRequest) Outcome { return Outcome{RequeueAfter: d} })
	}
	project := controller.ProjectIdentity{AuthorityID: "authority-example", RouteName: "project-a", UID: types.UID("project-a-uid")}
	request := ProjectRequest{AuthorityID: project.AuthorityID, ProjectUID: project.UID, Namespace: "default", Name: "node7", UID: "machine-uid"}
	owner := NewLifecycleOwner(after(0), Chain(after(0), after(9*time.Minute), after(4*time.Minute)))
	result, err := ProjectReconciler{Project: project, Handler: owner, Verifier: verified{}}.Reconcile(context.Background(), request)
	if err != nil || result.RequeueAfter != 4*time.Minute || result.Requeue {
		t.Fatalf("result = %+v, %v", result, err)
	}
	owner = NewLifecycleOwner(after(2*time.Minute), after(0))
	if result, err = (ProjectReconciler{Project: project, Handler: owner, Verifier: verified{}}).Reconcile(context.Background(), request); err != nil || result.RequeueAfter != 2*time.Minute {
		t.Fatalf("a coordinator's delay = %+v, %v", result, err)
	}
	if got := soonest(0, 0); got != 0 {
		t.Fatalf("no delay = %s", got)
	}
}
