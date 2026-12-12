package registration

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	admissionregistration "k8s.io/api/admissionregistration/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		device.Spec.BMC = &inventory.BMC{Endpoint: "https://192.0.2.20:443"}
		must(api.admin.Update(ctx, device))
		stamp := metav1.Now()
		device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: device.Spec.BMC.Endpoint, Inventory: &inventory.ObservedInventory{Endpoint: device.Spec.BMC.Endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{ID: "system", UUID: uuid, SerialNumber: name}}}}
		for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
			device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: device.Generation, LastTransitionTime: stamp, Reason: "Synthetic"})
		}
		must(api.admin.Status().Update(ctx, device))
		devices = append(devices, device)
	}
	patch := func(actor client.Client, device *inventory.Device, extra string, opts ...client.PatchOption) error {
		return actor.Patch(ctx, device.DeepCopyObject().(*inventory.Device), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"resourceVersion":"`+device.ResourceVersion+`"`+extra+`},"spec":{"identity":{"systemUUID":"`+uuid+`"}}}`)), opts...)
	}
	if err := patch(api.admin, devices[0], "", client.DryRunAll); err != nil {
		t.Fatalf("stock CRD refuses evidence-backed completion: %v", err)
	}
	target, other := devices[0], devices[1]
	handler := &Handler{Projects: []string{"datum-cloud"}, Authorize: Authorize, Resolve: func(context.Context, string) (Project, error) {
		return Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "datum-cloud", UID: "project-uid"}, Client: api.admin}, nil
	}}
	server := httptest.NewTLSServer(handler.Transport(nil, nil, nil))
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
	api.eventually("second Device eligible without configuration", func() bool { return patch(operator, other, "", client.DryRunAll) == nil })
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
	requireDenied(t, patch(operator, other, ""), "shares recorded hardware identity")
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

func TestDeviceUUIDCompletionSchema(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()
	const endpoint = "https://192.0.2.30:443"
	const observed = "aaaa1000-0000-4000-8000-000000000001"
	evidence := func(device *inventory.Device) {
		stamp := metav1.Now()
		device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: endpoint, Inventory: &inventory.ObservedInventory{Endpoint: endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{ID: "system", UUID: observed, SerialNumber: device.Spec.Identity.Serial}}}}
		device.Status.Conditions = nil
		for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
			device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: device.Generation, LastTransitionTime: stamp, Reason: "Synthetic"})
		}
	}
	probeSerial := func(name, serial string, alter func(*inventory.Device)) *inventory.Device {
		t.Helper()
		device := api.device(name, InventoryNamespace, serial, "")
		device.Spec.BMC = &inventory.BMC{Endpoint: endpoint}
		if err := api.admin.Update(ctx, device); err != nil {
			t.Fatal(err)
		}
		evidence(device)
		if alter != nil {
			alter(device)
		}
		if err := api.admin.Status().Update(ctx, device); err != nil {
			t.Fatal(err)
		}
		return device
	}
	probe := func(name string, alter func(*inventory.Device)) *inventory.Device {
		t.Helper()
		return probeSerial(name, "serial-"+name, alter)
	}
	refused := func(label string, err error) {
		t.Helper()
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "identity is immutable") {
			t.Errorf("%s: %v", label, err)
		}
	}
	patch := func(device *inventory.Device, body string, options ...client.PatchOption) error {
		return api.admin.Patch(ctx, device.DeepCopyObject().(*inventory.Device), client.RawPatch(types.MergePatchType, []byte(body)), options...)
	}
	addUUID := func(value string, extra string) string {
		return `{"spec":{` + extra + `"identity":{"systemUUID":"` + value + `"}}}`
	}

	unobserved := api.device("unobserved", InventoryNamespace, "serial-unobserved", "")
	unobserved.Spec.BMC = &inventory.BMC{Endpoint: endpoint}
	if err := api.admin.Update(ctx, unobserved); err != nil {
		t.Fatal(err)
	}
	refused("completion without discovery evidence", patch(unobserved, addUUID(observed, "")))
	evidence(unobserved)
	forged, err := json.Marshal(map[string]any{"spec": map[string]any{"identity": map[string]any{"systemUUID": observed}}, "status": unobserved.Status})
	if err != nil {
		t.Fatal(err)
	}
	refused("completion with evidence written through the main resource", patch(unobserved, string(forged)))

	for name, alter := range map[string]func(*inventory.Device){
		"unauthenticated":     func(d *inventory.Device) { d.Status.Conditions[0].Status = metav1.ConditionUnknown },
		"undiscovered":        func(d *inventory.Device) { d.Status.Conditions[1].Status = metav1.ConditionUnknown },
		"mismatched":          func(d *inventory.Device) { d.Status.Conditions[2].Status = metav1.ConditionFalse },
		"shared-key":          func(d *inventory.Device) { d.Status.Conditions[3].Status = metav1.ConditionFalse },
		"attempted-elsewhere": func(d *inventory.Device) { d.Status.Discovery.LastAttemptEndpoint = "https://192.0.2.31:443" },
		"ambiguous": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems = append(d.Status.Discovery.Inventory.Systems, inventory.ObservedSystem{ID: "other", UUID: observed, SerialNumber: d.Spec.Identity.Serial})
		},
		"moved": func(d *inventory.Device) { d.Status.Discovery.Inventory.Endpoint = "https://192.0.2.31:443" },
		"failed": func(d *inventory.Device) {
			later := metav1.NewTime(d.Status.Discovery.LastAttemptAt.Add(time.Minute))
			d.Status.Discovery.LastAttemptAt = &later
		},
		"serial": func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems[0].SerialNumber = "another-serial" },
		"zero": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems[0].UUID = "00000000-0000-0000-0000-000000000000"
		},
		"ones": func(d *inventory.Device) {
			d.Status.Discovery.Inventory.Systems[0].UUID = "ffffffff-ffff-ffff-ffff-ffffffffffff"
		},
	} {
		device := probe(name, alter)
		value := device.Status.Discovery.Inventory.Systems[0].UUID
		refused(name+" evidence", patch(device, addUUID(value, "")))
	}

	for index, serial := range append([]string{" ", " Unknown "}, placeholderSerials...) {
		device := probeSerial(fmt.Sprintf("placeholder-%d", index), serial, nil)
		refused("placeholder serial "+serial, patch(device, addUUID(observed, "")))
	}
	leaving := probe("leaving", nil)
	refused("completion while leaving Active", patch(leaving, addUUID(observed, `"lifecycle":"Decommissioning",`), client.DryRunAll))
	for _, lifecycle := range []inventory.DeviceLifecycle{inventory.DeviceDecommissioning, inventory.DeviceRetired} {
		api.setLifecycle(leaving, lifecycle)
		refused("completion while "+string(lifecycle), patch(leaving, addUUID(observed, "")))
		if lifecycle == inventory.DeviceDecommissioning {
			refused("completion while returning to Active", patch(leaving, addUUID(observed, `"lifecycle":"Active",`), client.DryRunAll))
		}
	}

	device := probe("complete", nil)
	for label, body := range map[string]string{
		"another UUID":     addUUID("aaaa1000-0000-4000-8000-000000000002", ""),
		"endpoint change":  addUUID(observed, `"bmc":{"endpoint":"https://192.0.2.31:443"},`),
		"model change":     `{"spec":{"identity":{"systemUUID":"` + observed + `","model":"different"}}}`,
		"serial change":    `{"spec":{"identity":{"systemUUID":"` + observed + `","serial":"different"}}}`,
		"serial removed":   `{"spec":{"identity":{"systemUUID":"` + observed + `","serial":null}}}`,
		"manufacturer set": `{"spec":{"identity":{"systemUUID":"` + observed + `","manufacturer":"different"}}}`,
	} {
		refused("completion with "+label, patch(device, body, client.DryRunAll))
	}
	if err := patch(device, addUUID(observed, "")); err != nil {
		t.Fatalf("completion from current discovery: %v", err)
	}
	var stored inventory.Device
	if err := api.admin.Get(ctx, client.ObjectKeyFromObject(device), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.UID != device.UID || stored.Spec.Identity.SystemUUID != observed {
		t.Fatal("completion did not persist on the original Device")
	}
	for _, value := range []string{`null`, `"aaaa1000-0000-4000-8000-000000000002"`} {
		refused("completed UUID changed to "+value, patch(&stored, `{"spec":{"identity":{"systemUUID":`+value+`}}}`))
	}
}
