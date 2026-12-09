package registration

import (
	"context"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/controller"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// tripwire is a project client that fails the test on any read or write, so
// a test can prove that a decision was reached before Devices, capacity or a
// SubjectAccessReview were touched.
func tripwire(t *testing.T, why string) client.Client {
	t.Helper()
	fail := func(operation string) error {
		t.Errorf("%s: project client %s was called", why, operation)
		return context.Canceled
	}
	return interceptor.NewClient(fake.NewClientBuilder().WithScheme(testScheme(t)).Build(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return fail("Get")
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return fail("List")
		},
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return fail("Create")
		},
	})
}

// tripwireAuthorize fails the test if a SubjectAccessReview is attempted.
func tripwireAuthorize(t *testing.T, why string) func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error {
	return func(_ context.Context, _ Project, _ authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
		t.Errorf("%s: SubjectAccessReview for %s was attempted", why, attributes.Resource)
		return context.Canceled
	}
}

// decisionPaths are the admission paths of registered capacity: a
// registration create, an update that tries to leave Disabled, the delete
// of Disabled capacity, and the projector's status write. All but the status
// write resolve the project; the status write must read nothing.
func decisionPaths(t *testing.T) map[string]admission.Request {
	t.Helper()
	_, device := fixture(t)
	removal := registrationRequest(t, device)
	removal.Operation, removal.OldObject, removal.Object = admissionv1.Delete, removal.Object, runtime.RawExtension{}
	status := capacityUpdate(t, device, "Disabled")
	status.SubResource, status.UserInfo.Username = "status", "capacity-projector"
	return map[string]admission.Request{
		"create":          registrationRequest(t, device),
		"enabling update": capacityUpdate(t, device, "Enabled"),
		"delete":          removal,
		"status":          status,
	}
}

// The provider-project check is the only gate on which project a request is
// judged in: Resolve, the webhook match conditions and the
// SubjectAccessReview all take the project from the request. A request
// routed through a project outside the configured scope must be denied
// before any of them run. The Resolve stub here behaves like the real one
// and resolves whatever name it is given, so no later check can mask a
// missing scope guard.
func TestOutOfScopeProjectIsDeniedBeforeAnyRead(t *testing.T) {
	for path, request := range decisionPaths(t) {
		t.Run(path, func(t *testing.T) {
			why := "out-of-scope project"
			handler := &Handler{Projects: []string{"provider"}, Resolve: func(_ context.Context, name string) (Project, error) {
				t.Errorf("%s: Resolve(%q) was called", why, name)
				return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: name, UID: types.UID("project-" + name)}, Client: tripwire(t, why)}, nil
			}, Authorize: tripwireAuthorize(t, why)}
			request.UserInfo.Extra = map[string]authenticationv1.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"consumer"}}
			response := handler.Handle(context.Background(), request)
			if response.Allowed || !strings.Contains(response.Result.Message, "outside the configured provider registration scope") {
				t.Fatalf("out-of-scope project: %+v", response.Result)
			}
		})
	}
}

// Resolve must return the project that was asked for. If it returns a
// different route, the request is denied before the returned project's
// client is used for a Device read or a SubjectAccessReview.
func TestResolvedRouteMismatchIsDenied(t *testing.T) {
	for path, request := range decisionPaths(t) {
		t.Run(path, func(t *testing.T) {
			why := "mismatched route"
			resolved := false
			handler := &Handler{Projects: []string{"provider"}, Projectors: []string{"capacity-projector"}, Resolve: func(context.Context, string) (Project, error) {
				resolved = true
				return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "elsewhere", UID: "project-elsewhere"}, Client: tripwire(t, why)}, nil
			}, Authorize: tripwireAuthorize(t, why)}
			response := handler.Handle(context.Background(), request)
			if request.SubResource == "status" {
				// The projector's status write is judged by its identity
				// alone: it resolves no project and reads nothing.
				if resolved || !response.Allowed {
					t.Fatalf("status write: resolved %v, %+v", resolved, response.Result)
				}
				return
			}
			if response.Allowed || response.Result.Message != "provider project lifetime is unavailable" {
				t.Fatalf("mismatched route: %+v", response.Result)
			}
		})
	}
}
