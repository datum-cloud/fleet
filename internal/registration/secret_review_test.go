package registration

import (
	"context"
	"errors"
	"testing"

	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody/creatorwebhook"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ creatorwebhook.Reviewer = (*Handler)(nil)

// TestReviewForTheCreatorWebhook: the reviewer the creator webhook uses
// passes the attributes through unchanged, answers a denial as not allowed,
// and reports every review it could not make as an error.
func TestReviewForTheCreatorWebhook(t *testing.T) {
	inScope := Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "provider", UID: "project-1"}}
	attributes := creatorwebhook.SecretRead("default")
	actor := authenticationv1.UserInfo{Username: "staff-example", UID: "staff-example-uid", Groups: []string{"fleet-install-operators"}}
	handler := func(resolve func(context.Context, string) (Project, error), authorize func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error) *Handler {
		return &Handler{Projects: []string{"provider"}, Resolve: resolve, Authorize: authorize}
	}
	resolved := func(context.Context, string) (Project, error) { return inScope, nil }

	t.Run("the attributes and caller reach the review unchanged", func(t *testing.T) {
		var got authorizationv1.ResourceAttributes
		var reviewed authenticationv1.UserInfo
		allowed, err := handler(resolved, func(_ context.Context, _ Project, who authenticationv1.UserInfo, what authorizationv1.ResourceAttributes) error {
			got, reviewed = what, who
			return nil
		}).Review(context.Background(), "provider", actor, attributes)
		if !allowed || err != nil || got != attributes || reviewed.Username != actor.Username || len(reviewed.Groups) != 1 {
			t.Fatalf("allowed = %v, err = %v, attributes = %+v, actor = %+v", allowed, err, got, reviewed)
		}
	})
	t.Run("a denial is not allowed and not an error", func(t *testing.T) {
		allowed, err := handler(resolved, func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error {
			return errors.New("current get permission on secrets is required")
		}).Review(context.Background(), "provider", actor, attributes)
		if allowed || err != nil {
			t.Fatalf("allowed = %v, err = %v", allowed, err)
		}
	})
	for name, test := range map[string]struct {
		project   string
		resolve   func(context.Context, string) (Project, error)
		authorize func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error
	}{
		"a project outside the scope": {"consumer", resolved, nil},
		"a project that does not resolve": {"provider", func(context.Context, string) (Project, error) {
			return Project{}, errors.New("deleting")
		}, nil},
		"a project that resolves to another route": {"provider", func(context.Context, string) (Project, error) {
			return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "elsewhere", UID: "project-2"}}, nil
		}, nil},
		"a review the API server did not answer": {"provider", resolved, func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error {
			return ErrAuthorizationUnavailable
		}},
	} {
		t.Run(name, func(t *testing.T) {
			authorize := test.authorize
			if authorize == nil {
				authorize = func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error {
					t.Error("a review was made")
					return nil
				}
			}
			if allowed, err := handler(test.resolve, authorize).Review(context.Background(), test.project, actor, attributes); allowed || err == nil {
				t.Fatalf("allowed = %v, err = %v", allowed, err)
			}
		})
	}
}

// TestAuthorizeSendsTheCallersAttributes: Authorize sends exactly the
// version, namespace and name its caller gives, and a review the API server
// refuses to evaluate is ErrAuthorizationUnavailable.
func TestAuthorizeSendsTheCallersAttributes(t *testing.T) {
	var sent *authorizationv1.SubjectAccessReview
	api := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, object client.Object, _ ...client.CreateOption) error {
		sent = object.(*authorizationv1.SubjectAccessReview).DeepCopy()
		object.(*authorizationv1.SubjectAccessReview).Status.Allowed = true
		return nil
	}}).Build()
	attributes := creatorwebhook.SecretRead("installs")
	actor := authenticationv1.UserInfo{Username: "staff-example", UID: "staff-example-uid", Groups: []string{"fleet-install-operators"}, Extra: map[string]authenticationv1.ExtraValue{"example": {"value"}}}
	if err := Authorize(context.Background(), Project{Client: api}, actor, attributes); err != nil {
		t.Fatal(err)
	}
	if *sent.Spec.ResourceAttributes != attributes || sent.Spec.User != actor.Username || sent.Spec.UID != actor.UID || len(sent.Spec.Groups) != 1 || sent.Spec.Extra["example"][0] != "value" {
		t.Fatalf("review = %+v", sent.Spec)
	}
	for name, status := range map[string]authorizationv1.SubjectAccessReviewStatus{
		"an evaluation error":              {EvaluationError: "webhook authorizer timed out"},
		"allowed with an evaluation error": {Allowed: true, EvaluationError: "one authorizer failed"},
		"denied with an evaluation error":  {Denied: true, EvaluationError: "one authorizer failed"},
		"not allowed":                      {},
	} {
		answered := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, object client.Object, _ ...client.CreateOption) error {
			object.(*authorizationv1.SubjectAccessReview).Status = status
			return nil
		}}).Build()
		err := Authorize(context.Background(), Project{Client: answered}, actor, attributes)
		unavailable := status.EvaluationError != "" && !status.Denied
		if err == nil || errors.Is(err, ErrAuthorizationUnavailable) != unavailable {
			t.Fatalf("%s: err = %v, want unavailable %v", name, err, unavailable)
		}
	}
	failing := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		return errors.New("connection refused")
	}}).Build()
	if err := Authorize(context.Background(), Project{Client: failing}, actor, attributes); !errors.Is(err, ErrAuthorizationUnavailable) {
		t.Fatalf("err = %v", err)
	}
}
