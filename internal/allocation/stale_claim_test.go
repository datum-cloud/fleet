package allocation

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// interleaved runs a step of another manager at an exact point of this one's
// work, once each: just before it claims custody, just after it reads an
// allocation, or just before it deletes one or writes its status.
type interleaved struct {
	client.Client
	claiming, read, ending func()
}

func once(step *func()) {
	if run := *step; run != nil {
		*step = nil
		run()
	}
}

func (c *interleaved) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	err := c.Client.Get(ctx, key, object, options...)
	if _, ok := object.(*fleetv1.MachineAllocation); ok {
		once(&c.read)
	}
	return err
}

func (c *interleaved) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	if state, ok := object.(*ops.DeviceCustody); ok && state.Spec.Holder.Type == ops.HolderAllocation {
		once(&c.claiming)
	}
	return c.Client.Update(ctx, object, options...)
}

func (c *interleaved) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	if _, ok := object.(*fleetv1.MachineAllocation); ok {
		once(&c.ending)
	}
	return c.Client.Delete(ctx, object, options...)
}

func (c *interleaved) Status() client.SubResourceWriter {
	return interleavedStatus{c.Client.Status(), c}
}

type interleavedStatus struct {
	client.SubResourceWriter
	client *interleaved
}

func (w interleavedStatus) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	if _, ok := object.(*fleetv1.MachineAllocation); ok {
		once(&w.client.ending)
	}
	return w.SubResourceWriter.Update(ctx, object, options...)
}

// manager is one more manager replica, with its own client and coordinator.
func (e *env) manager() (*Allocator, *interleaved) {
	steps := &interleaved{Client: e.admin}
	replica := *e.allocator
	replica.Provider = steps
	replica.Custody = &custody.Coordinator{Client: steps, Registry: e.allocator.Custody.Registry, Sites: e.allocator.Custody.Sites, Config: e.allocator.Custody.Config}
	return &replica, steps
}

// TestAClaimForAReleasedAllocationFreesTheServer has two managers work on one
// Machine: one claims the server for its allocation while the other releases
// that allocation. Whatever the order, the server ends up free once the
// allocation is over, and stays held while it is not.
func TestAClaimForAReleasedAllocationFreesTheServer(t *testing.T) {
	e := startEnv(t)
	q := &quota{}
	e.allocator.Quota = q
	device := e.server(1)
	number := 0
	next := func() int { number++; return number }
	pending := func(t *testing.T, n int) *fleetv1.MachineAllocation {
		t.Helper()
		allocation, err := e.allocator.newAllocation(e.ctx, e.request(n), e.capacity(device.Name), e.device(device.Name), fleetv1.Hardware{}, "")
		if err != nil {
			t.Fatal(err)
		}
		e.create(allocation)
		return allocation
	}
	active := func(t *testing.T, n int) *fleetv1.MachineAllocation {
		t.Helper()
		allocation, err := e.allocator.Allocate(e.ctx, e.request(n))
		if err != nil {
			t.Fatal(err)
		}
		return allocation
	}
	release := func(t *testing.T, allocator *Allocator, n int, want bool) {
		t.Helper()
		if released, err := allocator.ReleaseMachine(e.ctx, machine(n)); err != nil || released != want {
			t.Fatalf("release = %v, %v, want %v", released, err, want)
		}
	}
	phase := func(t *testing.T, allocation *fleetv1.MachineAllocation) string {
		t.Helper()
		current := &fleetv1.MachineAllocation{}
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), current); apierrors.IsNotFound(err) {
			return "deleted"
		} else if err != nil {
			t.Fatal(err)
		}
		return current.Status.Phase
	}
	heldBy := func() string {
		if holder := e.custody(device.Name).Spec.Holder; holder.AllocationRef != nil {
			return holder.AllocationRef.Name
		}
		return ""
	}
	requireFree := func(t *testing.T, n int, allocation *fleetv1.MachineAllocation, ended string) {
		t.Helper()
		if got := phase(t, allocation); got != ended {
			t.Fatalf("allocation is %q, want %q", got, ended)
		}
		if state := e.custody(device.Name); !Free(state, e.device(device.Name)) {
			t.Fatalf("the server is stranded: holder %+v of an allocation that is %s", state.Spec.Holder, ended)
		}
		if q.holds(machine(n)) {
			t.Fatal("the quota is still held")
		}
	}

	// A case that strands the server frees it by hand, so the next one can run.
	run := func(name string, test func(*testing.T)) {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if state := e.custody(device.Name); t.Failed() {
					state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
					if err := e.admin.Update(e.ctx, state); err != nil {
						t.Error(err)
					}
				}
			}()
			test(t)
		})
	}

	run("deleted before the claim", func(t *testing.T) {
		n := next()
		allocation := pending(t, n)
		claimer, steps := e.manager()
		steps.claiming = func() { release(t, e.allocator, n, true) }
		if _, err := claimer.Allocate(e.ctx, e.request(n)); !errors.Is(err, ErrReleased) {
			t.Errorf("allocate = %v", err)
		}
		requireFree(t, n, allocation, "deleted")
		if earlier, err := custody.EarlierHolder(e.ctx, e.admin, e.device(device.Name), ""); err != nil || earlier != "" {
			t.Fatalf("a server nobody held now has an earlier holder: %q, %v", earlier, err)
		}
	})
	run("deleted just after a claim whose manager stopped", func(t *testing.T) {
		n := next()
		allocation := pending(t, n)
		releaser, steps := e.manager()
		steps.ending = func() {
			if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
				t.Fatal(err)
			}
		}
		release(t, releaser, n, true)
		requireFree(t, n, allocation, "deleted")
	})
	run("the claim completes before the delete", func(t *testing.T) {
		n := next()
		allocation := pending(t, n)
		releaser, steps := e.manager()
		steps.ending = func() { active(t, n) }
		release(t, releaser, n, false)
		if heldBy() != allocation.Name || phase(t, allocation) != fleetv1.AllocationActive {
			t.Fatalf("a live allocation lost its server: held by %q, %s", heldBy(), phase(t, allocation))
		}
		e.release(allocation, machine(n))
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(allocation.Name, 1)}, &ops.DeviceWipe{}); err != nil {
			t.Fatalf("the server was freed with no wipe: %v", err)
		}
		requireFree(t, n, allocation, fleetv1.AllocationReleased)
	})
	// On a server an earlier allocation held, a release keeps the record of an
	// allocation that never claimed it as Released.
	run("Released before the claim", func(t *testing.T) {
		earlier := next()
		e.release(active(t, earlier), machine(earlier))
		n := next()
		allocation := pending(t, n)
		claimer, steps := e.manager()
		steps.claiming = func() { release(t, e.allocator, n, true) }
		if _, err := claimer.Allocate(e.ctx, e.request(n)); !errors.Is(err, ErrReleased) {
			t.Errorf("allocate = %v", err)
		}
		requireFree(t, n, allocation, fleetv1.AllocationReleased)
		if e.custody(device.Name).Spec.Held == nil {
			t.Fatal("the mark of the server's earlier holder was lost")
		}
	})
	run("Released after an Active allocation was read", func(t *testing.T) {
		n := next()
		allocation := active(t, n)
		claimer, steps := e.manager()
		steps.read = func() { e.release(allocation, machine(n)) }
		if _, err := claimer.Allocate(e.ctx, e.request(n)); !errors.Is(err, ErrReleased) {
			t.Errorf("allocate = %v", err)
		}
		requireFree(t, n, allocation, fleetv1.AllocationReleased)
	})
	for name, stopped := range map[string]bool{"claimed as the release ends": false, "claimed before the release reads custody": true} {
		run(name, func(t *testing.T) {
			n := next()
			allocation := active(t, n)
			stale := *allocation
			e.until("custody returns the server", func() bool {
				if heldBy() != "" {
					release(t, e.allocator, n, false)
				}
				return heldBy() == ""
			})
			claim := func() {
				if done, err := e.allocator.claim(e.ctx, &stale); done || !errors.Is(err, ErrReleased) {
					t.Errorf("claim = %v, %v", done, err)
				}
			}
			if stopped {
				claim()
				e.release(allocation, machine(n))
			} else {
				releaser, steps := e.manager()
				steps.ending = claim
				release(t, releaser, n, true)
			}
			requireFree(t, n, allocation, fleetv1.AllocationReleased)
		})
	}
	run("two managers claim for a live allocation", func(t *testing.T) {
		n := next()
		allocation := pending(t, n)
		claimer, steps := e.manager()
		steps.claiming = func() { active(t, n) }
		held, err := claimer.Allocate(e.ctx, e.request(n))
		if err != nil || held.UID != allocation.UID || held.Status.Phase != fleetv1.AllocationActive || heldBy() != allocation.Name {
			t.Fatalf("allocate = %v, held by %q", err, heldBy())
		}
		e.release(allocation, machine(n))
	})
	run("an operation ran since the claim", func(t *testing.T) {
		n := next()
		allocation := pending(t, n)
		free := e.custody(device.Name)
		if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
			t.Fatal(err)
		}
		if err := e.allocator.Custody.Unclaim(e.ctx, free, allocation.Name); err != nil || heldBy() != allocation.Name {
			t.Fatalf("unclaim of a live allocation = %v, held by %q", err, heldBy())
		}
		if err := e.admin.Delete(e.ctx, allocation); err != nil {
			t.Fatal(err)
		}
		state := e.custody(device.Name)
		state.Spec.Fence++
		if err := e.admin.Update(e.ctx, state); err != nil {
			t.Fatal(err)
		}
		if err := e.allocator.Custody.Unclaim(e.ctx, free, allocation.Name); !errors.Is(err, custody.ErrUnavailable) || heldBy() != allocation.Name {
			t.Fatalf("unclaim after an operation = %v, held by %q", err, heldBy())
		}
	})
}
