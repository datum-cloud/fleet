package allocation

import (
	"context"
	"errors"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// TestEachKindStaysActiveUntilItsDeadlineWithoutItsObject removes the object of
// each kind's operation after its delivery. Custody keeps the operation active
// for the same holder, and ends it at its deadline. The kinds share one
// environment.
func TestEachKindStaysActiveUntilItsDeadlineWithoutItsObject(t *testing.T) {
	shared := startEnv(t)
	gated := shared.gate()
	n := 0
	for name, test := range deliveredKinds {
		n++
		t.Run(name, func(t *testing.T) {
			copied := *shared
			e := &copied
			e.t = t
			// Each kind gets a server of its own, the only one offered.
			gated.set(false, true)
			e.allocator.PhysicalHTTPS, e.projector.PhysicalHTTPS = false, false
			device := e.server(n)
			defer func() {
				e.loop.Coordinator.Now = nil
				capacity := e.capacity(device.Name)
				capacity.Spec.AllocationPolicy = "Disabled"
				if err := e.admin.Update(e.ctx, capacity); err != nil {
					t.Fatal(err)
				}
			}()
			if test.used {
				device = e.useServer(device, 50+n)
			}
			gated.set(false, false)
			test.start(e, device)
			if err := e.loop.Pass(e.ctx); err != nil {
				t.Fatal(err)
			}
			before := e.custody(device.Name).Spec
			active := before.ActiveOperation
			if _, taken := gated.seen(); taken == 0 || active == nil || active.Kind != test.kind || active.Phase != ops.PhaseAdmitted {
				t.Fatalf("%d deliveries, active = %+v, want a delivered %s with no report", taken, active, test.kind)
			}
			operation := e.loop.Courier.Registry.Kind(active.Kind).New()
			if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: active.Name}, operation); err != nil {
				t.Fatal(err)
			}
			if err := e.admin.Delete(e.ctx, operation); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if err := e.loop.Pass(e.ctx); err != nil {
					t.Fatal(err)
				}
			}
			state := e.custody(device.Name).Spec
			if state.ActiveOperation == nil || state.ActiveOperation.Name != active.Name || state.ActiveOperation.Fence != active.Fence || state.Holder.Type != before.Holder.Type {
				t.Fatalf("custody = %+v, want the %s still active for %s", state, test.kind, before.Holder.Type)
			}
			if err := e.loop.Coordinator.Claim(e.ctx, device.Name, device.UID, "alloc-other"); !errors.Is(err, custody.ErrUnavailable) {
				t.Fatalf("claim = %v, want it refused", err)
			}
			e.loop.Coordinator.Now = func() time.Time { return time.Now().Add(1000 * time.Hour) }
			if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
				t.Fatal(err)
			}
			state = e.custody(device.Name).Spec
			last := state.LastResult
			if test.kind == "DeviceBMCReset" {
				last = state.LastBMCResult
			}
			if last == nil || last.Name != active.Name || last.Phase != ops.PhaseFailed || last.Reason != custody.ReasonDeadlineExceeded || state.Fence <= active.Fence {
				t.Fatalf("custody = %+v, last = %+v, want the deadline's end", state, last)
			}
		})
	}
}

// slowKind is a site worker that waits for open before it runs.
type slowKind struct {
	site.Kind
	began, open, done chan struct{}
}

func (k slowKind) Run(ctx context.Context, work *site.Work) (any, error) {
	close(k.began)
	defer close(k.done)
	select {
	case <-k.open:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return k.Kind.Run(ctx, work)
}

// TestACommissioningStaysActiveUntilItsResultWithoutItsObject removes a
// commissioning's object after its delivery. Custody keeps the commissioning
// active until the site reports its result.
func TestACommissioningStaysActiveUntilItsResultWithoutItsObject(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	slow := slowKind{Kind: e.runner.Kinds["DeviceCommissioning"], began: make(chan struct{}), open: make(chan struct{}), done: make(chan struct{})}
	e.runner.Kinds["DeviceCommissioning"] = slow
	operation, err := custody.NewCommissioning(device, e.plan, staffCreator, "synthetic commissioning")
	if err != nil {
		t.Fatal(err)
	}
	e.create(operation)
	if err := e.loop.Pass(e.ctx); err != nil {
		t.Fatal(err)
	}
	<-slow.began
	if err := e.admin.Delete(e.ctx, operation); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	select {
	case <-slow.done:
		t.Fatal("the commissioning stopped early")
	default:
	}
	if err == nil {
		t.Fatalf("Allocate = %s, want an error while the commissioning is active; custody %+v", allocation.Name, e.custody(device.Name).Spec)
	}
	close(slow.open)
	e.until("the site's result ends the commissioning", func() bool { return e.custody(device.Name).Spec.ActiveOperation == nil })
}
