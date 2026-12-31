package bmcdiscovery

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
)

// TestTheAddressEditEventCarriesTheConditions runs discovery against an API
// server with the packaged CRDs. An address-only edit moves every condition
// to the new generation on the Device's update event, within seconds and
// without a BMC read, though the next read is an hour away. Readers that
// compare generations, such as the staff portal, rely on that.
func TestTheAddressEditEventCarriesTheConditions(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	root := filepath.Join("..", "..", "config", "components")
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(root, "inventory", "crds"), filepath.Join(root, "device-operations", "crds")}, ErrorIfCRDPathMissing: true}
	admin, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme, err := NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(admin, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: credNS}}); err != nil {
		t.Fatal(err)
	}
	credential := secret(requestedDevice, pinA)
	credential.UID, credential.ResourceVersion = "", ""
	if err := c.Create(ctx, credential); err != nil {
		t.Fatal(err)
	}
	server := device(requestedDevice, "https://192.0.2.10:443")
	server.Generation = 0
	server.Spec.Identity.SystemUUID = "00000000-0000-4000-8000-000000000001"
	if err := c.Create(ctx, server); err != nil {
		t.Fatal(err)
	}

	config := Config{Project: project, MiloKubeconfig: "/k", DeviceNamespaces: []string{deviceNS}, CredentialNamespace: credNS}
	config.Default()
	if config.Interval.Duration < time.Hour {
		t.Fatalf("interval %v; the test needs the next read far away", config.Interval.Duration)
	}
	bmc := newFakeBMC()
	mgr, err := NewManager(config, admin, admin, scheme, bmc, func(o *manager.Options) { o.Controller.SkipNameValidation = ptr.To(true) })
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-exited })

	key := client.ObjectKeyFromObject(server)
	carried := func(d *inventory.Device) bool {
		if d.Status.ObservedSpec == nil || d.Status.ObservedSpec.Generation != d.Generation || len(d.Status.Conditions) == 0 {
			return false
		}
		for _, condition := range d.Status.Conditions {
			if condition.ObservedGeneration != d.Generation {
				return false
			}
		}
		return true
	}
	within := func(limit time.Duration, what string, done func(*inventory.Device) bool) *inventory.Device {
		t.Helper()
		for deadline := time.Now().Add(limit); ; time.Sleep(50 * time.Millisecond) {
			var d inventory.Device
			if err := c.Get(ctx, key, &d); err != nil {
				t.Fatal(err)
			}
			if done(&d) {
				return &d
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: generation %d, observed spec %+v, conditions %+v", what, d.Generation, d.Status.ObservedSpec, d.Status.Conditions)
			}
		}
	}
	read := within(30*time.Second, "the first read", carried)
	if probes, _ := bmc.calls(); probes != 1 {
		t.Fatalf("probes = %d after the first read", probes)
	}
	if matched := apimeta.FindStatusCondition(read.Status.Conditions, inventory.ConditionIdentityMatched); matched == nil || matched.Status != metav1.ConditionTrue {
		t.Fatalf("IdentityMatched = %+v", matched)
	}

	before := read.Generation
	read.Spec.Addresses = hostAddresses
	if err := c.Update(ctx, read); err != nil {
		t.Fatal(err)
	}
	if read.Generation != before+1 {
		t.Fatalf("generation = %d after the address edit, want %d", read.Generation, before+1)
	}
	edited := time.Now()
	got := within(10*time.Second, "the carry on the update event", func(d *inventory.Device) bool { return d.Generation == read.Generation && carried(d) })
	t.Logf("carried %v after the edit", time.Since(edited).Round(time.Millisecond))
	if probes, _ := bmc.calls(); probes != 1 {
		t.Fatalf("probes = %d; an address edit reads nothing", probes)
	}
	if got.Status.ObservedSpec.SHA256 != inventory.EvidenceSpecSHA256(&got.Spec) {
		t.Fatalf("observed spec %+v does not match the spec", got.Status.ObservedSpec)
	}
}
