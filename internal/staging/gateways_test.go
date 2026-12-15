package staging

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// relayReport is a site's relay endpoint report, per Device.
type relayReport struct {
	endpoint string
	reported bool
	err      error
	asked    []string
}

func (r *relayReport) RelayEndpoint(_ context.Context, device *inventory.Device) (string, bool, error) {
	r.asked = append(r.asked, device.Namespace+"/"+device.Name)
	return r.endpoint, r.reported, r.err
}

func sessionOperation(t *testing.T, phase ops.Phase, evidence any) *ops.DeviceManagementSession {
	t.Helper()
	operation := &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Namespace: "provider", Name: "alloc-0123-session-1"}}
	operation.Spec.DeviceRef.Name = "device-7"
	operation.Status.Phase = phase
	// Custody's copy of a running admission carries its fence twice.
	operation.Status.Fence, operation.Status.Admission = 7, &ops.OperationAdmission{Fence: 7}
	if evidence != nil {
		raw, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		operation.Status.Evidence = &runtime.RawExtension{Raw: raw}
	}
	return operation
}

func TestSiteGatewaysJoinsProgressAndTheSiteRelayEndpoint(t *testing.T) {
	pin := strings.Repeat("ab", 32)
	connection := ops.SessionEvidence{Connection: &ops.SessionConnection{Route: "route-example-0123456789", GatewayPin: pin}}
	site := &relayReport{endpoint: "https://relay.example.invalid:7443", reported: true}
	gateway, ok, err := SiteGateways{Sites: site}.Gateway(context.Background(), sessionOperation(t, ops.PhaseDispatched, connection))
	if err != nil || !ok {
		t.Fatalf("Gateway = %v, %v", ok, err)
	}
	want := SessionGateway{Fence: 7, Connection: fleetv1.SessionConnection{RelayURLs: []string{"https://relay.example.invalid:7443"}, RouteID: "route-example-0123456789", GatewayPin: pin}}
	if !reflect.DeepEqual(gateway, want) {
		t.Fatalf("gateway = %+v, want %+v", gateway, want)
	}
	if !reflect.DeepEqual(site.asked, []string{"provider/device-7"}) {
		t.Fatalf("asked the site about %v", site.asked)
	}
}

func TestSiteGatewaysWaitsForAConnectionAndARelay(t *testing.T) {
	pin := strings.Repeat("ab", 32)
	connection := ops.SessionEvidence{Connection: &ops.SessionConnection{Route: "route-example-0123456789", GatewayPin: pin}}
	commands := ops.SessionEvidence{Commands: []ops.SessionCommandEvidence{{Command: ops.SessionPowerCycle, SentAt: metav1.Now(), Proven: true}}}
	reporting := &relayReport{endpoint: "https://relay.example.invalid", reported: true}
	for name, test := range map[string]struct {
		sites     RelayEndpoints
		operation *ops.DeviceManagementSession
	}{
		"no site routing":          {nil, sessionOperation(t, ops.PhaseDispatched, connection)},
		"no progress yet":          {reporting, sessionOperation(t, ops.PhaseAdmitted, nil)},
		"progress without a route": {reporting, sessionOperation(t, ops.PhaseDispatched, ops.SessionEvidence{})},
		"a final result":           {reporting, sessionOperation(t, ops.PhaseSucceeded, commands)},
		"an ended operation":       {reporting, sessionOperation(t, ops.PhaseCancelled, connection)},
		"a site with no relay":     {&relayReport{}, sessionOperation(t, ops.PhaseDispatched, connection)},
		"no fence":                 {reporting, withStatus(sessionOperation(t, ops.PhaseDispatched, connection), func(s *ops.OperationStatus) { s.Fence, s.Admission = 0, nil })},
		"no admission record":      {reporting, withStatus(sessionOperation(t, ops.PhaseDispatched, connection), func(s *ops.OperationStatus) { s.Admission = nil })},
		// A status whose fence is not its admission's is no copy of one
		// active operation, so its progress has no fence to report.
		"another admission's fence": {reporting, withStatus(sessionOperation(t, ops.PhaseDispatched, connection), func(s *ops.OperationStatus) { s.Admission.Fence = 6 })},
		// Once stopped, progress may come from the stop's fence.
		"a stopping operation": {reporting, withStatus(sessionOperation(t, ops.PhaseDispatched, connection), func(s *ops.OperationStatus) { s.Reason = custody.ReasonStopping })},
	} {
		t.Run(name, func(t *testing.T) {
			if gateway, ok, err := (SiteGateways{Sites: test.sites}).Gateway(context.Background(), test.operation); ok || err != nil {
				t.Fatalf("Gateway = %+v, %v, %v; want nothing yet", gateway, ok, err)
			}
		})
	}
}

func withStatus(operation *ops.DeviceManagementSession, change func(*ops.OperationStatus)) *ops.DeviceManagementSession {
	change(&operation.Status)
	return operation
}

func TestSiteGatewaysReportsASiteFailure(t *testing.T) {
	connection := ops.SessionEvidence{Connection: &ops.SessionConnection{Route: "route-example-0123456789", GatewayPin: strings.Repeat("ab", 32)}}
	unreachable := errors.New("the site is unreachable")
	if _, ok, err := (SiteGateways{Sites: &relayReport{err: unreachable}}).Gateway(context.Background(), sessionOperation(t, ops.PhaseDispatched, connection)); ok || !errors.Is(err, unreachable) {
		t.Fatalf("Gateway = %v, %v; want the site's error", ok, err)
	}
	operation := sessionOperation(t, ops.PhaseDispatched, nil)
	operation.Status.Evidence = &runtime.RawExtension{Raw: []byte(`{"connection":`)}
	if _, ok, err := (SiteGateways{Sites: &relayReport{reported: true, endpoint: "https://relay.example.invalid"}}).Gateway(context.Background(), operation); ok || err == nil {
		t.Fatalf("Gateway = %v, %v; want an error for evidence it cannot read", ok, err)
	}
}

// The session's operation runs on the stack's site, whose gateway publishes
// its connection as progress and whose site API reports the relay.
func TestASessionServedByTheSiteGetsItsConnection(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	x.handler.Gateways = SiteGateways{Sites: s.sites}
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfilePower, time.Hour)

	ready := x.until(session, fleetv1.SessionReady)
	if ready.Status.Connection == nil || !reflect.DeepEqual(*ready.Status.Connection, exampleConnection) {
		t.Fatalf("connection = %+v, want %+v", ready.Status.Connection, exampleConnection)
	}
	operation := x.operation(session)
	gateway, ok, err := (SiteGateways{Sites: s.sites}).Gateway(s.ctx, operation)
	if err != nil || !ok || gateway.Fence == 0 || gateway.Fence != operation.Status.Fence {
		t.Fatalf("Gateway = %+v, %v, %v; want the operation's fence %d", gateway, ok, err, operation.Status.Fence)
	}

	// Deleting the session stops its operation at a new fence. The
	// connection the earlier fence published no longer counts.
	if err := x.public.Delete(s.ctx, x.current(session)); err != nil {
		t.Fatal(err)
	}
	var stopping *ops.DeviceManagementSession
	s.until("custody stops the operation", func() bool {
		x.reconcile(session)
		stopping = x.operation(session)
		return stopping.Status.Reason == custody.ReasonStopping || stopping.Status.Phase.Ended()
	})
	if gateway, ok, err := (SiteGateways{Sites: s.sites}).Gateway(s.ctx, stopping); ok || err != nil {
		t.Fatalf("a stopping operation's Gateway = %+v, %v, %v", gateway, ok, err)
	}
	if ending := x.current(session); ending != nil && ending.Status.Connection != nil {
		t.Fatalf("a stopping session kept its connection: %+v", ending.Status)
	}
}
