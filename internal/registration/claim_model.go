package registration

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// ClaimModelPath serves the DeviceClaim hardware model check.
const ClaimModelPath = "/validate-deviceclaim-model"

// checkClaimModel admits a DeviceClaim create, or an update that changes its
// DeviceType, only when the DeviceType exists in the claim's namespace, is
// not being deleted, and fits the claim's placement: a RackUnits placement
// spans the model's recorded height, and a ZeroU placement names a model
// that records no height above zero. An update that keeps the reference,
// including one to a stored claim that has none, is admitted. For a claim
// that names a model, the packaged webhook routes no other update, so an
// outage never blocks an edit that keeps it, such as a finalizer removal. A
// claim stored without a model sends every update through the webhook, so an
// outage blocks its finalizer removal until it is re-imported or deleted.
// The DeviceType is read with the service's credentials, as the deletion
// guard reads capacities: the check reveals only whether a model the caller
// named exists and fits.
func (handler *Handler) checkClaimModel(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != inventory.GroupVersion.Group || request.Resource.Resource != "deviceclaims" || request.SubResource != "" || (request.Operation != admissionv1.Create && request.Operation != admissionv1.Update) {
		return admission.Denied("the DeviceClaim model check admits only DeviceClaim creates and updates")
	}
	var claim inventory.DeviceClaim
	if err := json.Unmarshal(request.Object.Raw, &claim); err != nil {
		return admission.Denied("the DeviceClaim could not be decoded")
	}
	if request.Operation == admissionv1.Update {
		var previous inventory.DeviceClaim
		if err := json.Unmarshal(request.OldObject.Raw, &previous); err != nil {
			return admission.Denied("the stored DeviceClaim could not be decoded")
		}
		if previous.Spec.DeviceTypeRef == claim.Spec.DeviceTypeRef {
			return admission.Allowed("the DeviceClaim keeps its hardware model")
		}
	}
	name, err := projectName(request.UserInfo)
	if err != nil {
		return admission.Denied(err.Error())
	}
	if !slices.Contains(handler.Projects, name) {
		return admission.Denied("project is outside the configured provider registration scope")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return admission.Denied("provider project lifetime is unavailable")
	}
	reference := claim.Spec.DeviceTypeRef.Name
	if reference == "" {
		return admission.Denied("a DeviceClaim names its hardware model in spec.deviceTypeRef")
	}
	var model inventory.DeviceType
	if err := project.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: reference}, &model); apierrors.IsNotFound(err) {
		return admission.Denied(fmt.Sprintf("hardware model %s is not in the catalog; record the DeviceType first", reference))
	} else if err != nil {
		return admission.Denied("the hardware catalog is unavailable")
	}
	if !model.DeletionTimestamp.IsZero() {
		return admission.Denied(fmt.Sprintf("hardware model %s is being deleted", reference))
	}
	if err := inventory.ClaimFitsModel(&claim, &model); err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("the DeviceClaim names a catalog model that fits its placement")
}
