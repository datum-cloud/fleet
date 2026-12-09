package physicalbind

import (
	"encoding/json"
	"errors"

	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/tenancy"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReservationPatch prepares an explicit provider decision for an already
// reserved capacity. The owner must submit it on its authenticated provider
// route. Preparing it is not issuance; only the committed revision is evidence.
func ReservationPatch(provider, consumer controller.ProjectIdentity, capacity ObjectPin) (client.Patch, error) {
	if !provider.Valid() || !consumer.Valid() || provider.AuthorityID != consumer.AuthorityID || provider.RouteName == consumer.RouteName || provider.UID == consumer.UID || capacity.Name == "" || capacity.Namespace == "" || capacity.UID == "" || capacity.ResourceVersion == "" {
		return nil, errors.New("incomplete or out-of-scope reservation decision")
	}
	type operation struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	data, err := json.Marshal([]operation{
		{"test", "/metadata/namespace", capacity.Namespace},
		{"test", "/metadata/name", capacity.Name},
		{"test", "/metadata/uid", capacity.UID},
		{"test", "/metadata/resourceVersion", capacity.ResourceVersion},
		{"test", "/spec/reservedFor", tenancy.Project(consumer.RouteName)},
		{"add", "/spec/physicalBindProjectUID", consumer.UID},
	})
	if err != nil {
		return nil, err
	}
	return client.RawPatch(types.JSONPatchType, data), nil
}
