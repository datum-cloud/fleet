package site

import (
	"context"
	"slices"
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
	// ServerSilent says the server reports nothing in this step, although
	// the kind's step list expects it to.
	ServerSilent bool
	// Steps is every step this process began for the run, oldest first:
	// the first and the latest, up to ops.MaxOperationSteps.
	Steps []custody.SiteStep
	// Drives is each planned drive's erase, for a wipe.
	Drives []custody.SiteDrive
}

// SiteActivity is the activity as a report for the coordinator. The handoff
// that carries it adds its series and sequence.
func (a Activity) SiteActivity(assignment Assignment) custody.SiteActivity {
	return custody.SiteActivity{Device: deviceName(assignment.Device), Operation: assignment.Operation, Fence: assignment.Fence, Step: a.Step,
		StepStartedAt: a.StepStartedAt, StepDeadline: a.StepDeadline, LastReportAt: a.LastReportAt, ReportedAt: a.ReportedAt,
		ServerSilent: a.ServerSilent, Steps: slices.Clone(a.Steps), Drives: slices.Clone(a.Drives)}
}

// SiteSteps is the run's step list, as the site writes it with its result.
func (a Activity) SiteSteps(assignment Assignment) custody.SiteSteps {
	return custody.SiteSteps{Device: deviceName(assignment.Device), Operation: assignment.Operation, Fence: assignment.Fence, Steps: slices.Clone(a.Steps)}
}

func (a Activity) clone() Activity {
	a.StepDeadline, a.LastReportAt = cloneTime(a.StepDeadline), cloneTime(a.LastReportAt)
	a.Steps, a.Drives = slices.Clone(a.Steps), slices.Clone(a.Drives)
	return a
}

// SameReport reports whether two reports say the same thing, apart from
// when they were written and their place in order. Times compare to the
// second, as status keeps them.
func SameReport(a, b custody.SiteActivity) bool {
	return a.Device == b.Device && a.Operation == b.Operation && a.Fence == b.Fence && a.Step == b.Step &&
		secondEqual(a.StepStartedAt, b.StepStartedAt) && sameSecond(a.StepDeadline, b.StepDeadline) && sameSecond(a.LastReportAt, b.LastReportAt) &&
		a.ServerSilent == b.ServerSilent && SameSteps(a.Steps, b.Steps) && slices.EqualFunc(a.Drives, b.Drives, sameDrive)
}

// SameSteps reports whether two step lists name the same steps, with the
// same starts to the second.
func SameSteps(a, b []custody.SiteStep) bool {
	return slices.EqualFunc(a, b, func(x, y custody.SiteStep) bool { return x.Step == y.Step && secondEqual(x.StartedAt, y.StartedAt) })
}

func sameDrive(a, b custody.SiteDrive) bool {
	return a.Name == b.Name && a.State == b.State && a.Method == b.Method && a.ErasedPercent == b.ErasedPercent && a.VerifiedPercent == b.VerifiedPercent &&
		sameSecond(a.StartedAt, b.StartedAt) && sameSecond(a.CompletedAt, b.CompletedAt)
}

func secondEqual(a, b time.Time) bool { return a.Truncate(time.Second).Equal(b.Truncate(time.Second)) }

func sameSecond(x, y *time.Time) bool {
	return (x == nil) == (y == nil) && (x == nil || secondEqual(*x, *y))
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
	// reached is the last step the run began before any undo. The result
	// carries it as the step the run stopped at.
	reached string
	report  func(Activity)
}

// Report records that the run began a step. deadline is when the step must
// end by, or nil. A step the run is already on changes nothing, unless its
// deadline changes, which keeps the step's start.
func (w *Work) Report(step string, deadline *time.Time) {
	w.report(step, deadline, false, false)
}

// ReportSilent records that the run began a step in which the server
// reports nothing, although the kind's step list expects reports in it, as
// under a delivery method whose installer posts nothing. The step does not
// stall.
func (w *Work) ReportSilent(step string, deadline *time.Time) {
	w.report(step, deadline, false, true)
}

// Undoing records that the run failed and is undoing its work. No
// journaled step replaces it.
func (w *Work) Undoing(step string) {
	w.report(step, nil, true, false)
}

func (w *Work) report(step string, deadline *time.Time, sticky, silent bool) {
	a := w.activity
	if a == nil || a.report == nil {
		return
	}
	a.mu.Lock()
	if a.current.Step == step && sameTime(a.current.StepDeadline, deadline) && a.current.ServerSilent == silent {
		a.mu.Unlock()
		return
	}
	now := w.now()
	if a.current.Step != step {
		a.current.Step, a.current.StepStartedAt = step, now
		a.current.Steps = appendStep(a.current.Steps, custody.SiteStep{Step: step, StartedAt: now})
	}
	a.current.ReportedAt = now
	a.current.StepDeadline = cloneTime(deadline)
	a.current.ServerSilent = silent
	a.current.LastReportAt = cloneTime(a.heard)
	a.pending = false
	// Resuming is a takeover, not a step of the run's work: the earlier
	// process's steps are what the run reached.
	if !sticky && !a.sticky && step != ops.StepResuming {
		a.reached = step
	}
	a.sticky = a.sticky || sticky
	a.published = now
	report := a.current.clone()
	a.mu.Unlock()
	a.report(report)
}

// appendStep adds a step to the list, which keeps its first entry and the
// latest ones under ops.MaxOperationSteps, as the coordinator's record does.
func appendStep(steps []custody.SiteStep, step custody.SiteStep) []custody.SiteStep {
	steps = append(steps, step)
	if over := len(steps) - ops.MaxOperationSteps; over > 0 {
		steps = slices.Delete(steps, 1, 1+over)
	}
	return steps
}

// reached is the last step the run began before it undid anything, or empty.
func (w *Work) reached() string {
	if w == nil || w.activity == nil {
		return ""
	}
	w.activity.mu.Lock()
	defer w.activity.mu.Unlock()
	return w.activity.reached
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
	w.flush(a)
}

// Drives records each planned drive's erase, as the worker read it in its
// reads of the boot endpoint or the BMC. The report is written at once when
// a drive changes state, and otherwise at most once every HeardEvery, as
// for Heard.
func (w *Work) Drives(drives []custody.SiteDrive) {
	a := w.activity
	if a == nil || a.report == nil {
		return
	}
	a.mu.Lock()
	if slices.EqualFunc(a.current.Drives, drives, sameDrive) {
		// Nothing new: a change held back by the minute is written once it
		// passes.
		w.flush(a)
		return
	}
	changed := len(a.current.Drives) != len(drives) || slices.ContainsFunc(drives, func(drive custody.SiteDrive) bool {
		index := slices.IndexFunc(a.current.Drives, func(held custody.SiteDrive) bool { return held.Name == drive.Name })
		return index < 0 || a.current.Drives[index].State != drive.State
	})
	a.current.Drives = slices.Clone(drives)
	a.pending = true
	if changed {
		a.published = time.Time{}
	}
	w.flush(a)
}

// flush writes a pending report, at most once every HeardEvery. It unlocks
// a.mu.
func (w *Work) flush(a *activity) {
	now := w.now()
	if !a.pending || a.current.Step == "" || now.Sub(a.published) < HeardEvery {
		a.mu.Unlock()
		return
	}
	a.pending = false
	a.current.LastReportAt, a.current.ReportedAt, a.published = cloneTime(a.heard), now, now
	report := a.current.clone()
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
