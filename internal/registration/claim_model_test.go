package registration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// plannedClaim is a one-unit rack slot planned for the fixture's model.
func plannedClaim() *inventory.DeviceClaim {
	return &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: "slot-u12", Namespace: "default"}, Spec: inventory.DeviceClaimSpec{Lifecycle: inventory.ClaimInstallation,
		DeviceTypeRef: inventory.LocalReference{Name: "test"}, Placement: inventory.Placement{Scope: "RackUnits", RackRef: &inventory.LocalReference{Name: "rack9"}, Position: 12, Height: 1, Face: "front"}}}
}

// claimRequest is a DeviceClaim write in the provider project. old is nil
// for a create.
func claimRequest(t *testing.T, claim, old *inventory.DeviceClaim) admission.Request {
	t.Helper()
	encode := func(value *inventory.DeviceClaim) runtime.RawExtension {
		if value == nil {
			return runtime.RawExtension{}
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: raw}
	}
	operation := admissionv1.Create
	if old != nil {
		operation = admissionv1.Update
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{UID: types.UID("request-" + claim.Name), Name: claim.Name, Namespace: claim.Namespace, Operation: operation,
		Kind:     metav1.GroupVersionKind{Group: inventory.GroupVersion.Group, Version: "v1alpha1", Kind: "DeviceClaim"},
		Resource: metav1.GroupVersionResource{Group: inventory.GroupVersion.Group, Version: "v1alpha1", Resource: "deviceclaims"},
		UserInfo: authenticationv1.UserInfo{Username: "operator", UID: "actor-1", Extra: map[string]authenticationv1.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"provider"}}},
		Object:   encode(claim), OldObject: encode(old)}}
}

func TestClaimModelCheck(t *testing.T) {
	handler, _ := fixture(t)
	ctx := context.Background()
	deleting := &inventory.DeviceType{ObjectMeta: metav1.ObjectMeta{Name: "retiring", Namespace: "default", Finalizers: []string{"example.com/hold"}}, Spec: inventory.DeviceTypeSpec{ManufacturerRef: inventory.LocalReference{Name: "example-vendor"}, Model: "retiring"}}
	if err := providerClient(t, handler).Create(ctx, deleting); err != nil {
		t.Fatal(err)
	}
	if err := providerClient(t, handler).Delete(ctx, deleting); err != nil {
		t.Fatal(err)
	}
	unshaped := &inventory.DeviceType{ObjectMeta: metav1.ObjectMeta{Name: "unshaped", Namespace: "default"}, Spec: inventory.DeviceTypeSpec{ManufacturerRef: inventory.LocalReference{Name: "example-vendor"}, Model: "unshaped", Class: inventory.DeviceFunctionPassive}}
	if err := providerClient(t, handler).Create(ctx, unshaped); err != nil {
		t.Fatal(err)
	}
	with := func(mutate func(*inventory.DeviceClaim)) *inventory.DeviceClaim {
		claim := plannedClaim()
		mutate(claim)
		return claim
	}
	for name, test := range map[string]struct {
		request func() admission.Request
		want    string // empty when admitted
	}{
		"a catalog model that fits": {request: func() admission.Request { return claimRequest(t, plannedClaim(), nil) }},
		"a model with no recorded height fits any span": {request: func() admission.Request {
			return claimRequest(t, with(func(c *inventory.DeviceClaim) { c.Spec.DeviceTypeRef.Name, c.Spec.Placement.Height = "unshaped", 3 }), nil)
		}},
		"a partial placement has no span to check": {request: func() admission.Request {
			return claimRequest(t, with(func(c *inventory.DeviceClaim) {
				c.Spec.Placement = inventory.Placement{Scope: "RackMembership", RackRef: &inventory.LocalReference{Name: "rack9"}}
			}), nil)
		}},
		"a model not in the catalog": {request: func() admission.Request {
			return claimRequest(t, with(func(c *inventory.DeviceClaim) { c.Spec.DeviceTypeRef.Name = "absent" }), nil)
		}, want: "hardware model absent is not in the catalog"},
		"a model being deleted": {request: func() admission.Request {
			return claimRequest(t, with(func(c *inventory.DeviceClaim) { c.Spec.DeviceTypeRef.Name = "retiring" }), nil)
		}, want: "hardware model retiring is being deleted"},
		"a span taller than the model": {request: func() admission.Request {
			return claimRequest(t, with(func(c *inventory.DeviceClaim) { c.Spec.Placement.Height = 2 }), nil)
		}, want: "placement height 2U does not match the 1U height of hardware model test"},
		"no model": {request: func() admission.Request {
			return claimRequest(t, with(func(c *inventory.DeviceClaim) { c.Spec.DeviceTypeRef.Name = "" }), nil)
		}, want: "names its hardware model"},
		"an update that keeps the model": {request: func() admission.Request {
			// Even outside the provider scope and with a span that no
			// longer fits: the model is not being set.
			old := with(func(c *inventory.DeviceClaim) { c.Spec.Placement.Height = 2 })
			next := with(func(c *inventory.DeviceClaim) { c.Spec.Placement.Height, c.Spec.DisplayName = 2, "Renamed" })
			request := claimRequest(t, next, old)
			request.UserInfo = authenticationv1.UserInfo{Username: "garbage-collector"}
			return request
		}},
		"an update that changes the model to one not in the catalog": {request: func() admission.Request {
			return claimRequest(t, with(func(c *inventory.DeviceClaim) { c.Spec.DeviceTypeRef.Name = "absent" }), plannedClaim())
		}, want: "hardware model absent is not in the catalog"},
		"an update that corrects the model": {request: func() admission.Request {
			return claimRequest(t, plannedClaim(), with(func(c *inventory.DeviceClaim) { c.Spec.DeviceTypeRef.Name = "absent" }))
		}},
		"outside the provider scope": {request: func() admission.Request {
			request := claimRequest(t, plannedClaim(), nil)
			request.UserInfo.Extra[iam.ParentNameExtraKey] = []string{"another-project"}
			return request
		}, want: "outside the configured provider registration scope"},
		"another resource": {request: func() admission.Request {
			request := claimRequest(t, plannedClaim(), nil)
			request.Resource.Resource = "devices"
			return request
		}, want: "admits only DeviceClaim creates and updates"},
		"a delete": {request: func() admission.Request {
			request := claimRequest(t, plannedClaim(), nil)
			request.Operation = admissionv1.Delete
			return request
		}, want: "admits only DeviceClaim creates and updates"},
	} {
		t.Run(name, func(t *testing.T) {
			response := handler.checkClaimModel(ctx, test.request())
			if test.want == "" {
				if !response.Allowed {
					t.Fatalf("refused: %s", response.Result.Message)
				}
				return
			}
			if response.Allowed || !strings.Contains(response.Result.Message, test.want) {
				t.Fatalf("got allowed=%v %v, want refusal %q", response.Allowed, response.Result, test.want)
			}
		})
	}
}

// TestClaimModelCheckFailsClosed: a catalog that cannot be read refuses the
// write, never admits it.
func TestClaimModelCheckFailsClosed(t *testing.T) {
	api := fake.NewClientBuilder().WithScheme(testScheme(t)).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("the API server is unavailable")
	}}).Build()
	handler := &Handler{Projects: []string{"provider"}, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "provider", UID: "project-1"}, Client: api}, nil
	}}
	if response := handler.checkClaimModel(context.Background(), claimRequest(t, plannedClaim(), nil)); response.Allowed || !strings.Contains(response.Result.Message, "catalog is unavailable") {
		t.Fatalf("an unreadable catalog: %+v", response)
	}
	handler.Resolve = func(context.Context, string) (Project, error) { return Project{}, errors.New("unavailable") }
	if response := handler.checkClaimModel(context.Background(), claimRequest(t, plannedClaim(), nil)); response.Allowed {
		t.Fatal("an unresolved project was admitted")
	}
}
