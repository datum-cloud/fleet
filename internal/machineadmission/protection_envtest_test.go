package machineadmission

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"

	"go.datum.net/fleet/internal/allocation"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
)

const ownFinalizer = "example.com/mine"

type cluster struct {
	config *rest.Config
	admin  client.Client
	scheme *runtime.Scheme
}

func startCluster(t *testing.T) cluster {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{metal.AddToScheme, admissionregistrationv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return cluster{config: config, admin: admin, scheme: scheme}
}

// actor impersonates a user who is authorized for everything, so only
// admission decides.
func (c cluster) actor(t *testing.T, name string) client.WithWatch {
	t.Helper()
	cfg := rest.CopyConfig(c.config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: name, UID: name + "-uid", Groups: []string{"system:masters"}}
	api, err := client.NewWithWatch(cfg, client.Options{Scheme: c.scheme})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func (c cluster) machine(t *testing.T, finalizers ...string) *metal.Machine {
	t.Helper()
	machine := &metal.Machine{ObjectMeta: metav1.ObjectMeta{GenerateName: "machine-", Namespace: "default", Finalizers: finalizers}, Spec: metal.MachineSpec{
		MachineClassRef: metal.LocalReference{Name: "class-example"}, MachineProfileRef: metal.LocalReference{Name: "profile-example"}, LocationRef: metal.LocalReference{Name: "location-example"}, PowerState: "Off",
	}}
	if err := c.admin.Create(context.Background(), machine); err != nil {
		t.Fatal(err)
	}
	return machine
}

func (c cluster) get(t *testing.T, machine *metal.Machine) *metal.Machine {
	t.Helper()
	current := &metal.Machine{}
	if err := c.admin.Get(context.Background(), client.ObjectKeyFromObject(machine), current); err != nil {
		t.Fatal(err)
	}
	return current
}

func (c cluster) gone(t *testing.T, machine *metal.Machine) {
	t.Helper()
	if err := c.admin.Get(context.Background(), client.ObjectKeyFromObject(machine), &metal.Machine{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Machine remains: %v", err)
	}
}

// engaged retries a dry-run removal until it is refused, because admission
// configuration may take a moment to engage.
func (c cluster) engaged(t *testing.T) {
	t.Helper()
	probe := c.machine(t, allocation.MachineFinalizer)
	customer := c.actor(t, "customer-example")
	deadline := time.Now().Add(15 * time.Second)
	for {
		current := c.get(t, probe)
		current.Finalizers = nil
		if err := customer.Update(context.Background(), current, client.DryRunAll); apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the protection guard did not engage")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// removals are the requests that would take the protection finalizer off a
// Machine that has it.
func removals(c cluster) map[string]func(*testing.T, client.Client, *metal.Machine) error {
	ctx := context.Background()
	update := func(finalizers ...string) func(*testing.T, client.Client, *metal.Machine) error {
		return func(t *testing.T, api client.Client, machine *metal.Machine) error {
			current := c.get(t, machine)
			current.Finalizers = finalizers
			return api.Update(ctx, current)
		}
	}
	patch := func(kind types.PatchType, body string) func(*testing.T, client.Client, *metal.Machine) error {
		return func(_ *testing.T, api client.Client, machine *metal.Machine) error {
			return api.Patch(ctx, machine.DeepCopyObject().(client.Object), client.RawPatch(kind, []byte(body)))
		}
	}
	return map[string]func(*testing.T, client.Client, *metal.Machine) error{
		"update":                      update(),
		"update that swaps in theirs": update(ownFinalizer),
		"merge patch to null":         patch(types.MergePatchType, `{"metadata":{"finalizers":null}}`),
		"merge patch to empty":        patch(types.MergePatchType, `{"metadata":{"finalizers":[]}}`),
		"JSON patch remove":           patch(types.JSONPatchType, `[{"op":"remove","path":"/metadata/finalizers"}]`),
		"JSON patch replace":          patch(types.JSONPatchType, `[{"op":"replace","path":"/metadata/finalizers/0","value":"example.com/mine"}]`),
		"removal beside a spec edit":  patch(types.MergePatchType, `{"metadata":{"finalizers":null},"spec":{"powerState":"On"}}`),
	}
}

func refused(err error) bool {
	return err != nil && (apierrors.IsForbidden(err) || apierrors.IsInvalid(err)) && strings.Contains(err.Error(), "protection")
}

// exercise proves the rule against a live API server: remover takes the
// finalizer off, and every way another identity could is refused.
func exercise(t *testing.T, c cluster, remover string) {
	ctx := context.Background()
	customer, fleet := c.actor(t, "customer-example"), c.actor(t, remover)
	kept := func(t *testing.T, machine *metal.Machine) {
		t.Helper()
		if !slices.Contains(c.get(t, machine).Finalizers, allocation.MachineFinalizer) {
			t.Fatal("the protection finalizer was removed")
		}
	}

	for name, remove := range removals(c) {
		t.Run("refuses "+name, func(t *testing.T) {
			live := c.machine(t, allocation.MachineFinalizer)
			if err := remove(t, customer, live); !refused(err) {
				t.Fatalf("on a live Machine: %v", err)
			}
			kept(t, live)
			// A Machine being deleted is no different.
			if err := customer.Delete(ctx, live); err != nil {
				t.Fatal(err)
			}
			// The API server itself refuses a swap here, since a terminating
			// object takes no new finalizer.
			if err := remove(t, customer, live); !refused(err) && (err == nil || !strings.Contains(err.Error(), "no new finalizers")) {
				t.Fatalf("on a terminating Machine: %v", err)
			}
			kept(t, live)
		})
	}

	t.Run("refuses an apply that drops a finalizer the caller applied", func(t *testing.T) {
		live := c.machine(t)
		apply := func(finalizers ...string) error {
			object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": metal.GroupVersion.String(), "kind": "Machine", "metadata": map[string]any{"namespace": live.Namespace, "name": live.Name}}}
			if len(finalizers) > 0 {
				object.SetFinalizers(finalizers)
			}
			return customer.Apply(ctx, client.ApplyConfigurationFromUnstructured(object), client.FieldOwner("customer-example"), client.ForceOwnership)
		}
		if err := apply(allocation.MachineFinalizer); err != nil {
			t.Fatal(err)
		}
		if err := apply(); !refused(err) {
			t.Fatalf("apply: %v", err)
		}
		kept(t, live)
	})

	t.Run("a status write cannot remove it", func(t *testing.T) {
		live := c.machine(t, allocation.MachineFinalizer)
		current := c.get(t, live)
		current.Finalizers = nil
		current.Status.Phase = "Ready"
		if err := customer.Status().Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		if err := customer.Status().Patch(ctx, live.DeepCopyObject().(client.Object), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null},"status":{"phase":"Pending"}}`))); err != nil {
			t.Fatal(err)
		}
		kept(t, live)
	})

	for _, policy := range []metav1.DeletionPropagation{metav1.DeletePropagationBackground, metav1.DeletePropagationForeground, metav1.DeletePropagationOrphan} {
		t.Run(string(policy)+" delete keeps it until Fleet removes it", func(t *testing.T) {
			live := c.machine(t, allocation.MachineFinalizer)
			if err := customer.Delete(ctx, live, client.PropagationPolicy(policy), client.GracePeriodSeconds(0)); err != nil {
				t.Fatal(err)
			}
			kept(t, live)
			// Whatever the delete itself added stays removable.
			current := c.get(t, live)
			current.Finalizers = []string{allocation.MachineFinalizer}
			if err := customer.Update(ctx, current); err != nil {
				t.Fatal(err)
			}
			current = c.get(t, live)
			current.Finalizers = nil
			if err := fleet.Update(ctx, current); err != nil {
				t.Fatalf("Fleet's removal: %v", err)
			}
			c.gone(t, live)
		})
	}

	t.Run("Fleet removes it from a live Machine", func(t *testing.T) {
		live := c.machine(t, allocation.MachineFinalizer, ownFinalizer)
		current := c.get(t, live)
		current.Finalizers = []string{ownFinalizer}
		if err := fleet.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a customer's own finalizers stay theirs", func(t *testing.T) {
		live := c.machine(t, allocation.MachineFinalizer)
		for _, finalizers := range [][]string{{allocation.MachineFinalizer, ownFinalizer}, {ownFinalizer, allocation.MachineFinalizer}, {allocation.MachineFinalizer}} {
			current := c.get(t, live)
			current.Finalizers = finalizers
			if err := customer.Update(ctx, current); err != nil {
				t.Fatalf("%v: %v", finalizers, err)
			}
		}
	})

	t.Run("a Machine that was never protected deletes", func(t *testing.T) {
		for _, finalizers := range [][]string{nil, {ownFinalizer}} {
			live := c.machine(t, finalizers...)
			if err := customer.Delete(ctx, live); err != nil {
				t.Fatal(err)
			}
			if finalizers != nil {
				current := c.get(t, live)
				current.Finalizers = nil
				if err := customer.Update(ctx, current); err != nil {
					t.Fatal(err)
				}
			}
			c.gone(t, live)
		}
	})
}

// manifests decodes every document of a packaged file.
func manifests(t *testing.T, path ...string) []*unstructured.Unstructured {
	t.Helper()
	file, err := os.Open(filepath.Join(append([]string{"..", ".."}, path...)...))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	decoder := utilyaml.NewYAMLOrJSONDecoder(file, 4096)
	var objects []*unstructured.Unstructured
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(&object.Object); errors.Is(err, io.EOF) {
			return objects
		} else if err != nil {
			t.Fatal(err)
		}
		objects = append(objects, object)
	}
}

// TestProtectionWebhookAgainstAPIServer serves the Protector behind the
// packaged webhook configuration. The API server passes the original caller,
// as Milo's root API server does.
func TestProtectionWebhookAgainstAPIServer(t *testing.T) {
	const remover = "manager-example"
	c := startCluster(t)
	server := httptest.NewTLSServer(&admission.Webhook{Handler: &Protector{Remover: remover}})
	t.Cleanup(server.Close)
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "components", "machine-protection-admission", "webhook.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	webhooks := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := yaml.UnmarshalStrict(data, webhooks); err != nil {
		t.Fatal(err)
	}
	if len(webhooks.Webhooks) != 1 || !strings.HasSuffix(*webhooks.Webhooks[0].ClientConfig.URL, ProtectPath) || *webhooks.Webhooks[0].FailurePolicy != admissionregistrationv1.Fail {
		t.Fatalf("the packaged webhook must call %s and fail closed", ProtectPath)
	}
	url := server.URL + ProtectPath
	webhooks.Webhooks[0].ClientConfig = admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	if err := c.admin.Create(context.Background(), webhooks); err != nil {
		t.Fatal(err)
	}
	c.engaged(t)
	exercise(t, c, remover)

	t.Run("only removals are routed", func(t *testing.T) {
		// With the service down, a removal fails closed and every other
		// update still succeeds.
		live := c.machine(t, allocation.MachineFinalizer)
		server.Close()
		ctx := context.Background()
		current := c.get(t, live)
		current.Spec.PowerState = "On"
		if err := c.actor(t, "customer-example").Update(ctx, current); err != nil {
			t.Fatalf("an update that keeps the finalizer was routed: %v", err)
		}
		current = c.get(t, live)
		current.Finalizers = nil
		if err := c.actor(t, remover).Update(ctx, current); err == nil {
			t.Fatal("a removal was admitted without the webhook")
		}
	})
}

// TestStandaloneProtectionPolicyAgainstAPIServer applies the policy plain
// clusters use, where the manager runs as its service account.
func TestStandaloneProtectionPolicyAgainstAPIServer(t *testing.T) {
	c := startCluster(t)
	var applied []string
	for _, object := range manifests(t, "config", "components", "admission", "policies.yaml") {
		if object.GetName() != "fleet-machine-finalizer-protection" {
			continue
		}
		if err := c.admin.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
		applied = append(applied, object.GetKind())
	}
	if !slices.Equal(applied, []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}) {
		t.Fatalf("packaged policy = %v", applied)
	}
	c.engaged(t)
	exercise(t, c, "system:serviceaccount:fleet-system:fleet-manager")
}
