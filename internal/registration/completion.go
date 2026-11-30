package registration

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	strictjson "sigs.k8s.io/json"
)

type CompletionBinding struct {
	Authority  string `json:"authority"`
	Projects   string `json:"projects"`
	ProjectUID string `json:"projectUID"`
	Namespace  string `json:"namespace"`
	DeviceName string `json:"deviceName"`
	DeviceUID  string `json:"deviceUID"`
	ClaimName  string `json:"claimName"`
	Serial     string `json:"serial"`
	SystemUUID string `json:"systemUUID"`
}

func ParseCompletionBinding(raw, authority string, projects []string) (CompletionBinding, error) {
	var binding CompletionBinding
	if raw == "" {
		return binding, nil
	}
	violations, err := strictjson.UnmarshalStrict([]byte(raw), &binding)
	if err != nil || len(violations) > 0 {
		return CompletionBinding{}, errors.New("uuid-completion-binding requires one strict JSON object with known, unique fields")
	}
	for _, field := range []string{binding.Authority, binding.Projects, binding.ProjectUID, binding.DeviceName, binding.DeviceUID, binding.ClaimName, binding.Serial} {
		if strings.TrimSpace(field) == "" {
			return CompletionBinding{}, errors.New("uuid-completion-binding requires all identity and scope fields")
		}
	}
	if binding.Authority != authority || binding.Projects != strings.Join(projects, ",") || binding.Namespace != InventoryNamespace || !validCompletionUUID(binding.SystemUUID) {
		return CompletionBinding{}, errors.New("uuid-completion-binding requires configured authority, exact sorted provider scope, inventory namespace and canonical UUID")
	}
	return binding, nil
}

func (handler *Handler) completeUUID(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != inventory.GroupVersion.Group || request.Resource.Version != "v1alpha1" || request.Resource.Resource != "devices" || request.SubResource != "" || request.Namespace != InventoryNamespace || request.Name == "" || request.Operation != admissionv1.Update {
		return admission.Denied("UUID assignment requires updating a persisted Device in the inventory namespace; UUID-bearing creates are disabled")
	}
	name, err := projectName(request.UserInfo)
	if err != nil || !slices.Contains(handler.Projects, name) || handler.binding == (CompletionBinding{}) {
		return admission.Denied("trusted provider scope and reviewed completion binding required")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return admission.Denied("provider identity unavailable")
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, "completeuuid", inventory.GroupVersion.Group, "devices", request.Name); err != nil {
		return admission.Denied(err.Error())
	}
	var live inventory.Device
	if err := project.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Name}, &live); err != nil {
		return admission.Denied("current Device unavailable")
	}
	uuid, err := ObservedCompletionUUID(&live, time.Now())
	if err != nil {
		return admission.Denied(err.Error())
	}
	if !onlyUUIDChange(request, &live, uuid) {
		return admission.Denied("expected only the observed UUID on the current Device UID, claim and resourceVersion")
	}
	expected := CompletionBinding{Authority: project.Identity.AuthorityID, Projects: strings.Join(handler.Projects, ","), ProjectUID: string(project.Identity.UID), Namespace: live.Namespace, DeviceName: live.Name, DeviceUID: string(live.UID), ClaimName: live.Spec.ClaimRef.Name, Serial: live.Spec.Identity.Serial, SystemUUID: uuid}
	if handler.binding != expected {
		return admission.Denied("observed Device does not match the reviewed UUID completion binding")
	}
	live.Spec.Identity.SystemUUID = uuid
	if err := handler.duplicates(ctx, name, &live); err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("reviewed, observed UUID on current Device")
}

func onlyUUIDChange(request admission.Request, live *inventory.Device, uuid string) bool {
	var oldDevice inventory.Device
	if json.Unmarshal(request.OldObject.Raw, &oldDevice) != nil || oldDevice.UID != live.UID || oldDevice.ResourceVersion != live.ResourceVersion || oldDevice.Namespace != live.Namespace || oldDevice.Name != live.Name || oldDevice.Spec.ClaimRef != live.Spec.ClaimRef || oldDevice.Spec.Identity.SystemUUID != "" {
		return false
	}
	var before, after unstructured.Unstructured
	if before.UnmarshalJSON(request.OldObject.Raw) != nil || after.UnmarshalJSON(request.Object.Raw) != nil {
		return false
	}
	if err := unstructured.SetNestedField(before.Object, uuid, "spec", "identity", "systemUUID"); err != nil {
		return false
	}
	for _, obj := range []*unstructured.Unstructured{&before, &after} {
		unstructured.RemoveNestedField(obj.Object, "metadata", "generation")
		unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	}
	return reflect.DeepEqual(before.Object, after.Object)
}
