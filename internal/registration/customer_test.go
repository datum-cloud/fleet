package registration

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/milo"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	services "go.miloapis.com/service-catalog/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authentication "k8s.io/api/authentication/v1"
	authorization "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func currentMetal() *services.ServiceEntitlement {
	return &services.ServiceEntitlement{ObjectMeta: metav1.ObjectMeta{Name: milo.EntitlementName, UID: "entitlement-uid", Generation: 3}, Spec: services.ServiceEntitlementSpec{ServiceRef: services.ServiceRef{Name: milo.EntitlementName}}, Status: services.ServiceEntitlementStatus{Phase: services.EntitlementPhaseActive, ServiceName: milo.ServiceName, ObservedGeneration: 3, Conditions: []metav1.Condition{{Type: services.ConditionTypeReady, Status: metav1.ConditionTrue, ObservedGeneration: 3}, {Type: services.ConditionTypeSuspended, Status: metav1.ConditionFalse, ObservedGeneration: 3}}}}
}

func TestMetalEntitlementFailsClosed(t *testing.T) {
	for _, change := range []func(*services.ServiceEntitlement){
		func(ent *services.ServiceEntitlement) { ent.Status.Phase = services.EntitlementPhasePendingApproval },
		func(ent *services.ServiceEntitlement) { ent.Status.ServiceName = "other.example" },
		func(ent *services.ServiceEntitlement) { ent.Spec.ServiceRef.Name = "other" },
		func(ent *services.ServiceEntitlement) { ent.Status.ObservedGeneration-- },
		func(ent *services.ServiceEntitlement) { ent.Status.Conditions[0].ObservedGeneration-- },
		func(ent *services.ServiceEntitlement) { ent.Status.Conditions[1].ObservedGeneration-- },
		func(ent *services.ServiceEntitlement) { ent.Status.Conditions[1].Status = metav1.ConditionTrue },
		func(ent *services.ServiceEntitlement) { ent.Status.Conditions[1].Status = metav1.ConditionUnknown },
		func(ent *services.ServiceEntitlement) { ent.Status.Conditions = ent.Status.Conditions[:1] },
		func(ent *services.ServiceEntitlement) { now := metav1.Now(); ent.DeletionTimestamp = &now },
	} {
		ent := currentMetal()
		change(ent)
		if activeMetalEntitlement(ent) {
			t.Fatalf("accepted %+v", ent)
		}
	}
}

func TestCustomerPreflight(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := services.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	project := Project{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(currentMetal()).Build(), Identity: controller.ProjectIdentity{RouteName: "customer", UID: "project-uid", AuthorityID: "milo"}}
	actor := authentication.UserInfo{Username: "user", UID: "user-uid", Groups: []string{"group"}, Extra: map[string]authentication.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"customer"}}}
	for _, tc := range []struct {
		resource, spec string
		expected       []string
	}{
		{"machines", `"machineClassRef":{"name":"class"},"machineProfileRef":{"name":"profile"}`, []string{"create/machines/ns/", "use/machineclasses//class", "use/machineprofiles//profile"}},
		{"installations", `"machineRef":{"name":"machine"},"imageRef":{"name":"image"}`, []string{"create/installations/ns/", "install/machines/ns/machine", "use/machineimages/ns/image"}},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Create, UserInfo: actor, Resource: metav1.GroupVersionResource{Group: "metal.datumapis.com", Version: "v1alpha1", Resource: tc.resource}, Namespace: "ns", Name: "request", Object: runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"request","namespace":"ns"},"spec":{` + tc.spec + `}}`)}}}
			var seen []string
			deny := ""
			handler := Handler{Projects: []string{"provider"}, Resolve: func(_ context.Context, name string) (Project, error) {
				if name != "customer" {
					t.Fatal(name)
				}
				return project, nil
			}, Authorize: func(_ context.Context, target Project, user authentication.UserInfo, attr authorization.ResourceAttributes) error {
				if target.Identity != project.Identity || !reflect.DeepEqual(actor, user) || attr.Group != req.Resource.Group || attr.Version != req.Resource.Version {
					t.Fatalf("misdirected review: %+v %+v", user, attr)
				}
				check := attr.Verb + "/" + attr.Resource + "/" + attr.Namespace + "/" + attr.Name
				seen = append(seen, check)
				if deny == check {
					return errors.New("unavailable")
				}
				return nil
			}}
			if !handler.customerPreflight(context.Background(), req).Allowed || !reflect.DeepEqual(seen, tc.expected) {
				t.Fatalf("checks = %v", seen)
			}
			for _, deny = range tc.expected {
				if handler.customerPreflight(context.Background(), req).Allowed {
					t.Fatalf("ignored failed review %s", deny)
				}
			}
			deny = ""
			resolves := 0
			handler.Resolve = func(context.Context, string) (Project, error) {
				resolves++
				next := project
				if resolves > 1 {
					next.Identity.UID = "recreated"
				}
				return next, nil
			}
			if handler.customerPreflight(context.Background(), req).Allowed {
				t.Fatal("accepted project replacement")
			}
			handler.Resolve = func(context.Context, string) (Project, error) {
				t.Fatal("resolved missing identity")
				return Project{}, nil
			}
			req.UserInfo.UID = ""
			if handler.customerPreflight(context.Background(), req).Allowed {
				t.Fatal("accepted missing caller")
			}
		})
	}
}

// TestCustomerChecksRefuseARestartRequestOnCreate refuses a Machine created
// with a restart request: a value present when the Machine is bound asks for
// nothing, so admission says so instead of accepting a request that never
// runs.
func TestCustomerChecksRefuseARestartRequestOnCreate(t *testing.T) {
	request := func(spec string) admission.Request {
		return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Create, Namespace: "ns",
			Resource: metav1.GroupVersionResource{Group: "metal.datumapis.com", Version: "v1alpha1", Resource: "machines"},
			Object:   runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"request","namespace":"ns"},"spec":{"machineClassRef":{"name":"class"},"machineProfileRef":{"name":"profile"}` + spec + `}}`)}}}
	}
	if _, err := customerChecks(request(`,"powerState":"Off"`)); err != nil {
		t.Fatalf("a Machine created with powerState Off: %v", err)
	}
	if _, err := customerChecks(request(`,"restartRequest":"restart-1"`)); err == nil {
		t.Fatal("a Machine created with a restart request was admitted")
	}
}

// TestCustomerPreflightNamesFirstBootData refuses first-boot data by name,
// with the same answer for every Secret name, before it reads anything.
func TestCustomerPreflightNamesFirstBootData(t *testing.T) {
	handler := Handler{Projects: []string{"provider"}, Resolve: func(context.Context, string) (Project, error) {
		t.Error("the project was read")
		return Project{}, errors.New("unavailable")
	}, Authorize: func(context.Context, Project, authentication.UserInfo, authorization.ResourceAttributes) error {
		t.Error("a permission was checked")
		return nil
	}}
	actor := authentication.UserInfo{Username: "user", UID: "user-uid", Extra: map[string]authentication.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"customer"}}}
	for _, secret := range []string{"example-bootstrap", "example-absent"} {
		response := handler.customerPreflight(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Create, UserInfo: actor, Namespace: "ns", Name: "request",
			Resource: metav1.GroupVersionResource{Group: "metal.datumapis.com", Version: "v1alpha1", Resource: "installations"},
			Object:   runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"request","namespace":"ns"},"spec":{"machineRef":{"name":"machine"},"imageRef":{"name":"image"},"bootstrapConfigRef":{"name":"` + secret + `"}}}`)}}})
		if response.Allowed || response.Result.Message != custody.CustomerBootstrapUnsupported {
			t.Fatalf("%s: %+v", secret, response.Result)
		}
	}
}

// TestCustomerChecksRefuseABadSSHKey applies the manager's key check at create,
// and takes keys and the fixed name only together.
func TestCustomerChecksRefuseABadSSHKey(t *testing.T) {
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB"
	const named = `,"bootstrapConfigRef":{"name":"ssh-authorized-keys"}`
	request := func(fields string) admission.Request {
		return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Create, Namespace: "ns",
			Resource: metav1.GroupVersionResource{Group: "metal.datumapis.com", Version: "v1alpha1", Resource: "installations"},
			Object:   runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"request","namespace":"ns"},"spec":{"machineRef":{"name":"machine"},"imageRef":{"name":"image"}` + fields + `}}`)}}}
	}
	if _, err := customerChecks(request(`,"sshAuthorizedKeys":["` + key + `"]` + named)); err != nil {
		t.Fatal(err)
	}
	if _, err := customerChecks(request(`,"sshAuthorizedKeys":["not-a-key"]` + named)); err == nil || strings.Contains(err.Error(), "not-a-key") {
		t.Fatalf("a bad key: %v", err)
	}
	for name, fields := range map[string]string{"keys alone": `,"sshAuthorizedKeys":["` + key + `"]`, "the name alone": named} {
		if _, err := customerChecks(request(fields)); err == nil || !strings.Contains(err.Error(), "ssh-authorized-keys") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
