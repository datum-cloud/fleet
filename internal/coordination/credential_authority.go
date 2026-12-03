package coordination

import (
	"context"
	"encoding/json"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func (c *Cell) credentialAuthority(ctx context.Context, mode string) (map[string]string, error) {
	obj, err := c.API.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(c.Namespace).Get(ctx, "fleet-credential-authority", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	immutable, _, _ := unstructured.NestedBool(obj.Object, "immutable")
	data, _, err := unstructured.NestedStringMap(obj.Object, "data")
	if err != nil || !immutable || obj.GetUID() == "" || obj.GetDeletionTimestamp() != nil || len(obj.GetOwnerReferences()) != 0 || data["mode"] != mode || data["cell"] != c.Name {
		return nil, ErrNotDelivered
	}
	data["authorityUID"] = string(obj.GetUID())
	return data, nil
}

func (c *Cell) checkCellOwner(ctx context.Context, project, device, authorityUID string, binding ops.RunningHostBinding) error {
	data, err := c.credentialAuthority(ctx, "single-host-v1")
	if err != nil {
		return err
	}
	var owned ops.RunningHostBinding
	if data["authorityUID"] != authorityUID || data["project"] != project || data["device"] != device || json.Unmarshal([]byte(data["binding"]), &owned) != nil || owned != binding || c.CredentialMetadata == nil {
		return ErrNotDelivered
	}
	for _, ref := range []ops.PinnedSecretReference{binding.BMCSecret, binding.SSHSecret} {
		object, err := c.CredentialMetadata.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if object.GetDeletionTimestamp() != nil || string(object.GetUID()) != ref.UID || object.GetNamespace() != ref.Namespace || object.GetName() != ref.Name {
			return ErrNotDelivered
		}
	}
	return nil
}
