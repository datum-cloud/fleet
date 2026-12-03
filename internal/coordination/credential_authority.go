package coordination

import (
	"context"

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
