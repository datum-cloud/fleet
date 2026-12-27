package physicalbind

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	admission "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

func TestPhysicalBindJournalProtection(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := client.New(config, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := api.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: journalNamespace}}); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open("../../config/components/physical-bind-journal/protection.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
	for _, resource := range []client.Object{&admission.ValidatingAdmissionPolicy{}, &admission.ValidatingAdmissionPolicyBinding{}} {
		if err := decoder.Decode(resource); err != nil {
			t.Fatal(err)
		}
		if err := api.Create(ctx, resource); err != nil {
			t.Fatal(err)
		}
	}
	denied := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "Bind journal entries must be immutable")
	}
	probe := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: journalNamespace, Name: "bind-probe"}}
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		err := api.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		if err != nil && !denied(err) {
			return false, err
		}
		return denied(err), nil
	}); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: journalNamespace, Name: (IntentKey{MachineUID: "machine-uid"}).name("selection")}
	if err := retainBindEntry(ctx, api, key, "approved"); err != nil {
		t.Fatal(err)
	}
	var entry core.ConfigMap
	if err := api.Get(ctx, key, &entry); err != nil {
		t.Fatal(err)
	}
	entry.Annotations = map[string]string{"replacement": "true"}
	if err := api.Update(ctx, &entry); !denied(err) {
		t.Fatalf("metadata update: %v", err)
	}
	if err := api.Delete(ctx, &entry); !denied(err) {
		t.Fatalf("delete: %v", err)
	}
	if err := api.DeleteAllOf(ctx, &core.ConfigMap{}, client.InNamespace(journalNamespace)); err != nil && !denied(err) && !apierrors.IsForbidden(err) {
		t.Fatal(err)
	}
	if got, err := readBindEntry(ctx, api, key); err != nil || got != `"approved"` {
		t.Fatalf("deletecollection removed entry: %q %v", got, err)
	}
}
