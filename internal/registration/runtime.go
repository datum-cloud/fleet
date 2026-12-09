package registration

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/projectdiscovery"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NewHandler wires the handler to Milo. The root client resolves Project
// lifetimes; the template is re-addressed to each provider project's control
// plane for uncached Device and capacity reads and SubjectAccessReviews.
func NewHandler(authority string, projects []string, root client.Client, template *rest.Config, scheme *runtime.Scheme) *Handler {
	return &Handler{Projects: projects, Resolve: func(ctx context.Context, name string) (Project, error) {
		identity, err := manager.ResolveProjectIdentity(ctx, root, authority, name)
		if err != nil {
			return Project{}, err
		}
		config, err := projectdiscovery.ProjectRESTConfig(template, name)
		if err != nil {
			return Project{}, err
		}
		api, err := client.New(config, client.Options{Scheme: scheme})
		return Project{Identity: identity, Client: api}, err
	}, Authorize: Authorize}
}

// ErrAuthorizationUnavailable means a SubjectAccessReview could not be made,
// so nothing is known about the caller's permission.
var ErrAuthorizationUnavailable = errors.New("current registration authorization is unavailable")

// Authorize evaluates the caller's own permission with a SubjectAccessReview
// carrying the caller's username, UID when present, groups and extras. The
// caller supplies every resource attribute, including the API version and
// namespace. The service's credentials evaluate the review; they never stand
// in for the caller.
func Authorize(ctx context.Context, project Project, actor authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
	extra := map[string]authorizationv1.ExtraValue{}
	for key, values := range actor.Extra {
		extra[key] = authorizationv1.ExtraValue(append([]string(nil), values...))
	}
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: actor.Username, UID: actor.UID, Groups: append([]string(nil), actor.Groups...), Extra: extra, ResourceAttributes: &attributes}}
	if err := project.Client.Create(ctx, review); err != nil {
		return ErrAuthorizationUnavailable
	}
	denied := fmt.Errorf("current %s permission on %s is required", attributes.Verb, attributes.Resource)
	switch {
	case review.Status.Denied:
		return denied
	case review.Status.EvaluationError != "":
		// The authorizer could not finish, so the answer says nothing about
		// the caller. It refuses all the same.
		return ErrAuthorizationUnavailable
	case !review.Status.Allowed:
		return denied
	}
	return nil
}

// inventoryAccess is the attributes registration reviews: a verb on a kind
// in the inventory namespace.
func inventoryAccess(verb string, version schema.GroupVersion, resource, name string) authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Verb: verb, Group: version.Group, Version: version.Version, Resource: resource, Namespace: InventoryNamespace, Name: name}
}

// Review reports whether the caller may do what the attributes describe in
// the named provider project. It implements creatorwebhook.Reviewer with the
// service's project client. An error means the review could not be made.
func (handler *Handler) Review(ctx context.Context, name string, actor authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) (bool, error) {
	if !slices.Contains(handler.Projects, name) {
		return false, errors.New("the project is outside the provider scope")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return false, errors.New("provider project lifetime is unavailable")
	}
	switch err := handler.Authorize(ctx, project, actor, attributes); {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrAuthorizationUnavailable):
		return false, err
	default:
		return false, nil
	}
}
