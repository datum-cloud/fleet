package delivery

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestAnAssignmentAHubHoldsStaysWithItsOperation records the Device again
// after the hub took the wipe. The hub gets nothing more and keeps the
// assignment unanswered, and the cell's result still ends the operation.
func TestAnAssignmentAHubHoldsStaysWithItsOperation(t *testing.T) {
	m := newMove(t, hubAPI(), hubAPI(), activeWipe("cell-a"))
	m.to("facility-a")
	if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
		t.Fatal(err)
	}
	old, api := placedDevice("server-1", "slot-1"), m.courier.Coordinator.Client
	if err := api.Delete(m.ctx, &old); err != nil {
		t.Fatal(err)
	}
	again := placedDevice("server-1", "slot-1")
	again.UID = "uid-again"
	if err := api.Create(m.ctx, &again); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
			t.Fatal(err)
		}
		if err := m.courier.Retire(m.ctx); err != nil {
			t.Fatal(err)
		}
	}
	held := m.assignments("cell-a")
	for _, answered := range held {
		if len(held) != 1 || answered {
			t.Fatalf("cell-a holds %v, want the one assignment unanswered", held)
		}
	}
	if m.active() == nil {
		t.Fatal("the operation ended without a result")
	}
	m.finish("cell-a")
	if err := m.courier.Collect(m.ctx); err != nil {
		t.Fatal(err)
	}
	if active := m.active(); active != nil {
		t.Fatalf("the cell's result was not taken: %+v", active)
	}
}

// TestTheCourierDeliversOnlyForTheAdmittedDevice changes one of the three
// Device UIDs a delivery compares. A stop is delivered whatever they say, also
// once the Device is gone. An active operation takes three API reads, and a
// Device without one takes one, as before the UIDs were compared. A run whose
// custody was lost and that was admitted again is not delivered a second time,
// and neither is a stop of it.
func TestTheCourierDeliversOnlyForTheAdmittedDevice(t *testing.T) {
	const admitted, another = "uid-1", "uid-2"
	for name, test := range map[string]struct {
		device, custody, operation string
		stop, idle, lostRun        bool
		delivered, reads           int
	}{
		"the same Device":                     {device: admitted, custody: admitted, operation: admitted, delivered: 1, reads: 3},
		"another Device":                      {device: another, custody: admitted, operation: admitted, reads: 3},
		"custody is for another Device":       {device: admitted, custody: another, operation: admitted, reads: 3},
		"the operation is for another Device": {device: admitted, custody: admitted, operation: another, reads: 3},
		"the operation names no Device":       {device: admitted, custody: admitted, reads: 3},
		"a stop":                              {device: admitted, custody: admitted, operation: admitted, stop: true, delivered: 1, reads: 3},
		"a stop, another Device":              {device: another, custody: admitted, operation: admitted, stop: true, delivered: 1, reads: 3},
		"a stop, the Device is gone":          {custody: admitted, operation: admitted, stop: true, delivered: 1, reads: 3},
		"no operation runs":                   {device: another, custody: admitted, idle: true, reads: 1},
		"a run whose custody was lost":        {device: admitted, custody: admitted, operation: admitted, lostRun: true, reads: 2},
		"a stop of such a run":                {device: admitted, custody: admitted, operation: admitted, lostRun: true, stop: true, reads: 2},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{ops.AddToScheme, inventory.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			labels := func(uid string) map[string]string {
				if uid == "" {
					return nil
				}
				return map[string]string{ops.LabelDeviceUID: uid}
			}
			active := &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceManagementSession", Name: "session-example"}, Fence: 3, Phase: ops.PhaseAdmitted, Site: "a"}
			if test.stop {
				active.Stop = &ops.OperationStop{Fence: 4, Reason: ops.StopRequested}
			}
			if test.idle {
				active = nil
			}
			phase := ops.PhaseAdmitted
			if test.lostRun {
				phase = ops.PhaseDispatched
			}
			objects := []client.Object{
				&ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1", Labels: labels(test.custody)}, Spec: ops.DeviceCustodySpec{Fence: 4, ActiveOperation: active}},
				&ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "session-example", Labels: labels(test.operation)},
					Status: ops.OperationStatus{Fence: 3, Phase: phase, Admission: &ops.OperationAdmission{Fence: 3}}},
			}
			if test.device != "" {
				objects = append(objects, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1", UID: types.UID(test.device)}})
			}
			remote := &userDataSite{}
			sites := NewSites()
			if err := sites.Attach("a", remote, "server-1"); err != nil {
				t.Fatal(err)
			}
			registry, err := custody.DefaultRegistry()
			if err != nil {
				t.Fatal(err)
			}
			reads := 0
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, next client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
				reads++
				return next.Get(ctx, key, object, options...)
			}}).Build()
			courier := &Courier{Client: api, Registry: registry, Sites: sites, Namespace: "default"}
			if err := courier.Deliver(context.Background(), "server-1"); err != nil {
				t.Fatal(err)
			}
			if len(remote.delivered) != test.delivered || reads != test.reads {
				t.Fatalf("delivered %d with %d reads, want %d with %d", len(remote.delivered), reads, test.delivered, test.reads)
			}
			if test.stop && test.delivered != 0 && remote.delivered[0].Stop == nil {
				t.Fatalf("delivered %+v, want a stop", remote.delivered[0])
			}
		})
	}
}
