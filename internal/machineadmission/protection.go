package machineadmission

import (
	"context"
	"encoding/json"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"go.datum.net/fleet/internal/allocation"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
)

// ProtectPath is where the protection handler is served.
const ProtectPath = "/validate-machine-protection"

// Protector refuses an update that removes the protection finalizer from a
// Machine. The finalizer is what holds a Machine until its server, quota
// claim and network attachments are released, and anyone who may update or
// patch a Machine could otherwise remove it. Only Remover, which releases
// them first, may. Like the other handlers it reads nothing and keeps no
// state.
type Protector struct {
	// Remover is the username of the manager's Milo identity. Empty refuses
	// every removal.
	Remover string
}

func (p *Protector) Handle(_ context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != metal.GroupVersion.Group || request.Resource.Resource != "machines" || request.SubResource != "" || request.Operation != admissionv1.Update {
		return admission.Denied("unsupported Machine protection admission request")
	}
	var object, previous map[string]any
	if err := json.Unmarshal(request.Object.Raw, &object); err != nil {
		return admission.Denied("the Machine could not be decoded")
	}
	if err := json.Unmarshal(request.OldObject.Raw, &previous); err != nil {
		return admission.Denied("the Machine could not be decoded")
	}
	if !slices.Contains(finalizers(previous), allocation.MachineFinalizer) || slices.Contains(finalizers(object), allocation.MachineFinalizer) {
		return admission.Allowed("the protection finalizer is not removed")
	}
	if p.Remover != "" && request.UserInfo.Username == p.Remover {
		return admission.Allowed("the manager removes the finalizer it released")
	}
	return admission.Denied("only Fleet removes the protection finalizer, once the Machine is released; delete the Machine instead")
}
