package uuidcompletion

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionregistration "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/registration"
)

const (
	completerName = "uuid-completer"
	components    = "../../config/components/"
	endpoint      = "https://192.0.2.20:443"
)

func uuidOf(n int) string { return fmt.Sprintf("aaaa1000-0000-4000-8000-%012d", n) }

type plane struct {
	t       *testing.T
	config  *rest.Config
	scheme  *runtime.Scheme
	admin   client.Client
	server  *httptest.Server
	reviews atomic.Int64
	delay   atomic.Int64
	broken  atomic.Bool
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func startPlane(t *testing.T) *plane {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "base", "crd"), components + "inventory/crds"}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	must(t, err)
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, rbacv1.AddToScheme, inventory.AddToScheme, metal.AddToScheme, admissionregistration.AddToScheme, authorizationv1.AddToScheme} {
		must(t, add(scheme))
	}
	p := &plane{t: t, config: config, scheme: scheme}
	p.admin, err = client.New(config, client.Options{Scheme: scheme})
	must(t, err)
	p.grantRole()
	p.installWebhooks()
	return p
}

func (p *plane) grantRole() {
	p.t.Helper()
	data, err := os.ReadFile(components + "device-uuid-completer-role/role.yaml")
	must(p.t, err)
	var role iam.Role
	must(p.t, yaml.Unmarshal(data, &role))
	rule := rbacv1.PolicyRule{APIGroups: []string{inventory.GroupVersion.Group}, Resources: []string{"devices"}}
	for _, permission := range role.Spec.IncludedPermissions {
		verb, ok := strings.CutPrefix(permission, "fleet.datumapis.com/devices.")
		if !ok {
			p.t.Fatalf("the completer role grants %s", permission)
		}
		rule.Verbs = append(rule.Verbs, verb)
	}
	if strings.Join(rule.Verbs, " ") != "get list watch patch completeuuid" || len(role.Spec.InheritedRoles) != 0 {
		p.t.Fatalf("the completer role grants %v and inherits %v", rule.Verbs, role.Spec.InheritedRoles)
	}
	meta := metav1.ObjectMeta{Name: completerName, Namespace: registration.InventoryNamespace}
	must(p.t, p.admin.Create(context.Background(), &rbacv1.Role{ObjectMeta: meta, Rules: []rbacv1.PolicyRule{rule}}))
	must(p.t, p.admin.Create(context.Background(), &rbacv1.RoleBinding{ObjectMeta: meta, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: completerName}, Subjects: []rbacv1.Subject{{Kind: "User", Name: completerName}}}))
}

func (p *plane) installWebhooks() {
	p.t.Helper()
	ctx := context.Background()
	handler := &registration.Handler{Projects: []string{"project-a"}, Authorize: registration.Authorize, UUIDCompleter: completerName, Resolve: func(context.Context, string) (registration.Project, error) {
		return registration.Project{Identity: controller.ProjectIdentity{AuthorityID: "milo", RouteName: "project-a", UID: "project-uid"}, Client: p.admin}, nil
	}}
	transport := handler.Transport(nil, nil, nil)
	p.server = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		p.reviews.Add(1)
		if p.broken.Load() {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		recorder := httptest.NewRecorder()
		transport.ServeHTTP(recorder, request)
		time.Sleep(time.Duration(p.delay.Load()))
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(recorder.Body.Bytes())
	}))
	p.t.Cleanup(p.server.Close)
	for _, component := range []string{"device-uuid-completion", "device-uuid-completer-admission"} {
		data, err := os.ReadFile(components + component + "/webhook.yaml")
		must(p.t, err)
		var config admissionregistration.ValidatingWebhookConfiguration
		must(p.t, yaml.UnmarshalStrict(bytes.ReplaceAll(data, []byte("replace-with-uuid-completer"), []byte(completerName)), &config))
		for index := range config.Webhooks {
			packaged, err := neturl.Parse(*config.Webhooks[index].ClientConfig.URL)
			must(p.t, err)
			url := p.server.URL + packaged.Path
			config.Webhooks[index].ClientConfig = admissionregistration.WebhookClientConfig{URL: &url, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.server.Certificate().Raw})}
		}
		must(p.t, p.admin.Create(ctx, &config))
	}
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	crd.SetName("devices.fleet.datumapis.com")
	transition, err := os.ReadFile(components + "device-uuid-completion/transition.json")
	must(p.t, err)
	must(p.t, p.admin.Patch(ctx, crd, client.RawPatch(types.JSONPatchType, transition)))
	probe := p.device("probe", 999, time.Now())
	p.eventually("the CRD transition and both webhooks", func() bool {
		completer := p.client(p.actor(completerName, "system:masters"))
		label := probe.DeepCopyObject().(*inventory.Device)
		return p.patchUUID(completer, probe, 999, client.DryRunAll) == nil &&
			apierrors.IsForbidden(p.patchUUID(p.admin, probe, 999, client.DryRunAll)) &&
			apierrors.IsForbidden(completer.Patch(ctx, label, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"probe":"true"}}}`)), client.DryRunAll))
	})
	must(p.t, p.admin.Delete(ctx, probe))
}

func (p *plane) actor(name string, groups ...string) *rest.Config {
	config := rest.CopyConfig(p.config)
	config.Impersonate = rest.ImpersonationConfig{UserName: name, Groups: groups, Extra: map[string][]string{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"project-a"}}}
	return config
}

func (p *plane) client(config *rest.Config) client.WithWatch {
	p.t.Helper()
	api, err := client.NewWithWatch(config, client.Options{Scheme: p.scheme})
	must(p.t, err)
	return api
}

func (p *plane) completer() *Completer {
	return eager(p.client(p.actor(completerName)))
}

func eager(api client.Client) *Completer {
	completer := NewCompleter(api)
	completer.Settle = 0
	return completer
}

func (p *plane) record(name string) *inventory.Device {
	p.t.Helper()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: registration.InventoryNamespace}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot-" + name}, Identity: inventory.DeviceIdentity{Model: "test", Serial: "serial-" + name}, BMC: &inventory.BMC{Endpoint: endpoint}}}
	must(p.t, p.admin.Create(context.Background(), device))
	return device
}

func (p *plane) observe(device *inventory.Device, uuid int, at time.Time) {
	p.t.Helper()
	stamp := metav1.NewTime(at.Truncate(time.Second))
	device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: endpoint, Inventory: &inventory.ObservedInventory{Endpoint: endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{ID: "system", UUID: uuidOf(uuid), SerialNumber: device.Spec.Identity.Serial}}}}
	device.Status.Conditions = nil
	for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
		device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: device.Generation, LastTransitionTime: stamp, Reason: "Synthetic"})
	}
	must(p.t, p.admin.Status().Update(context.Background(), device))
}

func (p *plane) device(name string, uuid int, observed time.Time) *inventory.Device {
	p.t.Helper()
	device := p.record(name)
	p.observe(device, uuid, observed)
	return device
}

func (p *plane) patchUUID(actor client.Client, device *inventory.Device, uuid int, options ...client.PatchOption) error {
	return actor.Patch(context.Background(), device.DeepCopyObject().(*inventory.Device), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"identity":{"systemUUID":"`+uuidOf(uuid)+`"}}}`)), options...)
}

func (p *plane) stored(device *inventory.Device) *inventory.Device {
	p.t.Helper()
	var stored inventory.Device
	must(p.t, p.admin.Get(context.Background(), client.ObjectKeyFromObject(device), &stored))
	return &stored
}

func (p *plane) completed(devices ...*inventory.Device) int {
	p.t.Helper()
	count := 0
	for _, device := range devices {
		if p.stored(device).Spec.Identity.SystemUUID != "" {
			count++
		}
	}
	return count
}

func (p *plane) eventually(what string, condition func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !condition(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (p *plane) clear() {
	p.t.Helper()
	p.delay.Store(0)
	p.broken.Store(false)
	must(p.t, p.admin.DeleteAllOf(context.Background(), &inventory.Device{}, client.InNamespace(registration.InventoryNamespace)))
}

func reconcile(t *testing.T, c *Completer, device *inventory.Device) ctrl.Result {
	t.Helper()
	result, err := c.Reconcile(context.Background(), requestFor(device))
	must(t, err)
	return result
}

func reconcileDry(t *testing.T, p *plane, device *inventory.Device) ctrl.Result {
	t.Helper()
	return reconcile(t, eager(client.NewDryRunClient(p.client(p.actor(completerName)))), device)
}

func requestFor(device *inventory.Device) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(device)}
}

func refused(reason string) float64 { return testutil.ToFloat64(refusals.WithLabelValues(reason)) }

func expectRefusal(t *testing.T, reason string, act func()) {
	t.Helper()
	before := refused(reason)
	act()
	if got := refused(reason) - before; got != 1 {
		t.Fatalf("%v refusals for %s, want 1", got, reason)
	}
}

func TestCompleterAPI(t *testing.T) {
	p := startPlane(t)
	ctx := context.Background()
	operator := p.client(p.actor("operator", "system:masters"))

	for _, test := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"adds only the observed UUID", func(t *testing.T) {
			device := p.device("happy", 1, time.Now())
			before := testutil.ToFloat64(completions)
			if result := reconcile(t, p.completer(), device); result.RequeueAfter != 0 {
				t.Fatalf("requeued after %s", result.RequeueAfter)
			}
			stored := p.stored(device)
			want := device.DeepCopyObject().(*inventory.Device)
			want.Spec.Identity.SystemUUID = uuidOf(1)
			want.ResourceVersion, want.Generation, want.ManagedFields = stored.ResourceVersion, stored.Generation, stored.ManagedFields
			left, err := yaml.Marshal(stored)
			must(t, err)
			right, err := yaml.Marshal(want)
			must(t, err)
			if !bytes.Equal(left, right) {
				t.Fatalf("stored:\n%s\nwant:\n%s", left, right)
			}
			if testutil.ToFloat64(completions)-before != 1 {
				t.Fatal("completion not counted")
			}
		}},
		{"refuses every other caller", func(t *testing.T) {
			device := p.device("others", 1, time.Now())
			for _, actor := range []client.Client{operator, p.admin} {
				if err := p.patchUUID(actor, device, 1); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "only the configured UUID completer") {
					t.Fatalf("another caller: %v", err)
				}
			}
		}},
		{"refuses the completer any other Device change", func(t *testing.T) {
			device := p.device("edits", 1, time.Now())
			privileged := p.client(p.actor(completerName, "system:masters"))
			edit := func(body string, sub bool) error {
				target := device.DeepCopyObject().(*inventory.Device)
				if sub {
					return privileged.Status().Patch(ctx, target, client.RawPatch(types.MergePatchType, []byte(body)))
				}
				return privileged.Patch(ctx, target, client.RawPatch(types.MergePatchType, []byte(body)))
			}
			for name, err := range map[string]error{
				"label":         edit(`{"metadata":{"labels":{"edited":"true"}}}`, false),
				"annotation":    edit(`{"metadata":{"annotations":{"edited":"true"}}}`, false),
				"finalizer":     edit(`{"metadata":{"finalizers":["example.com/hold"]}}`, false),
				"owner":         edit(`{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"owner","uid":"owner-uid"}]}}`, false),
				"role":          edit(`{"spec":{"role":"power"}}`, false),
				"endpoint":      edit(`{"spec":{"bmc":{"endpoint":"https://192.0.2.21:443"}}}`, false),
				"lifecycle":     edit(`{"spec":{"lifecycle":"Decommissioning"}}`, false),
				"UUID and more": edit(`{"metadata":{"labels":{"edited":"true"}},"spec":{"identity":{"systemUUID":"`+uuidOf(1)+`"}}}`, false),
				"status":        edit(`{"status":{"observedGeneration":9}}`, true),
				"delete":        privileged.Delete(ctx, device.DeepCopyObject().(*inventory.Device)),
				"collection":    privileged.DeleteAllOf(ctx, &inventory.Device{}, client.InNamespace(registration.InventoryNamespace)),
				"claim":         edit(`{"spec":{"claimRef":{"name":"other"}}}`, false),
				"apply":         privileged.Patch(ctx, &inventory.Device{TypeMeta: metav1.TypeMeta{APIVersion: inventory.GroupVersion.String(), Kind: "Device"}, ObjectMeta: metav1.ObjectMeta{Name: "applied", Namespace: registration.InventoryNamespace}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot"}, Identity: inventory.DeviceIdentity{Model: "test", Serial: "applied"}}}, client.Apply, client.FieldOwner("edit")),
				"create":        privileged.Create(ctx, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "created", Namespace: registration.InventoryNamespace}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot"}, Identity: inventory.DeviceIdentity{Model: "test", Serial: "created"}}}),
			} {
				if name == "claim" && apierrors.IsInvalid(err) {
					continue
				}
				if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "admission webhook") {
					t.Errorf("%s: %v", name, err)
				}
			}
			if stored := p.stored(device); stored.ResourceVersion != device.ResourceVersion {
				t.Fatal("a refused edit changed the Device")
			}
		}},
		{"sends nobody else's edits to the webhook", func(t *testing.T) {
			p.broken.Store(true)
			device := p.device("neighbour", 1, time.Now())
			before := p.reviews.Load()
			must(t, operator.Patch(ctx, device, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"edited":"true"}}}`))))
			must(t, operator.Delete(ctx, device))
			if p.reviews.Load() != before {
				t.Fatal("an edit by another caller reached the webhook")
			}
		}},
		{"completes one of two Devices that report one UUID", func(t *testing.T) {
			p.delay.Store(int64(300 * time.Millisecond))
			devices := []*inventory.Device{p.device("twin-a", 1, time.Now()), p.device("twin-b", 1, time.Now())}
			completer := p.completer()
			duplicates := refused(refusedDuplicate)
			var workers sync.WaitGroup
			for _, device := range devices {
				workers.Go(func() {
					if _, err := completer.Reconcile(ctx, requestFor(device)); err != nil {
						t.Error(err)
					}
				})
			}
			workers.Wait()
			if count := p.completed(devices...); count != 1 {
				t.Fatalf("%d Devices hold one UUID", count)
			}
			if refused(refusedDuplicate)-duplicates != 1 {
				t.Fatal("the duplicate was not counted")
			}
		}},
		{"waits out a write its predecessor left in flight", func(t *testing.T) {
			p.delay.Store(int64(time.Second))
			devices := []*inventory.Device{p.device("handover-a", 1, time.Now()), p.device("handover-b", 1, time.Now())}
			before := p.reviews.Load()
			done := make(chan error, 1)
			go func() {
				_, err := p.completer().Reconcile(ctx, requestFor(devices[0]))
				done <- err
			}()
			p.eventually("the predecessor's write", func() bool { return p.reviews.Load() > before })
			successor := p.completer()
			successor.Settle = 3 * time.Second
			for {
				result := reconcile(t, successor, devices[1])
				if refused := p.completed(devices[1]); refused != 0 || result.RequeueAfter > successor.Settle || result.RequeueAfter == 0 {
					break
				}
				time.Sleep(result.RequeueAfter)
			}
			must(t, <-done)
			if count := p.completed(devices...); count != 1 {
				t.Fatalf("%d Devices hold one UUID", count)
			}
		}},
		{"does not use stale evidence", func(t *testing.T) {
			device := p.device("stale", 1, time.Now().Add(-16*time.Minute))
			before := p.reviews.Load()
			expectRefusal(t, refusedEvidence, func() {
				if result := reconcile(t, p.completer(), device); result.RequeueAfter != 0 {
					t.Fatalf("polls for new evidence every %s", result.RequeueAfter)
				}
			})
			if p.completed(device) != 0 || p.reviews.Load() != before {
				t.Fatal("stale evidence was used")
			}
		}},
		{"retries evidence its clock has not reached", func(t *testing.T) {
			device := p.device("ahead", 1, time.Now().Add(5*time.Second))
			if result := reconcile(t, p.completer(), device); result.RequeueAfter <= 0 || result.RequeueAfter > 10*time.Second {
				t.Fatalf("requeued after %s", result.RequeueAfter)
			}
		}},
		{"never touches a recorded UUID", func(t *testing.T) {
			device := p.device("recorded", 1, time.Now())
			completer := p.completer()
			reconcile(t, completer, device)
			recorded := p.stored(device)
			p.observe(recorded, 2, time.Now())
			before, evaluated := p.reviews.Load(), refused(refusedEvidence)
			reconcile(t, completer, device)
			if stored := p.stored(device); stored.ResourceVersion != recorded.ResourceVersion || stored.Spec.Identity.SystemUUID != uuidOf(1) || p.reviews.Load() != before || refused(refusedEvidence) != evaluated {
				t.Fatalf("the recorded UUID was touched: %s", stored.Spec.Identity.SystemUUID)
			}
			if err := p.patchUUID(p.client(p.actor(completerName)), device, 2); err == nil {
				t.Fatal("a recorded UUID was replaced")
			}
		}},
		{"does not complete a Device recreated under the same name", func(t *testing.T) {
			device := p.device("recreated", 1, time.Now())
			completer := p.completer()
			var replacement *inventory.Device
			completer.Client = interceptor.NewClient(p.client(p.actor(completerName)), interceptor.Funcs{Patch: func(ctx context.Context, api client.WithWatch, object client.Object, patch client.Patch, options ...client.PatchOption) error {
				if replacement == nil {
					must(t, p.admin.Delete(ctx, device))
					replacement = p.device("recreated", 2, time.Now())
				}
				return api.Patch(ctx, object, patch, options...)
			}})
			expectRefusal(t, refusedConflict, func() {
				if result := reconcile(t, completer, device); result.RequeueAfter != backoffBase {
					t.Fatalf("requeued after %s", result.RequeueAfter)
				}
			})
			if p.completed(replacement) != 0 {
				t.Fatal("the recreated Device took the earlier one's UUID")
			}
			reconcile(t, completer, replacement)
			if got := p.stored(replacement).Spec.Identity.SystemUUID; got != uuidOf(2) {
				t.Fatalf("the recreated Device records %q", got)
			}
		}},
		{"writes at most four UUIDs an hour, across a restart", func(t *testing.T) {
			var devices []*inventory.Device
			for index := range HourlyLimit + 1 {
				devices = append(devices, p.device(fmt.Sprintf("batch-%d", index), index+1, time.Now()))
			}
			completer := p.completer()
			for _, device := range devices[:HourlyLimit] {
				reconcile(t, completer, device)
			}
			if count := p.completed(devices...); count != HourlyLimit {
				t.Fatalf("%d completed, want %d", count, HourlyLimit)
			}
			restarted := p.completer()
			for name, each := range map[string]*Completer{"running": completer, "restarted": restarted} {
				expectRefusal(t, refusedRateLimit, func() {
					if result := reconcile(t, each, devices[HourlyLimit]); result.RequeueAfter < 55*time.Minute || result.RequeueAfter > limitWindow+time.Second {
						t.Fatalf("%s: requeued after %s", name, result.RequeueAfter)
					}
				})
			}
			if p.completed(devices[HourlyLimit]) != 0 {
				t.Fatal("the limit was exceeded")
			}
			for name, each := range map[string]*Completer{"running": completer, "restarted": restarted} {
				wait, err := each.untilSlot(ctx, time.Now().Add(limitWindow+2*time.Second))
				if err != nil || wait != 0 {
					t.Fatalf("%s: an hour later: wait %s, %v", name, wait, err)
				}
			}
		}},
		{"counts no forged completion", func(t *testing.T) {
			forge := func(device *inventory.Device, body string) {
				must(t, operator.Patch(ctx, device, client.RawPatch(types.MergePatchType, []byte(body)), client.FieldOwner(FieldManager)))
			}
			plant := func(device *inventory.Device, at time.Time) {
				stamp := at.UTC().Format(time.RFC3339)
				body := fmt.Sprintf(`{"metadata":{"annotations":{"planted":%q},"managedFields":[{"manager":%q,"operation":"Update","apiVersion":"fleet.datumapis.com/v1alpha1","time":%q,"fieldsType":"FieldsV1","fieldsV1":{"f:spec":{"f:identity":{"f:systemUUID":{}}}}}]}}`, stamp, FieldManager, stamp)
				must(t, operator.Patch(ctx, device, client.RawPatch(types.MergePatchType, []byte(body)), client.FieldOwner("forger")))
				for _, entry := range p.stored(device).ManagedFields {
					if entry.Manager == FieldManager && entry.Time.UTC().Format(time.RFC3339) == stamp {
						return
					}
				}
				t.Fatal("the API server kept no planted entry")
			}
			const label = `{"metadata":{"labels":{"edited":"true"}}}`
			var recorded []*inventory.Device
			for index := range HourlyLimit {
				device := p.device(fmt.Sprintf("forged-%d", index), index+1, time.Now())
				must(t, p.patchUUID(p.client(p.actor(completerName)), device, index+1, client.FieldOwner("a-person")))
				recorded = append(recorded, device)
			}
			target := p.device("target", 9, time.Now())
			for _, test := range []struct {
				name  string
				want  bool
				forge func(int)
			}{
				{"a label on a Device without a UUID", false, func(index int) { forge(p.record(fmt.Sprintf("bare-%d", index)), label) }},
				{"a forged entry on a Device without a UUID", false, func(index int) {
					plant(p.record(fmt.Sprintf("claimed-%d", index)), time.Now())
				}},
				{"a label on a completed Device", false, func(index int) { forge(p.stored(recorded[index]), label) }},
				{"a status write", false, func(index int) {
					must(t, operator.Status().Patch(ctx, p.stored(recorded[index]), client.RawPatch(types.MergePatchType, []byte(`{"status":{"observedGeneration":9}}`)), client.FieldOwner(FieldManager)))
				}},
				{"a timestamp far ahead", false, func(index int) {
					plant(p.stored(recorded[index]), time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))
				}},
				{"a timestamp just past the tolerance", false, func(index int) {
					plant(p.stored(recorded[index]), time.Now().Add(clockTolerance+10*time.Second))
				}},
				{"an entry that is indistinguishable", true, func(index int) { plant(p.stored(recorded[index]), time.Now()) }},
			} {
				for index := range HourlyLimit {
					test.forge(index)
				}
				wait, err := p.completer().untilSlot(ctx, time.Now())
				if err != nil || (wait > 0) != test.want || wait > limitWindow+clockTolerance+time.Second {
					t.Errorf("%s: wait %s, %v", test.name, wait, err)
				}
				if !test.want {
					if result := reconcileDry(t, p, target); result.RequeueAfter != 0 {
						t.Errorf("%s blocked the completer for %s", test.name, result.RequeueAfter)
					}
				}
			}
		}},
		{"lists Devices once while the limit is full", func(t *testing.T) {
			lists := 0
			completer := eager(interceptor.NewClient(p.client(p.actor(completerName)), interceptor.Funcs{List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
				lists++
				return api.List(ctx, list, options...)
			}}))
			for index := range HourlyLimit {
				completer.completed[types.UID(fmt.Sprint(index))] = time.Now()
			}
			for index := range 3 {
				device := p.device(fmt.Sprintf("waiting-%d", index), index+1, time.Now())
				if result := reconcile(t, completer, device); result.RequeueAfter < 55*time.Minute {
					t.Fatalf("requeued after %s", result.RequeueAfter)
				}
			}
			if lists != 1 {
				t.Fatalf("%d lists", lists)
			}
			if wait, err := completer.untilSlot(ctx, time.Now().Add(limitWindow+time.Second)); err != nil || wait != 0 || lists != 2 {
				t.Fatalf("an hour later: wait %s, %v, %d lists", wait, err, lists)
			}
		}},
		{"counts a completed Device that was deleted since", func(t *testing.T) {
			completer := p.completer()
			for index := range HourlyLimit {
				device := p.device(fmt.Sprintf("gone-%d", index), index+1, time.Now())
				reconcile(t, completer, device)
				if p.completed(device) != 1 {
					t.Fatal("not completed")
				}
				must(t, p.admin.Delete(ctx, device))
			}
			device := p.device("after", 9, time.Now())
			reconcile(t, completer, device)
			if p.completed(device) != 0 {
				t.Fatal("deleting Devices freed the limit")
			}
		}},
		{"backs off after a denial", func(t *testing.T) {
			completer := p.completer()
			reconcile(t, completer, p.device("holder", 1, time.Now()))
			device := p.device("denied", 1, time.Now())
			if result := reconcile(t, completer, device); result.RequeueAfter != backoffBase {
				t.Fatalf("requeued after %s", result.RequeueAfter)
			}
			before := p.reviews.Load()
			for range 20 {
				p.observe(p.stored(device), 1, time.Now())
				if result := reconcile(t, completer, device); result.RequeueAfter <= 0 {
					t.Fatal("no backoff")
				}
			}
			if p.reviews.Load() != before {
				t.Fatal("new events defeated the backoff")
			}
			at := time.Now().Add(backoffBase)
			completer.Now = func() time.Time { return at }
			if result := reconcile(t, completer, device); result.RequeueAfter != 2*backoffBase {
				t.Fatalf("second denial requeued after %s", result.RequeueAfter)
			}
		}},
		{"writes nothing while an earlier write is uncertain", func(t *testing.T) {
			devices := []*inventory.Device{p.device("uncertain", 1, time.Now()), p.device("next", 2, time.Now())}
			completer := p.completer()
			reconcile(t, completer, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "absent", Namespace: registration.InventoryNamespace}})
			completer.Settle = time.Minute
			p.broken.Store(true)
			expectRefusal(t, refusedUncertain, func() { reconcile(t, completer, devices[0]) })
			p.broken.Store(false)
			if result := reconcile(t, completer, devices[1]); result.RequeueAfter <= 0 || p.completed(devices...) != 0 {
				t.Fatal("wrote before the uncertain write settled")
			}
		}},
		{"acts on the status change, from one of two replicas", func(t *testing.T) { p.replicas(t) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			p.clear()
			test.run(t)
		})
	}
}

func (p *plane) replicas(t *testing.T) {
	elected := make(chan int, 2)
	stops := make([]context.CancelFunc, 2)
	done := make(chan error, 2)
	lastSync.Set(0)
	var timeouts sync.Map
	project := p.actor(completerName)
	project.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPatch {
				timeouts.Store(request.URL.Query().Get("timeout"), true)
			}
			return next.RoundTrip(request)
		})
	})
	short := func(d time.Duration) *time.Duration { return &d }
	skip := true
	for index := range 2 {
		mgr, err := ctrl.NewManager(p.config, ctrl.Options{Scheme: p.scheme, Metrics: metricsserver.Options{BindAddress: "0"}, Controller: controllerconfig.Controller{SkipNameValidation: &skip},
			LeaderElection: true, LeaderElectionID: "uuid-completer-test", LeaderElectionNamespace: "default", LeaseDuration: short(3 * time.Second), RenewDeadline: short(2 * time.Second), RetryPeriod: short(200 * time.Millisecond)})
		must(t, err)
		must(t, Setup(mgr, project, func(c *Completer) { c.Settle = time.Second }))
		ctx, cancel := context.WithCancel(context.Background())
		stops[index] = cancel
		defer cancel()
		go func() { done <- mgr.Start(ctx) }()
		go func() {
			select {
			case <-mgr.Elected():
				elected <- index
			case <-ctx.Done():
			}
		}()
	}
	leader := <-elected
	device := p.record("watched")
	time.Sleep(2 * time.Second)
	if p.completed(device) != 0 {
		t.Fatal("completed without evidence")
	}
	if len(elected) != 0 {
		t.Fatal("two replicas lead at once")
	}
	p.observe(device, 1, time.Now())
	changed := time.Now()
	p.eventually("completion", func() bool { return p.completed(device) == 1 })
	if took := time.Since(changed); took > 5*time.Second {
		t.Fatalf("completion took %s", took)
	}
	timeouts.Range(func(timeout, _ any) bool {
		if timeout != requestTimeout.String() {
			t.Errorf("the write asked the API server for a timeout of %q", timeout)
		}
		return true
	})
	if at := testutil.ToFloat64(lastSync); at < float64(changed.Add(-time.Minute).Unix()) || testutil.ToFloat64(configured) != 1 {
		t.Fatalf("last sync %v, configured %v", at, testutil.ToFloat64(configured))
	}
	p.eventually("the mismatch count", func() bool {
		count, err := testutil.GatherAndCount(metrics.Registry, "fleet_device_system_uuid_mismatch")
		must(t, err)
		return count == 1
	})
	stops[leader]()
	must(t, <-done)
	next := p.device("after-failover", 2, time.Now())
	p.eventually("completion by the other replica", func() bool { return p.completed(next) == 1 })
	stops[1-leader]()
	must(t, <-done)
}

func TestRefusalReasonIsBounded(t *testing.T) {
	devices := schema.GroupResource{Group: inventory.GroupVersion.Group, Resource: "devices"}
	for want, errs := range map[string][]error{
		refusedConflict:  {apierrors.NewConflict(devices, "server", errors.New("changed"))},
		refusedDuplicate: {apierrors.NewForbidden(devices, "server", errors.New("another Device "+registration.SharedIdentity))},
		refusedDenied:    {apierrors.NewForbidden(devices, "server", errors.New("no")), apierrors.NewNotFound(devices, "server"), apierrors.NewUnauthorized("no"), apierrors.NewTooManyRequestsError("slow")},
		refusedUncertain: {io.ErrUnexpectedEOF, context.DeadlineExceeded, apierrors.NewInternalError(errors.New("webhook")), apierrors.NewServerTimeout(devices, "patch", 1), apierrors.NewTimeoutError("late", 1)},
	} {
		for _, err := range errs {
			if got := refusalReason(err); got != want {
				t.Errorf("%v: %s, want %s", err, got, want)
			}
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestUnreachableHostLeavesTheManagerUp(t *testing.T) {
	scheme := runtime.NewScheme()
	must(t, inventory.AddToScheme(scheme))
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, Controller: controllerconfig.Controller{CacheSyncTimeout: time.Second}})
	must(t, err)
	must(t, Setup(mgr, &rest.Config{Host: "https://127.0.0.1:1"}))
	started := make(chan struct{})
	must(t, mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { close(started); <-ctx.Done(); return nil })))
	lastSync.Set(0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the manager's other work did not start")
	}
	select {
	case err := <-done:
		t.Fatalf("the manager stopped: %v", err)
	case <-time.After(4 * time.Second):
	}
	if testutil.ToFloat64(lastSync) != 0 {
		t.Fatal("a sync was recorded against an unreachable host")
	}
	cancel()
	must(t, <-done)
}

func observed(serial string) *inventory.Device {
	stamp := metav1.NewTime(time.Now().Truncate(time.Second))
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: registration.InventoryNamespace, UID: "server-uid", Generation: 1}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot"}, Identity: inventory.DeviceIdentity{Model: "test", Serial: "serial"}, BMC: &inventory.BMC{Endpoint: endpoint}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptAt: &stamp, LastAttemptEndpoint: endpoint, Inventory: &inventory.ObservedInventory{Endpoint: endpoint, ObservedAt: stamp, Systems: []inventory.ObservedSystem{{ID: "system", UUID: uuidOf(1), SerialNumber: serial}}}}
	for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
		device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: 1, LastTransitionTime: stamp, Reason: "Synthetic"})
	}
	return device
}

func fakePlane(t *testing.T, device *inventory.Device) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	must(t, inventory.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
}

func TestProductionTimings(t *testing.T) {
	device := observed("serial")
	var bounded bool
	completer := NewCompleter(interceptor.NewClient(fakePlane(t, device), interceptor.Funcs{
		Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			deadline, ok := ctx.Deadline()
			bounded = ok && time.Until(deadline) <= requestTimeout
			return api.Get(ctx, key, object, options...)
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "devices"}, "server", errors.New("no"))
		},
	}))
	if requestTimeout <= 0 || completer.Settle < 2*requestTimeout {
		t.Fatalf("settles for %s with a request timeout of %s", completer.Settle, requestTimeout)
	}
	if result := reconcile(t, completer, device); result.RequeueAfter <= requestTimeout {
		t.Fatalf("a new leader waits %s", result.RequeueAfter)
	}
	completer.quietUntil = time.Now().Add(-time.Second)
	completer.failures[client.ObjectKeyFromObject(device)] = failure{uid: device.UID, delay: backoffMax, until: time.Now().Add(-time.Second)}
	if result := reconcile(t, completer, device); result.RequeueAfter != backoffMax {
		t.Fatalf("backs off for %s, want at most %s", result.RequeueAfter, backoffMax)
	}
	if !bounded {
		t.Fatal("reads and writes have no deadline")
	}
}

func TestCompletedAtTrustsOnlyItsOwnWrite(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for name, test := range map[string]struct {
		change func(*inventory.Device, *metav1.ManagedFieldsEntry)
		want   bool
	}{
		"its own write":    {func(*inventory.Device, *metav1.ManagedFieldsEntry) {}, true},
		"within tolerance": {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) { e.Time.Time = now.Add(clockTolerance) }, true},
		"past tolerance":   {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) { e.Time.Time = now.Add(clockTolerance + 1) }, false},
		"an hour ago": {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) {
			e.Time.Time = now.Add(-limitWindow - time.Second)
		}, false},
		"no UUID":         {func(d *inventory.Device, _ *metav1.ManagedFieldsEntry) { d.Spec.Identity.SystemUUID = "" }, false},
		"another manager": {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) { e.Manager = "a-person" }, false},
		"an apply": {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) {
			e.Operation = metav1.ManagedFieldsOperationApply
		}, false},
		"a subresource": {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) { e.Subresource = "status" }, false},
		"no time":       {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) { e.Time = nil }, false},
		"no fields":     {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) { e.FieldsV1 = nil }, false},
		"other fields": {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) {
			e.FieldsV1 = metav1.NewFieldsV1(`{"f:spec":{"f:identity":{"f:serial":{}}}}`)
		}, false},
		"UUID named outside": {func(_ *inventory.Device, e *metav1.ManagedFieldsEntry) {
			e.FieldsV1 = metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:systemUUID":{}}}}`)
		}, false},
	} {
		device := &inventory.Device{}
		device.Spec.Identity.SystemUUID = uuidOf(1)
		entry := metav1.ManagedFieldsEntry{Manager: FieldManager, Operation: metav1.ManagedFieldsOperationUpdate, Time: &metav1.Time{Time: now}, FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:identity":{"f:systemUUID":{}}}}`)}
		test.change(device, &entry)
		device.ManagedFields = []metav1.ManagedFieldsEntry{entry}
		if _, got := completedAt(device, now); got != test.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestReportsRefusedEvidenceOncePerChange(t *testing.T) {
	device := observed("Serial")
	api := fakePlane(t, device)
	completer := eager(api)
	var lines []string
	ctx := log.IntoContext(context.Background(), funcr.New(func(_, line string) { lines = append(lines, line) }, funcr.Options{}))
	step := func(want int, change func(*inventory.Device)) {
		t.Helper()
		var stored inventory.Device
		must(t, api.Get(ctx, client.ObjectKeyFromObject(device), &stored))
		change(&stored)
		must(t, api.Update(ctx, &stored))
		for range 3 {
			_, err := completer.Reconcile(ctx, requestFor(device))
			must(t, err)
		}
		if len(lines) != want {
			t.Fatalf("%d lines, want %d: %v", len(lines), want, lines)
		}
	}
	step(1, func(*inventory.Device) {})
	if !strings.Contains(lines[0], "observed serial differs from inventory") || strings.Contains(lines[0], uuidOf(1)) {
		t.Fatal(lines[0])
	}
	step(1, func(d *inventory.Device) { d.Labels = map[string]string{"edited": "true"} })
	step(2, func(d *inventory.Device) { d.Status.Discovery.Inventory.Systems = nil })
	step(2, func(d *inventory.Device) { d.Status.Conditions[2].Status = metav1.ConditionFalse })
	step(3, func(d *inventory.Device) { d.Status.Conditions[2].Status = metav1.ConditionTrue })
	age := func(d *inventory.Device) {
		stamp := metav1.NewTime(time.Now().Add(-40 * time.Minute).Truncate(time.Second))
		d.Status.Discovery.LastAttemptAt, d.Status.Discovery.Inventory.ObservedAt = &stamp, stamp
	}
	step(4, func(d *inventory.Device) {
		d.Status = observed("Serial").Status
		age(d)
	})
	step(4, func(d *inventory.Device) {
		d.Status = observed("serial").Status
		age(d)
	})
}

type stubWatch struct {
	cache.Cache
	cache.Informer
	synced bool
	err    error
}

func (s stubWatch) GetInformer(context.Context, client.Object, ...cache.InformerGetOption) (cache.Informer, error) {
	return s, s.err
}

func (s stubWatch) HasSynced() bool { return s.synced }

func TestReachNeedsTheWatchAndTheCredential(t *testing.T) {
	device := observed("serial")
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "devices"}, "", errors.New("no"))
	for name, test := range map[string]struct {
		watch stubWatch
		list  error
		ok    bool
	}{
		"healthy":             {watch: stubWatch{synced: true}, ok: true},
		"list forbidden":      {watch: stubWatch{synced: true}, list: forbidden},
		"watch not synced":    {watch: stubWatch{}},
		"watch not startable": {watch: stubWatch{synced: true, err: forbidden}},
	} {
		api := interceptor.NewClient(fakePlane(t, device), interceptor.Funcs{List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if test.list != nil {
				return test.list
			}
			return api.List(ctx, list, options...)
		}})
		if err := reach(context.Background(), test.watch, api); (err == nil) != test.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCompleterIsNotInAnyBundle(t *testing.T) {
	must(t, filepath.WalkDir("../../config", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".yaml") || strings.Contains(path, "device-uuid-completer-") {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && bytes.Contains(data, []byte("uuid-completer")) {
			t.Errorf("%s enables the UUID completer", path)
		}
		return err
	}))
}
