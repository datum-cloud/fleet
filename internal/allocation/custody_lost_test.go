package allocation

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// recordedKind records the name of each operation the site starts, and keeps
// the first one running until it is stopped.
type recordedKind struct {
	site.Kind
	mu   sync.Mutex
	runs []string
}

func (k *recordedKind) Run(ctx context.Context, work *site.Work) (any, error) {
	k.mu.Lock()
	k.runs = append(k.runs, work.Operation.Name)
	first := len(k.runs) == 1
	k.mu.Unlock()
	if first {
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	return k.Kind.Run(ctx, work)
}

func (k *recordedKind) started() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.runs)
}

// record replaces the site's worker for the kind.
func (e *env) record(kind string) *recordedKind {
	recorded := &recordedKind{Kind: e.runner.Kinds[kind]}
	e.runner.Kinds[kind] = recorded
	return recorded
}

// loseCustody deletes a Device's custody as a restore would, and runs passes
// until custody holds the server for the operation again.
func (e *env) loseCustody(device, operation string) {
	e.t.Helper()
	state := e.custody(device)
	state.Finalizers = nil
	if err := e.admin.Update(e.ctx, state); err != nil {
		e.t.Fatal(err)
	}
	if err := e.admin.Delete(e.ctx, state); err != nil {
		e.t.Fatal(err)
	}
	e.until("custody holds the server again", func() bool {
		state := e.custody(device)
		return state != nil && state.Spec.ActiveOperation != nil && state.Spec.ActiveOperation.Name == operation
	})
	for range 10 {
		if err := e.loop.Pass(e.ctx); err != nil {
			e.t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// passDeadline runs passes with a clock past the active operation's deadline
// until ended reports true.
func (e *env) passDeadline(device string, ended func() bool) {
	e.t.Helper()
	at := e.custody(device).Spec.ActiveOperation.Deadline.Add(custody.DefaultSkewMargin + time.Second)
	e.loop.Coordinator.Now = func() time.Time { return at }
	defer func() { e.loop.Coordinator.Now = nil }()
	e.until("the deadline ends the operation", ended)
}

// TestAReleaseWipeIsHeldToItsDeadlineAfterCustodyIsLost loses custody while a release's
// wipe runs. The wipe holds the server until its deadline. The release then goes
// on by itself with its next wipe.
func TestAReleaseWipeIsHeldToItsDeadlineAfterCustodyIsLost(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	worker := e.record("DeviceWipe")
	e.until("the site runs the wipe", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(held), held); err != nil {
			t.Fatal(err)
		}
		if _, err := e.allocator.Release(e.ctx, held, machine(1)); err != nil {
			t.Logf("release: %v", err)
		}
		return len(worker.started()) == 1
	})
	first, second := custody.WipeName(held.Name, 1), custody.WipeName(held.Name, 2)
	e.loseCustody(device.Name, first)
	if got := worker.started(); !slices.Equal(got, []string{first}) {
		t.Fatalf("the site started %v, want only %s", got, first)
	}
	wipe := &ops.DeviceWipe{}
	e.passDeadline(device.Name, func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: first}, wipe); err != nil {
			t.Fatal(err)
		}
		return wipe.Status.Phase.Ended()
	})
	if wipe.Status.Reason != custody.ReasonDeadlineExceeded || !custody.MayHaveRun(wipe.Status) || wipe.Status.Outcome == nil || wipe.Status.Outcome.DiskEffect != ops.DiskMayHaveChanged {
		t.Fatalf("wipe = %+v, want its outcome unknown", wipe.Status)
	}
	e.release(held, machine(1))
	if got := worker.started(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("the site started %v, want %s and then %s", got, first, second)
	}
}

// TestAnInstallationIsHeldToItsDeadlineAfterCustodyIsLost loses custody while an
// installation runs. The installation holds the server until its deadline, its
// allocation keeps the server, and it ends with its outcome unknown.
func TestAnInstallationIsHeldToItsDeadlineAfterCustodyIsLost(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	worker := e.record("DeviceInstallation")
	operation, err := e.allocator.Install(e.ctx, e.read(held), Installation{Installation: e.installation(1, "example", ""), Image: image()})
	if err != nil {
		t.Fatal(err)
	}
	e.until("the site runs the installation", func() bool { return len(worker.started()) == 1 })
	e.loseCustody(device.Name, operation.Name)
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != held.Name {
		t.Fatalf("holder = %+v, want allocation %s", holder, held.Name)
	}
	e.passDeadline(device.Name, func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			t.Fatal(err)
		}
		return operation.Status.Phase.Ended()
	})
	if operation.Status.Reason != custody.ReasonDeadlineExceeded || !custody.MayHaveRun(operation.Status) || operation.Status.Outcome == nil || operation.Status.Outcome.DiskEffect != ops.DiskMayHaveChanged {
		t.Fatalf("installation = %+v, want its outcome unknown", operation.Status)
	}
	if got := worker.started(); !slices.Equal(got, []string{operation.Name}) {
		t.Fatalf("the site started %v, want only %s", got, operation.Name)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(held), held); err != nil || held.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("allocation = %+v, %v, want it Active", held.Status, err)
	}
}
