package registration

import (
	"context"
	"errors"
	"net/http"
	"slices"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	milorequest "go.miloapis.com/milo/pkg/request"
	authentication "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/types"
	auditapi "k8s.io/apiserver/pkg/apis/audit"
	"k8s.io/apiserver/pkg/audit"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
)

// ReviewBindConfirmation consumes the original in-process Milo request, after
// authentication, routing and authorization. decision must come from protected
// storage, requestedUID from the customer's confirmation. review is a synchronous
// read-only verifier, not a place to retain identity or start an operation.
func (handler *Handler) ReviewBindConfirmation(req *http.Request, requestedUID types.UID, decision MachineCreateDecision, review func(context.Context, authentication.UserInfo) error) error {
	if req == nil || req.URL == nil || req.Method != http.MethodPost || req.URL.RawQuery != "" || review == nil || requestedUID == "" || requestedUID != decision.MachineUID || !decision.Consumer.Valid() || decision.Namespace == "" || decision.Name == "" {
		return errors.New("named non-dry-run confirmation of the exact Machine UID is required")
	}
	ctx := req.Context()
	info, ok := apirequest.RequestInfoFrom(ctx)
	if !ok || info == nil || !info.IsResourceRequest || info.Verb != "create" || info.APIGroup != metal.GroupVersion.Group || info.APIVersion != metal.GroupVersion.Version || info.Resource != "machines" || info.Subresource != "bind" || info.Namespace != decision.Namespace || info.Name != decision.Name {
		return errors.New("request does not confirm this Machine")
	}
	routed, ok := milorequest.ProjectID(ctx)
	if !ok || routed != decision.Consumer.RouteName || handler.Resolve == nil || len(handler.Projects) == 0 || slices.Contains(handler.Projects, routed) {
		return errors.New("consumer project route is required")
	}
	principal, ok := apirequest.UserFrom(ctx)
	evidence := audit.AuditContextFrom(ctx)
	if !ok || principal == nil || principal.GetName() == "" || principal.GetUID() == "" || evidence == nil || evidence.GetEventLevel().Less(auditapi.LevelMetadata) || evidence.GetEventImpersonatedUser() != nil {
		return errors.New("direct authenticated caller evidence is required")
	}
	original := evidence.GetEventUser()
	if original.Username != principal.GetName() || original.UID != principal.GetUID() || original.Username != decision.Creator.Username || original.UID != decision.Creator.UID {
		return errors.New("confirmation is not from the authenticated Machine creator")
	}
	actor := authentication.UserInfo{Username: principal.GetName(), UID: principal.GetUID(), Groups: slices.Clone(principal.GetGroups()), Extra: map[string]authentication.ExtraValue{}}
	for key, values := range principal.GetExtra() {
		actor.Extra[key] = slices.Clone(values)
	}
	if route, err := projectName(actor); err != nil || route != routed {
		return errors.New("authenticated project extras disagree with routing")
	}
	project, err := handler.Resolve(ctx, routed)
	if err != nil || project.Identity != decision.Consumer {
		return errors.New("confirmed consumer project lifetime is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return review(ctx, actor)
}
