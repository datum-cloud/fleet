package hardwaretelemetrydiscovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	qualification "go.datum.net/fleet/internal/hardwarequalification"
)

func authenticationTraversal(fixture *fixture, referenceStyle string, paginated bool) []string {
	link := func(absolute, relative string) string {
		switch referenceStyle {
		case "absolute":
			return fixture.server.URL + absolute
		case "relative":
			return relative
		default:
			return absolute
		}
	}
	chassisPath := "/redfish/v1/Chassis/Self"
	fixture.responses["/redfish/v1/"] = fmt.Sprintf(`{"Systems":{"@odata.id":%q},"Chassis":{"@odata.id":%q}}`,
		link("/redfish/v1/Systems", "Systems"), link("/redfish/v1/Chassis", "Chassis"))
	fixture.responses[systemPath] = fmt.Sprintf(`{"UUID":%q,"Links":{"Chassis":[{"@odata.id":%q}]}}`, testUUID, link(chassisPath, chassisPath))
	fixture.responses[chassisPath] = fmt.Sprintf(`{"Thermal":{"@odata.id":%q},"Links":{"ComputerSystems":[{"@odata.id":%q}]}}`,
		link(thermalPath, "Self/Thermal"), link(systemPath, systemPath))
	for _, collection := range []string{"Systems", "Chassis"} {
		collectionPath := "/redfish/v1/" + collection
		if paginated {
			fixture.responses[collectionPath] = fmt.Sprintf(`{"Members":[],"Members@odata.count":1,"Members@odata.nextLink":%q}`, link(collectionPath+"/page2", collection+"/page2"))
			fixture.responses[collectionPath+"/page2"] = fmt.Sprintf(`{"Members":[{"@odata.id":%q}],"Members@odata.count":1}`, link(collectionPath+"/Self", "Self"))
		} else {
			fixture.responses[collectionPath] = fmt.Sprintf(`{"Members":[{"@odata.id":%q}],"Members@odata.count":1}`, link(collectionPath+"/Self", collection+"/Self"))
		}
	}
	requests := []string{"/redfish/v1/", "/redfish/v1/Systems"}
	if paginated {
		requests = append(requests, "/redfish/v1/Systems/page2")
	}
	requests = append(requests, systemPath, "/redfish/v1/Chassis")
	if paginated {
		requests = append(requests, "/redfish/v1/Chassis/page2")
	}
	return append(requests, chassisPath, thermalPath, systemPath)
}

func TestAuthenticationClassificationAtEveryRequest(t *testing.T) {
	for _, referenceStyle := range []string{"root-relative", "relative", "absolute"} {
		for _, paginated := range []bool{false, true} {
			stageNames := []string{"root", "systems-collection"}
			if paginated {
				stageNames = append(stageNames, "systems-page")
			}
			stageNames = append(stageNames, "system", "chassis-collection")
			if paginated {
				stageNames = append(stageNames, "chassis-page")
			}
			stageNames = append(stageNames, "chassis", "thermal", "final-system")
			for stage, stageName := range stageNames {
				for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
					t.Run(fmt.Sprintf("%s/paginated=%t/%s/%d", referenceStyle, paginated, stageName, status), func(t *testing.T) {
						fixture := newFixture(t)
						requests := authenticationTraversal(fixture, referenceStyle, paginated)
						original := fixture.server.Config.Handler
						var mutex sync.Mutex
						var observed []string
						var failAt atomic.Int32
						failAt.Store(int32(stage + 1))
						fixture.server.Config.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
							mutex.Lock()
							observed = append(observed, request.URL.Path)
							position := int32(len(observed))
							mutex.Unlock()
							if position == failAt.Load() {
								writer.Header().Set("WWW-Authenticate", "synthetic-secret-challenge")
								writer.Header().Set("Location", fixture.server.URL+"/redfish/v1/secret-redirect")
								writer.Header().Set("Retry-After", "0")
								writer.WriteHeader(status)
								io.WriteString(writer, "raw-response-secret "+request.Header.Get("Authorization")+" "+fixture.credential.Username+" "+fixture.credential.Password+" "+fixture.credential.SPKISHA256+" "+fixture.server.URL)
								return
							}
							original.ServeHTTP(writer, request)
						})
						oldSensor := qualification.SensorMapping{Family: qualification.FanFamily, ID: "old", Name: "Old", Units: "rpm"}
						ledger := Ledger{Next: map[string]uint32{qualification.FanFamily: 1}, Entries: map[string]uint32{sensorKey(oldSensor): 0}}
						before, err := json.Marshal(ledger)
						if err != nil {
							t.Fatal(err)
						}
						assignment, returned, err := Discover(context.Background(), fixture.device, fixture.credential, ledger)
						denied := status == http.StatusUnauthorized || status == http.StatusForbidden
						if !errors.Is(err, ErrDiscovery) || errors.Is(err, ErrAuthenticationDenied) != denied {
							t.Fatalf("unexpected error classification: %v", err)
						}
						wantError := "hardware sensor discovery unavailable"
						if denied {
							wantError += ": authentication denied"
							if !errors.Is(fmt.Errorf("caller context: %w", err), ErrAuthenticationDenied) {
								t.Fatal("caller wrapping lost denial classification")
							}
						} else if err != ErrDiscovery {
							t.Fatal("generic failure changed sentinel identity")
						}
						if err.Error() != wantError {
							t.Fatal("error contains unexpected response or credential data")
						}
						for cause := err; cause != nil; cause = errors.Unwrap(cause) {
							for _, secret := range []string{"raw-response-secret", "synthetic-secret-challenge", "secret-redirect", "Basic ", fixture.credential.Username, fixture.credential.Password, fixture.credential.SPKISHA256, fixture.server.URL} {
								if strings.Contains(fmt.Sprintf("%+v", cause), secret) {
									t.Fatal("error chain leaked response or credential data")
								}
							}
						}
						after, marshalErr := json.Marshal(ledger)
						if marshalErr != nil || string(after) != string(before) || !reflect.DeepEqual(returned, ledger) || !reflect.DeepEqual(assignment, qualification.Assignment{}) {
							t.Fatal("failure changed ledger or returned an assignment")
						}
						mutex.Lock()
						actual := append([]string(nil), observed...)
						observed = nil
						mutex.Unlock()
						if !reflect.DeepEqual(actual, requests[:stage+1]) {
							t.Fatalf("did not stop immediately: got %v, want %v", actual, requests[:stage+1])
						}
						failAt.Store(0)
						_, next := fixture.discover(t, ledger)
						if len(next.Entries) != 3 {
							t.Fatal("subsequent call did not retain and extend ledger")
						}
						mutex.Lock()
						actual = append([]string(nil), observed...)
						mutex.Unlock()
						if !reflect.DeepEqual(actual, requests) {
							t.Fatalf("subsequent call did not traverse successfully: %v", actual)
						}
					})
				}
			}
		}
	}
}
