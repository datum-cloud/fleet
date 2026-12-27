package powerwebhook

import (
	"context"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// InstallationStatusPath is where the Installation status handler is served.
const InstallationStatusPath = "/validate-installation-status"

// InstallationStatusHandler admits Installation status writes from the writer
// alone. Unlike Machine status, no part of it has another writer, so the
// handler does not compare the old and new objects.
type InstallationStatusHandler struct {
	// Writer is the username of the manager's Milo identity, the same one
	// that writes Machine power. Empty refuses every status write.
	Writer string
}

func (h *InstallationStatusHandler) Handle(_ context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != metal.GroupVersion.Group || request.Resource.Resource != "installations" || request.SubResource != "status" || request.Operation != admissionv1.Update {
		return admission.Denied("unsupported Installation status admission request")
	}
	if h.Writer != "" && request.UserInfo.Username == h.Writer {
		return admission.Allowed("the Fleet manager writes Installation status")
	}
	return admission.Denied("only the Fleet manager writes Installation status")
}
