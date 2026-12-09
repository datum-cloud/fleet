package registration

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	milorequest "go.miloapis.com/milo/pkg/request"
	authentication "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/types"
	auditapi "k8s.io/apiserver/pkg/apis/audit"
	"k8s.io/apiserver/pkg/audit"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
)

func TestReviewBindConfirmation(t *testing.T) {
	for _, scenario := range []string{"live", "revoked membership", "impersonation", "no audit", "another original caller", "no route", "wrong extras", "other machine", "replaced machine", "replaced project", "dry run", "no caller"} {
		t.Run(scenario, func(t *testing.T) {
			project := controller.ProjectIdentity{AuthorityID: "control", RouteName: "trial", UID: "project"}
			decision := MachineCreateDecision{Consumer: project, MachineUID: "machine-uid", Namespace: "tenant", Name: "server", Creator: metal.MachineCreator{UID: "caller-uid", Username: "customer"}}
			handler := Handler{Projects: []string{"provider"}, Resolve: func(context.Context, string) (Project, error) { return Project{Identity: project}, nil }}
			req := httptest.NewRequest("POST", "/apis/metal.datumapis.com/v1alpha1/namespaces/tenant/machines/server/bind", nil)
			ctx := audit.WithAuditContext(req.Context())
			current := &user.DefaultInfo{Name: "customer", UID: "caller-uid", Groups: []string{"current"}, Extra: map[string][]string{iam.ParentNameExtraKey: {"trial"}, iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}}}
			original := *current
			info := &apirequest.RequestInfo{IsResourceRequest: true, Verb: "create", APIGroup: metal.GroupVersion.Group, APIVersion: metal.GroupVersion.Version, Resource: "machines", Subresource: "bind", Name: "server", Namespace: "tenant"}
			requestedUID := types.UID("machine-uid")
			switch scenario {
			case "another original caller":
				original.Name = "manager"
			case "other machine":
				info.Name = "different"
			case "wrong extras":
				current.Extra[iam.ParentNameExtraKey] = []string{"another"}
			case "replaced machine":
				requestedUID = "replacement"
			case "replaced project":
				project.UID = "replacement"
			case "dry run":
				req.URL.RawQuery = "dryRun=All"
			case "revoked membership":
				current.Groups = nil
			}
			if scenario != "no audit" {
				if err := audit.AuditContextFrom(ctx).Init(audit.RequestAuditConfig{Level: auditapi.LevelMetadata}, nil); err != nil {
					t.Fatal(err)
				}
				audit.LogRequestMetadata(ctx, req, time.Now(), &authorizer.AttributesRecord{User: &original})
			}
			if scenario == "impersonation" {
				audit.LogImpersonatedUser(ctx, current, "")
			}
			if scenario != "no route" {
				ctx = milorequest.WithProject(ctx, "trial")
			}
			if scenario != "no caller" {
				ctx = apirequest.WithUser(ctx, current)
			}
			ctx = apirequest.WithRequestInfo(ctx, info)
			called := false
			err := handler.ReviewBindConfirmation(req.WithContext(ctx), requestedUID, decision, func(_ context.Context, actor authentication.UserInfo) error {
				called = true
				if !slices.Contains(actor.Groups, "current") {
					return errors.New("permission no longer granted")
				}
				return nil
			})
			if (err == nil) != (scenario == "live") || called != (scenario == "live" || scenario == "revoked membership") {
				t.Fatalf("review called=%v, err=%v", called, err)
			}
		})
	}
}
