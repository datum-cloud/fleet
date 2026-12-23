package registration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"

	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"
)

// portalPlan is the plan the staff portal's Create plan writes for one
// server, from the vector its own test reads.
func portalPlan(t *testing.T) *ops.DeviceCommissioningPlan {
	t.Helper()
	data, err := os.ReadFile("../../ui/provider/src/lib/burnin-plan-vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct{ Plan ops.DeviceCommissioningPlan }
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	return &vector.Plan
}

// testPlan has the portal plan's content, another name and selector, and no
// UID or generation, as a candidate before the API server sets them.
func testPlan(t *testing.T, name string, labels map[string]string, supersedes ...string) *ops.DeviceCommissioningPlan {
	t.Helper()
	plan := portalPlan(t)
	plan.Name, plan.Spec.DeviceSelector.MatchLabels, plan.Spec.Supersedes = name, labels, supersedes
	return plan
}

func storedPlan(plan *ops.DeviceCommissioningPlan) *ops.DeviceCommissioningPlan {
	plan.UID, plan.Generation = types.UID(plan.Name+"-uid"), 1
	return plan
}

func takesOffSale(plan *ops.DeviceCommissioningPlan, value string) *ops.DeviceCommissioningPlan {
	plan.Annotations = map[string]string{ops.AnnotationTakesOffSale: value}
	return plan
}

func planDevice(name string, labels map[string]string) *inventory.Device {
	return &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid"), Labels: labels},
		Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Model: "test", Serial: "SERIAL-" + name, SystemUUID: "11111111-1111-1111-1111-111111111111"}}}
}

// passedCommissioning is the Device's passed commissioning under the plan.
func passedCommissioning(t *testing.T, device *inventory.Device, plan *ops.DeviceCommissioningPlan) *ops.DeviceCommissioning {
	t.Helper()
	operation, err := custody.NewCommissioning(device, plan, ops.Creator{Username: "operator"}, "intake")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(ops.CommissioningEvidence{Plan: operation.Spec.Plan.ApprovedPlanReference, Result: ops.CommissioningPassed, SerialNumber: device.Spec.Identity.Serial, SystemUUID: device.Spec.Identity.SystemUUID})
	if err != nil {
		t.Fatal(err)
	}
	finished := metav1.NewTime(time.Now())
	operation.Name, operation.GenerateName = device.Name+"-passed", ""
	operation.Status = ops.OperationStatus{Phase: ops.PhaseSucceeded, FinishedAt: &finished, Evidence: &runtime.RawExtension{Raw: raw}}
	return operation
}

func planHandler(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) (*Handler, client.Client) {
	t.Helper()
	scheme := testScheme(t)
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})...).WithInterceptorFuncs(funcs).Build()
	return &Handler{Projects: []string{"provider"}, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "provider", UID: "project-1"}, Client: api}, nil
	}}, api
}

func planRequest(t *testing.T, operation admissionv1.Operation, plan *ops.DeviceCommissioningPlan) admission.Request {
	t.Helper()
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Name: plan.Name, Namespace: "default", Operation: operation,
		Resource: metav1.GroupVersionResource{Group: ops.GroupVersion.Group, Version: "v1alpha1", Resource: "devicecommissioningplans"},
		UserInfo: authenticationv1.UserInfo{Username: "operator", Extra: map[string]authenticationv1.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"provider"}}}}}
	if operation == admissionv1.Delete {
		request.OldObject.Raw = raw
	} else {
		request.Object.Raw = raw
	}
	return request
}

// checkPlanAnswer wants an admitted write when says is empty, and otherwise
// a refusal that has each of says and none of the server names not in it.
func checkPlanAnswer(t *testing.T, response admission.Response, says ...string) {
	t.Helper()
	if len(says) == 0 {
		if !response.Allowed {
			t.Fatalf("refused: %s", response.Result.Message)
		}
		return
	}
	if response.Allowed {
		t.Fatalf("admitted; want a refusal that says %q", says)
	}
	for _, text := range says {
		if !strings.Contains(response.Result.Message, text) {
			t.Errorf("the refusal does not say %q: %s", text, response.Result.Message)
		}
	}
	for _, server := range []string{"server-a", "server-b", "server-c"} {
		if !strings.Contains(strings.Join(says, " "), server) && strings.Contains(response.Result.Message, server) {
			t.Errorf("the refusal names %s: %s", server, response.Result.Message)
		}
	}
}

var (
	modelX = map[string]string{"example.com/model": "x"}
	modelY = map[string]string{"example.com/model": "y"}
)

// planWorld is two servers qualified under plan-x and one, never qualified,
// that plan-y selects.
func planWorld(t *testing.T) []client.Object {
	t.Helper()
	a, b, c := planDevice("server-a", modelX), planDevice("server-b", modelX), planDevice("server-c", modelY)
	x, y := storedPlan(testPlan(t, "plan-x", modelX)), storedPlan(testPlan(t, "plan-y", modelY))
	return []client.Object{a, b, c, x, y, passedCommissioning(t, a, x), passedCommissioning(t, b, x)}
}

func TestPlanCreateGuard(t *testing.T) {
	replacing := func(name string) *ops.DeviceCommissioningPlan { return testPlan(t, name, modelX, "plan-x") }
	oneServer := map[string]string{"example.com/unit": "a"}
	offSale := []string{"server-a, server-b off sale until each is qualified again", ops.AnnotationTakesOffSale + `: "server-a,server-b"`, "--take-off-sale server-a,server-b"}
	ambiguous := append(slices.Clone(offSale), "more than one plan applying to server-a, server-b", "spec.supersedes (--supersedes)")
	for name, test := range map[string]struct {
		plan *ops.DeviceCommissioningPlan
		says []string
	}{
		"replaces the current plan":           {replacing("plan-new"), offSale},
		"leaves two current plans":            {testPlan(t, "plan-new", modelX), ambiguous},
		"one of two servers":                  {testPlan(t, "plan-new", oneServer, "plan-x"), []string{"take server-a off sale", `: "server-a" on`}},
		"names both":                          {takesOffSale(replacing("plan-new"), "server-a,server-b"), nil},
		"names both, spaced":                  {takesOffSale(replacing("plan-new"), " server-b , server-a "), nil},
		"names one too many":                  {takesOffSale(replacing("plan-new"), "server-a,server-b,server-z"), nil},
		"names both, ambiguous":               {takesOffSale(testPlan(t, "plan-new", modelX), "server-a,server-b"), nil},
		"names one of two":                    {takesOffSale(replacing("plan-new"), "server-a"), offSale},
		"names a longer name":                 {takesOffSale(replacing("plan-new"), "server-a,server-bb"), offSale},
		"names none":                          {takesOffSale(replacing("plan-new"), ""), offSale},
		"selects no qualified server":         {testPlan(t, "plan-new", modelY), nil},
		"has a stored name":                   {testPlan(t, "plan-x", modelX, "plan-y"), nil},
		"has a stored name and other servers": {testPlan(t, "plan-y", modelX), nil},
	} {
		t.Run(name, func(t *testing.T) {
			objects := planWorld(t)
			objects[0].SetLabels(map[string]string{"example.com/model": "x", "example.com/unit": "a"})
			handler, _ := planHandler(t, interceptor.Funcs{}, objects...)
			checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), planRequest(t, admissionv1.Create, test.plan)), test.says...)
		})
	}
	t.Run("supersedes each other", func(t *testing.T) {
		a, x := planDevice("server-a", modelX), storedPlan(testPlan(t, "plan-x", modelX, "plan-new"))
		handler, _ := planHandler(t, interceptor.Funcs{}, a, x, passedCommissioning(t, a, x))
		checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), planRequest(t, admissionv1.Create, replacing("plan-new"))), "take server-a off sale", "more than one plan applying to server-a")
	})
	t.Run("a name a stored plan supersedes", func(t *testing.T) {
		a, x := planDevice("server-a", modelX), storedPlan(testPlan(t, "plan-x", modelX, "plan-old"))
		handler, _ := planHandler(t, interceptor.Funcs{}, a, x, passedCommissioning(t, a, x))
		checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), planRequest(t, admissionv1.Create, testPlan(t, "plan-old", modelX))))
	})
}

func TestPlanDeleteGuard(t *testing.T) {
	ctx := context.Background()
	remove := func(handler *Handler, plan *ops.DeviceCommissioningPlan) admission.Response {
		return handler.guardCommissioningPlan(ctx, planRequest(t, admissionv1.Delete, plan))
	}
	offSale := []string{"deleting plan plan-x would take server-a, server-b off sale", "first create a plan that replaces it", ops.AnnotationTakesOffSale + `: "server-a,server-b"`, "then delete this one"}
	t.Run("the current plan, then replaced", func(t *testing.T) {
		handler, api := planHandler(t, interceptor.Funcs{}, planWorld(t)...)
		x := storedPlan(testPlan(t, "plan-x", modelX))
		checkPlanAnswer(t, remove(handler, x), offSale...)
		checkPlanAnswer(t, remove(handler, takesOffSale(x, "server-a,server-b")), offSale...)
		// Each plan of a collection delete arrives without a request name.
		request := planRequest(t, admissionv1.Delete, x)
		request.Name = ""
		checkPlanAnswer(t, handler.guardCommissioningPlan(ctx, request), offSale...)
		request.OldObject.Raw = nil
		checkPlanAnswer(t, handler.guardCommissioningPlan(ctx, request), "could not be decoded")

		replacement := takesOffSale(testPlan(t, "plan-new", modelX, "plan-x"), "server-a,server-b")
		checkPlanAnswer(t, handler.guardCommissioningPlan(ctx, planRequest(t, admissionv1.Create, replacement)))
		if err := api.Create(ctx, storedPlan(replacement)); err != nil {
			t.Fatal(err)
		}
		checkPlanAnswer(t, remove(handler, x))
	})
	t.Run("a plan no qualification rests on", func(t *testing.T) {
		handler, _ := planHandler(t, interceptor.Funcs{}, planWorld(t)...)
		checkPlanAnswer(t, remove(handler, testPlan(t, "plan-y", modelY)))
	})
	t.Run("a superseded and a superseding plan", func(t *testing.T) {
		a, old := planDevice("server-a", modelX), storedPlan(testPlan(t, "plan-old", modelX))
		x := storedPlan(testPlan(t, "plan-x", modelX, "plan-old"))
		handler, _ := planHandler(t, interceptor.Funcs{}, a, old, x, passedCommissioning(t, a, x))
		checkPlanAnswer(t, remove(handler, old))
		checkPlanAnswer(t, remove(handler, x), "deleting plan plan-x would take server-a off sale")
		// Before the server is qualified under it, deleting it loses nothing.
		handler, _ = planHandler(t, interceptor.Funcs{}, a, old, x, passedCommissioning(t, a, old))
		checkPlanAnswer(t, remove(handler, x))
	})
	t.Run("a plan that supersedes older ones, then replaced", func(t *testing.T) {
		a := planDevice("server-a", modelX)
		zero, one, two := storedPlan(testPlan(t, "plan-0", modelX)), storedPlan(testPlan(t, "plan-1", modelX, "plan-0")), storedPlan(testPlan(t, "plan-2", modelX, "plan-1", "plan-gone"))
		handler, api := planHandler(t, interceptor.Funcs{}, a, zero, one, two, passedCommissioning(t, a, two))
		checkPlanAnswer(t, remove(handler, two), "would take server-a off sale", "with plan-2, plan-1, plan-0 in spec.supersedes")
		// The advice leaves the server only the replacement, whichever old
		// plans are then deleted.
		three := takesOffSale(testPlan(t, "plan-3", modelX, "plan-2", "plan-1", "plan-0"), "server-a")
		checkPlanAnswer(t, handler.guardCommissioningPlan(ctx, planRequest(t, admissionv1.Create, three)))
		if err := api.Create(ctx, storedPlan(three)); err != nil {
			t.Fatal(err)
		}
		for _, old := range []*ops.DeviceCommissioningPlan{two, one, zero} {
			checkPlanAnswer(t, remove(handler, old))
			if err := api.Delete(ctx, old); err != nil {
				t.Fatal(err)
			}
			if current, reason, err := custody.CurrentPlan(ctx, api, a); err != nil || current == nil || current.Name != "plan-3" {
				t.Fatalf("after deleting %s the current plan is %v, %s, %v", old.Name, current, reason, err)
			}
		}
	})
	t.Run("the middle of three plans", func(t *testing.T) {
		a := planDevice("server-a", modelX)
		one, two, three := storedPlan(testPlan(t, "plan-1", modelX)), storedPlan(testPlan(t, "plan-2", modelX, "plan-1")), storedPlan(testPlan(t, "plan-3", modelX, "plan-2"))
		handler, api := planHandler(t, interceptor.Funcs{}, a, one, two, three, passedCommissioning(t, a, three))
		answer := remove(handler, two)
		checkPlanAnswer(t, answer, "deleting plan plan-2 would take server-a off sale", "first delete the plans in its spec.supersedes")
		if strings.Contains(answer.Result.Message, "create a plan") {
			t.Fatalf("the refusal suggests a replacement: %s", answer.Result.Message)
		}
		// The advice works.
		checkPlanAnswer(t, remove(handler, one))
		if err := api.Delete(ctx, one); err != nil {
			t.Fatal(err)
		}
		checkPlanAnswer(t, remove(handler, two))
	})
	t.Run("a namespace being deleted", func(t *testing.T) {
		ending := false
		funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, object, opts...)
			if now := metav1.Now(); ending && err == nil {
				object.SetDeletionTimestamp(&now)
			}
			return err
		}}
		handler, _ := planHandler(t, funcs, planWorld(t)...)
		x := testPlan(t, "plan-x", modelX)
		checkPlanAnswer(t, remove(handler, x), offSale...)
		ending = true
		checkPlanAnswer(t, remove(handler, x))
		// The exemption is for deletes only.
		checkPlanAnswer(t, handler.guardCommissioningPlan(ctx, planRequest(t, admissionv1.Create, testPlan(t, "plan-new", modelX, "plan-x"))), "server-a, server-b off sale")
	})
}

// TestPlanGuardRefusesWhatItCannotRead fails each read in turn. The caller
// is told what to do and never the cause, which is logged.
func TestPlanGuardRefusesWhatItCannotRead(t *testing.T) {
	const detail = "example cause detail"
	for resource, test := range map[string]struct {
		verb    string
		of      client.ObjectList
		creates bool
	}{
		"devices.fleet.datumapis.com":                  {"list", &inventory.DeviceList{}, true},
		"devicecommissioningplans.fleet.datumapis.com": {"list", &ops.DeviceCommissioningPlanList{}, true},
		"devicecommissionings.fleet.datumapis.com":     {"list", &ops.DeviceCommissioningList{}, true},
		"machineallocations.metal.datumapis.com":       {"list", &metal.MachineAllocationList{}, true},
		"namespaces":                                   {"get", nil, false},
	} {
		for _, forbidden := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s forbidden %v", resource, forbidden), func(t *testing.T) {
				failure := errors.New(detail)
				if forbidden {
					failure = apierrors.NewForbidden(schema.ParseGroupResource(resource), "", errors.New(detail))
				}
				funcs := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if fmt.Sprintf("%T", list) == fmt.Sprintf("%T", test.of) {
						return failure
					}
					return c.List(ctx, list, opts...)
				}, Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if test.of == nil {
						return failure
					}
					return c.Get(ctx, key, object, opts...)
				}}
				handler, _ := planHandler(t, funcs, planWorld(t)...)
				says := []string{resource, "could not be checked", "try again"}
				if forbidden {
					says = []string{"Fleet's admission service lacks " + test.verb + " permission on " + resource, "an administrator must grant it"}
				}
				requests := []admission.Request{planRequest(t, admissionv1.Delete, testPlan(t, "plan-x", modelX))}
				if test.creates {
					requests = append(requests, planRequest(t, admissionv1.Create, testPlan(t, "plan-new", modelX, "plan-x")),
						planRequest(t, admissionv1.Create, takesOffSale(testPlan(t, "plan-new", modelX, "plan-x"), "server-a,server-b")))
				}
				for _, request := range requests {
					var logged strings.Builder
					ctx := logr.NewContext(context.Background(), funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{}))
					response := handler.guardCommissioningPlan(ctx, request)
					checkPlanAnswer(t, response, says...)
					if strings.Contains(response.Result.Message, detail) {
						t.Errorf("the refusal carries the cause: %s", response.Result.Message)
					}
					for _, text := range append(says, detail) {
						if !strings.Contains(logged.String(), text) {
							t.Errorf("the log does not say %q: %s", text, logged.String())
						}
					}
				}
			})
		}
	}
}

// TestPlanGuardAndThePortal sends the plan the staff portal writes, for
// servers in each state its Create plan meets.
func TestPlanGuardAndThePortal(t *testing.T) {
	plan := portalPlan(t)
	labels := plan.Spec.DeviceSelector.MatchLabels
	device := planDevice("server-a", labels)
	first, second := storedPlan(testPlan(t, "plan-first", labels)), storedPlan(testPlan(t, "plan-second", labels))
	superseding := portalPlan(t)
	superseding.Spec.Supersedes = []string{first.Name, second.Name}
	for name, test := range map[string]struct {
		plan    *ops.DeviceCommissioningPlan
		objects []client.Object
		says    []string
	}{
		"no plan":             {plan, []client.Object{device}, nil},
		"two ambiguous plans": {superseding, []client.Object{device, first, second, passedCommissioning(t, device, first)}, nil},
		"a qualified server":  {plan, []client.Object{device, first, passedCommissioning(t, device, first)}, []string{"take server-a off sale", "--supersedes"}},
	} {
		t.Run(name, func(t *testing.T) {
			handler, _ := planHandler(t, interceptor.Funcs{}, test.objects...)
			checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), planRequest(t, admissionv1.Create, test.plan)), test.says...)
		})
	}
}

func TestPlanGuardChecksTheRequest(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*admission.Request)
		says   string
	}{
		"an update":              {func(r *admission.Request) { r.Operation = admissionv1.Update }, "admits only"},
		"a subresource":          {func(r *admission.Request) { r.SubResource = "status" }, "admits only"},
		"another resource":       {func(r *admission.Request) { r.Resource.Resource = "devicecommissionings" }, "admits only"},
		"another group":          {func(r *admission.Request) { r.Resource.Group = "example.com" }, "admits only"},
		"no project":             {func(r *admission.Request) { r.UserInfo.Extra = nil }, ""},
		"a project out of scope": {func(r *admission.Request) { r.UserInfo.Extra[iam.ParentNameExtraKey] = []string{"consumer"} }, "outside the configured provider registration scope"},
		"an undecodable plan":    {func(r *admission.Request) { r.Object.Raw = []byte("[]") }, "could not be decoded"},
	} {
		t.Run(name, func(t *testing.T) {
			handler, _ := planHandler(t, interceptor.Funcs{})
			resolve := handler.Resolve
			handler.Resolve = func(ctx context.Context, project string) (Project, error) {
				if project != "provider" {
					t.Error("resolved a project out of scope")
				}
				return resolve(ctx, project)
			}
			request := planRequest(t, admissionv1.Create, testPlan(t, "plan-new", modelX))
			test.change(&request)
			checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), request), test.says)
		})
	}
	t.Run("a project that does not resolve", func(t *testing.T) {
		handler := &Handler{Projects: []string{"provider"}, Resolve: func(context.Context, string) (Project, error) { return Project{}, errors.New("unavailable") }}
		checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), planRequest(t, admissionv1.Create, testPlan(t, "plan-new", modelX))), "lifetime is unavailable")
	})
}

// planGuardRules are the shipped guard Role's permissions as Kubernetes rules.
func planGuardRules(t *testing.T) []rbacv1.PolicyRule {
	t.Helper()
	data, err := os.ReadFile("../../config/components/device-operations/roles/commissioning-plan-guard.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var role iam.Role
	if err := yaml.UnmarshalStrict(data, &role); err != nil {
		t.Fatal(err)
	}
	if role.Name != "fleet.datumapis.com-commissioning-plan-guard" || len(role.Spec.IncludedPermissions) == 0 || len(role.Spec.InheritedRoles) != 0 {
		t.Fatalf("role = %+v", role)
	}
	var rules []rbacv1.PolicyRule
	for _, permission := range role.Spec.IncludedPermissions {
		group, access, _ := strings.Cut(permission, "/")
		resource, verb, ok := strings.Cut(access, ".")
		if !ok {
			t.Fatalf("permission %q", permission)
		}
		if group == "core.miloapis.com" {
			group = ""
		}
		rules = append(rules, rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, Verbs: []string{verb}})
	}
	return rules
}

// TestThePlanGuardRoleIsExact fails when the guard reads something its shipped
// Role does not grant, or the Role grants something the guard never reads.
func TestThePlanGuardRoleIsExact(t *testing.T) {
	granted := map[string]bool{}
	for _, rule := range planGuardRules(t) {
		granted[rule.Verbs[0]+" "+schema.GroupResource{Group: rule.APIGroups[0], Resource: rule.Resources[0]}.String()] = true
	}
	read := map[string]bool{}
	check := func(api client.WithWatch, verb string, object runtime.Object) error {
		kind, err := api.GroupVersionKindFor(object)
		if err != nil {
			return err
		}
		kind.Kind = strings.TrimSuffix(kind.Kind, "List")
		plural, _ := meta.UnsafeGuessKindToResource(kind)
		access := verb + " " + plural.GroupResource().String()
		read[access] = true
		if !granted[access] {
			t.Errorf("the guard needs %s, which its Role does not grant", access)
		}
		return nil
	}
	device, plan := planDevice("server-a", modelX), storedPlan(testPlan(t, "plan-x", modelX))
	handler, _ := planHandler(t, interceptor.Funcs{
		Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if err := check(api, "get", object); err != nil {
				return err
			}
			return api.Get(ctx, key, object, options...)
		},
		List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if err := check(api, "list", list); err != nil {
				return err
			}
			return api.List(ctx, list, options...)
		},
	}, device, plan, passedCommissioning(t, device, plan))
	checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), planRequest(t, admissionv1.Create, testPlan(t, "plan-new", modelX))), "server-a")
	checkPlanAnswer(t, handler.guardCommissioningPlan(context.Background(), planRequest(t, admissionv1.Delete, plan)), "server-a")
	for access := range granted {
		if !read[access] {
			t.Errorf("the Role grants %s, which the guard never reads", access)
		}
	}
}

const planComponent = "../../config/components/commissioning-plan-admission"

func planWebhookConfiguration(t *testing.T) *admissionregistrationv1.ValidatingWebhookConfiguration {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(planComponent, "webhook.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var configuration admissionregistrationv1.ValidatingWebhookConfiguration
	if err := yaml.UnmarshalStrict(data, &configuration); err != nil {
		t.Fatal(err)
	}
	return &configuration
}

func TestPackagedPlanWebhook(t *testing.T) {
	configuration := planWebhookConfiguration(t)
	if configuration.Name != "fleet-commissioning-plan" || len(configuration.Webhooks) != 1 {
		t.Fatalf("configuration = %+v", configuration)
	}
	webhook := configuration.Webhooks[0]
	if webhook.Name != "plans.commissioning.fleet.datumapis.com" || *webhook.FailurePolicy != admissionregistrationv1.Fail || *webhook.SideEffects != admissionregistrationv1.SideEffectClassNone ||
		*webhook.MatchPolicy != admissionregistrationv1.Equivalent || *webhook.TimeoutSeconds != 10 || !strings.HasSuffix(*webhook.ClientConfig.URL, ":9443"+CommissioningPlanPath) ||
		webhook.NamespaceSelector != nil || webhook.ObjectSelector != nil || len(webhook.MatchConditions) != 0 || len(webhook.Rules) != 1 {
		t.Fatalf("webhook = %+v", webhook)
	}
	rule := webhook.Rules[0]
	if !slices.Equal(rule.Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Delete}) || !slices.Equal(rule.APIGroups, []string{ops.GroupVersion.Group}) || !slices.Equal(rule.Resources, []string{"devicecommissioningplans"}) {
		t.Fatalf("rule = %+v", rule)
	}
}

// TestNoRootRegistersThePlanGuard: merging the guard turns nothing on. No
// kustomization refers to the component, and the Milo root renders none of it.
func TestNoRootRegistersThePlanGuard(t *testing.T) {
	seen := 0
	err := filepath.WalkDir("../../config", func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasPrefix(entry.Name(), "kustomization.y") {
			return err
		}
		seen++
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), filepath.Base(planComponent)) {
			t.Errorf("%s includes the opt-in component", path)
		}
		return err
	})
	if err != nil || seen < 10 {
		t.Fatalf("read %d kustomizations: %v", seen, err)
	}
	kustomize, err := exec.LookPath("kustomize")
	if err != nil {
		t.Skip("kustomize required")
	}
	output, err := exec.Command(kustomize, "build", "../../config/milo").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	if strings.Contains(string(output), "fleet-commissioning-plan") || strings.Contains(string(output), CommissioningPlanPath) {
		t.Fatal("config/milo registers the opt-in plan guard")
	}
}
