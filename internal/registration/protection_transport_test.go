package registration

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/machineadmission"
)

func TestTransportServesTheMachineProtectionWebhook(t *testing.T) {
	handler := (&Handler{}).Transport(nil, nil, &machineadmission.Protector{Remover: "manager-example"})
	review := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"review-example","operation":"UPDATE",` +
		`"resource":{"group":"metal.datumapis.com","version":"v1alpha1","resource":"machines"},"userInfo":{"username":"customer-example"},` +
		`"object":{"metadata":{}},"oldObject":{"metadata":{"finalizers":["fleet.datumapis.com/machine-protection"]}}}}`
	request := httptest.NewRequest(http.MethodPost, machineadmission.ProtectPath, strings.NewReader(review))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if body := response.Body.String(); !strings.Contains(body, `"allowed":false`) || !strings.Contains(body, "protection finalizer") {
		t.Fatalf("%d %s", response.Code, body)
	}
}
