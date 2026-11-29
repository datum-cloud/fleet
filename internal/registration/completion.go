package registration

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const reservationNamespace = "fleet-uuid-reservations"

func (handler *Handler) completeUUID(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != inventory.GroupVersion.Group || request.Resource.Version != "v1alpha1" || request.Resource.Resource != "devices" || request.SubResource != "" || request.Namespace != InventoryNamespace || request.Name == "" || request.Operation != admissionv1.Update {
		return admission.Denied("UUID assignment requires updating a persisted Device in the inventory namespace; UUID-bearing creates are disabled")
	}
	name, err := projectName(request.UserInfo)
	if err != nil || !slices.Contains(handler.Projects, name) || handler.ReservationReader == nil {
		return admission.Denied("trusted provider scope and reservation store required")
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
	var reservation corev1.ConfigMap
	expected := map[string]string{"authority": project.Identity.AuthorityID, "projectUID": string(project.Identity.UID), "deviceUID": string(live.UID), "deviceName": live.Name, "claimName": live.Spec.ClaimRef.Name, "projects": strings.Join(handler.Projects, ",")}
	if err := handler.ReservationReader.Get(ctx, client.ObjectKey{Namespace: reservationNamespace, Name: uuid}, &reservation); err != nil || reservation.Immutable == nil || !*reservation.Immutable || reservation.DeletionTimestamp != nil || len(reservation.OwnerReferences) != 0 || !reflect.DeepEqual(reservation.Data, expected) {
		return admission.Denied("no matching immutable UUID reservation")
	}
	live.Spec.Identity.SystemUUID = uuid
	if err := handler.duplicates(ctx, name, &live); err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("reserved, observed UUID on current Device")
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
