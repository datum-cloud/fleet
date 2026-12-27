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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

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
}

// ErrActivityRefused means the coordinator dropped a progress report: it is
// for no running operation, from the wrong site, stale, a duplicate, or
// malformed. Nothing changed.
var ErrActivityRefused = errors.New("custody: the progress report was dropped")

// maxStepLength bounds a step name.
const maxStepLength = 64

// AcceptActivity copies a site's progress report to the running operation's
// status. site is the site the report came from. The report must be for
// custody's active operation at its current fence, from the site it was
// admitted at, name a step its kind declares, and carry a higher sequence
// than the report the status holds from the same fence. The report the status already holds
// changes nothing and returns nil. Any other report changes nothing and
// returns ErrActivityRefused. A report with a new step records an Event on
// the operation and its Device before the status is written.
//
// Custody is read and never written: progress cannot change the phase, the
// fence, a release gate or any proof custody keeps.
func (c *Coordinator) AcceptActivity(ctx context.Context, site string, activity SiteActivity) error {
	state := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: activity.Device}, state); apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: the Device has no custody", ErrActivityRefused)
	} else if err != nil {
		return err
	}
	active := state.Spec.ActiveOperation
	switch {
	case active == nil || active.OperationReference != activity.Operation || active.CurrentFence() != activity.Fence:
		return fmt.Errorf("%w: it is not for the running operation", ErrActivityRefused)
	case active.Site != "" && active.Site != site:
		return fmt.Errorf("%w: it comes from site %s, not the site the operation runs at", ErrActivityRefused, site)
	}
	operation, kind, err := c.get(ctx, active.OperationReference, active.Fence)
	if err != nil {
		return err
	}
	if operation == nil || operation.OperationStatus().Phase.Ended() || !operation.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("%w: the operation is gone or has ended", ErrActivityRefused)
	}
	progress, err := validActivity(kind, activity)
	if err != nil {
		return err
	}
	status := operation.OperationStatus()
	if status.Reason == ReasonStopping && active.Stop == nil {
		return fmt.Errorf("%w: the operation was stopped after custody was read", ErrActivityRefused)
	}
	want := *status
	if !copiedAtFence(status, *active) {
		// The status still describes an earlier fence. Its step has no place
		// in this fence's order, and this fence's step is not shown beside it.
		want = activeStatus(*active)
	}
	held := want.Progress
	if held != nil && held.Series.Equal(&progress.Series) && held.Sequence == progress.Sequence {
		// The report the status holds, read again on a later pass.
		return nil
	}
	if held != nil && !held.Before(*progress) {
		return fmt.Errorf("%w: report %d is not later than %d, the one the status holds", ErrActivityRefused, progress.Sequence, held.Sequence)
	}
	if held == nil || held.Step != progress.Step || !held.StepStartedAt.Equal(&progress.StepStartedAt) {
		c.stepEvent(ctx, operation, state, active.CurrentFence(), progress)
	}
	want.Progress = progress
	_, err = c.writeStatus(ctx, operation, want)
	return err
}

// validActivity checks a report on its own and returns it as status. Times
// are kept to the second, as status stores them. A server's last report
// later than the site's write is set to the write, because the two come
// from different clocks.
func validActivity(kind *Kind, activity SiteActivity) (*ops.OperationProgress, error) {
	reported := activity.ReportedAt.UTC().Truncate(time.Second)
	started := activity.StepStartedAt.UTC().Truncate(time.Second)
	switch {
	case kind == nil || len(activity.Step) > maxStepLength || !slices.Contains(kind.Steps, activity.Step):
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
		Series: metav1.NewTime(activity.Series.UTC().Truncate(time.Second)), Sequence: activity.Sequence}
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
func (c *Coordinator) endEvent(ctx context.Context, operation ops.Operation, state *ops.DeviceCustody, result ops.OperationResult) {
	reason, kind := EventFailed, corev1.EventTypeWarning
	switch result.Phase {
	case ops.PhaseSucceeded:
		reason, kind = EventSucceeded, corev1.EventTypeNormal
	case ops.PhaseCancelled:
		reason = EventCancelled
	}
	message := fmt.Sprintf("%s %s %s", c.gvkOf(operation).Kind, operation.GetName(), strings.ToLower(string(result.Phase)))
	if result.Reason != "" {
		message += " (" + result.Reason + ")"
	}
	if result.Message != "" {
		message += ": " + result.Message
	}
	c.events(ctx, operation, state, "end."+strconv.FormatInt(result.Fence, 10), kind, reason, message, result.FinishedAt.Time)
}

// events writes one Event on the operation and one on its Device. Each
// Event's name is derived from the operation, the regarded object and key,
// so a second write of the same Event finds it and changes nothing. An
// Event that cannot be written is logged and does not hold back the caller.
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
		event := &corev1.Event{
			ObjectMeta:          metav1.ObjectMeta{Namespace: operation.GetNamespace(), Name: eventName(gvk.Kind, operation.GetName(), object.Kind, key)},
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

// eventName is a valid object name for one Event: the operation's name, cut
// to fit, and a digest of everything that tells the Event apart.
func eventName(kind, name, regarding, key string) string {
	sum := sha256.Sum256([]byte(kind + "/" + name + "/" + regarding + "/" + key))
	prefix := name
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	return strings.TrimRight(prefix, ".-") + "." + hex.EncodeToString(sum[:])[:16]
}

// stepWords says a step in a sentence.
var stepWords = map[string]string{
	ops.WipeStepResuming:          "a new site process is taking the wipe over",
	ops.WipeStepBMCErasing:        "the BMC is erasing the drives behind a RAID controller",
	ops.WipeStepPoweringOff:       "powering the server off",
	ops.WipeStepArmingBoot:        "arming the network boot",
	ops.WipeStepPoweringOn:        "powering the server on into the installer",
	ops.WipeStepAwaitingInstaller: "waiting for the server to fetch the installer",
	ops.WipeStepInstallerRunning:  "the installer is running",
	ops.WipeStepErasing:           "erasing",
	ops.WipeStepVerifying:         "reading the drives back",
	ops.WipeStepCheckingEvidence:  "checking the server and closing the boot window",
	ops.WipeStepUndoing:           "the wipe failed; closing the boot window and powering the server off",
}

func stepSentence(step string) string {
	if words, ok := stepWords[step]; ok {
		return words
	}
	return step
}
