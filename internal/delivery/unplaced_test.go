package delivery

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
)

func TestOnlyFacilityRoutingLeavesADeviceUnplaced(t *testing.T) {
	device := placedDevice("server-1", "slot-1")
	static := NewSites()
	if err := static.Attach("cell-a", idleSite{}, "server-2"); err != nil {
		t.Fatal(err)
	}
	single := NewSites()
	if err := single.AttachDefault("cell-a", idleSite{}); err != nil {
		t.Fatal(err)
	}
	for name, sites := range map[string]*Sites{"no sites": NewSites(), "another Device's site": static, "a single default site": single} {
		if sites.Unplaced(&device) {
			t.Errorf("%s: the Device waits for a placement", name)
		}
	}
	if err := single.ServeFacility("facility-a", "cell-a"); err != nil {
		t.Fatal(err)
	}
	if !single.Unplaced(&device) {
		t.Error("before the first placement, the Device does not wait")
	}
}

// waitingReset is a BMC reset for a Device in facility-b, whose claim cannot
// be read while unreadable is set, nor BMC resets be listed while unlisted is.
type waitingReset struct {
	*move
	api        client.WithWatch
	loop       *Loop
	device     inventory.Device
	reset      *ops.DeviceBMCReset
	unreadable bool
	unlisted   bool
}

func newWaitingReset(t *testing.T, now metav1.Time) *waitingReset {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	const systemUUID, endpoint = "00000000-0000-4000-8000-000000000001", "https://192.0.2.10:443"
	device := placedDevice("server-1", "slot-1")
	device.Generation = 1
	device.Spec.Identity = inventory.DeviceIdentity{Model: "example", Serial: "EXAMPLE-SN-1", SystemUUID: systemUUID}
	device.Spec.BMC = &inventory.BMC{Endpoint: endpoint}
	device.Status.Discovery = &inventory.DeviceDiscovery{
		TLS:       &inventory.ObservedTLS{ObservedAt: now, Endpoint: endpoint, PublicKeySHA256: "example"},
		Inventory: &inventory.ObservedInventory{ObservedAt: now, Endpoint: endpoint, Systems: []inventory.ObservedSystem{{ID: "System-1", UUID: systemUUID}}},
	}
	device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, Reason: "Matched", ObservedGeneration: 1, LastTransitionTime: now}}
	reset := &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1-bmcreset-1", GenerateName: "server-1-bmcreset-", CreationTimestamp: now, UID: "uid-reset", Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceBMCResetSpec{OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "staff@example.com"}, DeviceRef: ops.DeviceReference{Name: "server-1"},
			Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "example"}}}, ExpectedSystemUUID: systemUUID}}
	w := &waitingReset{move: newMove(t, hubAPI(), hubAPI(), nil), reset: reset, unreadable: true}
	api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&ops.DeviceBMCReset{}, &inventory.Device{}).
		WithObjects(&device, reset, facility("facility-b"), claimIn("slot-1", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}})).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, claim := object.(*inventory.DeviceClaim); claim && w.unreadable {
				return apierrors.NewServiceUnavailable("the API server is unavailable")
			}
			return inner.Get(ctx, key, object, options...)
		}, List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if _, resets := list.(*ops.DeviceBMCResetList); resets && w.unlisted {
				return apierrors.NewServiceUnavailable("the API server is unavailable")
			}
			return inner.List(ctx, list, options...)
		}}).Build()
	registry := w.courier.Registry
	coordinator := &custody.Coordinator{Client: api, Registry: registry, Sites: w.courier.Sites, Config: custody.Config{Namespace: "default"}}
	w.courier.Client, w.courier.Coordinator = api, coordinator
	w.api, w.device = api, device
	w.loop = &Loop{Client: api, Coordinator: coordinator, Courier: w.courier, Namespace: "default"}
	return w
}

// A restarted coordinator knows no placement. Its first pass cannot read the
// claim, so a BMC reset waits, and the next pass admits and delivers it.
func TestAnOperationWaitsOutAnUnreadableFirstPass(t *testing.T) {
	w := newWaitingReset(t, metav1.Now())
	m, api, loop, device, reset := w.move, w.api, w.loop, w.device, w.reset

	if err := loop.Pass(m.ctx); err == nil {
		t.Fatal("the pass that could not read the placement reported no error")
	}
	if err := api.Get(m.ctx, client.ObjectKeyFromObject(reset), reset); err != nil {
		t.Fatal(err)
	}
	if reset.Status.Phase != ops.PhasePending || reset.Status.Reason != custody.ReasonDeviceUnplaced || m.active() != nil {
		t.Fatalf("after an unreadable first pass: %+v, active %+v", reset.Status, m.active())
	}

	w.unreadable = false
	if err := loop.Pass(m.ctx); err != nil {
		t.Fatal(err)
	}
	active := m.active()
	if active == nil || active.Site != "cell-b" || !active.Deadline.After(time.Now()) {
		t.Fatalf("active = %+v, want the reset at cell-b", active)
	}
	if a, b := m.assignments("cell-a"), m.assignments("cell-b"); len(a) != 0 || len(b) != 1 {
		t.Fatalf("cell-a holds %v and cell-b %v", a, b)
	}

	if err := m.courier.Sites.Locate(m.ctx, inventoryReader(t), []inventory.Device{device}); err == nil {
		t.Fatal("a missing claim was placed")
	}
	if !m.courier.Sites.Unplaced(&device) {
		t.Fatal("the Device is still placed")
	}
	if err := m.hubs["cell-b"].Resource(coordination.Resource).Namespace(hubNamespace).DeleteCollection(m.ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
		t.Fatal(err)
	}
	if b := m.assignments("cell-b"); len(b) != 1 {
		t.Fatalf("an admitted operation was not delivered while its Device was unplaced: cell-b holds %v", b)
	}
}
