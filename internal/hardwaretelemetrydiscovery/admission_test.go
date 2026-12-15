package hardwaretelemetrydiscovery

import (
	"context"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	qualification "go.datum.net/fleet/internal/hardwarequalification"
	"go.datum.net/fleet/internal/hardwaretelemetryadmission"
)

func TestDiscoveryUsesDurableAdmissionForEveryRequest(t *testing.T) {
	fixture := newFixture(t)
	requests := authenticationTraversal(fixture, "relative", true)
	directory := t.TempDir()
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	binding := hardwaretelemetryadmission.Binding{ScopeID: fixture.device.SystemUUID, PhysicalUUID: fixture.device.SystemUUID, BMCOrigin: fixture.server.URL, SPKISHA256: strings.Repeat("a", 64)}
	if err := hardwaretelemetryadmission.Initialize(directory, "test", []hardwaretelemetryadmission.Enrollment{{Binding: binding, State: hardwaretelemetryadmission.Allowed}}); err != nil {
		t.Fatal(err)
	}
	store, err := hardwaretelemetryadmission.Open(directory, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	calls := 0
	execute := func(request *http.Request) (*http.Response, error) {
		calls++
		return store.Do(binding, strings.Repeat("a", 64), fixture.server.Client(), request)
	}
	assignment, ledger, err := DiscoverUsing(context.Background(), fixture.device, fixture.credential, Ledger{}, execute)
	if err != nil || assignment.Validate() != nil || calls != len(requests) || int(fixture.requests.Load()) != calls {
		t.Fatal("not every discovery request executed through gate", err, calls)
	}
	fixture.server.Config.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fixture.requests.Add(1)
		writer.WriteHeader(http.StatusForbidden)
	})
	assignment, next, err := DiscoverUsing(context.Background(), fixture.device, fixture.credential, ledger, execute)
	if !errors.Is(err, ErrAuthenticationDenied) || !reflect.DeepEqual(assignment, qualification.Assignment{}) || !reflect.DeepEqual(next, ledger) {
		t.Fatal("denial modified mappings or lost classification")
	}
	before := fixture.requests.Load()
	if _, _, err := DiscoverUsing(context.Background(), fixture.device, fixture.credential, ledger, execute); err == nil || fixture.requests.Load() != before {
		t.Fatal("discovery retried blocked device")
	}
}
