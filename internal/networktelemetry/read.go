package networktelemetry

import (
	"context"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reader is an uncached named-GET client bound to one inventory authority.
type Reader struct {
	Authority string
	Client    client.Reader
}

// Read returns an empty scoped plan on read failure as well as on withdrawal.
// The caller must suppress that scope even when retrying a non-nil error.
func (reader Reader) Read(ctx context.Context, scope Scope, approval *Approval, clock func() time.Time) (Plan, error) {
	empty := Plan{Scope: scope}
	if reader.Authority == "" || reader.Authority != scope.Authority || approval == nil || approval.Scope != scope {
		return empty, nil
	}
	var device inventory.Device
	err := reader.Client.Get(ctx, client.ObjectKey{Namespace: scope.Namespace, Name: scope.Name}, &device)
	if apierrors.IsNotFound(err) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	return Desired(scope, &device, approval, clock()), nil
}
