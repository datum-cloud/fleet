package registration

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func (handler *Handler) completeUUID(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != inventory.GroupVersion.Group || request.Resource.Version != "v1alpha1" || request.Resource.Resource != "devices" || request.SubResource != "" || request.Namespace != InventoryNamespace || request.Name == "" || request.Operation != admissionv1.Update {
		return admission.Denied("UUID assignment requires updating a persisted Device in the inventory namespace; UUID-bearing creates are disabled")
	}
	if handler.UUIDCompleter != "" && request.UserInfo.Username != handler.UUIDCompleter {
		return admission.Denied("only the configured UUID completer may complete a Device UUID")
	}
	name, err := projectName(request.UserInfo)
	if err != nil || !slices.Contains(handler.Projects, name) {
		return admission.Denied("trusted provider scope required")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return admission.Denied("provider identity unavailable")
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("completeuuid", inventory.GroupVersion, "devices", request.Name)); err != nil {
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
	live.Spec.Identity.SystemUUID = uuid
	if err := handler.duplicates(ctx, name, &live); err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("observed UUID on current Device")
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
