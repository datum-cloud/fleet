package staging

import (
	"context"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	fleetcontroller "go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
)

// TestAnAdoptedMachineFollowsTheDevicesDiscoveryResult runs the provider
// event controller the manager runs, on a watch of the Device. A failed
// discovery attempt written to the Device's status turns the Machine's Ready
// to Unknown with reason AdoptedUnobserved, and a later success turns it back,
// with no Machine event and no clock.
func TestAnAdoptedMachineFollowsTheDevicesDiscoveryResult(t *testing.T) {
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.adopt(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	handler := s.handler()
	claim := dedicatedClaim("adopted")
	s.createIn(s.public, claim)
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, ReasonAdopted)

	providerCache, err := cache.New(s.config, cache.Options{Scheme: stackScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	verified := manager.ProjectVerifierFunc(func(context.Context, fleetcontroller.ProjectIdentity) error { return nil })
	reconciler := reconcile.TypedFunc[manager.ProviderEventRequest](func(ctx context.Context, request manager.ProviderEventRequest) (reconcile.Result, error) {
		return manager.ProviderEventReconciler{Consumer: consumerProject, Provider: providerProject, ConsumerVerifier: verified, ProviderVerifier: verified,
			Reader: s.public, Handler: handler}.Reconcile(ctx, request)
	})
	events, err := controller.NewTypedUnmanaged("adopted-device-events", controller.TypedOptions[manager.ProviderEventRequest]{Reconciler: reconciler, SkipNameValidation: ptrTrue()})
	if err != nil {
		t.Fatal(err)
	}
	if err := events.Watch(source.TypedKind(providerCache, client.Object(&inventory.Device{}), manager.ProviderEventHandler(providerProject), manager.DependencyPredicate())); err != nil {
		t.Fatal(err)
	}
	go func() { _ = providerCache.Start(s.ctx) }()
	go func() { _ = events.Start(s.ctx) }()
	if !providerCache.WaitForCacheSync(s.ctx) {
		t.Fatal("the Device cache did not sync")
	}

	// discoveryAttempt is what one attempt writes to the Device's status.
	discoveryAttempt := func(discovered, matched metav1.ConditionStatus) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(s.ctx, 50*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
			current := &inventory.Device{}
			if err := s.admin.Get(ctx, client.ObjectKeyFromObject(device), current); err != nil {
				return false, err
			}
			at := metav1.NewTime(time.Now())
			if current.Status.Discovery == nil {
				current.Status.Discovery = &inventory.DeviceDiscovery{}
			}
			current.Status.Discovery.LastAttemptAt = &at
			apiMeta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: discovered, Reason: "Attempt", ObservedGeneration: current.Generation})
			apiMeta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: inventory.ConditionIdentityMatched, Status: matched, Reason: "Attempt", ObservedGeneration: current.Generation})
			return s.admin.Status().Update(ctx, current) == nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	ready := func(want metav1.ConditionStatus, reason string) {
		t.Helper()
		var last *metav1.Condition
		err := wait.PollUntilContextTimeout(s.ctx, 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
			last = apiMeta.FindStatusCondition(s.get(claim).Status.Conditions, "Ready")
			return last != nil && last.Status == want && last.Reason == reason, nil
		})
		if err != nil {
			t.Fatalf("Ready = %+v, want %s %s", last, want, reason)
		}
	}

	discoveryAttempt(metav1.ConditionUnknown, metav1.ConditionTrue)
	ready(metav1.ConditionUnknown, ReasonAdoptedUnobserved)
	discoveryAttempt(metav1.ConditionTrue, metav1.ConditionTrue)
	ready(metav1.ConditionTrue, ReasonAdopted)
}

func ptrTrue() *bool { v := true; return &v }
