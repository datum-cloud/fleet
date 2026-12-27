package registration

import (
	"context"
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"go.datum.net/fleet/internal/assetnote"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody/creatorwebhook"
	"go.datum.net/fleet/internal/machineadmission"
	"go.datum.net/fleet/internal/powerwebhook"
)

// Transport serves the admission webhooks and a transport probe. All sit
// behind the same mutually authenticated TLS listener. The operation creator
// webhook and the asset note author webhooks share this server: they have the
// same caller, the same transport and the same provider scope, and keep no
// state. The Machine power webhook shares it for the same reasons, across every
// consuming project, and so do the Machine protection webhook and the
// Installation status webhook, whose one writer is the power webhook's.
func (handler *Handler) Transport(creator *creatorwebhook.Handler, power *powerwebhook.Handler, protection *machineadmission.Protector) http.Handler {
	base := handler.Log
	if base.GetSink() == nil {
		base = ctrl.Log.WithName("registration")
	}
	mux := http.NewServeMux()
	serve := func(path string, inner admission.Handler) {
		log := base.WithValues("webhook", path)
		mux.Handle(path, &admission.Webhook{Handler: decisions{inner: inner}, LogConstructor: func(_ logr.Logger, request *admission.Request) logr.Logger {
			return admission.DefaultLogConstructor(log, request)
		}})
	}
	serve(customerPreflightPath, admission.HandlerFunc(handler.customerPreflight))
	serve("/validate-device-uuid", admission.HandlerFunc(handler.completeUUID))
	serve("/validate-registration", handler)
	serve(ClaimDeletionPath, admission.HandlerFunc(handler.guardClaimDeletion))
	serve(ClaimModelPath, admission.HandlerFunc(handler.checkClaimModel))
	serve(CommissioningPlanPath, admission.HandlerFunc(handler.guardCommissioningPlan))
	serve(creatorwebhook.Path, creator)
	serve(powerwebhook.Path, power)
	installationStatus := &powerwebhook.InstallationStatusHandler{}
	if power != nil {
		installationStatus.Writer = power.Writer
	}
	serve(powerwebhook.InstallationStatusPath, installationStatus)
	serve(machineadmission.ProtectPath, protection)
	serve(machineadmission.MutatePath, machineadmission.Mutator{})
	serve(machineadmission.ValidatePath, machineadmission.Validator{})
	serve(cleaning.WebhookPath, cleaning.Webhook{})
	serve(assetnote.MutatePath, assetnote.Mutator{Projects: handler.Projects})
	serve(assetnote.ValidatePath, assetnote.Validator{Projects: handler.Projects})
	mux.HandleFunc("/transportz", func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	})
	return mux
}

type decisions struct {
	inner admission.Handler
}

func (d decisions) Handle(ctx context.Context, request admission.Request) admission.Response {
	log := logr.FromContextOrDiscard(ctx).WithValues("dryRun", request.DryRun != nil && *request.DryRun, "kind", request.Kind.Kind, "operation", request.Operation, "subResource", request.SubResource, "userUID", request.UserInfo.UID)
	defer func() {
		// The webhook outside recovers the panic and refuses the request with
		// this code and message.
		if recovered := recover(); recovered != nil {
			log.Info("admission refused", "code", http.StatusInternalServerError, "reason", fmt.Sprintf("panic: %v [recovered]", recovered))
			panic(recovered)
		}
	}()
	response := d.inner.Handle(ctx, request)
	if response.Allowed {
		log.V(1).Info("admission allowed")
		return response
	}
	var code int32
	var reason string
	if response.Result != nil {
		code, reason = response.Result.Code, response.Result.Message
	}
	log.Info("admission refused", "code", code, "reason", reason)
	return response
}
