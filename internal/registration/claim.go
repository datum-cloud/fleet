package registration

import (
	"context"
	"fmt"
	"slices"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// ClaimDeletionPath serves the DeviceClaim deletion guard.
const ClaimDeletionPath = "/validate-deviceclaim-deletion"

// guardClaimDeletion refuses the delete of a DeviceClaim while a
// MachineCapacity in its namespace names it: the claim is the capacity's
// slot, and a capacity whose slot is gone could never be attached. A delete
// outside the provider scope, or one the guard cannot check, is refused; no
// capacity can be registered outside the scope, so a provider keeps its
// inventory there. A delete in a namespace that is being deleted is
// admitted, as Device deletion protection admits it.
func (handler *Handler) guardClaimDeletion(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != inventory.GroupVersion.Group || request.Resource.Resource != "deviceclaims" || request.SubResource != "" || request.Operation != admissionv1.Delete || request.Name == "" {
		return admission.Denied("the DeviceClaim guard admits only DeviceClaim deletes")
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
	// The one teardown exemption Device deletion protection grants: a
	// namespace being deleted takes its claims with it, so namespace
	// deletion finishes. Garbage collection gets no exemption of its own.
	if ending, err := namespaceEnding(ctx, project, request.Namespace); err != nil {
		return admission.Denied("the DeviceClaim's namespace is unavailable")
	} else if ending {
		return admission.Allowed("the DeviceClaim's namespace is being deleted")
	}
	var capacities metal.MachineCapacityList
	if err := project.Client.List(ctx, &capacities, client.InNamespace(request.Namespace)); err != nil {
		return admission.Denied("the capacities that may name the DeviceClaim are unavailable")
	}
	for _, capacity := range capacities.Items {
		if capacity.Spec.DeviceClaimRef.Name == request.Name {
			return admission.Denied(fmt.Sprintf("capacity %s names the DeviceClaim; delete the capacity first", capacity.Name))
		}
	}
	return admission.Allowed("no capacity names the DeviceClaim")
}

func namespaceEnding(ctx context.Context, project Project, name string) (bool, error) {
	var namespace corev1.Namespace
	err := project.Client.Get(ctx, client.ObjectKey{Name: name}, &namespace)
	return !namespace.DeletionTimestamp.IsZero(), err
}
