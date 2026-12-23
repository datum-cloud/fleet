package registration

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestPlanGuardAgainstAPIServer runs the guard behind the packaged webhook
// and the production transport. The guard's own identity holds only its
// shipped Role, so any other read it makes is refused.
func TestPlanGuardAgainstAPIServer(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	api.model("test", "default")
	device := api.device("server-a", "default", "SERIAL-A", "11111111-1111-1111-1111-111111111111")
	device.Labels = modelX
	if err := api.admin.Update(ctx, device); err != nil {
		t.Fatal(err)
	}
	current := testPlan(t, "plan-x", modelX)
	if err := api.admin.Create(ctx, current); err != nil {
		t.Fatal(err)
	}
	passed := passedCommissioning(t, device, current)
	status := passed.Status
	if err := api.admin.Create(ctx, passed); err != nil {
		t.Fatal(err)
	}
	passed.Status = status
	if err := api.admin.Status().Update(ctx, passed); err != nil {
		t.Fatal(err)
	}

	name := metav1.ObjectMeta{Name: "plan-guard"}
	for _, object := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: name, Rules: planGuardRules(t)},
		&rbacv1.ClusterRoleBinding{ObjectMeta: name, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name.Name}, Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: name.Name}}},
	} {
		if err := api.admin.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	service := api.actor(name.Name)
	api.eventually("the guard's grant", func() bool {
		return service.List(ctx, &ops.DeviceCommissioningPlanList{}, client.InNamespace("default")) == nil
	})
	if err := service.List(ctx, &metal.MachineCapacityList{}, client.InNamespace("default")); !apierrors.IsForbidden(err) {
		t.Fatalf("the guard's identity reads what its Role does not grant: %v", err)
	}
	handler := &Handler{Projects: []string{"datum-cloud"}, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "datum-cloud", UID: "project-1"}, Client: service}, nil
	}}
	var mu sync.Mutex
	created := map[string]metav1.ObjectMeta{}
	transport := handler.Transport(nil, nil, nil)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		var review admissionv1.AdmissionReview
		var plan ops.DeviceCommissioningPlan
		if err := json.Unmarshal(body, &review); err != nil {
			t.Error(err)
		} else if review.Request.Operation == admissionv1.Create {
			if err := json.Unmarshal(review.Request.Object.Raw, &plan); err != nil {
				t.Error(err)
			}
			mu.Lock()
			created[plan.Name] = plan.ObjectMeta
			mu.Unlock()
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		transport.ServeHTTP(writer, request)
	}))
	t.Cleanup(server.Close)
	configuration := planWebhookConfiguration(t)
	url := server.URL + CommissioningPlanPath
	configuration.Webhooks[0].ClientConfig = admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	if err := api.admin.Create(ctx, configuration); err != nil {
		t.Fatal(err)
	}
	staff := api.actor("staff", "system:masters")
	replacement := func() *ops.DeviceCommissioningPlan { return testPlan(t, "plan-new", modelX, "plan-x") }
	refused := func(err error, says string) {
		t.Helper()
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), says) {
			t.Fatalf("err = %v, want a refusal that says %q", err, says)
		}
	}
	api.eventually("the plan webhook", func() bool {
		return apierrors.IsForbidden(staff.Create(ctx, replacement(), client.DryRunAll))
	})

	refused(staff.Create(ctx, replacement()), "take server-a off sale")
	generated := replacement()
	generated.Name, generated.GenerateName = "", "plan-generated-"
	refused(staff.Create(ctx, generated), "take server-a off sale")
	if err := staff.Create(ctx, testPlan(t, "plan-x", modelX)); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("a duplicate name: %v", err)
	}
	refused(staff.Delete(ctx, current), "deleting plan plan-x would take server-a off sale")
	refused(staff.DeleteAllOf(ctx, &ops.DeviceCommissioningPlan{}, client.InNamespace("default")), "deleting plan plan-x would take server-a off sale")
	if err := staff.Create(ctx, takesOffSale(replacement(), "server-a")); err != nil {
		t.Fatalf("a create that names the server: %v", err)
	}
	if err := staff.Delete(ctx, current); err != nil {
		t.Fatalf("a delete of the replaced plan: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if meta := created["plan-new"]; meta.UID == "" || meta.Generation != 1 {
		t.Fatalf("the webhook saw UID %q and generation %d on create", meta.UID, meta.Generation)
	}
}
