package nso

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/network"
)

func fixture(t *testing.T, objects ...client.Object) (Adapter, client.Client, *fleetv1.MachineAllocation, *fleetv1.Machine, fleetv1.AllocatedInterface) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := networkingv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// The fake API server assigns no UIDs; this one does, as a real one would.
	created := 0
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&networkingv1.NetworkInterfaceClaim{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.CreateOption) error {
			created++
			object.SetUID(types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", created)))
			return c.Create(ctx, object, options...)
		}}).Build()
	allocation := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-example", Namespace: "fleet-provider"}}
	machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default", UID: "00000000-0000-4000-8000-000000000601", Generation: 2}, Spec: fleetv1.MachineSpec{
		NetworkInterfaces: []fleetv1.NetworkInterfaceRequest{{Name: "primary", Network: fleetv1.NamespacedReference{Name: "customer-a"}}},
	}}
	recorded := fleetv1.AllocatedInterface{Name: "primary", Network: fleetv1.NamespacedReference{Namespace: "default", Name: "customer-a"},
		Claim: fleetv1.ClaimReference{Namespace: "default", Name: ClaimName(allocation.Name, "primary")}}
	return Adapter{Client: api, Mode: "Physical"}, api, allocation, machine, recorded
}

// TestEnsureAdoptsOnlyFleetsOwnClaim recovers the claim by name when its
// UID was not recorded, and refuses a claim with another allocation, another
// Machine, another spec, or another UID, and a recorded claim that is gone.
func TestEnsureAdoptsOnlyFleetsOwnClaim(t *testing.T) {
	ctx := context.Background()
	adapter, api, allocation, machine, recorded := fixture(t)
	request := machine.Spec.NetworkInterfaces[0]
	uid, observation, err := adapter.Ensure(ctx, allocation, machine, request, recorded)
	if err != nil || uid == "" || observation.Ready {
		t.Fatalf("first ensure: %q %+v %v", uid, observation, err)
	}
	if again, _, err := adapter.Ensure(ctx, allocation, machine, request, recorded); err != nil || again != uid {
		t.Fatalf("recovery by name: %q %v", again, err)
	}
	recorded.Claim.UID = string(uid)
	claim := &networkingv1.NetworkInterfaceClaim{}
	if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: recorded.Claim.Name}, claim); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*networkingv1.NetworkInterfaceClaim){
		"another allocation": func(c *networkingv1.NetworkInterfaceClaim) { c.Labels[AllocationLabel] = "alloc-other" },
		"another Machine":    func(c *networkingv1.NetworkInterfaceClaim) { c.Labels[MachineUIDLabel] = "other" },
		"another spec": func(c *networkingv1.NetworkInterfaceClaim) {
			c.Spec.AttachmentMode = networkingv1.NetworkInterfaceAttachmentModeNetns
		},
	} {
		changed := claim.DeepCopy()
		mutate(changed)
		if err := api.Update(ctx, changed); err != nil {
			t.Fatal(err)
		}
		if _, _, err := adapter.Ensure(ctx, allocation, machine, request, recorded); !errors.Is(err, network.ErrConflict) {
			t.Errorf("%s: %v", name, err)
		}
		restored := &networkingv1.NetworkInterfaceClaim{}
		_ = api.Get(ctx, client.ObjectKeyFromObject(claim), restored)
		claim.ResourceVersion = restored.ResourceVersion
		if err := api.Update(ctx, claim.DeepCopy()); err != nil {
			t.Fatal(err)
		}
		_ = api.Get(ctx, client.ObjectKeyFromObject(claim), claim)
	}
	// The recorded claim is gone: Fleet does not create another.
	if err := api.Delete(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if _, _, err := adapter.Ensure(ctx, allocation, machine, request, recorded); !errors.Is(err, network.ErrConflict) {
		t.Fatalf("a recorded claim that is gone was recreated: %v", err)
	}
	// A same-name claim someone else created is not Fleet's.
	if err := api.Create(ctx, adapter.Desired(allocation, machine, request)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := adapter.Ensure(ctx, allocation, machine, request, recorded); !errors.Is(err, network.ErrConflict) {
		t.Fatalf("a claim with another UID was adopted: %v", err)
	}
	// Release treats Fleet's own claim as gone and leaves the other alone.
	if gone, err := adapter.Release(ctx, recorded.Claim); err != nil || !gone {
		t.Fatalf("release = %v, %v", gone, err)
	}
	if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: recorded.Claim.Name}, &networkingv1.NetworkInterfaceClaim{}); err != nil {
		t.Fatalf("release deleted a claim that is not Fleet's: %v", err)
	}
	if _, _, err := (Adapter{Client: api}).Ensure(ctx, allocation, machine, request, recorded); !errors.Is(err, network.ErrUnsupported) {
		t.Fatalf("no attachment mode: %v", err)
	}
}

// TestAnUnreportedConditionCarriesNoTime: the adapter gives a time only to a
// condition NSO reported at the claim's generation, and that is NSO's own. A
// made-up time would differ on every read, and each pass would write status.
func TestAnUnreportedConditionCarriesNoTime(t *testing.T) {
	ctx := context.Background()
	adapter, api, allocation, machine, recorded := fixture(t)
	request := machine.Spec.NetworkInterfaces[0]
	if _, _, err := adapter.Ensure(ctx, allocation, machine, request, recorded); err != nil {
		t.Fatal(err)
	}
	claim := &networkingv1.NetworkInterfaceClaim{}
	if err := api.Get(ctx, client.ObjectKey{Namespace: recorded.Claim.Namespace, Name: recorded.Claim.Name}, claim); err != nil {
		t.Fatal(err)
	}
	then := metav1.NewTime(time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC))
	claim.Status.Conditions = []metav1.Condition{
		{Type: networkingv1.NetworkInterfaceClaimAllocated, Status: metav1.ConditionTrue, Reason: "Allocated", ObservedGeneration: claim.Generation, LastTransitionTime: then},
		{Type: networkingv1.NetworkInterfaceClaimPrepared, Status: metav1.ConditionTrue, Reason: "Prepared", ObservedGeneration: claim.Generation + 1, LastTransitionTime: then},
	}
	observation, err := adapter.observe(ctx, machine, request, recorded, claim)
	if err != nil {
		t.Fatal(err)
	}
	if len(observation.Status.Conditions) != 3 {
		t.Fatalf("conditions = %+v", observation.Status.Conditions)
	}
	for _, condition := range observation.Status.Conditions {
		if condition.Type == networkingv1.NetworkInterfaceClaimAllocated {
			if !condition.LastTransitionTime.Equal(&then) {
				t.Errorf("%s time = %s, want NSO's %s", condition.Type, condition.LastTransitionTime, then)
			}
		} else if condition.Reason != "NotReported" || !condition.LastTransitionTime.IsZero() {
			t.Errorf("%s = %+v, want NotReported without a time", condition.Type, condition)
		}
	}
}

// networkUse allows a principal only the Networks it names.
type networkUse map[string]bool

func (n networkUse) AuthorizeNetworkUse(_ context.Context, _ string, network fleetv1.NamespacedReference) error {
	if !n[network.Namespace+"/"+network.Name] {
		return errors.New("network use denied")
	}
	return nil
}

func TestCheckRefusesAnInterfaceNameNoClaimTakes(t *testing.T) {
	ready := &networkingv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "customer-a", Namespace: "default", Generation: 1},
		Status: networkingv1.NetworkStatus{Conditions: []metav1.Condition{{Type: networkingv1.NetworkReady, Status: metav1.ConditionTrue, ObservedGeneration: 1, Reason: "Ready", LastTransitionTime: metav1.Now()}}}}
	adapter, _, _, machine, _ := fixture(t, ready)
	adapter.Authorizer = networkUse{"default/customer-a": true}
	for name, want := range map[string]error{strings.Repeat("a", 15): nil, strings.Repeat("a", 16): network.ErrInterfaceName} {
		named := *machine
		named.Spec.NetworkInterfaces = []fleetv1.NetworkInterfaceRequest{{Name: name, Network: fleetv1.NamespacedReference{Name: "customer-a"}}}
		if err := adapter.Check(context.Background(), &named, "fixture"); !errors.Is(err, want) {
			t.Errorf("a name of %d characters: %v, want %v", len(name), err, want)
		}
	}
}

// TestCheckRefusesAnotherTenantsNetworkAndFailsClosed refuses an interface on
// a Network outside the Machine's namespace, even one the principal may use,
// and refuses every interface when no network-use check can run: no
// authorizer, no principal, or an authorizer that denies.
func TestCheckRefusesAnotherTenantsNetworkAndFailsClosed(t *testing.T) {
	ready := func(namespace string) *networkingv1.Network {
		return &networkingv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "customer-a", Namespace: namespace, Generation: 1},
			Status: networkingv1.NetworkStatus{Conditions: []metav1.Condition{{Type: networkingv1.NetworkReady, Status: metav1.ConditionTrue, ObservedGeneration: 1, Reason: "Ready", LastTransitionTime: metav1.Now()}}}}
	}
	adapter, _, _, machine, _ := fixture(t, ready("default"), ready("other-tenant"))
	allowed := networkUse{"default/customer-a": true, "other-tenant/customer-a": true}
	adapter.Authorizer = allowed
	ctx := context.Background()
	if err := adapter.Check(ctx, machine, "fixture"); err != nil {
		t.Fatalf("a ready Network in the Machine's namespace: %v", err)
	}
	cross := *machine
	cross.Spec.NetworkInterfaces = []fleetv1.NetworkInterfaceRequest{{Name: "primary", Network: fleetv1.NamespacedReference{Namespace: "other-tenant", Name: "customer-a"}}}
	if err := adapter.Check(ctx, &cross, "fixture"); !errors.Is(err, network.ErrUnauthorized) {
		t.Errorf("another tenant's Network: %v, want %v", err, network.ErrUnauthorized)
	}
	for name, c := range map[string]struct {
		authorizer Authorizer
		principal  string
	}{
		"no authorizer":             {nil, "fixture"},
		"no principal":              {allowed, ""},
		"an authorizer that denies": {networkUse{}, "fixture"},
	} {
		denied := adapter
		denied.Authorizer = c.authorizer
		if err := denied.Check(ctx, machine, c.principal); !errors.Is(err, network.ErrUnauthorized) {
			t.Errorf("%s: %v, want %v", name, err, network.ErrUnauthorized)
		}
	}
}
