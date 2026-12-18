package registration

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody/creatorwebhook"
	"go.datum.net/fleet/internal/powerwebhook"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const cloudInitSecret = "edge-worker-cloud-init"

// installCreatorWebhook serves the production transport, with the creator
// webhook's reviewer backed by the registration handler, behind the packaged
// creator webhook configuration.
func (api *liveAPI) installCreatorWebhook(handler *Handler) {
	api.t.Helper()
	server := httptest.NewTLSServer(handler.Transport(&creatorwebhook.Handler{Projects: handler.Projects, Resources: creatorwebhook.Resources, Reviewer: handler}, &powerwebhook.Handler{}, nil))
	api.t.Cleanup(server.Close)
	data, err := os.ReadFile("../../config/components/device-operations/webhook.yaml")
	if err != nil {
		api.t.Fatal(err)
	}
	webhooks := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := yaml.UnmarshalStrict(data, webhooks); err != nil {
		api.t.Fatal(err)
	}
	webhooks.Webhooks = slices.DeleteFunc(webhooks.Webhooks, func(webhook admissionregistrationv1.ValidatingWebhook) bool {
		return !strings.HasSuffix(*webhook.ClientConfig.URL, creatorwebhook.Path)
	})
	if len(webhooks.Webhooks) != 1 {
		api.t.Fatalf("the packaged configuration must have one webhook that calls %s", creatorwebhook.Path)
	}
	url := server.URL + creatorwebhook.Path
	webhooks.Webhooks[0].ClientConfig = admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	if err := api.admin.Create(context.Background(), webhooks); err != nil {
		api.t.Fatal(err)
	}
	probe := api.actor("probe", "system:masters")
	api.eventually("creator webhook", func() bool {
		return apierrors.IsForbidden(probe.Create(context.Background(), staffInstallation(ops.Creator{Username: "forged"}, nil), client.DryRunAll))
	})
}

func (api *liveAPI) grant(name string, rule rbacv1.PolicyRule, subjects ...rbacv1.Subject) {
	api.t.Helper()
	ctx := context.Background()
	if err := api.admin.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Rules: []rbacv1.PolicyRule{rule}}); err != nil {
		api.t.Fatal(err)
	}
	if err := api.admin.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: subjects}); err != nil {
		api.t.Fatal(err)
	}
}

func staffInstallation(creator ops.Creator, ref *ops.BootstrapSecretReference) *ops.DeviceInstallation {
	return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: "server-example-install-", Namespace: "default"}, Spec: ops.DeviceInstallationSpec{
		OperationEnvelope:  ops.OperationEnvelope{Creator: creator, DeviceRef: ops.DeviceReference{Name: "server-example"}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "bring up edge worker"}}},
		Image:              ops.ImageInput{Name: "example-os", Digest: "sha256:" + strings.Repeat("a", 64), FirmwareModes: []string{"UEFI"}},
		BootstrapSecretRef: ref, BootInterface: "eno1", TargetDisks: []string{"serial:S5XXNA0R123456"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
	}}
}

// TestBootstrapSecretReviewAgainstAPIServer runs the creator webhook's
// project-wide Secret review against a real API server's RBAC authorizer:
// the packaged webhook, the production transport and the registration
// handler's reviewer. It shows the Kubernetes semantics of a review with no
// resource name. Milo's authorizer is not run here.
func TestBootstrapSecretReviewAgainstAPIServer(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	handler := &Handler{Projects: []string{"datum-cloud"}, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "datum-cloud", UID: "project-1"}, Client: api.admin}, nil
	}, Authorize: Authorize}
	user := func(name string) rbacv1.Subject {
		return rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "User", Name: name}
	}
	api.grant("installation-operator", rbacv1.PolicyRule{APIGroups: []string{ops.GroupVersion.Group}, Resources: []string{"deviceinstallations"}, Verbs: []string{"create"}}, rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "installers"})
	api.grant("secret-reader", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}, user("reader"), rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "fleet-install-operators"})
	api.grant("one-secret-reader", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{cloudInitSecret}, Verbs: []string{"get"}}, user("single"))
	api.installCreatorWebhook(handler)

	t.Run("the review semantics, without the webhook", func(t *testing.T) {
		project, err := handler.Resolve(ctx, "datum-cloud")
		if err != nil {
			t.Fatal(err)
		}
		for name, test := range map[string]struct {
			actor   authenticationv1.UserInfo
			secret  string
			allowed bool
		}{
			"a project-wide reader, every Secret": {authenticationv1.UserInfo{Username: "reader"}, "", true},
			"a one-Secret reader, every Secret":   {authenticationv1.UserInfo{Username: "single"}, "", false},
			// The grant a review by name would accept, and the reason the
			// webhook's review carries none.
			"a one-Secret reader, that Secret by name":   {authenticationv1.UserInfo{Username: "single"}, cloudInitSecret, true},
			"a reader through a group, every Secret":     {authenticationv1.UserInfo{Username: "member", Groups: []string{"fleet-install-operators"}}, "", true},
			"the same user without the group":            {authenticationv1.UserInfo{Username: "member"}, "", false},
			"a caller with no Secret read, every Secret": {authenticationv1.UserInfo{Username: "nobody"}, "", false},
		} {
			attributes := creatorwebhook.SecretRead("default")
			attributes.Name = test.secret
			err := Authorize(ctx, project, test.actor, attributes)
			if (err == nil) != test.allowed {
				t.Fatalf("%s: err = %v, want allowed %v", name, err, test.allowed)
			}
		}
	})

	operator := func(name string, groups ...string) client.Client {
		return api.actor(name, append([]string{"installers"}, groups...)...)
	}
	self := func(name string) ops.Creator { return ops.Creator{Username: name, UID: name + "-uid"} }
	named := &ops.BootstrapSecretReference{Name: cloudInitSecret}
	denied := fmt.Sprintf("the creator needs get on every Secret in namespace %q to name one on an installation; a grant on one Secret is not enough; ask for Secret read across the project", "default")

	t.Run("a project-wide Secret reader names a Secret", func(t *testing.T) {
		pinned := &ops.BootstrapSecretReference{Name: cloudInitSecret, Digest: "sha256:" + strings.Repeat("9", 64)}
		for _, ref := range []*ops.BootstrapSecretReference{named, pinned} {
			created := staffInstallation(self("reader"), ref)
			if err := operator("reader").Create(ctx, created); err != nil {
				t.Fatal(err)
			}
			stored := &ops.DeviceInstallation{}
			if err := api.admin.Get(ctx, client.ObjectKeyFromObject(created), stored); err != nil {
				t.Fatal(err)
			}
			if stored.Spec.BootstrapSecretRef == nil || *stored.Spec.BootstrapSecretRef != *ref {
				t.Fatalf("stored reference = %+v", stored.Spec.BootstrapSecretRef)
			}
		}
	})
	t.Run("a reader only through a group names a Secret", func(t *testing.T) {
		if err := operator("member", "fleet-install-operators").Create(ctx, staffInstallation(self("member"), named)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a reader of that one Secret, or of none, is refused", func(t *testing.T) {
		for _, name := range []string{"single", "nobody"} {
			for _, options := range [][]client.CreateOption{nil, {client.DryRunAll}} {
				err := operator(name).Create(ctx, staffInstallation(self(name), named), options...)
				if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), denied) {
					t.Fatalf("%s %v: %v", name, options, err)
				}
			}
		}
		list := &ops.DeviceInstallationList{}
		if err := api.admin.List(ctx, list, client.InNamespace("default")); err != nil {
			t.Fatal(err)
		}
		for _, item := range list.Items {
			if item.Spec.Creator.Username == "single" || item.Spec.Creator.Username == "nobody" {
				t.Fatalf("a refused installation was stored: %s", item.Name)
			}
		}
	})
	t.Run("a create without a Secret needs no Secret read", func(t *testing.T) {
		if err := operator("nobody").Create(ctx, staffInstallation(self("nobody"), nil)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a review that cannot be made refuses", func(t *testing.T) {
		resolve := handler.Resolve
		handler.Resolve = func(context.Context, string) (Project, error) {
			return Project{}, context.DeadlineExceeded
		}
		t.Cleanup(func() { handler.Resolve = resolve })
		err := operator("reader").Create(ctx, staffInstallation(self("reader"), named))
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), `the creator's permission to read Secrets in namespace "default" could not be checked; try again`) {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestBootstrapSecretRefSchema: the API server refuses a malformed name or
// pin, and keeps the reference immutable with the rest of the spec.
func TestBootstrapSecretRefSchema(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	creator := ops.Creator{Username: "admin"}
	for name, ref := range map[string]*ops.BootstrapSecretReference{
		"no name":                  {},
		"an uppercase name":        {Name: "Edge-Worker"},
		"a name with a slash":      {Name: "default/edge-worker"},
		"a name too long":          {Name: strings.Repeat("a", 254)},
		"an unprefixed digest":     {Name: cloudInitSecret, Digest: strings.Repeat("a", 64)},
		"an uppercase digest":      {Name: cloudInitSecret, Digest: "sha256:" + strings.Repeat("A", 64)},
		"a short digest":           {Name: cloudInitSecret, Digest: "sha256:" + strings.Repeat("a", 63)},
		"another algorithm digest": {Name: cloudInitSecret, Digest: "sha512:" + strings.Repeat("a", 64)},
	} {
		if err := api.admin.Create(ctx, staffInstallation(creator, ref)); !apierrors.IsInvalid(err) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	created := staffInstallation(creator, &ops.BootstrapSecretReference{Name: "edge.worker-cloud-init"})
	if err := api.admin.Create(ctx, created); err != nil {
		t.Fatal(err)
	}
	unnamed := staffInstallation(creator, nil)
	if err := api.admin.Create(ctx, unnamed); err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		object *ops.DeviceInstallation
		ref    *ops.BootstrapSecretReference
	}{
		{created, &ops.BootstrapSecretReference{Name: "another"}},
		{created, &ops.BootstrapSecretReference{Name: "edge.worker-cloud-init", Digest: "sha256:" + strings.Repeat("a", 64)}},
		{created, nil},
		{unnamed, &ops.BootstrapSecretReference{Name: cloudInitSecret}},
	} {
		current := &ops.DeviceInstallation{}
		if err := api.admin.Get(ctx, client.ObjectKeyFromObject(change.object), current); err != nil {
			t.Fatal(err)
		}
		current.Spec.BootstrapSecretRef = change.ref
		if err := api.admin.Update(ctx, current); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec: Invalid value: ") || !strings.HasSuffix(err.Error(), "an operation spec is immutable after create") {
			t.Fatalf("%+v: err = %v", change.ref, err)
		}
	}
}
