package sessionwork

import (
	"context"
	"net/http"
	"net/http/httptest"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/redfishview"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// WithoutRelay runs one customer request on a session's own Redfish view
// and worker, with no relay or gateway between them.
type WithoutRelay struct {
	Session Session
	Request func() *http.Request
	Status  int
}

func (w *WithoutRelay) Check(ctx context.Context, work *site.Work) *custody.Refusal {
	return w.Session.Check(ctx, work)
}

func (w *WithoutRelay) Run(ctx context.Context, work *site.Work) (any, error) {
	connection, _ := w.Session.adapt(work.Connection)
	run := &run{kind: w.Session, work: work, current: connection, serving: ctx}
	defer run.close()
	view := &redfishview.Handler{Connection: run, Profile: redfishview.ProfileBoot, Capabilities: connection.Capabilities(), Step: run.step, SessionID: sessionID()}
	reply := httptest.NewRecorder()
	view.ServeHTTP(reply, w.Request())
	w.Status = reply.Code
	return ops.SessionEvidence{}, nil
}
