package allocation

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// interleaved runs a step of another manager at an exact point of this one's
// work, once each: just before it claims custody, just after it reads an
// allocation or custody, or just before it deletes one or writes its status. With lost
// set, the answer of one claim is lost after the API server stored it.
type interleaved struct {
	client.Client
	claiming, read, looked, ending func()
	lost                           bool
}

var errLost = errors.New("the answer was lost")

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
	if _, ok := object.(*ops.DeviceCustody); ok {
		once(&c.looked)
	}
	return err
}

func (c *interleaved) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	if state, ok := object.(*ops.DeviceCustody); ok && state.Spec.Holder.Type == ops.HolderAllocation {
		once(&c.claiming)
		if c.lost {
			c.lost = false
			return errors.Join(errLost, c.Client.Update(ctx, object, options...))
		}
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
	// The first server has been used, so a release keeps the record of an
	// allocation that never claimed it as Released. A case that needs the
	// record deleted uses the other one, or adds a server of its own.
	used, other := e.server(1).Name, e.server(2).Name
	number, servers := 0, 2
	next := func() int { number++; return number }
	unused := func() string { servers++; return e.server(servers).Name }
	pending := func(t *testing.T, device string, n int) *fleetv1.MachineAllocation {
		t.Helper()
		allocation, err := e.allocator.newAllocation(e.ctx, e.request(n), e.capacity(device), e.device(device), fleetv1.Hardware{}, "")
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
	claim := func(t *testing.T, allocation *fleetv1.MachineAllocation) {
		t.Helper()
		device := e.device(allocation.Spec.DeviceRef.Name)
		if err := e.allocator.Custody.Claim(e.ctx, device.Name, device.UID, allocation.Name); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(t *testing.T, object client.Object) {
		t.Helper()
		if err := e.admin.Delete(e.ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	release := func(t *testing.T, allocator *Allocator, n int, want bool) {
		t.Helper()
		if released, err := allocator.ReleaseMachine(e.ctx, machine(n)); err != nil || released != want {
			t.Fatalf("release = %v, %v, want %v", released, err, want)
		}
	}
	refused := func(t *testing.T, claimer *Allocator, n int) {
		t.Helper()
		if _, err := claimer.Allocate(e.ctx, e.request(n)); !errors.Is(err, ErrReleased) {
			t.Errorf("allocate = %v", err)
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
	heldBy := func(device string) string {
		if holder := e.custody(device).Spec.Holder; holder.AllocationRef != nil {
			return holder.AllocationRef.Name
		}
		return ""
	}
	requireFree := func(t *testing.T, allocation *fleetv1.MachineAllocation, ended string) {
		t.Helper()
		if got := phase(t, allocation); got != ended {
			t.Fatalf("allocation is %q, want %q", got, ended)
		}
		device := allocation.Spec.DeviceRef.Name
		if state := e.custody(device); !Free(state, e.device(device)) {
			t.Fatalf("the server is stranded: holder %+v of an allocation that is %s", state.Spec.Holder, ended)
		}
	}
	available := func(t *testing.T, device string, status metav1.ConditionStatus, reason string) {
		t.Helper()
		e.until("the capacity says "+reason, func() bool {
			condition := apiMeta.FindStatusCondition(e.capacity(device).Status.Conditions, custody.ConditionAvailable)
			return condition != nil && condition.Status == status && condition.Reason == reason
		})
	}
	requireNoQuota := func(t *testing.T, n int) {
		t.Helper()
		if q.holds(machine(n)) {
			t.Fatal("the quota is still held")
		}
	}
	// A case that strands the used server frees it by hand, so the next one
	// can run.
	run := func(name string, test func(*testing.T)) {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if state := e.custody(used); t.Failed() {
					state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
					if err := e.admin.Update(e.ctx, state); err != nil {
						t.Error(err)
					}
				}
			}()
			test(t)
		})
	}
	first := next()
	e.release(active(t, first), machine(first))

	run("deleted before the claim", func(t *testing.T) {
		n := next()
		allocation := pending(t, other, n)
		claimer, steps := e.manager()
		steps.claiming = func() {
			release(t, e.allocator, n, true)
			if _, err := q.Acquire(e.ctx, machine(n)); err != nil {
				t.Fatal(err)
			}
		}
		refused(t, claimer, n)
		requireFree(t, allocation, "deleted")
		// The refused pass is retried, finds the Machine gone and releases it.
		release(t, claimer, n, true)
		requireNoQuota(t, n)
	})
	run("deleted just after a claim whose manager stopped", func(t *testing.T) {
		n := next()
		allocation := pending(t, unused(), n)
		releaser, steps := e.manager()
		steps.ending = func() { claim(t, allocation) }
		release(t, releaser, n, true)
		requireFree(t, allocation, "deleted")
		requireNoQuota(t, n)
	})
	run("Released before a claim whose answer is lost", func(t *testing.T) {
		n := next()
		allocation := pending(t, used, n)
		claimer, steps := e.manager()
		steps.claiming = func() { release(t, e.allocator, n, true) }
		steps.lost = true
		if _, err := claimer.Allocate(e.ctx, e.request(n)); !errors.Is(err, errLost) {
			t.Errorf("allocate = %v", err)
		}
		requireFree(t, allocation, fleetv1.AllocationReleased)
	})
	run("withdrawn while its Machine is live", func(t *testing.T) {
		n := next()
		allocation := pending(t, used, n)
		claimer, steps := e.manager()
		steps.claiming = func() { remove(t, allocation) }
		refused(t, claimer, n)
		requireFree(t, allocation, "deleted")
		if !q.holds(machine(n)) {
			t.Fatal("a live Machine lost its quota")
		}
		e.release(active(t, n), machine(n))
	})
	run("withdrawn and allocated again on another server", func(t *testing.T) {
		n, device := next(), other
		allocation := pending(t, device, n)
		claimer, steps := e.manager()
		var again *fleetv1.MachineAllocation
		steps.claiming = func() {
			remove(t, allocation)
			again = active(t, n)
		}
		refused(t, claimer, n)
		if again.Name != allocation.Name || again.Spec.DeviceRef.Name != used {
			t.Fatalf("the fixture allocated %s on %s", again.Name, again.Spec.DeviceRef.Name)
		}
		if heldBy(device) != "" || heldBy(used) != again.Name || phase(t, again) != fleetv1.AllocationActive || !q.holds(machine(n)) {
			t.Fatalf("held by %q and %q, allocation %s, quota held %v", heldBy(device), heldBy(used), phase(t, again), q.holds(machine(n)))
		}
		e.release(again, machine(n))
	})
	for name, stale := range map[string]bool{"allocated again on the same server while the claim is undone": false, "allocated again, and the earlier claim goes on, while another manager undoes it": true} {
		run(name, func(t *testing.T) {
			n, device := next(), unused()
			allocation := pending(t, device, n)
			var again *fleetv1.MachineAllocation
			undoer, steps := e.manager()
			if stale {
				claim(t, allocation)
				remove(t, allocation)
				steps.read = func() {
					pending(t, device, n)
					claimed := *allocation
					again = &claimed
					if err := e.allocator.activate(e.ctx, again, true); err != nil {
						t.Errorf("activate = %v", err)
					}
				}
				if err := undoer.Custody.Unclaim(e.ctx, device, allocation.Name); err != nil {
					t.Errorf("unclaim = %v", err)
				}
			} else {
				steps.claiming = func() {
					remove(t, allocation)
					steps.read = func() {
						steps.looked = func() {
							steps.read = func() {
								pending(t, device, n)
								again = active(t, n)
							}
						}
					}
				}
				refused(t, undoer, n)
			}
			if again == nil || again.UID == allocation.UID || again.Name != allocation.Name {
				t.Fatalf("the fixture did not allocate again: %+v", again)
			}
			if heldBy(device) != again.Name || phase(t, again) != fleetv1.AllocationActive {
				t.Fatalf("a live allocation lost its server: held by %q, %s", heldBy(device), phase(t, again))
			}
			e.release(again, machine(n))
			requireFree(t, again, fleetv1.AllocationReleased)
		})
	}
	run("takes a claim over, and the answer is lost", func(t *testing.T) {
		n, device := next(), unused()
		allocation := pending(t, device, n)
		claim(t, allocation)
		claimer, steps := e.manager()
		steps.lost = true
		if _, err := claimer.Allocate(e.ctx, e.request(n)); !errors.Is(err, errLost) || phase(t, allocation) == fleetv1.AllocationActive {
			t.Fatalf("allocate = %v, allocation %q", err, phase(t, allocation))
		}
		taken := e.custody(device)
		if taken.Labels[ops.LabelAllocationUID] != string(allocation.UID) {
			t.Fatalf("labels = %v, want the allocation's UID", taken.Labels)
		}
		held, err := claimer.Allocate(e.ctx, e.request(n))
		if err != nil || held.UID != allocation.UID || held.Status.Phase != fleetv1.AllocationActive || heldBy(device) != allocation.Name {
			t.Fatalf("retry = %v, held by %q", err, heldBy(device))
		}
		if again := e.custody(device); again.Labels[ops.LabelAllocationUID] != string(allocation.UID) {
			t.Fatalf("labels after the retry = %v", again.Labels)
		}
		e.release(allocation, machine(n))
	})
	run("allocated again on the same server, and over again", func(t *testing.T) {
		n, device := next(), unused()
		allocation := pending(t, device, n)
		claim(t, allocation)
		remove(t, allocation)
		pending(t, device, n)
		again := active(t, n)
		if err := e.allocator.Custody.TakeOver(e.ctx, device, again.Name, again.UID); err != nil {
			t.Fatal(err)
		}
		remove(t, again)
		if err := e.allocator.Custody.Unclaim(e.ctx, device, allocation.Name); err != nil {
			t.Fatal(err)
		}
		requireFree(t, allocation, "deleted")
		if err := e.allocator.Custody.TakeOver(e.ctx, device, again.Name, again.UID); !errors.Is(err, custody.ErrUnavailable) {
			t.Fatalf("take over of a freed server = %v", err)
		}
	})
	run("the claim completes before the delete", func(t *testing.T) {
		n := next()
		allocation := pending(t, unused(), n)
		device := allocation.Spec.DeviceRef.Name
		releaser, steps := e.manager()
		steps.ending = func() { active(t, n) }
		release(t, releaser, n, false)
		if heldBy(device) != allocation.Name || phase(t, allocation) != fleetv1.AllocationActive {
			t.Fatalf("a live allocation lost its server: held by %q, %s", heldBy(device), phase(t, allocation))
		}
		e.release(allocation, machine(n))
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(allocation.Name, 1)}, &ops.DeviceWipe{}); err != nil {
			t.Fatalf("the server was freed with no wipe: %v", err)
		}
		requireFree(t, allocation, fleetv1.AllocationReleased)
		requireNoQuota(t, n)
	})
	run("Released before the claim", func(t *testing.T) {
		n := next()
		allocation := pending(t, used, n)
		claimer, steps := e.manager()
		steps.claiming = func() {
			release(t, e.allocator, n, true)
			if _, err := q.Acquire(e.ctx, machine(n)); err != nil {
				t.Fatal(err)
			}
		}
		refused(t, claimer, n)
		requireFree(t, allocation, fleetv1.AllocationReleased)
		requireNoQuota(t, n)
	})
	run("Released after an Active allocation was read", func(t *testing.T) {
		n := next()
		allocation := active(t, n)
		claimer, steps := e.manager()
		steps.read = func() { e.release(allocation, machine(n)) }
		refused(t, claimer, n)
		requireFree(t, allocation, fleetv1.AllocationReleased)
		requireNoQuota(t, n)
	})
	for name, before := range map[string]bool{"claimed as the release ends": false, "claimed before the release reads custody": true} {
		run(name, func(t *testing.T) {
			n := next()
			allocation := active(t, n)
			stale := *allocation
			e.until("custody returns the server", func() bool {
				if heldBy(used) != "" {
					release(t, e.allocator, n, false)
				}
				return heldBy(used) == ""
			})
			late := func() {
				if done, err := e.allocator.claim(e.ctx, &stale); done || !errors.Is(err, ErrReleased) {
					t.Errorf("claim = %v, %v", done, err)
				}
			}
			if before {
				late()
				e.release(allocation, machine(n))
			} else {
				releaser, steps := e.manager()
				steps.ending = late
				release(t, releaser, n, true)
			}
			requireFree(t, allocation, fleetv1.AllocationReleased)
			requireNoQuota(t, n)
		})
	}
	run("claimed after the release looked and before it ends", func(t *testing.T) {
		n := next()
		allocation := pending(t, used, n)
		releaser, steps := e.manager()
		steps.looked = func() { claim(t, allocation) }
		release(t, releaser, n, false)
		if heldBy(used) != allocation.Name || phase(t, allocation) == fleetv1.AllocationReleased {
			t.Fatalf("the release ended: held by %q, allocation %q", heldBy(used), phase(t, allocation))
		}
		release(t, releaser, n, false)
		if holder := e.custody(used).Spec.Holder; holder.Type != ops.HolderRelease || !slices.Contains(holder.OpenGates, ops.GateCleaning) {
			t.Fatalf("the release did not open its gates: %+v", holder)
		}
		e.release(allocation, machine(n))
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(allocation.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
			t.Fatalf("the server was freed with no wipe: %q, %v", wipe.Status.Phase, err)
		}
		requireFree(t, allocation, fleetv1.AllocationReleased)
		requireNoQuota(t, n)
	})
	for name, late := range map[string]bool{"another allocation held the server as the release began": false, "another allocation held it, and the claim lands as the release ends": true} {
		run(name, func(t *testing.T) {
			n := next()
			allocation := pending(t, used, n)
			state := e.custody(used)
			state.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "another-allocation"}}
			if err := e.admin.Update(e.ctx, state); err != nil {
				t.Fatal(err)
			}
			releaser, steps := e.manager()
			steps.looked = func() {
				state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
				state.Spec.Fence++
				if err := e.admin.Update(e.ctx, state); err != nil {
					t.Fatal(err)
				}
			}
			if late {
				steps.ending = func() { claim(t, allocation) }
			}
			release(t, releaser, n, true)
			requireFree(t, allocation, fleetv1.AllocationReleased)
			requireNoQuota(t, n)
		})
	}
	run("two managers claim for a live allocation", func(t *testing.T) {
		n := next()
		allocation := pending(t, used, n)
		claimer, steps := e.manager()
		steps.claiming = func() { active(t, n) }
		held, err := claimer.Allocate(e.ctx, e.request(n))
		if err != nil || held.UID != allocation.UID || held.Status.Phase != fleetv1.AllocationActive || heldBy(used) != allocation.Name {
			t.Fatalf("allocate = %v, held by %q", err, heldBy(used))
		}
		e.release(allocation, machine(n))
	})
	run("the mark of an earlier customer stays", func(t *testing.T) {
		allocation := pending(t, unused(), next())
		device := allocation.Spec.DeviceRef.Name
		free := e.custody(device)
		if free.Spec.Held != nil {
			t.Fatalf("the fixture's server is marked: %+v", free.Spec.Held)
		}
		marked := e.custody(device)
		marked.Spec.Held = &ops.HeldServer{Allocation: "allocation-of-another-customer", DriveSerials: []string{"drive-of-another-customer"}}
		if err := e.admin.Update(e.ctx, marked); err != nil {
			t.Fatal(err)
		}
		claim(t, allocation)
		remove(t, allocation)
		available(t, device, metav1.ConditionFalse, "Held")
		if err := e.allocator.Custody.Unclaim(e.ctx, device, allocation.Name); err != nil {
			t.Fatal(err)
		}
		requireFree(t, allocation, "deleted")
		available(t, device, metav1.ConditionTrue, "Available")
		if held := e.custody(device).Spec.Held; held == nil || held.Allocation != marked.Spec.Held.Allocation {
			t.Fatalf("a used server's mark is now %+v", held)
		}
	})
	run("an operation was admitted since the claim", func(t *testing.T) {
		n := next()
		allocation := active(t, n)
		refuses := func(when string) {
			t.Helper()
			if err := e.allocator.Custody.Unclaim(e.ctx, used, allocation.Name); !errors.Is(err, custody.ErrUnavailable) || heldBy(used) != allocation.Name {
				t.Fatalf("unclaim %s = %v, held by %q", when, err, heldBy(used))
			}
		}
		if err := e.allocator.Custody.Unclaim(e.ctx, used, allocation.Name); err != nil || heldBy(used) != allocation.Name {
			t.Fatalf("unclaim of a live allocation = %v, held by %q", err, heldBy(used))
		}
		operation, err := e.allocator.Install(e.ctx, allocation, Installation{Installation: e.installation(n, "debian-12", ""), Image: image()})
		if err != nil {
			t.Fatal(err)
		}
		admitted := func(want bool) {
			t.Helper()
			for range 50 {
				if (e.custody(used).Spec.ActiveOperation != nil) == want {
					return
				}
				if _, err := e.loop.Coordinator.Reconcile(e.ctx, used); err != nil {
					t.Fatal(err)
				}
			}
			t.Fatalf("custody = %+v, want an admitted operation %v", e.custody(used).Spec, want)
		}
		settle := func() {
			t.Helper()
			if err := e.loop.Settle(e.ctx, used); err != nil {
				t.Fatal(err)
			}
		}
		admitted(true)
		remove(t, allocation)
		refuses("with an operation admitted")
		// The operation stays active without its object until its deadline.
		settle()
		before := *e.custody(used).Spec.ActiveOperation
		remove(t, operation)
		coordinator := e.loop.Coordinator
		defer func(now func() time.Time) { coordinator.Now = now }(coordinator.Now)
		for _, at := range []time.Time{time.Now(), before.Deadline.Add(coordinator.SkewMargin() - time.Second)} {
			coordinator.Now = func() time.Time { return at }
			settle()
			if active := e.custody(used).Spec.ActiveOperation; active == nil || active.OperationReference != before.OperationReference || active.Fence != before.Fence {
				t.Fatalf("at %s, active = %+v, want %+v", at, active, before)
			}
			refuses("with the operation active without its object")
		}
		// Then only the raised fence still shows it.
		coordinator.Now = func() time.Time { return before.Deadline.Add(coordinator.SkewMargin() + time.Second) }
		settle()
		state := e.custody(used).Spec
		if last := state.LastResult; state.ActiveOperation != nil || last == nil || last.OperationReference != before.OperationReference || last.Reason != custody.ReasonDeadlineExceeded {
			t.Fatalf("custody = %+v, want the operation ended at its deadline", state)
		}
		if claimed := state.Holder.ClaimFence; claimed == nil || state.Fence <= *claimed {
			t.Fatalf("custody = %+v, want its fence above the claim's", state)
		}
		refuses("after the deadline")
	})
}
