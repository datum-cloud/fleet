package registration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestCompletionGuards(t *testing.T) {
	const uuid = "aaaa1000-0000-4000-8000-000000000001"
	const endpoint = "https://192.0.2.20:443"
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	type attempt struct {
		handler       *Handler
		identity      controller.ProjectIdentity
		before, after *inventory.Device
		live          []client.Object
		request       admission.Request
	}
	run := func(t *testing.T, change func(*attempt)) admission.Response {
		t.Helper()
		stamp := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
		live := &inventory.Device{TypeMeta: metav1.TypeMeta{APIVersion: inventory.GroupVersion.String(), Kind: "Device"}, ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: InventoryNamespace, UID: "server-uid", ResourceVersion: "7", Generation: 2}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot"}, Identity: inventory.DeviceIdentity{Model: "test", Serial: "serial-1"}, BMC: &inventory.BMC{Endpoint: endpoint}}}
		live.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: endpoint, Inventory: &inventory.ObservedInventory{Endpoint: endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{ID: "system", UUID: uuid, SerialNumber: "serial-1"}}}}
		for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
			live.Status.Conditions = append(live.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: 2, LastTransitionTime: stamp, Reason: "Synthetic"})
		}
		a := &attempt{identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "project-a", UID: "project-uid"}, before: live.DeepCopyObject().(*inventory.Device), after: live.DeepCopyObject().(*inventory.Device), live: []client.Object{live}}
		a.after.Spec.Identity.SystemUUID = uuid
		a.handler = &Handler{Projects: []string{"project-a"}, Authorize: func(_ context.Context, _ Project, _ authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
			if attributes != inventoryAccess("completeuuid", inventory.GroupVersion, "devices", "server") {
				return errors.New("unexpected review")
			}
			return nil
		}}
		a.request.Operation = admissionv1.Update
		a.request.Resource = metav1.GroupVersionResource{Group: inventory.GroupVersion.Group, Version: "v1alpha1", Resource: "devices"}
		a.request.Namespace, a.request.Name = InventoryNamespace, "server"
		a.request.UserInfo = authenticationv1.UserInfo{Username: "operator", Extra: map[string]authenticationv1.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"project-a"}}}
		change(a)
		api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a.live...).Build()
		a.handler.Resolve = func(context.Context, string) (Project, error) {
			return Project{Identity: a.identity, Client: api}, nil
		}
		var err error
		if a.request.OldObject.Raw, err = json.Marshal(a.before); err != nil {
			t.Fatal(err)
		}
		if a.request.Object.Raw, err = json.Marshal(a.after); err != nil {
			t.Fatal(err)
		}
		return a.handler.completeUUID(context.Background(), a.request)
	}
	for name, change := range map[string]func(*attempt){
		"any caller without a configured completer": func(*attempt) {},
		"the configured completer":                  func(a *attempt) { a.handler.UUIDCompleter = "operator" },
	} {
		t.Run(name, func(t *testing.T) {
			if response := run(t, change); !response.Allowed {
				t.Fatalf("refused: %v", response.Result)
			}
		})
	}
	const target, scope, identity, pinned = "UUID assignment requires", "trusted provider scope", "provider identity unavailable", "expected only the observed UUID"
	both := func(change func(*inventory.Device)) func(*attempt) {
		return func(a *attempt) { change(a.before); change(a.after) }
	}
	for name, test := range map[string]struct {
		change func(*attempt)
		want   string
	}{
		"another group":              {func(a *attempt) { a.request.Resource.Group = "other.example" }, target},
		"another version":            {func(a *attempt) { a.request.Resource.Version = "v1" }, target},
		"another resource":           {func(a *attempt) { a.request.Resource.Resource = "deviceclaims" }, target},
		"a subresource":              {func(a *attempt) { a.request.SubResource = "status" }, target},
		"another namespace":          {func(a *attempt) { a.request.Namespace = "other" }, target},
		"no name":                    {func(a *attempt) { a.request.Name = "" }, target},
		"a create":                   {func(a *attempt) { a.request.Operation = admissionv1.Create }, target},
		"a delete":                   {func(a *attempt) { a.request.Operation = admissionv1.Delete }, target},
		"another caller":             {func(a *attempt) { a.handler.UUIDCompleter = "uuid-completer" }, "only the configured UUID completer"},
		"a caller without a project": {func(a *attempt) { a.request.UserInfo.Extra = nil }, scope},
		"a caller outside the scope": {func(a *attempt) { a.handler.Projects = []string{"project-b"} }, scope},
		"an unresolved project":      {func(a *attempt) { a.identity.UID = "" }, identity},
		"another project's identity": {func(a *attempt) { a.identity.RouteName = "project-b" }, identity},
		"a caller without permission": {func(a *attempt) {
			a.handler.Authorize = func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error {
				return errors.New("no permission")
			}
		}, "no permission"},
		"a deleted Device":                  {func(a *attempt) { a.live = nil }, "current Device unavailable"},
		"a recreated Device":                {both(func(d *inventory.Device) { d.UID = "earlier-uid" }), pinned},
		"a stale version":                   {both(func(d *inventory.Device) { d.ResourceVersion = "6" }), pinned},
		"another claim":                     {both(func(d *inventory.Device) { d.Spec.ClaimRef.Name = "other" }), pinned},
		"another name":                      {both(func(d *inventory.Device) { d.Name = "other" }), pinned},
		"another object namespace":          {both(func(d *inventory.Device) { d.Namespace = "other" }), pinned},
		"a UUID recorded before the update": {func(a *attempt) { a.before.Spec.Identity.SystemUUID = "aaaa1000-0000-4000-8000-000000000002" }, pinned},
		"a UUID recorded on the Device": {func(a *attempt) {
			a.live[0].(*inventory.Device).Spec.Identity.SystemUUID = "aaaa1000-0000-4000-8000-000000000002"
		}, "serial-only Device"},
		"a UUID discovery did not observe": {func(a *attempt) { a.after.Spec.Identity.SystemUUID = "aaaa1000-0000-4000-8000-000000000002" }, pinned},
		"a label in the same write":        {func(a *attempt) { a.after.Labels = map[string]string{"added": "true"} }, pinned},
		"a label alone": {func(a *attempt) {
			a.after.Spec.Identity.SystemUUID, a.after.Labels = "", map[string]string{"added": "true"}
		}, pinned},
		"a UUID another Device records": {func(a *attempt) {
			a.live = append(a.live, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "elsewhere", UID: "other-uid"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uuid}}})
		}, SharedIdentity},
	} {
		t.Run(name, func(t *testing.T) {
			response := run(t, test.change)
			if response.Allowed || !strings.Contains(response.Result.Message, test.want) {
				t.Fatalf("allowed %v: %v, want %q", response.Allowed, response.Result, test.want)
			}
		})
	}
}

func TestCompletionRefusesEveryOtherDeviceField(t *testing.T) {
	const uuid = "aaaa1000-0000-4000-8000-000000000001"
	live := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: InventoryNamespace, UID: "server-uid", ResourceVersion: "7", Generation: 2}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot"}, Identity: inventory.DeviceIdentity{Model: "test", Serial: "serial-1"}, BMC: &inventory.BMC{Endpoint: "https://192.0.2.20:443"}}}
	for name, edit := range map[string]func(*inventory.Device){
		"nothing else":  func(*inventory.Device) {},
		"label":         func(d *inventory.Device) { d.Labels = map[string]string{"edited": "true"} },
		"annotation":    func(d *inventory.Device) { d.Annotations = map[string]string{"edited": "true"} },
		"finalizer":     func(d *inventory.Device) { d.Finalizers = []string{"example.com/hold"} },
		"owner":         func(d *inventory.Device) { d.OwnerReferences = []metav1.OwnerReference{{Name: "owner"}} },
		"claimRef":      func(d *inventory.Device) { d.Spec.ClaimRef.Name = "other" },
		"endpoint":      func(d *inventory.Device) { d.Spec.BMC = &inventory.BMC{Endpoint: "https://192.0.2.21:443"} },
		"no BMC":        func(d *inventory.Device) { d.Spec.BMC = nil },
		"lifecycle":     func(d *inventory.Device) { d.Spec.Lifecycle = inventory.DeviceDecommissioning },
		"function":      func(d *inventory.Device) { d.Spec.Function = "power" },
		"serial":        func(d *inventory.Device) { d.Spec.Identity.Serial = "other" },
		"model":         func(d *inventory.Device) { d.Spec.Identity.Model = "other" },
		"provider host": func(d *inventory.Device) { d.Spec.ProviderHostRef = &inventory.ExternalReference{ID: "other"} },
	} {
		for _, withUUID := range []bool{false, true} {
			after := live.DeepCopyObject().(*inventory.Device)
			after.APIVersion, after.Kind = inventory.GroupVersion.String(), "Device"
			before := after.DeepCopyObject().(*inventory.Device)
			edit(after)
			if withUUID {
				after.Spec.Identity.SystemUUID = uuid
			}
			var request admission.Request
			request.OldObject.Raw, _ = json.Marshal(before)
			request.Object.Raw, _ = json.Marshal(after)
			if got, want := onlyUUIDChange(request, live, uuid), withUUID && name == "nothing else"; got != want {
				t.Errorf("%s with UUID %v: %v", name, withUUID, got)
			}
		}
	}
}
