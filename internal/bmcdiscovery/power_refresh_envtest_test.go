package bmcdiscovery

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/envteststart"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestThePowerRefreshNeedsItsRoleAndOnlyThePowerRefreshDoes(t *testing.T) {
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
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(admin, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	create := func(o client.Object) {
		t.Helper()
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	const user = "discovery-example"
	grant := func(name, group string, resources, verbs []string) {
		t.Helper()
		create(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{group}, Resources: resources, Verbs: verbs}}})
		create(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}, Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}})
	}
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: credNS}})
	grant("devices", ops.GroupVersion.Group, []string{"devices"}, []string{"get", "list", "watch"})
	grant("devices-status", ops.GroupVersion.Group, []string{"devices/status"}, []string{"update", "patch"})
	credential := secret(requestedDevice, pinA)
	credential.UID, credential.ResourceVersion = "", ""
	create(credential)
	server := device(requestedDevice, "https://192.0.2.10:443")
	server.Generation = 0
	server.Spec.Identity.SystemUUID = "00000000-0000-4000-8000-000000000001"
	create(server)

	var custodyRequests, custodyGets, missingRoleReports atomic.Int64
	logger := funcr.New(func(_, args string) {
		if strings.Contains(args, "Bind the role fleet.datumapis.com-discovery-power-refresh-reader") {
			missingRoleReports.Add(1)
		}
	}, funcr.Options{})
	milo := rest.CopyConfig(admin)
	milo.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated"}}
	milo.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "/devicecustodies") {
				custodyRequests.Add(1)
				if strings.HasSuffix(r.URL.Path, "/devicecustodies/"+requestedDevice) {
					custodyGets.Add(1)
				}
			}
			return next.RoundTrip(r)
		})
	})
	within := func(limit time.Duration, what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(limit); !done(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	start := func(refresh bool) (*fakeBMC, func()) {
		t.Helper()
		config := Config{Project: project, MiloKubeconfig: "/k", DeviceNamespaces: []string{deviceNS}, CredentialNamespace: credNS, RefreshAfterPowerOperations: refresh}
		config.Default()
		config.MinContactInterval.Duration = time.Millisecond
		bmc := newFakeBMC()
		mgr, err := NewManager(config, milo, admin, scheme, bmc, func(o *manager.Options) {
			o.Logger, o.Controller.SkipNameValidation = logger, ptr.To(true)
		})
		if err != nil {
			t.Fatal(err)
		}
		run, stop := context.WithCancel(ctx)
		exited := make(chan error, 1)
		go func() { exited <- mgr.Start(run) }()
		return bmc, func() {
			t.Helper()
			select {
			case err := <-exited:
				t.Fatalf("discovery stopped by itself: %v", err)
			default:
			}
			stop()
			<-exited
		}
	}
	reads := func(bmc *fakeBMC) int { probes, _ := bmc.calls(); return probes }

	if err := c.Get(ctx, client.ObjectKeyFromObject(server), server); err != nil {
		t.Fatal(err)
	}
	state := custodyOf(server.UID, nil, nil)
	state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	create(state)

	bmc, stop := start(false)
	within(30*time.Second, "a read with the setting off", func() bool { return reads(bmc) == 1 })
	time.Sleep(time.Second)
	stop()
	if n := custodyRequests.Load(); n != 0 {
		t.Fatalf("with the setting off discovery asked for custody %d times", n)
	}

	bmc, stop = start(true)
	within(30*time.Second, "a read without the role", func() bool { return reads(bmc) == 1 })
	if custodyRequests.Load() == 0 {
		t.Fatal("with the setting on discovery never asked for custody")
	}
	time.Sleep(2 * time.Second)
	state.Spec.LastResult = powerResult(ops.PhaseFailed, custody.ReasonStepFailed, time.Now())
	state.Spec.LastResult.Fence = 1
	if err := c.Update(ctx, state); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if n := reads(bmc); n != 1 {
		t.Fatalf("%d reads without the role, want the scheduled one", n)
	}
	if n := custodyGets.Load(); n != 0 {
		t.Fatalf("%d live custody reads before the watch showed a failure, want none", n)
	}
	if n := missingRoleReports.Load(); n != 1 {
		t.Fatalf("the missing role was reported %d times, want once", n)
	}
	grant("custody", ops.GroupVersion.Group, []string{"devicecustodies"}, []string{"get", "list", "watch"})
	within(90*time.Second, "the read once the role is granted", func() bool { return reads(bmc) == 2 })
	time.Sleep(2 * time.Second)
	if n := reads(bmc); n != 2 {
		t.Fatalf("%d reads, want one for the operation", n)
	}
	var read inventory.Device
	if err := c.Get(ctx, client.ObjectKeyFromObject(server), &read); err != nil {
		t.Fatal(err)
	}
	if !read.Status.Discovery.LastAttemptAt.After(state.Spec.LastResult.FinishedAt.Time.Truncate(time.Second)) {
		t.Fatalf("attempt %v is not after the finish %v", read.Status.Discovery.LastAttemptAt, state.Spec.LastResult.FinishedAt)
	}
	proven := powerResult(ops.PhaseSucceeded, "", time.Now())
	proven.Fence = 2
	state.Spec.LastResult = proven
	if err := c.Update(ctx, state); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	before := custodyGets.Load()
	for i := range 3 {
		if err := c.Get(ctx, client.ObjectKeyFromObject(server), server); err != nil {
			t.Fatal(err)
		}
		server.Labels = map[string]string{"example.invalid/touched": strconv.Itoa(i)}
		if err := c.Update(ctx, server); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if n := custodyGets.Load() - before; n != 0 {
		t.Fatalf("%d live custody reads for a Device with no unproven power result, want none", n)
	}
	stop()
}
