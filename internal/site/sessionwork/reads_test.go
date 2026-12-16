package sessionwork_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/sessionwork"
	"go.datum.net/fleet/internal/site/systemreads"
)

const (
	sessionReadReads            = 2
	sessionBootOnceReads        = 6
	sessionPowerReads           = 5
	sessionLastingUnprovenReads = 28
	sessionRestartUnprovenReads = 52
)

func get() *http.Request {
	return httptest.NewRequest(http.MethodGet, "/redfish/v1/Systems/1", nil)
}

func bootOnce() *http.Request {
	return httptest.NewRequest(http.MethodPatch, "/redfish/v1/Systems/1", strings.NewReader(`{"Boot":{"BootSourceOverrideEnabled":"Once","BootSourceOverrideTarget":"Pxe"}}`))
}

func reset(kind string) func() *http.Request {
	return func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", strings.NewReader(`{"ResetType":"`+kind+`"}`))
	}
}

func requested(t *testing.T, b *bmc, request func() *http.Request) (status, reads int) {
	t.Helper()
	memory := systemreads.Serve(t, b.server, path)
	access := site.RedfishAccess{Credentials: &credentials{pin: b.pin()}, Dial: memory.Dial,
		Targets: site.StaticTargets{device: {Device: device, Endpoint: b.server.URL, SystemID: systemID, SystemUUID: uuid}}}
	session := &sessionwork.WithoutRelay{Session: sessionwork.Session{Access: access}, Request: request}
	store := site.NewStore(nil)
	worker := &site.Runner{Site: siteName, Store: store, Results: site.NewResults(store), Begun: &site.ProcessBeginnings{}, Access: access,
		Kinds: map[string]site.Kind{sessionwork.Kind: session}}
	public, _ := keys(t)
	if result, err := worker.Run(context.Background(), (&world{bmc: b}).assignment(spec(ops.ProfileBoot, public), time.Hour)); err != nil {
		t.Fatalf("result = %+v, %v", result, err)
	}
	return session.Status, memory.Reads()
}

func TestSystemReadsOfASessionRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request func() *http.Request
		ignored bool
		status  int
		budget  int
	}{
		{"read", get, false, http.StatusOK, sessionReadReads},
		{"one-time boot", bootOnce, false, http.StatusNoContent, sessionBootOnceReads},
		{"ForceOff", reset("ForceOff"), false, http.StatusNoContent, sessionPowerReads},
		{"PowerCycle", reset("PowerCycle"), false, http.StatusNoContent, sessionPowerReads},
		{"ForceOff that never shows", reset("ForceOff"), true, http.StatusBadGateway, sessionLastingUnprovenReads},
		{"PowerCycle that never shows", reset("PowerCycle"), true, http.StatusBadGateway, sessionRestartUnprovenReads},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "-"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBMC(t)
				b.drop = tc.ignored
				status, reads := requested(t, b, tc.request)
				if status != tc.status {
					t.Fatalf("HTTP %d, want %d", status, tc.status)
				}
				systemreads.Within(t, "session request "+tc.name, reads, tc.budget)
			})
		})
	}
}

func TestASessionSeesALateRestartOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBMC(t)
		b.drop = true
		go func() {
			time.Sleep(73*time.Second + 500*time.Millisecond)
			b.set(func(b *bmc) { b.power = "Off" })
			time.Sleep(sessionwork.DefaultPoll)
			b.set(func(b *bmc) { b.power = "On" })
		}()
		if status, _ := requested(t, b, reset("PowerCycle")); status != http.StatusNoContent {
			t.Fatalf("HTTP %d", status)
		}
	})
}
