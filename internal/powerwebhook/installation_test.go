package powerwebhook

import (
	"context"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"
)

var installationStatusComponent = filepath.Join(root, "config", "components", "installation-status-admission")

func TestInstallationStatusHandler(t *testing.T) {
	request := func(user string) admission.Request {
		return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update, UserInfo: authenticationv1.UserInfo{Username: user},
			Resource:    metav1.GroupVersionResource{Group: "metal.datumapis.com", Version: "v1alpha1", Resource: "installations"},
			SubResource: "status",
		}}
	}
	for name, test := range map[string]struct {
		writer, user string
		mutate       func(*admission.Request)
		allowed      bool
	}{
		"the manager":                    {writer: writer, user: writer, allowed: true},
		"a customer":                     {writer: writer, user: "consumer-example"},
		"an unknown identity":            {writer: writer, user: "unknown-example"},
		"no username":                    {writer: writer},
		"a writer named only by prefix":  {writer: writer, user: writer + "-other"},
		"no configured writer":           {user: writer},
		"no configured writer, no user":  {},
		"the Installation itself":        {writer: writer, user: writer, mutate: func(r *admission.Request) { r.SubResource = "" }},
		"another kind":                   {writer: writer, user: writer, mutate: func(r *admission.Request) { r.Resource.Resource = "machines" }},
		"another group":                  {writer: writer, user: writer, mutate: func(r *admission.Request) { r.Resource.Group = "fleet.datumapis.com" }},
		"an operation other than update": {writer: writer, user: writer, mutate: func(r *admission.Request) { r.Operation = admissionv1.Create }},
	} {
		t.Run(name, func(t *testing.T) {
			r := request(test.user)
			if test.mutate != nil {
				test.mutate(&r)
			}
			if got := (&InstallationStatusHandler{Writer: test.writer}).Handle(context.Background(), r).Allowed; got != test.allowed {
				t.Fatalf("allowed = %v, want %v", got, test.allowed)
			}
		})
	}
}

// TestInstallationStatusWebhookIsOptIn renders every directory under config.
// Wherever the webhook appears it covers the whole status subresource and
// fails closed. No root includes it, because a root applied before
// fleet-registration serves it would stop the manager's status writes.
func TestInstallationStatusWebhookIsOptIn(t *testing.T) {
	kustomize, err := exec.LookPath("kustomize")
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("kustomize required")
		}
		t.Skip("kustomize required")
	}
	var holders []string
	for dir, objects := range renderRoots(t, kustomize, filepath.Join(root, "config")) {
		for _, object := range objects {
			if _, n := name(object); object["kind"] != "ValidatingWebhookConfiguration" || n != "fleet-installation-status" {
				continue
			}
			holders = append(holders, dir)
			data, err := yaml.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			var webhooks admissionregistrationv1.ValidatingWebhookConfiguration
			if err := yaml.UnmarshalStrict(data, &webhooks); err != nil {
				t.Fatal(err)
			}
			checkInstallationStatusWebhook(t, dir, &webhooks)
		}
	}
	if !slices.Equal(holders, []string{installationStatusComponent}) {
		t.Fatalf("the webhook is rendered by %v, want only its own component", holders)
	}
}

func checkInstallationStatusWebhook(t *testing.T, where string, webhooks *admissionregistrationv1.ValidatingWebhookConfiguration) {
	t.Helper()
	if len(webhooks.Webhooks) != 1 {
		t.Fatalf("%s: %d webhooks, want 1", where, len(webhooks.Webhooks))
	}
	webhook := webhooks.Webhooks[0]
	scope := admissionregistrationv1.NamespacedScope
	want := []admissionregistrationv1.RuleWithOperations{{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
		Rule:       admissionregistrationv1.Rule{APIGroups: []string{"metal.datumapis.com"}, APIVersions: []string{"*"}, Resources: []string{"installations/status"}, Scope: &scope},
	}}
	if !reflect.DeepEqual(webhook.Rules, want) || webhook.MatchConditions != nil || webhook.NamespaceSelector != nil || webhook.ObjectSelector != nil {
		t.Fatalf("%s: the webhook must route every Installation status write and nothing else: %+v", where, webhook)
	}
	if webhook.FailurePolicy == nil || *webhook.FailurePolicy != admissionregistrationv1.Fail || webhook.ClientConfig.URL == nil || !strings.HasSuffix(*webhook.ClientConfig.URL, InstallationStatusPath) {
		t.Fatalf("%s: the webhook must call %s and fail closed: %+v", where, InstallationStatusPath, webhook)
	}
}

// TestInstallationStatusWebhookAgainstAPIServer serves the handler behind the
// packaged webhook configuration. RBAC lets the customer, the manager and an
// unknown identity write status, as Milo's authorizer lets anyone who may
// update the Installation, so only the webhook decides.
func TestInstallationStatusWebhookAgainstAPIServer(t *testing.T) {
	config, admin, scheme := start(t)
	ctx := context.Background()
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const customer, unknown = "consumer-example", "unknown-example"
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "installation-writer-example"}, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{"metal.datumapis.com"}, Resources: []string{"installations", "installations/status"}, Verbs: []string{"get", "create", "update", "patch"},
	}}}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: role.ObjectMeta, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name}}
	for _, user := range []string{writer, customer, unknown} {
		binding.Subjects = append(binding.Subjects, rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "User", Name: user})
	}
	for _, object := range []client.Object{role, binding} {
		if err := admin.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	as := func(user string) client.Client {
		cfg := rest.CopyConfig(config)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
		api, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		return api
	}
	manager, consumer := as(writer), as(customer)

	installation := &metal.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "install-example"}, Spec: metal.InstallationSpec{
		MachineRef: metal.MachineReference{Name: "machine-example"}, ExpectedPredecessor: metal.InstallationPredecessor{Type: "None"}, ImageRef: metal.LocalReference{Name: "image-example"},
	}, Status: metal.InstallationStatus{Phase: "Ready"}}
	if err := consumer.Create(ctx, installation); err != nil {
		t.Fatal(err)
	}
	fresh := func() *metal.Installation {
		t.Helper()
		current := &metal.Installation{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(installation), current); err != nil {
			t.Fatal(err)
		}
		return current
	}
	if phase := fresh().Status.Phase; phase != "" {
		t.Fatalf("a create stored status.phase %q", phase)
	}
	update := func(api client.Client, phase string, opts ...client.SubResourceUpdateOption) error {
		current := fresh()
		current.Status.Phase = phase
		return api.Status().Update(ctx, current, opts...)
	}
	// RBAC may take a moment to see the binding. Without the webhook, the
	// customer's write goes through.
	deadline := time.Now().Add(15 * time.Second)
	for err := update(consumer, "Ready", client.DryRunAll); err != nil; err = update(consumer, "Ready", client.DryRunAll) {
		if time.Now().After(deadline) {
			t.Fatalf("a status write without the webhook: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	server := httptest.NewTLSServer(&admission.Webhook{Handler: &InstallationStatusHandler{Writer: writer}})
	t.Cleanup(server.Close)
	data, err := os.ReadFile(filepath.Join(installationStatusComponent, "webhook.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	webhooks := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := yaml.UnmarshalStrict(data, webhooks); err != nil {
		t.Fatal(err)
	}
	checkInstallationStatusWebhook(t, "the packaged component", webhooks)
	url := server.URL + InstallationStatusPath
	webhooks.Webhooks[0].ClientConfig = admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	if err := admin.Create(ctx, webhooks); err != nil {
		t.Fatal(err)
	}
	refused := func(err error) bool {
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "only the Fleet manager writes Installation status")
	}
	deadline = time.Now().Add(15 * time.Second)
	for !refused(update(consumer, "Ready", client.DryRunAll)) {
		if time.Now().After(deadline) {
			t.Fatal("the status guard did not engage")
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := update(manager, "Installing"); err != nil {
		t.Fatalf("the manager's status update: %v", err)
	}
	merge := func(phase string) client.Patch {
		return client.RawPatch(types.MergePatchType, []byte(`{"status":{"phase":"`+phase+`"}}`))
	}
	if err := manager.Status().Patch(ctx, fresh(), merge("Installing")); err != nil {
		t.Fatalf("the manager's status patch: %v", err)
	}
	for _, user := range []string{customer, unknown} {
		t.Run(user+" cannot write status", func(t *testing.T) {
			api := as(user)
			if err := update(api, "Ready"); !refused(err) {
				t.Fatalf("update: %v", err)
			}
			if err := api.Status().Patch(ctx, fresh(), merge("Ready")); !refused(err) {
				t.Fatalf("merge patch: %v", err)
			}
			apply := client.RawPatch(types.ApplyPatchType, []byte(`{"apiVersion":"metal.datumapis.com/v1alpha1","kind":"Installation","metadata":{"name":"install-example","namespace":"default"},"status":{"phase":"Ready"}}`))
			if err := api.Status().Patch(ctx, fresh(), apply, client.FieldOwner(user), client.ForceOwnership); !refused(err) {
				t.Fatalf("server-side apply: %v", err)
			}
			if phase := fresh().Status.Phase; phase != "Installing" {
				t.Fatalf("status.phase = %q", phase)
			}
		})
	}
	// The status subresource makes the API server drop status from a write
	// to the Installation itself.
	exerciseMain := func(t *testing.T, label string) {
		t.Helper()
		current := fresh()
		current.Labels, current.Status.Phase = map[string]string{"updated": label}, "Ready"
		if err := consumer.Update(ctx, current); err != nil {
			t.Fatalf("update: %v", err)
		}
		patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"patched":"`+label+`"}},"status":{"phase":"Ready"}}`))
		if err := consumer.Patch(ctx, fresh(), patch); err != nil {
			t.Fatalf("patch: %v", err)
		}
		if got := fresh(); got.Labels["updated"] != label || got.Labels["patched"] != label || got.Status.Phase != "Installing" {
			t.Fatalf("labels %v, status.phase %q", got.Labels, got.Status.Phase)
		}
	}
	t.Run("a customer still writes the Installation, without its status", func(t *testing.T) { exerciseMain(t, "served") })
	t.Run("without the service only status writes stop", func(t *testing.T) {
		server.Close()
		if err := update(manager, "Ready"); err == nil {
			t.Fatal("a status write was admitted without the webhook")
		}
		exerciseMain(t, "down")
	})
}
