package staging

import (
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// RelayEndpoints reports the relay endpoint of the site that runs a Device's
// session. *delivery.Courier implements it over the site API and the
// handoff. *delivery.Sites does too where a Device never moves.
type RelayEndpoints interface {
	RelayEndpoint(ctx context.Context, device *inventory.Device) (string, bool, error)
}

// SiteGateways is the SessionGateways fleet-manager runs. A session's route
// and gateway pin come from its operation's status.evidence.connection,
// which custody copies from the site's progress while the session runs. The
// relay URL is the endpoint the site running the session reports, read when
// it is asked for and never stored.
//
// The gateway's Fence is the operation status's fence. Progress evidence
// does not record a fence, but custody accepts progress only at the
// active operation's current fence, starts every admission without
// progress, and copies the progress and the admission fence to the status
// in one write. So a running, unstopped status that is the copy of this
// object's own admission carries progress its fence published. A stopping
// operation's progress may come from the stop's fence, so it is never read.
//
// It reads nothing on a schedule: the manager reconciles a session when its
// DeviceManagementSession changes, and that change is when the connection
// appears.
type SiteGateways struct {
	Sites RelayEndpoints
}

var _ SessionGateways = SiteGateways{}

func (g SiteGateways) Gateway(ctx context.Context, operation *ops.DeviceManagementSession) (SessionGateway, bool, error) {
	if g.Sites == nil || operation == nil || operation.Status.Evidence == nil || len(operation.Status.Evidence.Raw) == 0 {
		return SessionGateway{}, false, nil
	}
	// Only a running operation's evidence is progress. A final result
	// never carries the connection.
	status := operation.Status
	if !status.Phase.Running() || status.Reason == custody.ReasonStopping {
		return SessionGateway{}, false, nil
	}
	// The status must be custody's copy of this object's admission, so its
	// evidence and its fence come from the same active operation.
	if status.Fence == 0 || status.Admission == nil || status.Admission.Fence != status.Fence {
		return SessionGateway{}, false, nil
	}
	var evidence ops.SessionEvidence
	if err := json.Unmarshal(operation.Status.Evidence.Raw, &evidence); err != nil {
		return SessionGateway{}, false, fmt.Errorf("read the session's progress evidence: %w", err)
	}
	connection := evidence.Connection
	if connection == nil || connection.Route == "" || connection.GatewayPin == "" {
		return SessionGateway{}, false, nil
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: operation.Namespace, Name: operation.Spec.DeviceRef.Name}}
	endpoint, ok, err := g.Sites.RelayEndpoint(ctx, device)
	if err != nil || !ok {
		return SessionGateway{}, false, err
	}
	return SessionGateway{Fence: status.Fence, Connection: fleetv1.SessionConnection{
		RelayURLs:  []string{endpoint},
		RouteID:    connection.Route,
		GatewayPin: connection.GatewayPin,
	}}, true, nil
}
