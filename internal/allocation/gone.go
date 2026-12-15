package allocation

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// Gone reports whether this Machine no longer exists, as live, a reader that
// is not cached, answers now. A Machine of the same name with another UID is
// another Machine. Only an answer that names the Machine as missing counts:
// any other failure, such as a project that does not serve Machines, which is
// also a NotFound, leaves the answer unknown and is returned as an error.
// Nothing is released on an error.
func (m Machine) Gone(ctx context.Context, live client.Reader) (bool, error) {
	if live == nil || !m.Valid() {
		return false, errors.New("allocation: an exact Machine and a live reader are required")
	}
	current := &fleetv1.Machine{}
	err := live.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: m.Name}, current)
	if err == nil {
		return current.UID != m.UID, nil
	}
	var status apierrors.APIStatus
	if apierrors.IsNotFound(err) && errors.As(err, &status) && status.Status().Details != nil && status.Status().Details.Name == m.Name {
		return true, nil
	}
	return false, err
}
