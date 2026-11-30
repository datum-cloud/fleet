package registration

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	admissionregistration "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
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
	must(api.admin.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: reservationNamespace}}))
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(file("ledger.yaml")), 4096)
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		must(err)
		must(api.admin.Create(ctx, &obj))
	}
	api.eventually("append-only ledger", func() bool {
		return apierrors.IsInvalid(api.admin.Create(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: reservationNamespace}}, client.DryRunAll))
	})
	handler := &Handler{Projects: []string{"datum-cloud"}, ReservationReader: api.admin, Authorize: Authorize, Resolve: func(context.Context, string) (Project, error) {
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
	if err := patch(operator, devices[0], ""); !apierrors.IsForbidden(err) {
		t.Fatalf("unreserved: %v", err)
	}
	type result struct {
		device *inventory.Device
		record *core.ConfigMap
		err    error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, device := range devices {
		go func() {
			record := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: uuid, Namespace: reservationNamespace}, Immutable: ptr.To(true), Data: map[string]string{"authority": "milo", "projectUID": "project-uid", "deviceName": device.Name, "deviceUID": string(device.UID), "claimName": "installation", "projects": "datum-cloud"}}
			<-start
			results <- result{device, record, api.admin.Create(ctx, record)}
		}()
	}
	close(start)
	var winner, loser result
	for range devices {
		attempt := <-results
		switch {
		case attempt.err == nil:
			winner = attempt
		case apierrors.IsAlreadyExists(attempt.err):
			loser = attempt
		default:
			t.Fatal(attempt.err)
		}
	}
	if winner.device == nil || loser.device == nil {
		t.Fatal("expected exactly one reservation winner")
	}
	if err := api.admin.Delete(ctx, winner.record); err == nil {
		t.Fatal("ledger deletion succeeded")
	}
	if err := patch(operator, loser.device, ""); !apierrors.IsForbidden(err) {
		t.Fatalf("other UID: %v", err)
	}
	if err := patch(operator, winner.device, `,"labels":{"added":"true"}`); !apierrors.IsForbidden(err) {
		t.Fatalf("mixed write: %v", err)
	}
	role := &rbac.Role{ObjectMeta: metav1.ObjectMeta{Name: "patch-only", Namespace: "default"}, Rules: []rbac.PolicyRule{{APIGroups: []string{inventory.GroupVersion.Group}, Resources: []string{"devices"}, Verbs: []string{"patch"}}}}
	must(api.admin.Create(ctx, role))
	must(api.admin.Create(ctx, &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: role.Namespace}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name}, Subjects: []rbac.Subject{{Kind: "User", Name: "patch-only"}}}))
	requireDenied(t, patch(api.actor("patch-only"), winner.device, ""), "completeuuid")
	legacy := api.device("legacy", "default", winner.device.Name, "")
	if err := patch(operator, winner.device, ""); !apierrors.IsForbidden(err) {
		t.Fatalf("existing alias collision: %v", err)
	}
	must(api.admin.Delete(ctx, legacy))
	role.Rules = append(role.Rules, rbac.PolicyRule{APIGroups: []string{inventory.GroupVersion.Group}, Resources: []string{"devices"}, Verbs: []string{"completeuuid"}, ResourceNames: []string{winner.device.Name}})
	must(api.admin.Update(ctx, role))
	limited := api.actor("patch-only")
	requireDenied(t, patch(limited, loser.device, ""), "completeuuid")
	must(patch(limited, winner.device, ""))
	var stored inventory.Device
	must(api.admin.Get(ctx, client.ObjectKeyFromObject(winner.device), &stored))
	if stored.UID != winner.device.UID || stored.Spec.Identity.SystemUUID != uuid {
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
