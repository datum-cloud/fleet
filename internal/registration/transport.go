package registration

import (
	"net/http"

	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"go.datum.net/fleet/internal/assetnote"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody/creatorwebhook"
	"go.datum.net/fleet/internal/machineadmission"
	"go.datum.net/fleet/internal/powerwebhook"
)

// Transport serves the admission webhooks and a transport probe. All sit
// behind the same mutually authenticated TLS listener. The operation creator
// and asset note author webhooks share this server: they have the same
// caller, the same transport and the same provider scope, and keep no state.
// The Machine power webhook shares it for the same reasons, across every
// consuming project.
func (handler *Handler) Transport(creator *creatorwebhook.Handler, power *powerwebhook.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(customerPreflightPath, &admission.Webhook{Handler: admission.HandlerFunc(handler.customerPreflight)})
	mux.Handle("/validate-device-uuid", &admission.Webhook{Handler: admission.HandlerFunc(handler.completeUUID)})
	mux.Handle("/validate-registration", &admission.Webhook{Handler: handler})
	mux.Handle(creatorwebhook.Path, &admission.Webhook{Handler: creator})
	mux.Handle(powerwebhook.Path, &admission.Webhook{Handler: power})
	mux.Handle(machineadmission.MutatePath, &admission.Webhook{Handler: machineadmission.Mutator{}})
	mux.Handle(machineadmission.ValidatePath, &admission.Webhook{Handler: machineadmission.Validator{}})
	mux.Handle(assetnote.MutatePath, &admission.Webhook{Handler: assetnote.Mutator{Projects: handler.Projects}})
	mux.Handle(assetnote.ValidatePath, &admission.Webhook{Handler: assetnote.Validator{Projects: handler.Projects}})
	mux.Handle(cleaning.WebhookPath, &admission.Webhook{Handler: cleaning.Webhook{}})
	mux.HandleFunc("/transportz", func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	})
	return mux
}
