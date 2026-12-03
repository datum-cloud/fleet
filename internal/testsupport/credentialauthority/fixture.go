package credentialauthority

import (
	"context"
	"encoding/json"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata/fake"
)

func Publish(t *testing.T, api dynamic.Interface, namespace, cell, project, device string, binding *ops.RunningHostBinding) *fake.FakeMetadataClient {
	return PublishWithEvidence(t, api, namespace, cell, project, device, binding, nil)
}

func PublishWithEvidence(t *testing.T, api dynamic.Interface, namespace, cell, project, device string, binding *ops.RunningHostBinding, evidence map[string]string) *fake.FakeMetadataClient {
	t.Helper()
	data := map[string]any{"cell": cell, "mode": "legacy-v1"}
	for key, value := range evidence {
		data[key] = value
	}
	meta := fake.NewSimpleMetadataClient(runtime.NewScheme())
	if binding != nil {
		encoded, err := json.Marshal(binding)
		if err != nil {
			t.Fatal(err)
		}
		data["mode"], data["project"], data["device"], data["binding"] = "single-host-v1", project, device, string(encoded)
		for _, ref := range []ops.PinnedSecretReference{binding.BMCSecret, binding.SSHSecret} {
			obj := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: types.UID(ref.UID)}}
			if err := meta.Tracker().Create(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, obj, ref.Namespace); err != nil {
				t.Fatal(err)
			}
		}
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "fleet-credential-authority", "namespace": namespace, "uid": "synthetic-authority"}, "immutable": true, "data": data}}
	if _, err := api.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(namespace).Create(context.Background(), obj, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return meta
}
