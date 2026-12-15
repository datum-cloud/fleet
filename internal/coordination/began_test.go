package coordination

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// recording is a kind that reads its own handoff as it starts to run, and
// keeps the begun record it found there.
type recording struct {
	read  func() *Began
	runs  atomic.Int32
	found atomic.Pointer[Began]
}

func (*recording) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (k *recording) Run(context.Context, *site.Work) (any, error) {
	k.runs.Add(1)
	k.found.Store(k.read())
	return struct{}{}, nil
}

// began is the begun record on the named handoff's status, or nil.
func (f *rig) began(name string) *Began {
	f.t.Helper()
	handoff := &MachineAllocationHandoff{}
	if err := f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
		f.t.Fatal(err)
	}
	if handoff.Status.Observation == nil {
		return nil
	}
	return handoff.Status.Observation.Began
}

// deliverWipe delivers a wipe assignment's handoff at the cell.
func (f *rig) deliverWipe(assignment site.Assignment) string {
	f.t.Helper()
	data, err := json.Marshal(assignment)
	if err != nil {
		f.t.Fatal(err)
	}
	name := AssignmentName(assignment)
	f.deliver(name, RoleAssignment, Spec{Cell: cellName, Device: assignment.Device, AssignmentJSON: string(data)})
	return name
}

// TestTheBegunRecordIsOnTheHandoffBeforeTheKindRuns: the site writes the
// record to the assignment's own handoff status before the kind runs, it
// names the operation and the fence, and every later status write keeps it:
// the result, and the observation left once the result is answered.
func TestTheBegunRecordIsOnTheHandoffBeforeTheKindRuns(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000301")
	name := f.deliverWipe(assignment)
	kind := &recording{read: func() *Began { return f.began(name) }}
	f.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
	// The handoff is reconciled before its worker starts: no record yet.
	f.observe()
	if began := f.began(name); began != nil {
		t.Fatalf("a handoff whose worker never started carries %+v", began)
	}
	if err := f.work(name); err != nil {
		t.Fatal(err)
	}
	found := kind.found.Load()
	if found == nil || found.Operation != assignment.Operation || found.Fence != assignment.Fence || found.At.IsZero() {
		t.Fatalf("the kind ran with the record %+v on its handoff", found)
	}
	f.observe()
	handoff := &MachineAllocationHandoff{}
	if err := f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
		t.Fatal(err)
	}
	observation := handoff.Status.Observation
	if observation == nil || observation.Result == nil || observation.Result.Phase != ops.PhaseSucceeded || observation.Began == nil || !sameBegan(*observation.Began, *found) {
		t.Fatalf("the result's observation = %+v", observation)
	}
	handoff.Labels[AnsweredLabel] = "true"
	if err := f.cell.Client.Update(f.ctx, handoff); err != nil {
		t.Fatal(err)
	}
	f.observe()
	if began := f.began(name); began == nil || !sameBegan(*began, *found) {
		t.Fatalf("the record did not outlive the answered result: %+v", began)
	}
}

// failingStatus is a cell client whose status writes fail. applied makes
// the write reach the API server first, as a write whose answer is lost
// does.
func failingStatus(under ctrlclient.Client, fail *atomic.Bool, applied bool) ctrlclient.Client {
	return interceptor.NewClient(under.(ctrlclient.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, client ctrlclient.Client, subResource string, object ctrlclient.Object, patch ctrlclient.Patch, options ...ctrlclient.SubResourcePatchOption) error {
			if !fail.Load() {
				return client.SubResource(subResource).Patch(ctx, object, patch, options...)
			}
			if applied {
				if err := client.SubResource(subResource).Patch(ctx, object, patch, options...); err != nil {
					return err
				}
			}
			return errors.New("the API server did not answer")
		},
	})
}

// TestAnUnconfirmedRecordSendsNothing: a worker whose record write is not
// confirmed does not run its kind and stores no result. When the write did
// reach the API server and only its answer was lost, the record the worker
// finds on its next start is its own, written before it sent anything, so
// the assignment runs and is not taken for one an earlier process began.
func TestAnUnconfirmedRecordSendsNothing(t *testing.T) {
	for name, applied := range map[string]bool{"the write is refused": false, "the answer is lost": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var fail atomic.Bool
			fail.Store(true)
			f.cell.Client = failingStatus(f.cell.Client, &fail, applied)
			assignment := f.wipe(3, "00000000-0000-4000-8000-000000000302")
			handoff := f.deliverWipe(assignment)
			kind := &recoverable{}
			f.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
			if err := f.work(handoff); err == nil {
				t.Fatal("the worker went on without a confirmed record")
			}
			if kind.runs.Load() != 0 || kind.recovers.Load() != 0 {
				t.Fatalf("%d runs, %d recoveries", kind.runs.Load(), kind.recovers.Load())
			}
			if _, found, _ := f.results.Get(device, assignment.Operation, assignment.Fence); found {
				t.Fatal("a result was stored")
			}
			if began := f.began(handoff); (began != nil) != applied {
				t.Fatalf("the handoff carries %+v", began)
			}
			fail.Store(false)
			if err := f.work(handoff); err != nil {
				t.Fatal(err)
			}
			if kind.runs.Load() != 1 || kind.recovers.Load() != 0 {
				t.Fatalf("%d runs, %d recoveries", kind.runs.Load(), kind.recovers.Load())
			}
			if result, found, _ := f.results.Get(device, assignment.Operation, assignment.Fence); !found || result.Phase != ops.PhaseSucceeded {
				t.Fatalf("result = %+v, %v", result, found)
			}
		})
	}
}

// recoverable is a kind that must not run twice.
type recoverable struct {
	runs, recovers atomic.Int32
}

func (*recoverable) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (k *recoverable) Run(context.Context, *site.Work) (any, error) {
	k.runs.Add(1)
	return struct{}{}, nil
}

func (*recoverable) RecoverWithin() time.Duration { return time.Minute }

func (k *recoverable) Recover(context.Context, *site.Work, *custody.Refusal) error {
	k.recovers.Add(1)
	return &site.Cause{Message: "an earlier site process began it; the outcome is unknown"}
}

// TestOnlyThisAttemptsRecordCounts: a record counts only for the cell, the
// assignment, the operation and the fence it names. Any other is ignored,
// so the assignment runs and its own record replaces it.
func TestOnlyThisAttemptsRecordCounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Observation)
		began  bool
	}{
		{name: "this attempt's record", change: func(*Observation) {}, began: true},
		{name: "an earlier fence", change: func(o *Observation) { o.Began.Fence-- }},
		{name: "another operation", change: func(o *Observation) { o.Began.Operation.Name += "-other" }},
		{name: "another kind", change: func(o *Observation) { o.Began.Operation.Kind = "DeviceInstallation" }},
		{name: "another assignment's digest", change: func(o *Observation) { o.AssignmentDigest = Digest("other") }},
		{name: "another cell", change: func(o *Observation) { o.Cell = "cell-example-other" }},
		{name: "no record", change: func(o *Observation) { o.Began = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			assignment := f.wipe(3, "00000000-0000-4000-8000-000000000303")
			name := f.deliverWipe(assignment)
			handoff := &MachineAllocationHandoff{}
			if err := f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
				t.Fatal(err)
			}
			// What an earlier site process left on the handoff.
			observation := Observation{Cell: cellName, AssignmentDigest: Digest(handoff.Spec.AssignmentJSON), ObservedAt: time.Now().UTC().Truncate(time.Second),
				Began: &Began{Operation: assignment.Operation, Fence: assignment.Fence, At: time.Now().UTC().Truncate(time.Second)}}
			tc.change(&observation)
			handoff.Status.Observation = &observation
			if err := f.cell.Client.Status().Update(f.ctx, handoff); err != nil {
				t.Fatal(err)
			}
			if began, err := f.cell.Began(f.ctx, assignment); err != nil || began != tc.began {
				t.Fatalf("began = %v, %v", began, err)
			}
			kind := &recoverable{}
			f.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
			if err := f.work(name); err != nil {
				t.Fatal(err)
			}
			result, found, _ := f.results.Get(device, assignment.Operation, assignment.Fence)
			if !found {
				t.Fatal("no result")
			}
			if tc.began {
				// An earlier process began it: recovered, never run, and
				// never reported as nothing ran.
				if kind.runs.Load() != 0 || kind.recovers.Load() != 1 || result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep {
					t.Fatalf("%d runs, %d recoveries, %+v", kind.runs.Load(), kind.recovers.Load(), result)
				}
				return
			}
			if kind.runs.Load() != 1 || kind.recovers.Load() != 0 || result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%d runs, %d recoveries, %+v", kind.runs.Load(), kind.recovers.Load(), result)
			}
			if began := f.began(name); began == nil || began.Operation != assignment.Operation || began.Fence != assignment.Fence {
				t.Fatalf("the run left the record %+v", began)
			}
		})
	}
}

// TestAnotherProcessesRecordIsNotThisOnes: two site processes can overlap
// for a moment, and both can find no record when they start. Whichever
// writes second finds the other's record. It must not take that record for
// its own confirmation and run: it stops, and its next start recovers.
func TestAnotherProcessesRecordIsNotThisOnes(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000307")
	name := f.deliverWipe(assignment)
	if began, err := f.cell.Began(f.ctx, assignment); err != nil || began {
		t.Fatalf("began = %v, %v", began, err)
	}
	// The other process writes its record after this one looked.
	handoff := &MachineAllocationHandoff{}
	if err := f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
		t.Fatal(err)
	}
	theirs := Began{Operation: assignment.Operation, Fence: assignment.Fence, At: time.Now().UTC().Add(-time.Minute).Truncate(time.Second)}
	handoff.Status.Observation = &Observation{Cell: cellName, AssignmentDigest: Digest(handoff.Spec.AssignmentJSON), ObservedAt: theirs.At, Began: &theirs}
	if err := f.cell.Client.Status().Update(f.ctx, handoff); err != nil {
		t.Fatal(err)
	}
	if err := f.cell.Begin(f.ctx, assignment); !errors.Is(err, ErrBegunElsewhere) {
		t.Fatalf("began over another process's record: %v", err)
	}
	if left := f.began(name); left == nil || !left.At.Equal(theirs.At) {
		t.Fatalf("the other process's record became %+v", left)
	}
	// The next start reads the record as an earlier process's and recovers.
	if began, err := f.cell.Began(f.ctx, assignment); err != nil || !began {
		t.Fatalf("began = %v, %v", began, err)
	}
}

// TestARecordWrittenInTheSameSecondIsNotThisOnes: two site processes begin
// one assignment in the same second. The other process's record lands
// between this one's read and its write, so this one's write conflicts. Its
// next try finds a record for the same operation, fence and second. It must
// not take that record for its own and run: it stops, and sends nothing.
func TestARecordWrittenInTheSameSecondIsNotThisOnes(t *testing.T) {
	f, other := newFixture(t), newFixture(t)
	now := time.Now().UTC()
	f.cell.Now, other.cell.Now = func() time.Time { return now }, func() time.Time { return now }
	other.cell.Client, other.cell.Reader = f.fed.cell, f.fed.cell
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000312")
	name := f.deliverWipe(assignment)
	var raced atomic.Bool
	f.cell.Client = interceptor.NewClient(f.fed.cell.(ctrlclient.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, client ctrlclient.Client, subResource string, object ctrlclient.Object, patch ctrlclient.Patch, options ...ctrlclient.SubResourcePatchOption) error {
			if raced.CompareAndSwap(false, true) {
				if err := other.cell.Begin(ctx, assignment); err != nil {
					t.Errorf("the other process could not write its record: %v", err)
				}
			}
			return client.SubResource(subResource).Patch(ctx, object, patch, options...)
		},
	})
	kind := &recoverable{}
	f.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
	if err := f.work(name); !errors.Is(err, ErrBegunElsewhere) {
		t.Fatalf("the worker returned %v, want ErrBegunElsewhere", err)
	}
	if kind.runs.Load() != 0 || kind.recovers.Load() != 0 {
		t.Fatalf("this process took the other's record for its own: %d runs, %d recoveries", kind.runs.Load(), kind.recovers.Load())
	}
	if _, found, _ := f.results.Get(device, assignment.Operation, assignment.Fence); found {
		t.Fatal("a result was stored")
	}
	// The other process's record stands, and it is the other process's own.
	if err := other.cell.Begin(f.ctx, assignment); err != nil {
		t.Fatalf("the other process does not know its record: %v", err)
	}
}

// TestARecordTheCacheHasNotShownIsKept: the worker's record reaches the API
// server while a reconcile still reads the handoff as it was before. That
// reconcile keeps the record, because the worker goes on to its first
// effect.
func TestARecordTheCacheHasNotShownIsKept(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000309")
	name := f.deliverWipe(assignment)
	f.observe()
	was := f.handoff(name)
	f.cell.Client = interceptor.NewClient(f.fed.cell.(ctrlclient.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, client ctrlclient.Client, subResource string, object ctrlclient.Object, patch ctrlclient.Patch, options ...ctrlclient.SubResourcePatchOption) error {
			if err := client.SubResource(subResource).Patch(ctx, object, patch, options...); err != nil {
				return err
			}
			// The record is written, and the worker does not know it yet.
			f.cell.Client = staleCache{f.fed.cell, was}
			f.observe()
			return nil
		},
	})
	if err := f.cell.Begin(f.ctx, assignment); err != nil {
		t.Fatal(err)
	}
	handoff := f.handoff(name)
	if handoff.Status.Observation.Began == nil {
		t.Fatal("the worker goes on, and its handoff carries no begun record")
	}
	if f.cell.overwritten(handoff) {
		t.Fatal("the site takes its own begun record for another writer's")
	}
}

// TestAnotherAssignmentsRecordIsNotKept: a begun record that another writer
// put on the handoff for another assignment does not stay on it.
func TestAnotherAssignmentsRecordIsNotKept(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000310")
	name := f.deliverWipe(assignment)
	was := f.handoff(name)
	f.observe()
	other := f.handoff(name)
	other.Status.Observation.AssignmentDigest = Digest("another assignment")
	other.Status.Observation.Began = &Began{Operation: assignment.Operation, Fence: assignment.Fence}
	if err := f.fed.cell.Status().Update(f.ctx, other); err != nil {
		t.Fatal(err)
	}
	f.cell.Client = staleCache{f.fed.cell, was}
	f.observe()
	if began := f.handoff(name).Status.Observation.Began; began != nil {
		t.Fatalf("the handoff carries another assignment's record: %+v", began)
	}
}

// TestAStoppingSiteWritesNoRecord: once the site stops its workers, as it
// does when it loses its lease, it writes no record, so a worker that was
// about to begin sends nothing.
func TestAStoppingSiteWritesNoRecord(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000304")
	name := f.deliverWipe(assignment)
	kind := &recoverable{}
	f.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
	f.cell.init()
	f.cell.mu.Lock()
	f.cell.stopped = true
	f.cell.mu.Unlock()
	if err := f.cell.Begin(f.ctx, assignment); !errors.Is(err, ErrNotServing) {
		t.Fatalf("a stopping site answered %v", err)
	}
	if err := f.work(name); !errors.Is(err, ErrNotServing) {
		t.Fatalf("the worker stopped with %v", err)
	}
	if kind.runs.Load() != 0 || f.began(name) != nil {
		t.Fatalf("%d runs, record %+v", kind.runs.Load(), f.began(name))
	}
}

// TestADrainingSiteStillWritesTheRecord: a drain starts no worker, but a
// worker that is already running keeps the site's lease and connection, so
// it writes its record and goes on. A drain that blocked the record would
// leave the worker waiting on the drain and the drain on the worker.
func TestADrainingSiteStillWritesTheRecord(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000306")
	name := f.deliverWipe(assignment)
	kind := &recoverable{}
	f.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
	f.cell.init()
	f.cell.mu.Lock()
	f.cell.draining = true
	f.cell.mu.Unlock()
	if err := f.work(name); err != nil {
		t.Fatal(err)
	}
	if began := f.began(name); kind.runs.Load() != 1 || began == nil || began.Fence != assignment.Fence {
		t.Fatalf("%d runs, record %+v", kind.runs.Load(), began)
	}
}

// TestAPublishedResultIsNeverRunAgain: the API server may hold a result the
// site's cache has not shown. The worker reads the handoff from the API
// server, finds the result and sends nothing.
func TestAPublishedResultIsNeverRunAgain(t *testing.T) {
	f := newFixture(t)
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000305")
	name := f.deliverWipe(assignment)
	handoff := &MachineAllocationHandoff{}
	if err := f.cell.Client.Get(f.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
		t.Fatal(err)
	}
	handoff.Status.Observation = &Observation{Cell: cellName, AssignmentDigest: Digest(handoff.Spec.AssignmentJSON), ObservedAt: time.Now().UTC().Truncate(time.Second),
		Result: &custody.SiteResult{Site: cellName, Device: "server-example-001", Operation: assignment.Operation, Fence: assignment.Fence, Phase: ops.PhaseSucceeded}}
	if err := f.cell.Client.Status().Update(f.ctx, handoff); err != nil {
		t.Fatal(err)
	}
	kind := &recoverable{}
	f.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
	if err := f.work(name); !errors.Is(err, ErrResultPublished) {
		t.Fatalf("the worker stopped with %v", err)
	}
	if kind.runs.Load() != 0 || kind.recovers.Load() != 0 {
		t.Fatalf("%d runs, %d recoveries", kind.runs.Load(), kind.recovers.Load())
	}
}
