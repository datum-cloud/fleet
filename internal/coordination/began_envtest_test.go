package coordination

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// unrepeatable is a held kind that must not run twice: found begun with no
// journal, it is recovered and not run.
type unrepeatable struct {
	held
	recovers atomic.Int32
}

func (*unrepeatable) RecoverWithin() time.Duration { return time.Minute }

func (k *unrepeatable) Recover(context.Context, *site.Work, *custody.Refusal) error {
	k.recovers.Add(1)
	return &site.Cause{Message: "an earlier site process began it; the outcome is unknown"}
}

func newUnrepeatable() *unrepeatable {
	return &unrepeatable{held: held{release: make(chan struct{})}}
}

// old is the assignment admitted a minute ago with its deadline still ahead,
// as one that waited out a rollout. The API server dates its handoff now, so
// an older one would look like a handoff created again.
func old(assignment site.Assignment) site.Assignment {
	now := time.Now().UTC()
	assignment.AdmittedAt, assignment.Deadline = now.Add(-time.Minute), now.Add(time.Hour)
	return assignment
}

// TestAnAssignmentDeliveredDuringADrainIsRunByTheNextSite: an operation
// created while the site drains is not started by the draining process and
// gets no begun record. The next site process finds it a minute after its
// admission with no record, so it knows nothing ran, and runs it: a kind
// that must not run twice is run, not recovered, and succeeds.
func TestAnAssignmentDeliveredDuringADrainIsRunByTheNextSite(t *testing.T) {
	firstKind := newUnrepeatable()
	first := startSite(t, firstKind, nil)
	running := first.deliverAssignment(old(first.wipe(3, "00000000-0000-4000-8000-000000000221")))
	eventually(t, "the first site's worker runs", func() bool { return firstKind.starts.Load() == 1 })
	drained := make(chan error, 1)
	go func() { drained <- first.reconciler.Drain(context.Background()) }()
	eventually(t, "the site drains", func() bool {
		first.reconciler.mu.Lock()
		defer first.reconciler.mu.Unlock()
		return first.reconciler.draining
	})
	// Created during the drain.
	waiting := old(first.wipe(4, "00000000-0000-4000-8000-000000000222"))
	later := first.deliverAssignment(waiting)
	eventually(t, "the later handoff is reconciled", func() bool { return first.handoff(later).Status.Observation != nil })
	close(firstKind.release)
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the drain did not return once its worker finished")
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	// The drained operation left its record and its result. The one created
	// during the drain has neither.
	if observation := first.handoff(running).Status.Observation; observation.Began == nil || observation.Began.Fence != 3 || observation.Result == nil {
		t.Fatalf("the drained operation's observation = %+v", observation)
	}
	if observation := first.handoff(later).Status.Observation; observation.Began != nil || observation.Result != nil || firstKind.starts.Load() != 1 {
		t.Fatalf("the draining site began the operation created during the drain: %+v", observation)
	}

	secondKind := newUnrepeatable()
	close(secondKind.release)
	second := startSite(t, secondKind, nil)
	if result := second.result(later); result.Phase != ops.PhaseSucceeded || result.Fence != 4 || result.Operation != waiting.Operation {
		t.Fatalf("result = %+v", result)
	}
	// Only the operation created during the drain ran, and it was run, not
	// recovered. The drained one's result stands.
	if secondKind.starts.Load() != 1 || secondKind.recovers.Load() != 0 {
		t.Fatalf("the next site started %d workers and recovered %d", secondKind.starts.Load(), secondKind.recovers.Load())
	}
	if began := second.handoff(later).Status.Observation.Began; began == nil || began.Operation != waiting.Operation || began.Fence != 4 {
		t.Fatalf("the next site ran it with the record %+v", began)
	}
}

// TestAnAssignmentAnEarlierSiteBeganIsRecoveredNotRun: a site process that
// stops with an operation running leaves its begun record and no result.
// The next process has no journal and finds the record. It does not run the
// operation again, although it was admitted only seconds ago, and reports
// its outcome unknown, never as nothing ran.
func TestAnAssignmentAnEarlierSiteBeganIsRecoveredNotRun(t *testing.T) {
	firstKind := newUnrepeatable()
	first := startSite(t, firstKind, nil)
	assignment := first.wipe(3, "00000000-0000-4000-8000-000000000223")
	assignment.Deadline = assignment.AdmittedAt.Add(time.Hour)
	name := first.deliverAssignment(assignment)
	eventually(t, "the first site's worker runs", func() bool { return firstKind.starts.Load() == 1 })
	if began := first.handoff(name).Status.Observation.Began; began == nil || began.Operation != assignment.Operation || began.Fence != 3 {
		t.Fatalf("the worker ran with the record %+v on its handoff", began)
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	if observation := first.handoff(name).Status.Observation; observation.Began == nil || observation.Result != nil {
		t.Fatalf("the stopped site left %+v", observation)
	}

	secondKind := newUnrepeatable()
	second := startSite(t, secondKind, nil)
	result := second.result(name)
	if result.Phase != ops.PhaseFailed || result.Reason != site.ReasonStep || result.Reason == site.ReasonStale {
		t.Fatalf("result = %+v", result)
	}
	if !custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, Admission: &ops.OperationAdmission{Fence: result.Fence}}) {
		t.Fatalf("custody takes %q as proof that nothing ran", result.Reason)
	}
	if secondKind.starts.Load() != 0 || secondKind.recovers.Load() != 1 {
		t.Fatalf("the next site started %d workers and recovered %d", secondKind.starts.Load(), secondKind.recovers.Load())
	}
}

// TestAHandoffCreatedLongAfterItsAdmissionIsNotRun: the API server's own
// creation time shows a handoff created hours after an admission from before
// the site started. The site does not run it and reports the outcome unknown.
func TestAHandoffCreatedLongAfterItsAdmissionIsNotRun(t *testing.T) {
	kind := newUnrepeatable()
	close(kind.release)
	s := startSite(t, kind, nil)
	assignment := old(s.wipe(3, "00000000-0000-4000-8000-000000000224"))
	assignment.AdmittedAt = assignment.AdmittedAt.Add(-3 * time.Hour)
	name := s.deliverAssignment(assignment)
	requireUnknown(t, s.result(name), site.ReasonStep)
	if kind.starts.Load() != 0 || kind.recovers.Load() != 0 || s.handoff(name).Status.Observation.Began != nil {
		t.Fatalf("the site started %d workers and recovered %d", kind.starts.Load(), kind.recovers.Load())
	}
}

// gated is a kind whose check, which runs before the begun record is
// written, waits until it is released.
type gated struct {
	held
	checking chan struct{}
	pass     chan struct{}
}

func (k *gated) Check(context.Context, *site.Work) *custody.Refusal {
	close(k.checking)
	<-k.pass
	return nil
}

// TestASiteThatLostItsLeaseWritesNoRecord: a site process whose lease is
// taken stops its workers. A worker that had not begun yet writes no record
// and sends nothing, so the operation is left for the lease's holder with
// proof that nothing ran.
func TestASiteThatLostItsLeaseWritesNoRecord(t *testing.T) {
	kind := &gated{held: held{release: make(chan struct{})}, checking: make(chan struct{}), pass: make(chan struct{})}
	s := startSite(t, kind, nil)
	assignment := s.wipe(3, "00000000-0000-4000-8000-000000000224")
	assignment.Deadline = assignment.AdmittedAt.Add(time.Hour)
	name := s.deliverAssignment(assignment)
	select {
	case <-kind.checking:
	case <-time.After(30 * time.Second):
		t.Fatal("the worker never reached its checks")
	}
	// Another holder takes the lease, as it may once this process stops
	// renewing it.
	lease := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "coordination.k8s.io/v1", "kind": "Lease"}}
	if err := s.admin.Get(s.ctx, ctrlclient.ObjectKey{Namespace: siteNamespace, Name: SiteLease}, lease); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(lease.Object, "another-site-process", "spec", "holderIdentity"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(lease.Object, int64(3600), "spec", "leaseDurationSeconds"); err != nil {
		t.Fatal(err)
	}
	if err := s.admin.Update(s.ctx, lease); err != nil {
		t.Fatal(err)
	}
	// The manager gives up the lease after its renew deadline, which is
	// seconds; the wait allows a slow runner minutes.
	lost := false
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline) && !lost; time.Sleep(50 * time.Millisecond) {
		s.reconciler.mu.Lock()
		lost = s.reconciler.stopped
		s.reconciler.mu.Unlock()
	}
	if !lost {
		t.Fatal("the site kept its workers after its lease was taken")
	}
	// The worker's checks pass only now: its next step is the record.
	close(kind.pass)
	if err := s.stop(); err == nil {
		t.Fatal("a manager that lost its lease stopped without saying so")
	}
	// The manager's stop was read here; the cleanup must not report it.
	s.stop = func() error { return nil }
	if kind.starts.Load() != 0 {
		t.Fatal("a site without its lease ran the kind")
	}
	observation := s.handoff(name).Status.Observation
	if observation != nil && (observation.Began != nil || observation.Result != nil) {
		t.Fatalf("a site without its lease wrote %+v", observation)
	}
	if _, found, _ := s.results.Get(device, assignment.Operation, assignment.Fence); found {
		t.Fatal("a site without its lease stored a result")
	}
	// The lease is the other holder's still: this process did not take it
	// back or release it.
	if err := s.admin.Get(s.ctx, ctrlclient.ObjectKey{Namespace: siteNamespace, Name: SiteLease}, lease); err != nil {
		t.Fatal(err)
	}
	if holder, _, _ := unstructured.NestedString(lease.Object, "spec", "holderIdentity"); holder != "another-site-process" {
		t.Fatalf("the lease is held by %q", holder)
	}
	// Leave no foreign holder for the tests that follow.
	if err := s.admin.Delete(s.ctx, lease); err != nil {
		t.Fatal(err)
	}
}

func TestAHoldOutlivesTheSiteProcessOnTheDevicesReport(t *testing.T) {
	first := startSite(t, nil, nil)
	report := ReportName(device)
	first.create(report, RoleReport, Spec{Cell: cellName, Device: device})
	eventually(t, "the site reports the Device", func() bool { return first.handoff(report).Status.Observation != nil })
	hold := site.Hold{Name: "httpboot-firmware", Setting: "NWSK006", Digest: "digest-a", Message: "held", Since: time.Now().UTC().Truncate(time.Second)}
	if err := first.reconciler.Hold(first.ctx, device, hold); err != nil {
		t.Fatal(err)
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	if holds := first.handoff(report).Status.Observation.Holds; len(holds) != 1 || !holds[0].Since.Equal(hold.Since) || holds[0].Digest != hold.Digest {
		t.Fatalf("the report carries %+v", holds)
	}

	second := startSite(t, nil, nil)
	second.label(report, "example.com/wake", "1")
	got, found, err := second.runner.Holds.Held(second.ctx, device, hold.Name)
	if err != nil || !found || got.Digest != hold.Digest || got.Setting != hold.Setting || got.Message != hold.Message {
		t.Fatalf("the next site process read %+v %v: %v", got, found, err)
	}
	// The next site owns the report once it adopts or writes an observation
	// and the handoff shows it: before that, the first site's write passes.
	eventually(t, "the next site reconciles the report", func() bool {
		second.reconciler.mu.Lock()
		wrote, known := second.reconciler.published[report]
		second.reconciler.mu.Unlock()
		observation := second.handoff(report).Status.Observation
		return known && observation != nil && observation.ObservedAt.Equal(wrote.ObservedAt) && sameObservation(*observation, wrote)
	})
	if holds := second.handoff(report).Status.Observation.Holds; len(holds) != 1 || holds[0].Digest != hold.Digest {
		t.Fatalf("the next site's report reconcile left %+v", holds)
	}
	if err := second.runner.Holds.Release(second.ctx, device, hold.Name); err != nil {
		t.Fatal(err)
	}
	if holds := second.handoff(report).Status.Observation.Holds; len(holds) != 0 {
		t.Fatalf("a released hold stayed: %+v", holds)
	}
	if _, found, err := second.runner.Holds.Held(second.ctx, device, hold.Name); err != nil || found {
		t.Fatalf("a released hold is still read: %v", err)
	}
}

func TestAHoldWithNoReportIsRefused(t *testing.T) {
	s := startSite(t, nil, nil)
	if err := s.reconciler.Hold(s.ctx, device, site.Hold{Name: "httpboot-firmware"}); !apierrors.IsNotFound(err) {
		t.Fatalf("a hold with no report handoff returned %v", err)
	}
	if _, found, err := s.reconciler.Held(s.ctx, device, "httpboot-firmware"); err != nil || found {
		t.Fatalf("held %v: %v", found, err)
	}
	if err := s.reconciler.Release(s.ctx, device, "httpboot-firmware"); err != nil {
		t.Fatal(err)
	}
}
