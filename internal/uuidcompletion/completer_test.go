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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/controller"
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
	config, err := environment.Start()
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
	return NewCompleter(p.client(p.actor(completerName)), 0)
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
			for _, device := range devices[:HourlyLimit] {
				must(t, p.admin.Delete(ctx, device))
			}
			fresh := p.completer()
			for range 2 {
				fresh.completed[types.UID(fmt.Sprint(len(fresh.completed)))] = time.Now()
			}
			if wait, err := fresh.untilSlot(ctx, time.Now()); err != nil || wait != 0 {
				t.Fatalf("two of four slots used: wait %s, %v", wait, err)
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
	short := func(d time.Duration) *time.Duration { return &d }
	skip := true
	for index := range 2 {
		mgr, err := ctrl.NewManager(p.config, ctrl.Options{Scheme: p.scheme, Metrics: metricsserver.Options{BindAddress: "0"}, Controller: controllerconfig.Controller{SkipNameValidation: &skip},
			LeaderElection: true, LeaderElectionID: "uuid-completer-test", LeaderElectionNamespace: "default", LeaseDuration: short(3 * time.Second), RenewDeadline: short(2 * time.Second), RetryPeriod: short(200 * time.Millisecond)})
		must(t, err)
		must(t, setup(mgr, p.actor(completerName), time.Second))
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

func TestMismatchedCountsOnlySystemUUIDMismatch(t *testing.T) {
	with := func(status metav1.ConditionStatus, reason string) inventory.Device {
		return inventory.Device{Status: inventory.DeviceStatus{Conditions: []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: status, Reason: reason}}}}
	}
	if got := mismatched([]inventory.Device{{}, with(metav1.ConditionTrue, "Matched"), with(metav1.ConditionFalse, "SerialMismatch"), with(metav1.ConditionFalse, bmcdiscovery.ReasonSystemUUIDMismatch)}); got != 1 {
		t.Fatalf("counted %d", got)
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
