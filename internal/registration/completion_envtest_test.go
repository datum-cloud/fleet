package registration

import (
	"context"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	admissionregistration "k8s.io/api/admissionregistration/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

func TestDeviceUUIDCompletionAPI(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	const dir = "../../config/components/device-uuid-completion/"
	const uuid = "aaaa1000-0000-4000-8000-000000000001"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	file := func(name string) []byte { data, err := os.ReadFile(dir + name); must(err); return data }
	devices := []*inventory.Device{}
	for _, name := range []string{"first", "second"} {
		device := api.device(name, "default", name, "")
		device.Spec.BMC = &inventory.BMC{Endpoint: "https://bmc.example.test"}
		must(api.admin.Update(ctx, device))
		stamp := metav1.Now()
		device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: device.Spec.BMC.Endpoint, Inventory: &inventory.ObservedInventory{Endpoint: device.Spec.BMC.Endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{ID: "system", UUID: uuid, SerialNumber: name}}}}
		for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
			device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: device.Generation, LastTransitionTime: stamp, Reason: "Synthetic"})
		}
		must(api.admin.Status().Update(ctx, device))
		devices = append(devices, device)
	}
	patch := func(actor client.Client, device *inventory.Device, extra string) error {
		return actor.Patch(ctx, device.DeepCopyObject().(*inventory.Device), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"resourceVersion":"`+device.ResourceVersion+`"`+extra+`},"spec":{"identity":{"systemUUID":"`+uuid+`"}}}`)))
	}
	if err := patch(api.admin, devices[0], ""); !apierrors.IsInvalid(err) {
		t.Fatalf("stock CRD: %v", err)
	}
	target, other := devices[0], devices[1]
	binding := CompletionBinding{Authority: "milo", Projects: "datum-cloud", ProjectUID: "project-uid", Namespace: target.Namespace, DeviceName: target.Name, DeviceUID: string(target.UID), ClaimName: target.Spec.ClaimRef.Name, Serial: target.Spec.Identity.Serial, SystemUUID: uuid}
	handler := &Handler{Projects: []string{"datum-cloud"}, binding: binding, Authorize: Authorize, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "datum-cloud", UID: "project-uid"}, Client: api.admin}, nil
	}}
	server := httptest.NewTLSServer(handler.Transport(nil, nil))
	defer server.Close()
	var config admissionregistration.ValidatingWebhookConfiguration
	must(yaml.UnmarshalStrict(file("webhook.yaml"), &config))
	url := server.URL + "/validate-device-uuid"
	config.Webhooks[0].ClientConfig = admissionregistration.WebhookClientConfig{URL: &url, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	must(api.admin.Create(ctx, &config))
	operator := api.actor("operator", "system:masters")
	create := func() error {
		return operator.Create(ctx, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "create-probe", Namespace: "default"}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "installation"}, Identity: inventory.DeviceIdentity{Model: "test", SystemUUID: uuid}}}, client.DryRunAll)
	}
	api.eventually("UUID create freeze", func() bool { return apierrors.IsForbidden(create()) })
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	crd.SetName("devices.fleet.datumapis.com")
	must(api.admin.Patch(ctx, crd, client.RawPatch(types.JSONPatchType, file("transition.json"))))
	if err := patch(operator, other, ""); !apierrors.IsForbidden(err) {
		t.Fatalf("other UID: %v", err)
	}
	if err := patch(operator, target, `,"labels":{"added":"true"}`); !apierrors.IsForbidden(err) {
		t.Fatalf("mixed write: %v", err)
	}
	role := &rbac.Role{ObjectMeta: metav1.ObjectMeta{Name: "patch-only", Namespace: "default"}, Rules: []rbac.PolicyRule{{APIGroups: []string{inventory.GroupVersion.Group}, Resources: []string{"devices"}, Verbs: []string{"patch"}}}}
	must(api.admin.Create(ctx, role))
	must(api.admin.Create(ctx, &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: role.Namespace}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name}, Subjects: []rbac.Subject{{Kind: "User", Name: "patch-only"}}}))
	requireDenied(t, patch(api.actor("patch-only"), target, ""), "completeuuid")
	legacy := api.device("legacy", "default", target.Name, "")
	if err := patch(operator, target, ""); !apierrors.IsForbidden(err) {
		t.Fatalf("existing alias collision: %v", err)
	}
	must(api.admin.Delete(ctx, legacy))
	role.Rules = append(role.Rules, rbac.PolicyRule{APIGroups: []string{inventory.GroupVersion.Group}, Resources: []string{"devices"}, Verbs: []string{"completeuuid"}, ResourceNames: []string{target.Name}})
	must(api.admin.Update(ctx, role))
	limited := api.actor("patch-only")
	requireDenied(t, patch(limited, other, ""), "completeuuid")
	must(patch(limited, target, ""))
	var stored inventory.Device
	must(api.admin.Get(ctx, client.ObjectKeyFromObject(target), &stored))
	if stored.UID != target.UID || stored.Spec.Identity.SystemUUID != uuid {
		t.Fatal("completion did not persist on original Device")
	}
	for _, value := range []string{`null`, `"aaaa1000-0000-4000-8000-000000000002"`} {
		if err := limited.Patch(ctx, &stored, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"identity":{"systemUUID":`+value+`}}}`))); err == nil {
			t.Fatalf("completed UUID changed to %s", value)
		}
	}
	server.Close()
	if err := create(); err == nil {
		t.Fatal("UUID create allowed while webhook offline")
	}
}

func TestDeviceUUIDTransitionSchemaWithoutWebhook(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	device := api.device("schema-probe", InventoryNamespace, "example-serial", "")
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	crd.SetName("devices.fleet.datumapis.com")
	transition, err := os.ReadFile("../../config/components/device-uuid-completion/transition.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.admin.Patch(ctx, crd, client.RawPatch(types.JSONPatchType, transition)); err != nil {
		t.Fatal(err)
	}
	const addUUID = `"systemUUID":"aaaa1000-0000-4000-8000-000000000001"`
	patch := func(fields string, options ...client.PatchOption) error {
		return api.admin.Patch(ctx, device.DeepCopyObject().(*inventory.Device), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"identity":{`+fields+`}}}`)), options...)
	}
	api.eventually("schema accepts serial-only UUID completion", func() bool { return patch(addUUID, client.DryRunAll) == nil })
	for _, extra := range []string{`"model":"different"`, `"model":null`, `"serial":"different"`, `"serial":null`, `"manufacturer":"different"`, `"unidentified":true,"unidentifiedReason":"unknown"`} {
		if err := patch(addUUID + "," + extra); !apierrors.IsInvalid(err) {
			t.Fatalf("completion with %s: %v", extra, err)
		}
	}
	if err := patch(addUUID); err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{`"systemUUID":null`, `"systemUUID":"aaaa1000-0000-4000-8000-000000000002"`} {
		if err := patch(fields); !apierrors.IsInvalid(err) {
			t.Fatalf("completed identity change %s: %v", fields, err)
		}
	}
}
