package delivery

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestARequestWipeIsDeliveredOnlyWhileItsStatusIsAdmitted has custody name a
// free server's wipe, and changes what the wipe's own status says of it.
func TestARequestWipeIsDeliveredOnlyWhileItsStatusIsAdmitted(t *testing.T) {
	for name, test := range map[string]struct {
		phase     ops.Phase
		fence     int64
		delivered int
	}{
		"admitted":              {ops.PhaseAdmitted, 3, 1},
		"admitted before":       {ops.PhaseAdmitted, 2, 0},
		"pending":               {ops.PhasePending, 3, 0},
		"refused, so it failed": {ops.PhaseFailed, 3, 0},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{ops.AddToScheme, inventory.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "wipe-a-wipe-1"}, Spec: ops.DeviceWipeSpec{Step: 1, WipeRequest: &ops.LocalReference{Name: "wipe-a"}},
				Status: ops.OperationStatus{Phase: test.phase, Fence: test.fence, Admission: &ops.OperationAdmission{Fence: 3}}}
			state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1"}, Spec: ops.DeviceCustodySpec{Fence: 3, Holder: ops.Holder{Type: ops.HolderService},
				ActiveOperation: &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: 3, Phase: ops.PhaseAdmitted}}}
			remote := &userDataSite{}
			sites := NewSites()
			if err := sites.Attach("a", remote, "server-1"); err != nil {
				t.Fatal(err)
			}
			registry, err := custody.DefaultRegistry()
			if err != nil {
				t.Fatal(err)
			}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(state, wipe, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1"}}).Build()
			courier := &Courier{Client: api, Registry: registry, Sites: sites, Namespace: "default"}
			if err := courier.Deliver(context.Background(), "server-1"); err != nil || len(remote.delivered) != test.delivered {
				t.Fatalf("delivered %d, %v, want %d", len(remote.delivered), err, test.delivered)
			}
		})
	}
}
