package staging

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
)

type relaySite struct {
	delivery.Site
	endpoint string
}

func (s relaySite) RelayEndpoint(context.Context, string) (string, bool, error) {
	return s.endpoint, true, nil
}

func TestAMovedSessionKeepsTheRelayOfTheSiteThatRunsIt(t *testing.T) {
	connection := ops.SessionEvidence{Connection: &ops.SessionConnection{Route: "route-example-0123456789", GatewayPin: strings.Repeat("ab", 32)}}
	operation := sessionOperation(t, ops.PhaseDispatched, connection)
	for name, test := range map[string]struct{ recorded, want string }{
		"admitted at the former site": {"cell-a", "https://relay-a.example.com"},
		"no recorded site":            {"", "https://relay-b.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := ops.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "provider", Name: "device-7"}, Spec: ops.DeviceCustodySpec{Fence: 7, ActiveOperation: &ops.ActiveOperation{
				OperationReference: ops.OperationReference{Kind: "DeviceManagementSession", Name: operation.Name}, Fence: 7, Phase: ops.PhaseDispatched, Site: test.recorded,
			}}}
			sites := delivery.NewSites()
			if err := sites.Attach("cell-a", relaySite{endpoint: "https://relay-a.example.com"}); err != nil {
				t.Fatal(err)
			}
			if err := sites.Attach("cell-b", relaySite{endpoint: "https://relay-b.example.com"}, "device-7"); err != nil {
				t.Fatal(err)
			}
			courier := &delivery.Courier{Sites: sites, Namespace: "provider", Coordinator: &custody.Coordinator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(state).Build()}}
			gateway, ok, err := (SiteGateways{Sites: courier}).Gateway(context.Background(), operation)
			if err != nil || !ok || len(gateway.Connection.RelayURLs) != 1 || gateway.Connection.RelayURLs[0] != test.want {
				t.Fatalf("gateway = %+v, %v, %v; want relay %s", gateway, ok, err, test.want)
			}
		})
	}
}
