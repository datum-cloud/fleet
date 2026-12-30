package coordination

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/simwork"
)

// counted counts what a kind does to its server.
type counted struct {
	site.Kind
	runs, recovers atomic.Int32
}

func (k *counted) Run(ctx context.Context, work *site.Work) (any, error) {
	k.runs.Add(1)
	return k.Kind.Run(ctx, work)
}

func (*counted) RecoverWithin() time.Duration { return time.Minute }

func (k *counted) Recover(context.Context, *site.Work, *custody.Refusal) error {
	k.recovers.Add(1)
	return &site.Cause{Message: "recovered; the outcome is unknown"}
}

// startedAt adds a site process that started at the given time.
func (f *rig) startedAt(started time.Time, name string, kind site.Kind) *SiteReconciler {
	process := f.overlapping(nil)
	process.Cell, process.Runner.Site = f.cell.Cell, f.cell.Cell
	process.Runner.Kinds = map[string]site.Kind{name: kind}
	process.Now = func() time.Time { return started }
	process.init()
	process.leads()
	process.Now = nil
	return process
}

// TestAProcessThatWaitsForTheLeaseDoubtsWhatWasAdmittedMeanwhile: another
// process served until this one took the lease, so an operation admitted
// after this one was set up may have begun there.
func TestAProcessThatWaitsForTheLeaseDoubtsWhatWasAdmittedMeanwhile(t *testing.T) {
	f, now := newFixture(t), time.Now()
	assignment := f.admitted("DeviceWipe", nil, now.Add(-10*time.Minute))
	f.copyCreated(assignment, now)
	kind := &counted{Kind: simwork.Wipe{}}
	process := f.overlapping(kind)
	process.Now = func() time.Time { return now.Add(-time.Hour) }
	process.init()
	process.Now = nil
	leading, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- process.shutdown(leading) }()
	eventually(t, "the process takes the lease", func() bool {
		process.mu.Lock()
		defer process.mu.Unlock()
		return !process.started.IsZero()
	})
	requireUnknown(t, resultAt(t, process, assignment), site.ReasonStep)
	stop()
	if err := <-ended; err != nil || kind.runs.Load() != 0 {
		t.Fatalf("%d runs, %v", kind.runs.Load(), err)
	}
}

// copyCreated puts the assignment's handoff on the cell as a copy created at
// the given time, in place of any copy and its status.
func (f *rig) copyCreated(assignment site.Assignment, created time.Time) string {
	f.t.Helper()
	data, err := json.Marshal(assignment)
	if err != nil {
		f.t.Fatal(err)
	}
	copied := &MachineAllocationHandoff{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: AssignmentName(assignment), CreationTimestamp: metav1.NewTime(created), Labels: map[string]string{CellLabel: f.cell.Cell, RoleLabel: RoleAssignment}},
		Spec:       Spec{Cell: f.cell.Cell, Device: assignment.Device, AssignmentJSON: string(data)}}
	if err := f.fed.cell.Delete(f.ctx, copied.DeepCopy()); ctrlclient.IgnoreNotFound(err) != nil {
		f.t.Fatal(err)
	}
	if err := f.fed.cell.Create(f.ctx, copied); err != nil {
		f.t.Fatal(err)
	}
	if got := f.handoff(copied.Name).CreationTimestamp; !got.Time.Equal(metav1.NewTime(created).Rfc3339Copy().Time) {
		f.t.Fatalf("the copy was created at %s, want %s", got, created)
	}
	return copied.Name
}

// admitted is an assignment of the kind admitted at the given time.
func (f *rig) admitted(kind string, spec any, at time.Time) site.Assignment {
	f.t.Helper()
	assignment := f.wipe(3, "00000000-0000-4000-8000-000000000950")
	assignment.AdmittedAt, assignment.Deadline = at, at.Add(time.Hour)
	if spec == nil {
		return assignment
	}
	inputs, err := json.Marshal(spec)
	if err != nil {
		f.t.Fatal(err)
	}
	digest, err := custody.SpecDigest(spec)
	if err != nil {
		f.t.Fatal(err)
	}
	assignment.Operation = ops.OperationReference{Kind: kind, Name: "alloc-example-1"}
	assignment.Inputs, assignment.InputDigest = inputs, digest
	return assignment
}

func resultAt(t *testing.T, process *SiteReconciler, assignment site.Assignment) custody.SiteResult {
	t.Helper()
	if err := process.work(context.Background(), assignment); err != nil {
		t.Fatal(err)
	}
	result, found, err := process.Runner.Results.Get(assignment.Device, assignment.Operation, assignment.Fence)
	if err != nil || !found {
		t.Fatalf("no result: %v", err)
	}
	return result
}

func requireUnknown(t *testing.T, result custody.SiteResult, reason string) {
	t.Helper()
	status := ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, Admission: &ops.OperationAdmission{Fence: result.Fence}}
	if result.Phase != ops.PhaseFailed || result.Reason != reason || !custody.MayHaveRun(status) || !custody.Unproven(status) {
		t.Fatalf("result = %+v, want Failed %s with an unknown outcome", result, reason)
	}
}

// TestALostRecordRunsNothingAgain: one site process ran the operation, the
// cell's copy of its handoff was then deleted and created again, and the next
// process finds no record. It neither runs nor recovers the operation, and
// writes no record.
func TestALostRecordRunsNothingAgain(t *testing.T) {
	envelope := ops.OperationEnvelope{Creator: ops.Creator{Username: "provider", UID: "u"}, DeviceRef: ops.DeviceReference{Name: "server-example-001"}, Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: "alloc-example"}}}
	for name, operation := range map[string]struct {
		kind site.Kind
		spec any
	}{
		"DeviceInstallation": {simwork.Installation{}, ops.DeviceInstallationSpec{OperationEnvelope: envelope, Image: ops.ImageInput{Name: "example-os", Digest: "sha256:" + keyDigest},
			TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}}},
		"DeviceWipe":           {simwork.Wipe{}, nil},
		"DevicePowerOperation": {simwork.Power{}, ops.DevicePowerOperationSpec{OperationEnvelope: envelope, Action: ops.PowerOn}},
	} {
		t.Run(name, func(t *testing.T) {
			f, now := newFixture(t), time.Now()
			assignment := f.admitted(name, operation.spec, now.Add(-10*time.Minute))
			f.copyCreated(assignment, now.Add(-10*time.Minute))
			kind := &counted{Kind: operation.kind}
			if result := resultAt(t, f.startedAt(now.Add(-time.Hour), name, kind), assignment); result.Phase != ops.PhaseSucceeded {
				t.Fatalf("the first process's result = %+v", result)
			}
			handoff := f.copyCreated(assignment, now)
			result := resultAt(t, f.startedAt(now, name, kind), assignment)
			if kind.runs.Load() != 1 || kind.recovers.Load() != 0 {
				t.Fatalf("%d runs and %d recoveries", kind.runs.Load(), kind.recovers.Load())
			}
			requireUnknown(t, result, site.ReasonStep)
			if f.began(handoff) != nil {
				t.Fatal("the refusal wrote a begun record")
			}
		})
	}
}

// TestWhichFirstDeliveriesRun: a copy with no record runs unless it was
// created long after an admission that is older than the site process. The
// cases where no process ever ran the operation and it is still refused are
// the price of the rule.
func TestWhichFirstDeliveriesRun(t *testing.T) {
	const runs, stale = "", custody.ReasonStale
	for name, test := range map[string]struct {
		copied, started, deadline time.Duration // after the admission
		want                      string
	}{
		"queued while the site rolled out":                           {time.Second, 10 * time.Minute, time.Hour, runs},
		"queued while the site rolled out, past its deadline":        {time.Second, 10 * time.Minute, 9 * time.Minute, stale},
		"admitted since the site started":                            {time.Second, -time.Hour, time.Hour, runs},
		"the federation was slow, and the site restarted":            {firstDelivery, 10 * time.Minute, time.Hour, runs},
		"the cell was offline, and the site kept running":            {10 * time.Minute, -time.Hour, time.Hour, runs},
		"the cell was offline, the site kept running, past it":       {10 * time.Minute, -time.Hour, 9 * time.Minute, stale},
		"the cell was offline, and the site restarted":               {10 * time.Minute, 10 * time.Minute, time.Hour, site.ReasonStep},
		"the cell was offline, the site restarted, past it":          {10 * time.Minute, 10 * time.Minute, 9 * time.Minute, site.ReasonDeadline},
		"the federation was slower than that and the site restarted": {firstDelivery + time.Second, 10 * time.Minute, time.Hour, site.ReasonStep},
		// A cell clock 3 minutes fast makes a queued operation look late.
		"the cell's clock is fast": {3 * time.Minute, 10 * time.Minute, time.Hour, site.ReasonStep},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			admission := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
			assignment := f.admitted("DeviceWipe", nil, admission)
			assignment.Deadline = admission.Add(test.deadline)
			f.copyCreated(assignment, admission.Add(test.copied))
			kind := &counted{Kind: simwork.Wipe{}}
			result := resultAt(t, f.startedAt(admission.Add(test.started), "DeviceWipe", kind), assignment)
			switch test.want {
			case runs:
				if result.Phase != ops.PhaseSucceeded || kind.runs.Load() != 1 {
					t.Fatalf("%d runs, result = %+v", kind.runs.Load(), result)
				}
				return
			case stale:
				if result.Reason != stale {
					t.Fatalf("result = %+v", result)
				}
			default:
				requireUnknown(t, result, test.want)
			}
			if kind.runs.Load() != 0 || kind.recovers.Load() != 0 {
				t.Fatalf("%d runs and %d recoveries", kind.runs.Load(), kind.recovers.Load())
			}
		})
	}
}

// TestAMovedDevicesOperationsStillRun: an operation runs at the cell it was
// admitted at, and one admitted after the move runs at the new cell. Both
// sites restarted since.
func TestAMovedDevicesOperationsStillRun(t *testing.T) {
	hub, now := hubClient(), time.Now()
	for cell, admitted := range map[string]time.Time{cellName: now.Add(-20 * time.Minute), "cell-example-b": now.Add(-10 * time.Minute)} {
		f := newCell(t, hub, cell)
		assignment := f.admitted("DeviceWipe", nil, admitted)
		f.copyCreated(assignment, admitted.Add(time.Second))
		kind := &counted{Kind: simwork.Wipe{}}
		if result := resultAt(t, f.startedAt(now, "DeviceWipe", kind), assignment); result.Phase != ops.PhaseSucceeded || kind.runs.Load() != 1 {
			t.Fatalf("%s: %d runs, result = %+v", cell, kind.runs.Load(), result)
		}
	}
}

// TestAStopWhenTheRunsHandoffWasCreatedAgain: the process that runs a session
// stops it from its own journal. A process that started since cannot tell
// whether the session sent anything, so its stop does not end Stopped.
func TestAStopWhenTheRunsHandoffWasCreatedAgain(t *testing.T) {
	f, now := newFixture(t), time.Now()
	run := f.admitted("DeviceWipe", nil, now.Add(-10*time.Minute))
	f.copyCreated(run, run.AdmittedAt)
	kind := &serving{sent: make(chan struct{})}
	first := f.startedAt(now.Add(-time.Hour), "DeviceWipe", kind)
	ended := make(chan error, 1)
	go func() { ended <- first.work(context.Background(), run) }()
	<-kind.sent
	f.copyCreated(run, now)
	stop := run
	stop.Fence, stop.Stop = 4, &site.StopAssignment{RunFence: run.Fence}
	f.copyCreated(stop, now)

	if result := resultAt(t, first, stop); result.Phase != ops.PhaseSucceeded || result.Reason != custody.ReasonStopped || kind.observed.Load() != 1 {
		t.Fatalf("the running process's stop = %+v", result)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	next := &serving{sent: make(chan struct{})}
	requireUnknown(t, resultAt(t, f.startedAt(now, "DeviceWipe", next), stop), site.ReasonStep)
	if next.starts.Load() != 0 || next.observed.Load() != 0 {
		t.Fatal("the stop reached the server")
	}
}
