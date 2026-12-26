package site

import (
	"context"
	"sync"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// HeardEvery is how often a worker's report is written again when only the
// server's last report time moved.
const HeardEvery = time.Minute

// Activity is the step a running assignment is on, as the site keeps it in
// memory. It is progress, never evidence: the coordinator copies it to the
// operation's status only. A site that restarts forgets it.
type Activity struct {
	Step          string
	StepStartedAt time.Time
	StepDeadline  *time.Time
	LastReportAt  *time.Time
	// ReportedAt is when the worker last changed the report.
	ReportedAt time.Time
}

// SiteActivity is the activity as a report for the coordinator. The handoff
// that carries it adds its series and sequence.
func (a Activity) SiteActivity(assignment Assignment) custody.SiteActivity {
	return custody.SiteActivity{Device: deviceName(assignment.Device), Operation: assignment.Operation, Fence: assignment.Fence, Step: a.Step,
		StepStartedAt: a.StepStartedAt, StepDeadline: a.StepDeadline, LastReportAt: a.LastReportAt, ReportedAt: a.ReportedAt}
}

// SameReport reports whether two reports say the same thing, apart from
// when they were written and their place in order. Times compare to the
// second, as status keeps them.
func SameReport(a, b custody.SiteActivity) bool {
	same := func(x, y *time.Time) bool {
		return (x == nil) == (y == nil) && (x == nil || x.Truncate(time.Second).Equal(y.Truncate(time.Second)))
	}
	return a.Device == b.Device && a.Operation == b.Operation && a.Fence == b.Fence && a.Step == b.Step &&
		a.StepStartedAt.Truncate(time.Second).Equal(b.StepStartedAt.Truncate(time.Second)) && same(a.StepDeadline, b.StepDeadline) && same(a.LastReportAt, b.LastReportAt)
}

// activities holds one report per Device: that of its latest assignment,
// since custody runs one operation on a Device at a time. A newer fence's
// report replaces an older one's, so nothing is kept for a superseded run.
type activities struct {
	mu sync.Mutex
	by map[string]heldActivity
}

type heldActivity struct {
	key      string
	fence    int64
	activity Activity
}

// Activity returns the step the site keeps for an assignment.
func (r *Results) Activity(device string, operation ops.OperationReference, fence int64) (Activity, bool) {
	r.activity.mu.Lock()
	defer r.activity.mu.Unlock()
	held, ok := r.activity.by[device]
	if !ok || held.key != activityKey(device, operation, fence) {
		return Activity{}, false
	}
	return held.activity, true
}

// PutActivity stores the step report for an assignment. The runner calls it
// for a running worker. A report for an older fence than the one held is
// dropped, so a worker that raced a newer fence cannot hide its report.
func (r *Results) PutActivity(device string, operation ops.OperationReference, fence int64, activity Activity) {
	r.activity.mu.Lock()
	defer r.activity.mu.Unlock()
	if r.activity.by == nil {
		r.activity.by = map[string]heldActivity{}
	}
	if held, ok := r.activity.by[device]; ok && fence < held.fence {
		return
	}
	r.activity.by[device] = heldActivity{key: activityKey(device, operation, fence), fence: fence, activity: activity}
}

func (r *Results) forgetActivity(device string, operation ops.OperationReference, fence int64) {
	r.activity.mu.Lock()
	defer r.activity.mu.Unlock()
	if held, ok := r.activity.by[device]; ok && held.key == activityKey(device, operation, fence) {
		delete(r.activity.by, device)
	}
}

func activityKey(device string, operation ops.OperationReference, fence int64) string {
	return device + "/" + custody.OperationKey(operation, fence)
}

// StepReporter is a Kind that names the step each of its journaled steps
// begins. A step it does not name leaves the step as it was.
type StepReporter interface {
	ReportedStep(journaled string) (string, bool)
}

// activity is a running assignment's report, kept by its Work.
type activity struct {
	mu        sync.Mutex
	current   Activity
	published time.Time
	heard     *time.Time
	// pending is true when a newer heard time waits for the next write.
	pending bool
	// sticky is a step no journaled step replaces, such as Undoing.
	sticky bool
	report func(Activity)
}

// Report records that the run began a step. deadline is when the step must
// end by, or nil. A step the run is already on changes nothing, unless its
// deadline changes.
func (w *Work) Report(step string, deadline *time.Time) {
	w.report(step, deadline, false)
}

// Undoing records that the run failed and is undoing its work. No
// journaled step replaces it.
func (w *Work) Undoing(step string) {
	w.report(step, nil, true)
}

func (w *Work) report(step string, deadline *time.Time, sticky bool) {
	a := w.activity
	if a == nil || a.report == nil {
		return
	}
	a.mu.Lock()
	if a.current.Step == step && sameTime(a.current.StepDeadline, deadline) {
		a.mu.Unlock()
		return
	}
	now := w.now()
	a.current.Step, a.current.StepStartedAt, a.current.ReportedAt = step, now, now
	a.current.StepDeadline = cloneTime(deadline)
	a.current.LastReportAt = cloneTime(a.heard)
	a.pending = false
	a.sticky = a.sticky || sticky
	a.published = now
	report := a.current
	a.mu.Unlock()
	a.report(report)
}

// stepped reports the step a journaled step begins, if the kind names one.
func (w *Work) stepped(name string) {
	if w.activity == nil || w.reporter == nil {
		return
	}
	step, ok := w.reporter.ReportedStep(name)
	if !ok {
		return
	}
	w.activity.mu.Lock()
	sticky := w.activity.sticky
	w.activity.mu.Unlock()
	if !sticky {
		w.Report(step, nil)
	}
}

// Heard records when the server last reported to the site: a boot file it
// fetched, or a post from its installer. A reading of the server's BMC is
// not one. The report is written again at most once every HeardEvery when
// only this time moves. A time held back by that limit is written by the
// first call after the minute, so callers pass the latest time on each read.
func (w *Work) Heard(at time.Time) {
	a := w.activity
	if a == nil || a.report == nil || at.IsZero() {
		return
	}
	a.mu.Lock()
	if a.heard == nil || at.After(*a.heard) {
		heard := at.UTC()
		a.heard = &heard
		a.pending = true
	}
	now := w.now()
	if !a.pending || a.current.Step == "" || now.Sub(a.published) < HeardEvery {
		a.mu.Unlock()
		return
	}
	a.pending = false
	a.current.LastReportAt, a.current.ReportedAt, a.published = cloneTime(a.heard), now, now
	report := a.current
	a.mu.Unlock()
	a.report(report)
}

func (w *Work) now() time.Time {
	if w.clock != nil {
		return w.clock().UTC()
	}
	return time.Now().UTC()
}

func sameTime(a, b *time.Time) bool {
	return (a == nil) == (b == nil) && (a == nil || a.Equal(*b))
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	out := *t
	return &out
}

// reportActivity stores a run's report and wakes the site, unless a newer
// fence passed the assignment.
func (r *Runner) reportActivity(ctx context.Context, assignment Assignment, activity Activity) {
	if fence, err := r.Store.Current(assignment.Device); err != nil || fence != assignment.Fence {
		return
	}
	if _, final, err := r.Results.Get(assignment.Device, assignment.Operation, assignment.Fence); err != nil || final {
		return
	}
	previous, _ := r.Results.Activity(assignment.Device, assignment.Operation, assignment.Fence)
	r.Results.PutActivity(assignment.Device, assignment.Operation, assignment.Fence, activity)
	if previous.Step != activity.Step {
		attrs := []any{"device", assignment.Device, "kind", assignment.Operation.Kind, "operation", assignment.Operation.Name, "fence", assignment.Fence, "step", activity.Step}
		if previous.Step != "" {
			attrs = append(attrs, "previous", previous.Step)
		}
		if activity.StepDeadline != nil {
			attrs = append(attrs, "stepDeadline", activity.StepDeadline.UTC().Format(time.RFC3339))
		}
		r.logger().InfoContext(ctx, "site operation step", attrs...)
	}
	if r.Progressed != nil {
		r.Progressed(assignment)
	}
}
