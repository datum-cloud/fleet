package delivery

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestOnePassSharesOneLimitForEvents ends two wipes in one pass with an
// Events API that is slow but answers. The second wipe's Events get only what
// the first left of the pass's limit, and the next pass starts with all of it.
func TestOnePassSharesOneLimitForEvents(t *testing.T) {
	const slow = 100 * time.Millisecond
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	ended := func(n int) (*ops.DeviceWipe, *ops.DeviceCustody) {
		wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("wipe-%d", n)},
			Status: ops.OperationStatus{Fence: 1, Phase: ops.PhaseAdmitted, Admission: &ops.OperationAdmission{Fence: 1}}}
		wipe.Spec.DeviceRef.Name = fmt.Sprintf("server-%d", n)
		return wipe, &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: wipe.Spec.DeviceRef.Name}, Spec: ops.DeviceCustodySpec{Fence: 1,
			LastResult: &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: 1, Phase: ops.PhaseFailed, Reason: "Example", FinishedAt: metav1.Now()}}}
	}
	// left is how long each Event create had when it began.
	var left []time.Duration
	first, firstState := ended(1)
	second, secondState := ended(2)
	api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&ops.DeviceWipe{}).WithObjects(first, firstState, second, secondState).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, under client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if _, ok := object.(*corev1.Event); ok {
				deadline, _ := ctx.Deadline()
				left = append(left, time.Until(deadline))
				time.Sleep(slow)
			}
			return under.Create(ctx, object, options...)
		}}).Build()
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	sites := NewSites()
	coordinator := &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: "default"}}
	loop := &Loop{Client: api, Coordinator: coordinator, Namespace: "default",
		Courier: &Courier{Client: api, Registry: registry, Sites: sites, Namespace: "default", Coordinator: coordinator}}
	if err := loop.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(left) != 4 || left[2] > left[0]-2*slow {
		t.Fatalf("time left at each create = %v, want the second wipe's to start %v below the first's", left, 2*slow)
	}
	spent := left[2]
	left = nil
	third, thirdState := ended(3)
	for _, object := range []client.Object{third, thirdState} {
		if err := api.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	if err := loop.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0] <= spent {
		t.Fatalf("time left at each create = %v, want a new pass's whole limit, above %v", left, spent)
	}
}
