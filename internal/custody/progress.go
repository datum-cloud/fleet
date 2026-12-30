package custody

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// SiteActivity is a site's report of the step a running operation is on. It
// is progress, never evidence: the coordinator copies it to the operation's
// status only, and custody never records it.
type SiteActivity struct {
	Device    string                 `json:"device"`
	Operation ops.OperationReference `json:"operation"`
	Fence     int64                  `json:"fence"`
	Step      string                 `json:"step"`
	// StepStartedAt is when the site began the step, and StepDeadline when
	// the step must end by, if it has its own limit.
	StepStartedAt time.Time  `json:"stepStartedAt"`
	StepDeadline  *time.Time `json:"stepDeadline,omitempty"`
	// LastReportAt is when the server last reported to the site.
	LastReportAt *time.Time `json:"lastReportAt,omitempty"`
	// ReportedAt is when the site wrote the report. It is shown only.
	ReportedAt time.Time `json:"reportedAt"`
	// Series is when the handoff was created, and Sequence the report's
	// number on it. A later series, or the same series and a higher number,
	// replaces a report.
	Series   time.Time `json:"series"`
	Sequence int64     `json:"sequence"`
	// ServerSilent says the server reports nothing in this step although the
	// kind's step list expects it to, as under a delivery method whose
	// installer posts nothing. The step then does not stall.
	ServerSilent bool `json:"serverSilent,omitempty"`
	// Steps is every step this site process began for the run, with each
	// start, oldest first, under ops.MaxOperationSteps. It keeps a step
	// that began and ended between two coordinator reads.
	Steps []SiteStep `json:"steps,omitempty"`
	// Drives is each planned drive's erase, for a wipe.
	Drives []SiteDrive `json:"drives,omitempty"`
}

// SiteStep is one step a site process began for a run.
type SiteStep struct {
	Step      string    `json:"step"`
	StartedAt time.Time `json:"startedAt"`
}

// SiteDrive is one planned drive's erase as the site read it, keyed by the
// plan's name.
type SiteDrive struct {
	Name            string              `json:"name"`
	State           ops.DriveEraseState `json:"state"`
	Method          ops.CleaningMethod  `json:"method,omitempty"`
	ErasedPercent   int32               `json:"erasedPercent"`
	VerifiedPercent int32               `json:"verifiedPercent"`
	StartedAt       *time.Time          `json:"startedAt,omitempty"`
	CompletedAt     *time.Time          `json:"completedAt,omitempty"`
}

// SiteSteps is a run's final step list, which the site writes with its
// result.
type SiteSteps struct {
	Device    string                 `json:"device"`
	Operation ops.OperationReference `json:"operation"`
	Fence     int64                  `json:"fence"`
	Steps     []SiteStep             `json:"steps,omitempty"`
}

// ErrActivityRefused means the coordinator dropped a progress report: it is
// for no running operation, from the wrong site, stale, a duplicate, or
// malformed. Nothing changed.
var ErrActivityRefused = errors.New("custody: the progress report was dropped")

// maxStepLength bounds a step name.
const maxStepLength = 64

var (
	mergedSteps = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fleet_custody_step_entries_merged_total",
		Help: "Entries the coordinator added to an operation's kept step record, by kind.",
	}, []string{"kind"})
	droppedDrives = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fleet_custody_drive_entries_dropped_total",
		Help: "Drive erase entries the coordinator dropped from a wipe's progress report, by kind: an unplanned drive, an unknown state, or a state that went back within one fence.",
	}, []string{"kind"})
)

func init() {
	metrics.Registry.MustRegister(mergedSteps, droppedDrives)
}

// running is custody's active operation, read for a progress report or a
// step list, after the checks every one of them passes: it is the report's
// operation at the fence it names, from the site it was admitted at, and
// still runs.
func (c *Coordinator) running(ctx context.Context, site, device string, reference ops.OperationReference, fence int64) (*ops.DeviceCustody, ops.Operation, *Kind, error) {
	state := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: device}, state); apierrors.IsNotFound(err) {
		return nil, nil, nil, fmt.Errorf("%w: the Device has no custody", ErrActivityRefused)
	} else if err != nil {
		return nil, nil, nil, err
	}
	active := state.Spec.ActiveOperation
	switch {
	case active == nil || active.OperationReference != reference || active.CurrentFence() != fence:
		return nil, nil, nil, fmt.Errorf("%w: it is not for the running operation", ErrActivityRefused)
	case active.Site != "" && active.Site != site:
		return nil, nil, nil, fmt.Errorf("%w: it comes from site %s, not the site the operation runs at", ErrActivityRefused, site)
	}
	operation, kind, err := c.get(ctx, active.OperationReference, active.Fence)
	if err != nil {
		return nil, nil, nil, err
	}
	if operation == nil || operation.OperationStatus().Phase.Ended() || !operation.GetDeletionTimestamp().IsZero() {
		return nil, nil, nil, fmt.Errorf("%w: the operation is gone or has ended", ErrActivityRefused)
	}
	if len(kind.Steps) == 0 {
		return nil, nil, nil, fmt.Errorf("%w: %s reports no steps", ErrActivityRefused, kind.GVK.Kind)
	}
	if status := operation.OperationStatus(); status.Reason == ReasonStopping && active.Stop == nil {
		return nil, nil, nil, fmt.Errorf("%w: the operation was stopped after custody was read", ErrActivityRefused)
	}
	return state, operation, kind, nil
}

// runningStatus is the status the operation's next write starts from: its
// own while it copies the active operation at its current fence, and else a
// fresh copy of the active operation that keeps the step record.
func runningStatus(status *ops.OperationStatus, active ops.ActiveOperation) ops.OperationStatus {
	if copiedAtFence(status, active) {
		want := *status
		want.Steps = slices.Clone(status.Steps)
		return want
	}
	// The status still describes an earlier fence. Its step has no place
	// in this fence's order, and this fence's step is not shown beside it.
	want := activeStatus(active)
	want.Steps, want.OmittedSteps = carriedSteps(status, active)
	return want
}

// AcceptActivity copies a site's progress report to the running operation's
// status. site is the site the report came from. The report must be for
// custody's active operation at its current fence, from the site it was
// admitted at, name a step its kind declares, and carry a higher sequence
// than the report the status holds from the same fence. The report the status already holds
// changes nothing and returns nil. Any other report changes nothing and
// returns ErrActivityRefused. A report with a new step records an Event on
// the operation and its Device before the status is written.
//
// The report's step list is merged into the kept step record in the same
// write, and the first report clears the operation's waiting reason.
//
// Custody is read and never written: progress cannot change the phase, the
// fence, a release gate or any proof custody keeps.
func (c *Coordinator) AcceptActivity(ctx context.Context, site string, activity SiteActivity) error {
	state, operation, kind, err := c.running(ctx, site, activity.Device, activity.Operation, activity.Fence)
	if err != nil {
		return err
	}
	active := *state.Spec.ActiveOperation
	progress, err := validActivity(kind, activity)
	if err != nil {
		return err
	}
	steps, err := validSteps(kind, activity.Steps, progress.ReportedAt.Time)
	if err != nil {
		return err
	}
	want := runningStatus(operation.OperationStatus(), active)
	held := want.Progress
	if held != nil && held.Series.Equal(&progress.Series) && held.Sequence == progress.Sequence {
		// The report the status holds, read again on a later pass.
		return nil
	}
	if held != nil && !held.Before(*progress) {
		return fmt.Errorf("%w: report %d is not later than %d, the one the status holds", ErrActivityRefused, progress.Sequence, held.Sequence)
	}
	drives, dropped := validDrives(operation, held, activity.Drives)
	if dropped > 0 {
		droppedDrives.WithLabelValues(kind.GVK.Kind).Add(float64(dropped))
		log.FromContext(ctx).Info("drive entries dropped from a progress report", "kind", kind.GVK.Kind, "operation", operation.GetName(), "fence", activity.Fence, "dropped", dropped)
	}
	progress.Drives = drives
	if held == nil || held.Step != progress.Step || !held.StepStartedAt.Equal(&progress.StepStartedAt) {
		c.stepEvent(ctx, operation, state, active.CurrentFence(), progress)
	}
	want.Progress = progress
	want.Waiting = nil
	// The report's own step is in the record even when the site sent no
	// list, as an older site does.
	steps = append(steps, SiteStep{Step: progress.Step, StartedAt: progress.StepStartedAt.Time})
	var merged int
	want.Steps, want.OmittedSteps, merged = MergeSteps(want.Steps, want.OmittedSteps, steps)
	if _, err := c.writeStatus(ctx, operation, want); err != nil {
		return err
	}
	if merged > 0 {
		mergedSteps.WithLabelValues(kind.GVK.Kind).Add(float64(merged))
	}
	return nil
}

// AcceptSteps merges a run's final step list, which the site writes with its
// result, into the running operation's kept step record. It takes the same
// checks a progress report does, and returns ErrActivityRefused for a list
// that fails them. The delivery pass calls it before it hands the result to
// AcceptResult, so the result's write closes the merged record. Once the
// operation ended, its status is final and the list is dropped. A write that
// conflicts returns its error, so the pass holds the result and reads the
// list again: the result's write would otherwise close a record that lacks
// it.
func (c *Coordinator) AcceptSteps(ctx context.Context, site string, list SiteSteps) error {
	if len(list.Steps) == 0 {
		return nil
	}
	state, operation, kind, err := c.running(ctx, site, list.Device, list.Operation, list.Fence)
	if err != nil {
		return err
	}
	steps, err := validSteps(kind, list.Steps, c.now())
	if err != nil {
		return err
	}
	want := runningStatus(operation.OperationStatus(), *state.Spec.ActiveOperation)
	var merged int
	want.Steps, want.OmittedSteps, merged = MergeSteps(want.Steps, want.OmittedSteps, steps)
	if merged == 0 {
		return nil
	}
	want.Message = BoundMessage(want.Message)
	*operation.OperationStatus() = want
	if err := c.Client.Status().Update(ctx, operation); err != nil {
		return err
	}
	mergedSteps.WithLabelValues(kind.GVK.Kind).Add(float64(merged))
	return nil
}

// validActivity checks a report on its own and returns it as status. Times
// are kept to the second, as status stores them. A server's last report
// later than the site's write is set to the write, because the two come
// from different clocks.
func validActivity(kind *Kind, activity SiteActivity) (*ops.OperationProgress, error) {
	reported := activity.ReportedAt.UTC().Truncate(time.Second)
	started := activity.StepStartedAt.UTC().Truncate(time.Second)
	declared, ok := kind.Step(activity.Step)
	switch {
	case !ok || len(activity.Step) > maxStepLength:
		return nil, fmt.Errorf("%w: step %q is not one its kind reports", ErrActivityRefused, activity.Step)
	case activity.Sequence < 1:
		return nil, fmt.Errorf("%w: it has no sequence", ErrActivityRefused)
	case activity.ReportedAt.IsZero() || activity.StepStartedAt.IsZero() || activity.Series.IsZero():
		return nil, fmt.Errorf("%w: it has no report or step time", ErrActivityRefused)
	}
	if started.After(reported) {
		started = reported
	}
	progress := &ops.OperationProgress{Step: activity.Step, StepStartedAt: metav1.NewTime(started), ReportedAt: metav1.NewTime(reported),
		Series: metav1.NewTime(activity.Series.UTC().Truncate(time.Second)), Sequence: activity.Sequence,
		ReportExpected: declared.ReportExpected && !activity.ServerSilent, OverdueMessage: declared.OverdueMessage}
	if progress.ReportExpected {
		progress.StalledMessage = declared.StalledMessage
	}
	if activity.StepDeadline != nil {
		deadline := metav1.NewTime(activity.StepDeadline.UTC().Truncate(time.Second))
		progress.StepDeadline = &deadline
	}
	if activity.LastReportAt != nil {
		last := activity.LastReportAt.UTC().Truncate(time.Second)
		if last.After(reported) {
			last = reported
		}
		at := metav1.NewTime(last)
		progress.LastReportAt = &at
	}
	return progress, nil
}

// validSteps checks a site's step list: every step is one the kind declares
// and has a start, no later than written, the site's write time. A list
// longer than the record's bound is refused, since a site keeps it under
// the bound.
func validSteps(kind *Kind, steps []SiteStep, written time.Time) ([]SiteStep, error) {
	if len(steps) > ops.MaxOperationSteps {
		return nil, fmt.Errorf("%w: the step list holds %d entries, more than %d", ErrActivityRefused, len(steps), ops.MaxOperationSteps)
	}
	out := make([]SiteStep, 0, len(steps)+1)
	written = written.UTC().Truncate(time.Second)
	for _, step := range steps {
		if _, ok := kind.Step(step.Step); !ok || step.StartedAt.IsZero() {
			return nil, fmt.Errorf("%w: the step list names %q, which its kind does not report, or a step with no start", ErrActivityRefused, step.Step)
		}
		started := step.StartedAt.UTC().Truncate(time.Second)
		if started.After(written) {
			started = written
		}
		out = append(out, SiteStep{Step: step.Step, StartedAt: started})
	}
	return out, nil
}

// validDrives returns a wipe's drive entries as status, and how many it
// dropped: an entry for a drive the plan does not name, one in an unknown
// state, a repeat, and one whose state goes back from the one the status
// holds at this fence, which keeps the held entry. A drive's start and
// completion, once held, are kept, and so is a held drive the report leaves
// out, such as one from a site process that took the run over.
func validDrives(operation ops.Operation, held *ops.OperationProgress, drives []SiteDrive) ([]ops.DriveProgress, int) {
	wipe, ok := operation.(*ops.DeviceWipe)
	if !ok {
		return nil, len(drives)
	}
	planned := map[string]bool{}
	for _, drive := range wipe.Spec.Drives {
		planned[drive.Name] = true
	}
	before := map[string]ops.DriveProgress{}
	if held != nil {
		for _, drive := range held.Drives {
			before[drive.Name] = drive
		}
	}
	var out []ops.DriveProgress
	seen := map[string]bool{}
	dropped := 0
	for _, drive := range drives {
		if !planned[drive.Name] || drive.State.Rank() < 0 || seen[drive.Name] || len(out) == ops.MaxProgressDrives {
			dropped++
			continue
		}
		seen[drive.Name] = true
		entry := ops.DriveProgress{Name: drive.Name, State: drive.State, Method: drive.Method,
			ErasedPercent: percent(drive.ErasedPercent), VerifiedPercent: percent(drive.VerifiedPercent),
			StartedAt: secondOf(drive.StartedAt), CompletedAt: secondOf(drive.CompletedAt)}
		if last, ok := before[drive.Name]; ok {
			if entry.State.Rank() < last.State.Rank() {
				dropped++
				out = append(out, last)
				continue
			}
			if last.StartedAt != nil {
				entry.StartedAt = last.StartedAt
			}
			if last.CompletedAt != nil {
				entry.CompletedAt = last.CompletedAt
			}
		}
		if entry.State != ops.DriveComplete {
			entry.CompletedAt = nil
		}
		if entry.State == ops.DriveWaiting {
			entry.StartedAt = nil
		}
		out = append(out, entry)
	}
	if held != nil {
		for _, drive := range held.Drives {
			if !seen[drive.Name] && planned[drive.Name] && len(out) < ops.MaxProgressDrives {
				seen[drive.Name] = true
				out = append(out, drive)
			}
		}
	}
	return out, dropped
}

func percent(value int32) int32 {
	return min(max(value, 0), 100)
}

func secondOf(at *time.Time) *metav1.Time {
	if at == nil || at.IsZero() {
		return nil
	}
	second := metav1.NewTime(at.UTC().Truncate(time.Second))
	return &second
}

// MergeSteps adds the entries of steps the record lacks, and returns the
// record, its count of omitted entries and how many entries it added. An
// entry is identified by its step and its start, so a list read again adds
// nothing. Entries keep their start order; one that starts in the same
// second as a held entry goes after it.
//
// Each entry before the last ends when the next begins: Done, or Failed when
// the next is Undoing. An entry already closed Unknown, Cancelled or Skipped
// keeps its end. The last entry runs, unless it was closed Unknown when the
// operation was admitted again. The record keeps its first entry and the
// latest ones, up to ops.MaxOperationSteps, and counts the rest as omitted;
// an incoming entry that falls among the omitted ones is not added again.
func MergeSteps(record []ops.OperationStep, omitted int32, steps []SiteStep) ([]ops.OperationStep, int32, int) {
	record = slices.Clone(record)
	added := 0
	for _, step := range steps {
		started := metav1.NewTime(step.StartedAt.UTC().Truncate(time.Second))
		if slices.ContainsFunc(record, func(entry ops.OperationStep) bool {
			return entry.Step == step.Step && entry.StartedAt.Time.Equal(started.Time)
		}) {
			continue
		}
		if omitted > 0 && len(record) > 1 && started.Before(&record[1].StartedAt) {
			continue
		}
		index := len(record)
		for index > 0 && started.Before(&record[index-1].StartedAt) {
			index--
		}
		record = slices.Insert(record, index, ops.OperationStep{Step: step.Step, StartedAt: started, State: ops.StepRunning})
		added++
	}
	if added == 0 {
		return record, omitted, 0
	}
	for index := range record {
		entry := &record[index]
		switch entry.State {
		case ops.StepUnknown, ops.StepCancelled, ops.StepSkipped:
			continue
		}
		if index == len(record)-1 {
			entry.State, entry.EndedAt = ops.StepRunning, nil
			continue
		}
		next := record[index+1]
		ended := next.StartedAt
		entry.EndedAt, entry.State = &ended, ops.StepDone
		if next.Step == ops.StepUndoing {
			entry.State = ops.StepFailed
		}
	}
	if over := len(record) - ops.MaxOperationSteps; over > 0 {
		record = slices.Delete(record, 1, 1+over)
		omitted += int32(over)
	}
	return record, omitted, added
}

// CloseSteps ends the record's open entry at at, in state: the write that
// ends the operation, or that copies a new admission, closes it.
func CloseSteps(record []ops.OperationStep, state ops.StepState, at metav1.Time) []ops.OperationStep {
	if len(record) == 0 || record[len(record)-1].State != ops.StepRunning {
		return record
	}
	record = slices.Clone(record)
	last := &record[len(record)-1]
	ended := metav1.NewTime(at.UTC().Truncate(time.Second))
	if ended.Before(&last.StartedAt) {
		ended = last.StartedAt
	}
	last.EndedAt, last.State = &ended, state
	return record
}

// carriedSteps is the record a running status keeps when it is copied from
// custody again: as it is at the same admission, and with its open entry
// closed Unknown at a new admission, since nobody saw that step end.
func carriedSteps(status *ops.OperationStatus, active ops.ActiveOperation) ([]ops.OperationStep, int32) {
	if status.Fence == active.Fence || len(status.Steps) == 0 {
		return slices.Clone(status.Steps), status.OmittedSteps
	}
	return CloseSteps(status.Steps, ops.StepUnknown, active.AdmittedAt), status.OmittedSteps
}

// endedStepState is how a result leaves the record's open entry: Done on a
// success, Cancelled on a cancel, Failed on a failure the site reported, and
// Unknown on a failure without a site result, such as the deadline, or one
// whose result the coordinator could not accept.
func endedStepState(result ops.OperationResult) ops.StepState {
	switch {
	case result.Phase == ops.PhaseSucceeded:
		return ops.StepDone
	case result.Phase == ops.PhaseCancelled:
		return ops.StepCancelled
	case result.Reason == ReasonDeadlineExceeded, result.Reason == ReasonInvalidEvidence:
		return ops.StepUnknown
	}
	return ops.StepFailed
}

// EventReporter is the component the coordinator's Events name.
const EventReporter = "fleet.datumapis.com/coordinator"

// Event reasons the coordinator records on an operation and its Device. A
// step Event's reason is the step itself.
const (
	EventSucceeded = "Succeeded"
	EventFailed    = "Failed"
	EventCancelled = "Cancelled"
)

// defaultEventTimeout is how long the Events of one delivery pass may take
// together, or of one change outside a pass. A healthy API server answers a
// create in milliseconds, so two seconds covers a busy one. It is short because
// a pass writes Events before the status they announce, passes start a second
// apart, and an Event is only a best-effort record: losing one costs less than
// late status.
const defaultEventTimeout = 2 * time.Second

type eventBudgetKey struct{}

// eventBudget is the time Events have taken under one context, and whether
// their skip was logged.
type eventBudget struct {
	mu      sync.Mutex
	spent   time.Duration
	skipped bool
}

// WithEventBudget returns a context under which all Events share one time
// limit. A delivery pass takes a new one, so what one pass spent does not
// carry to the next.
func WithEventBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, eventBudgetKey{}, &eventBudget{})
}

// left is how much of limit remains. first is set the first time none does.
func (b *eventBudget) left(limit time.Duration) (remaining time.Duration, first bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if remaining = limit - b.spent; remaining <= 0 {
		first, b.skipped = !b.skipped, true
	}
	return remaining, first
}

func (b *eventBudget) spend(took time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.spent += took
}

// stepEvent records that the operation began a step.
func (c *Coordinator) stepEvent(ctx context.Context, operation ops.Operation, state *ops.DeviceCustody, fence int64, progress *ops.OperationProgress) {
	message := fmt.Sprintf("%s %s: %s", c.gvkOf(operation).Kind, operation.GetName(), stepSentence(progress.Step))
	if progress.StepDeadline != nil {
		message += ", due by " + progress.StepDeadline.UTC().Format(time.RFC3339)
	}
	c.events(ctx, operation, state, "step."+progress.Step+"."+strconv.FormatInt(fence, 10)+"."+strconv.FormatInt(progress.StepStartedAt.Unix(), 10), corev1.EventTypeNormal, progress.Step, message, progress.StepStartedAt.Time)
}

// endEvent records how the operation ended.
//
// A kind with an outcome names the outcome's result as the reason, with the
// cause's staff words and the next step: Normal for Succeeded and Warning
// otherwise. The Event is written before the status, and is best-effort.
func (c *Coordinator) endEvent(ctx context.Context, operation ops.Operation, state *ops.DeviceCustody, result ops.OperationResult) {
	c.endEventAt(ctx, operation, state, "end."+strconv.FormatInt(result.Fence, 10), result.Phase, result.Reason, result.Message, result.Outcome, result.FinishedAt.Time)
}

// unadmittedEvent records how an operation that custody never ran ended:
// refused, cancelled or withdrawn. Only a kind with an outcome records one.
func (c *Coordinator) unadmittedEvent(ctx context.Context, operation ops.Operation, state *ops.DeviceCustody, status ops.OperationStatus) {
	if status.Outcome == nil {
		return
	}
	var at time.Time
	if status.FinishedAt != nil {
		at = status.FinishedAt.Time
	}
	c.endEventAt(ctx, operation, state, "end.unadmitted", status.Phase, status.Reason, status.Message, status.Outcome, at)
}

func (c *Coordinator) endEventAt(ctx context.Context, operation ops.Operation, state *ops.DeviceCustody, key string, phase ops.Phase, why, said string, outcome *ops.Outcome, at time.Time) {
	kind := c.gvkOf(operation).Kind
	if outcome != nil {
		eventType := corev1.EventTypeWarning
		if outcome.Result == ops.ResultSucceeded {
			eventType = corev1.EventTypeNormal
		}
		c.events(ctx, operation, state, key, eventType, string(outcome.Result), endWords(kind, operation.GetName(), outcome), at)
		return
	}
	reason, eventType := EventFailed, corev1.EventTypeWarning
	switch phase {
	case ops.PhaseSucceeded:
		reason, eventType = EventSucceeded, corev1.EventTypeNormal
	case ops.PhaseCancelled:
		reason = EventCancelled
	}
	message := fmt.Sprintf("%s %s %s", kind, operation.GetName(), strings.ToLower(string(phase)))
	if why != "" {
		message += " (" + why + ")"
	}
	if said != "" {
		message += ": " + said
	}
	c.events(ctx, operation, state, key, eventType, reason, message, at)
}

// events writes one Event on the operation and one on its Device. Each
// Event's name and UID are derived from the operation, the regarded object
// and key. The name is read first through the coordinator's client, which
// reads past any cache, because Milo's Events API does not refuse a second
// Event of one name: a retried pass or a restarted coordinator finds the
// Event and records none. A create that finds the name taken is done too.
// An Event that cannot be read or written is logged and does not hold back
// the caller; one whose read fails is skipped, since it may exist.
// All Events under one WithEventBudget share defaultEventTimeout. Once it is
// spent, the rest are skipped, which is logged once.
func (c *Coordinator) events(ctx context.Context, operation ops.Operation, state *ops.DeviceCustody, key, eventType, reason, message string, at time.Time) {
	gvk := c.gvkOf(operation)
	regarding := []corev1.ObjectReference{{APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind, Namespace: operation.GetNamespace(), Name: operation.GetName(), UID: operation.GetUID()}}
	device := corev1.ObjectReference{APIVersion: ops.GroupVersion.String(), Kind: "Device", Namespace: operation.GetNamespace(), Name: operation.Envelope().DeviceRef.Name}
	if state != nil {
		device.UID = types.UID(state.Labels[ops.LabelDeviceUID])
	}
	regarding = append(regarding, device)
	message = BoundMessage(message)
	if at.IsZero() {
		at = c.now()
	}
	limit := c.eventTimeout
	if limit == 0 {
		limit = defaultEventTimeout
	}
	budget, ok := ctx.Value(eventBudgetKey{}).(*eventBudget)
	if !ok {
		budget = &eventBudget{}
	}
	remaining, first := budget.left(limit)
	if remaining <= 0 {
		if first {
			log.FromContext(ctx).Info("Events took too long; the rest of this pass records none", "limit", limit.String(), "kind", gvk.Kind, "operation", operation.GetName(), "reason", reason)
		}
		return
	}
	began := time.Now()
	defer func() { budget.spend(time.Since(began)) }()
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	for _, object := range regarding {
		if ctx.Err() != nil {
			// The budget ran out on the Event before; this one is skipped
			// with it, and the next change logs the skip.
			return
		}
		name, uid := eventIdentity(gvk.Kind, operation.GetName(), object.Kind, key)
		err := c.Client.Get(ctx, client.ObjectKey{Namespace: operation.GetNamespace(), Name: name}, &corev1.Event{})
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("the operation's Event could not be read, so it is not recorded", "kind", gvk.Kind, "operation", operation.GetName(), "regarding", object.Kind, "reason", reason, "error", err.Error())
			continue
		}
		event := &corev1.Event{
			ObjectMeta:          metav1.ObjectMeta{Namespace: operation.GetNamespace(), Name: name, UID: uid},
			InvolvedObject:      object,
			Reason:              reason,
			Message:             message,
			Type:                eventType,
			Source:              corev1.EventSource{Component: EventReporter},
			ReportingController: EventReporter,
			ReportingInstance:   EventReporter,
			FirstTimestamp:      metav1.NewTime(at),
			LastTimestamp:       metav1.NewTime(at),
			Count:               1,
		}
		if err := c.Client.Create(ctx, event); err != nil && !apierrors.IsAlreadyExists(err) {
			log.FromContext(ctx).Info("the operation's Event could not be recorded", "kind", gvk.Kind, "operation", operation.GetName(), "regarding", object.Kind, "reason", reason, "error", err.Error())
		}
	}
}

// gvkOf is the operation's kind as the registry names it: an object read
// with a typed client carries no kind.
func (c *Coordinator) gvkOf(operation ops.Operation) schema.GroupVersionKind {
	if gvk := operation.GetObjectKind().GroupVersionKind(); gvk.Kind != "" {
		return gvk
	}
	for _, kind := range c.Registry.Kinds() {
		if reflect.TypeOf(kind.New()) == reflect.TypeOf(operation) {
			return kind.GVK
		}
	}
	return schema.GroupVersionKind{}
}

// eventIdentity is one Event's object name and UID. The name is the
// operation's name, cut to fit, and a digest of everything that tells the
// Event apart. The UID is a UUID made from the same digest, so a store that
// keeps a client-set UID drops a copy written again.
func eventIdentity(kind, name, regarding, key string) (string, types.UID) {
	sum := sha256.Sum256([]byte(kind + "/" + name + "/" + regarding + "/" + key))
	prefix := name
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	uuid := sum
	uuid[6] = uuid[6]&0x0f | 0x50
	uuid[8] = uuid[8]&0x3f | 0x80
	return strings.TrimRight(prefix, ".-") + "." + hex.EncodeToString(sum[:])[:16],
		types.UID(fmt.Sprintf("%x-%x-%x-%x-%x", uuid[0:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:16]))
}

// stepWords says a step in a sentence.
var stepWords = map[string]string{
	ops.StepResuming:          "a new site process is taking the run over",
	ops.StepInspecting:        "reading the server's hardware and firmware",
	ops.StepBMCErasing:        "the BMC is erasing the drives behind a RAID controller",
	ops.StepPoweringOff:       "powering the server off",
	ops.StepArmingBoot:        "arming the boot",
	ops.StepPoweringOn:        "powering the server on into the boot image",
	ops.StepAwaitingInstaller: "waiting for the server to fetch the boot image",
	ops.StepInstallerRunning:  "the installer is running",
	ops.StepErasing:           "erasing",
	ops.StepVerifying:         "reading the drives back",
	ops.StepWritingImage:      "writing the image",
	ops.StepWritingBootData:   "writing the first-boot data",
	ops.StepRestartingToDisk:  "restoring the boot order and starting the server from its disk",
	ops.StepAwaitingFirstBoot: "waiting for the installed OS to report its first boot",
	ops.StepBurningIn:         "running the burn-in",
	ops.StepCheckingEvidence:  "checking the server and closing the boot window",
	ops.StepUndoing:           "the run failed; undoing what it did",
}

func stepSentence(step string) string {
	if words, ok := stepWords[step]; ok {
		return words
	}
	return step
}
