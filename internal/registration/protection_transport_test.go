package registration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody/creatorwebhook"
	"go.datum.net/fleet/internal/machineadmission"
	"go.datum.net/fleet/internal/powerwebhook"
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

func TestTransportServesTheInstallationStatusWebhook(t *testing.T) {
	const manager = "manager-example"
	for name, test := range map[string]struct {
		power *powerwebhook.Handler
		user  string
		want  string
	}{
		"the power writer": {&powerwebhook.Handler{Writer: manager}, manager, `"allowed":true`},
		"a customer":       {&powerwebhook.Handler{Writer: manager}, "customer-example", `"allowed":false`},
		"no power writer":  {nil, manager, `"allowed":false`},
	} {
		t.Run(name, func(t *testing.T) {
			review := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"review-example","operation":"UPDATE","subResource":"status",` +
				`"resource":{"group":"metal.datumapis.com","version":"v1alpha1","resource":"installations"},"userInfo":{"username":"` + test.user + `"}}}`
			request := httptest.NewRequest(http.MethodPost, powerwebhook.InstallationStatusPath, strings.NewReader(review))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			(&Handler{}).Transport(nil, test.power, nil).ServeHTTP(response, request)
			if body := response.Body.String(); !strings.Contains(body, test.want) {
				t.Fatalf("%d %s", response.Code, body)
			}
		})
	}
}

func TestTransportLogsEachRefusal(t *testing.T) {
	review := func(t *testing.T, handler http.Handler, path string, request admission.Request) string {
		t.Helper()
		body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: &request.AdmissionRequest})
		if err != nil {
			t.Fatal(err)
		}
		served := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		served.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, served)
		var answer admissionv1.AdmissionReview
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || answer.Response == nil {
			t.Fatalf("%d %s: %v", response.Code, response.Body, err)
		}
		if answer.Response.Allowed || answer.Response.Result == nil {
			t.Fatalf("the request was not refused: %s", response.Body)
		}
		return answer.Response.Result.Message
	}
	for name, scenario := range map[string]struct {
		path    string
		request func(*testing.T, *Handler, *inventory.Device) admission.Request
		user    string
		dryRun  bool
		panics  bool
	}{
		"dry run": {path: "/validate-registration", user: "operator", dryRun: true, request: func(t *testing.T, _ *Handler, device *inventory.Device) admission.Request {
			request := registrationRequest(t, device)
			request.Operation, request.SubResource = admissionv1.Update, "scale"
			return request
		}},
		// The test serves this path with a nil handler, which panics.
		"panic": {path: creatorwebhook.Path, user: "operator", panics: true, request: func(t *testing.T, _ *Handler, device *inventory.Device) admission.Request {
			request := registrationRequest(t, device)
			request.Resource.Group = ops.GroupVersion.Group
			return request
		}},
		"capacity": {path: "/validate-registration", user: "operator", request: func(t *testing.T, _ *Handler, device *inventory.Device) admission.Request {
			request := registrationRequest(t, device)
			request.Operation, request.SubResource = admissionv1.Update, "scale"
			return request
		}},
		"slot deletion": {path: ClaimDeletionPath, user: "operator", request: func(t *testing.T, handler *Handler, device *inventory.Device) admission.Request {
			capacity := planned(t, device)
			if err := providerClient(t, handler).Create(context.Background(), &capacity); err != nil {
				t.Fatal(err)
			}
			request := registrationRequest(t, device)
			request.Name, request.Operation, request.Object = device.Spec.ClaimRef.Name, admissionv1.Delete, runtime.RawExtension{}
			request.Kind = metav1.GroupVersionKind{Group: inventory.GroupVersion.Group, Version: "v1alpha1", Kind: "DeviceClaim"}
			request.Resource = metav1.GroupVersionResource{Group: inventory.GroupVersion.Group, Version: "v1alpha1", Resource: "deviceclaims"}
			return request
		}},
		"service identity": {path: "/validate-registration", user: "manager-example", request: func(t *testing.T, _ *Handler, device *inventory.Device) admission.Request {
			request := registrationRequest(t, device)
			request.UserInfo.Username = "manager-example"
			return request
		}},
	} {
		t.Run(name, func(t *testing.T) {
			handler, device := fixture(t)
			handler.Managers = []string{"manager-example"}
			var lines []string
			handler.Log = funcr.NewJSON(func(line string) { lines = append(lines, line) }, funcr.Options{})
			request := scenario.request(t, handler, device)
			if request.Kind.Kind == "" {
				request.Kind = metav1.GroupVersionKind{Group: "metal.datumapis.com", Version: "v1alpha1", Kind: "MachineCapacity"}
			}
			if scenario.dryRun {
				request.DryRun = &scenario.dryRun
			}
			reason := review(t, handler.Transport(nil, nil, nil), scenario.path, request)
			if strings.HasPrefix(reason, "panic: ") != scenario.panics {
				t.Fatalf("answered %q, want a panic: %t", reason, scenario.panics)
			}
			var refusals []map[string]any
			for _, line := range lines {
				var entry map[string]any
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatalf("%s: %v", line, err)
				}
				if entry["msg"] == "admission refused" {
					refusals = append(refusals, entry)
				}
				for _, secret := range []string{"client-" + request.Name, "resourcemanager.miloapis.com", "SERIAL-1"} {
					if strings.Contains(line, secret) {
						t.Errorf("the log carries %q: %s", secret, line)
					}
				}
			}
			if len(refusals) != 1 {
				t.Fatalf("refusals logged: %d, want 1: %v", len(refusals), lines)
			}
			for key, want := range map[string]any{"reason": reason, "user": scenario.user, "userUID": "actor-1", "kind": request.Kind.Kind, "operation": string(request.Operation), "name": request.Name, "namespace": request.Namespace, "requestID": string(request.UID), "webhook": scenario.path, "dryRun": scenario.dryRun} {
				if got := refusals[0][key]; got != want {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
			}
		})
	}
}

func TestTransportLogsAnAllowedRequestOnlyAtDebug(t *testing.T) {
	handler, device := fixture(t)
	request := registrationRequest(t, device)
	dryRun := true
	request.DryRun = &dryRun
	body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: &request.AdmissionRequest})
	if err != nil {
		t.Fatal(err)
	}
	for verbosity, want := range map[int]int{0: 0, 1: 1} {
		var lines []string
		handler.Log = funcr.NewJSON(func(line string) { lines = append(lines, line) }, funcr.Options{Verbosity: verbosity})
		served := httptest.NewRequest(http.MethodPost, "/validate-registration", bytes.NewReader(body))
		served.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.Transport(nil, nil, nil).ServeHTTP(response, served)
		if !strings.Contains(response.Body.String(), `"allowed":true`) {
			t.Fatalf("%d %s", response.Code, response.Body)
		}
		allowed := 0
		for _, line := range lines {
			if strings.Contains(line, `"msg":"admission allowed"`) {
				allowed++
			}
		}
		if allowed != want {
			t.Errorf("verbosity %d: %d allowed lines, want %d: %v", verbosity, allowed, want, lines)
		}
	}
}
