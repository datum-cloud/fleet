package redfishwork

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRuntimeV2SourceWithdrawalPreservesAdmittedServerPaths(t *testing.T) {
	fixture := installerFixtureV2(t)
	device, operation, held := runtimeProviderObjectsV2(t, &fixture)
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, operation, held).Build()
	withdrawn := false
	calls := 0
	sources := func(context.Context, *custody.Admission, ops.RuntimeInstallationV2Input) error {
		calls++
		if withdrawn {
			return errors.New("source withdrawn")
		}
		return nil
	}
	registry := custody.NewRegistry()
	registry.RuntimeV2Check = sources
	admission := &custody.Admission{Operation: operation, Device: device, Registry: registry}
	if err := registry.RuntimeV2Check(context.Background(), admission, *operation.Spec.RuntimeV2); err != nil {
		t.Fatalf("source approval at admission: %v", err)
	}
	if calls != 1 {
		t.Fatalf("source checks at admission: %d", calls)
	}
	authority := RuntimeAuthorityV2{Provider: api, Authority: "https://provider.example", Project: "provider", CheckSources: sources}
	fixture.delivery.Current, fixture.adapter.Current = authority.Current, authority.Current
	if err := fixture.delivery.Store.DeleteRecord(fixture.assignment.Device, runtimeAdmissionsV2, fixture.assignment.Key()); err != nil {
		t.Fatal(err)
	}
	if err := fixture.adapter.Retain(context.Background(), fixture.assignment); err != nil {
		t.Fatal(err)
	}
	withdrawn = true
	for _, resource := range []string{"config", "rootfs"} {
		response := httptest.NewRecorder()
		fixture.delivery.Handler().ServeHTTP(response, fixture.request(http.MethodGet, "/runtime-install-v3/"+Key(runtimeOperationUIDV2(fixture.assignment))+"/"+resource, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s after withdrawal: %d %s", resource, response.Code, response.Body.String())
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		response := httptest.NewRecorder()
		RuntimeEnrollmentHandlerV2(fixture.delivery.Store, fixture.adapter.Receipts, authority.Current).ServeHTTP(response, fixture.request(http.MethodPost, "/runtime-enroll-v3/"+Key(runtimeOperationUIDV2(fixture.assignment)), fixture.receipt))
		if response.Code != http.StatusOK {
			t.Fatalf("enrollment after withdrawal: %d %s", response.Code, response.Body.String())
		}
		if err := fixture.adapter.Installed(context.Background(), fixture.assignment); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("continuation rechecked source approval: %d", calls)
	}
	if refusal := custody.DeviceInstallationKind().Check(context.Background(), admission); refusal == nil || calls != 2 {
		t.Fatalf("withdrawn source admitted: %v, checks=%d", refusal, calls)
	}
}

func TestRuntimeV2LegacyAdmissionCannotAcquireFixedAuthorization(t *testing.T) {
	fixture := installerFixtureV2(t)
	if err := fixture.delivery.Store.DeleteRecord(fixture.assignment.Device, runtimeAdmissionsV2, fixture.assignment.Key()); err != nil {
		t.Fatal(err)
	}
	if err := fixture.delivery.Store.PutRecord(fixture.assignment.Device, fixture.assignment.Fence, runtimeAdmissionsLegacyV3, fixture.assignment.Key(), fixture.assignment); err != nil {
		t.Fatal(err)
	}
	if err := fixture.adapter.Retain(context.Background(), fixture.assignment); err == nil {
		t.Fatal("legacy admission silently migrated")
	}
	for _, resource := range []string{"config", "rootfs"} {
		response := httptest.NewRecorder()
		fixture.delivery.Handler().ServeHTTP(response, fixture.request(http.MethodGet, "/runtime-install-v3/"+Key(runtimeOperationUIDV2(fixture.assignment))+"/"+resource, nil))
		if response.Code != http.StatusForbidden {
			t.Fatalf("legacy %s accepted: %d", resource, response.Code)
		}
	}
	response := httptest.NewRecorder()
	RuntimeEnrollmentHandlerV2(fixture.delivery.Store, fixture.adapter.Receipts, fixture.delivery.Current).ServeHTTP(response, fixture.request(http.MethodPost, "/runtime-enroll-v3/"+Key(runtimeOperationUIDV2(fixture.assignment)), fixture.receipt))
	if response.Code == http.StatusOK {
		t.Fatal("legacy enrollment accepted")
	}
	if err := fixture.adapter.Installed(context.Background(), fixture.assignment); err == nil {
		t.Fatal("legacy receipt accepted")
	}
	fixture.boot.Purpose = ""
	if legacyBoot(fixture.delivery.Store, fixture.assignment.Device, fixture.boot) {
		t.Fatal("legacy protected admission downgraded")
	}
}
