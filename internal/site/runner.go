package site

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Assignment is the handoff payload: one admitted operation, its fence and
// deadline, the Device snapshot the coordinator captured at admission, and
// the exact inputs. Sealed bootstrap data is never in the assignment: the
// inputs carry its reference and digest, and the payload arrives beside the
// assignment. Public user-data is part of the inputs.
type Assignment struct {
	// Device is "<namespace>/<name>" in the provider project.
	Device      string                 `json:"device"`
	Operation   ops.OperationReference `json:"operation"`
	Fence       int64                  `json:"fence"`
	AdmittedAt  time.Time              `json:"admittedAt"`
	Deadline    time.Time              `json:"deadline"`
	Snapshot    ops.DeviceSnapshot     `json:"snapshot"`
	InputDigest string                 `json:"inputDigest"`
	// Inputs is the operation's spec exactly as admitted. Its SHA-256 is
	// InputDigest.
	Inputs json.RawMessage `json:"inputs"`
	// Stop marks a stop assignment: the coordinator stopped the operation,
	// and Fence is the stop's fence. The site never runs the kind for it.
	// It raises the fence, which stops the run, settles the run's journal
	// and stores the result at Fence.
	Stop *StopAssignment `json:"stop,omitempty"`
}

// StopAssignment is what a stop assignment adds.
type StopAssignment struct {
	// RunFence is the fence the stopped run was admitted at.
	RunFence int64 `json:"runFence"`
}

// Run is the assignment of the run a stop assignment stops: the same
// operation at the fence it was admitted at, exactly as it was delivered.
// For any other assignment it is the assignment itself.
func (a Assignment) Run() Assignment {
	run := a
	if a.Stop != nil {
		run.Fence = a.Stop.RunFence
	}
	run.Stop = nil
	return run
}

// Key names this admission at the site: the journal, results and boot
// records are keyed by it.
func (a Assignment) Key() string { return custody.OperationKey(a.Operation, a.Fence) }

func (a Assignment) Digest() (string, error) {
	data, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Validate checks the payload's shape. It does not check the inputs
// against their digest; the worker does, before anything is sent.
func (a Assignment) Validate() error {
	namespace, name, ok := strings.Cut(a.Device, "/")
	switch {
	case !ok || namespace == "" || name == "" || strings.Contains(name, "/"):
		return errors.New("site: an assignment names one Device as namespace/name")
	case a.Operation.Kind == "" || a.Operation.Name == "":
		return errors.New("site: an assignment names one operation")
	case a.Fence < 1 || a.AdmittedAt.IsZero() || a.Deadline.IsZero() || !a.AdmittedAt.Before(a.Deadline) || a.InputDigest == "":
		return errors.New("site: an assignment carries a fence, its admission time, a later deadline and an input digest")
	case len(a.Inputs) == 0 || len(a.Inputs) > custody.MaxAssignmentInputs:
		return errors.New("site: an assignment carries bounded inputs")
	case a.Snapshot.BMCEndpoint == "" || a.Snapshot.SystemUUID == "" || a.Snapshot.BMCPublicKeySHA256 == "":
		return errors.New("site: an assignment carries the Device snapshot")
	case a.Stop != nil && (a.Stop.RunFence < 1 || a.Stop.RunFence >= a.Fence):
		return errors.New("site: a stop assignment's fence is above the fence of the run it stops")
	}
	return nil
}

// Reasons the site framework reports. They are shared reasons in custody,
// so every kind may report them. A refusal ends the operation Failed.
const (
	ReasonUnsupportedKind   = custody.ReasonUnsupportedKind
	ReasonInputMismatch     = custody.ReasonInputMismatch
	ReasonCredentialMissing = custody.ReasonCredentialMissing
	ReasonPinNotApproved    = custody.ReasonPinNotApproved
	ReasonPublicKeyMismatch = custody.ReasonPublicKeyMismatch
	ReasonNotEnrolled       = custody.ReasonNotEnrolled
	ReasonBMCUnavailable    = custody.ReasonBMCUnavailable
	ReasonWorkerRunning     = custody.ReasonWorkerRunning
	ReasonStale             = custody.ReasonStale
	ReasonSuperseded        = custody.ReasonSuperseded
	ReasonDeadline          = custody.ReasonDeadlineExceeded
	ReasonStep              = custody.ReasonStepFailed
)

// Work is what a kind sees while it runs.
type Work struct {
	Assignment
	// Connection is what the site's Access prepared, such as a
	// *RedfishConnection. A kind asserts the type it supports.
	Connection any
	store      *Store
	holds      Holds
	sent       bool
	payload    *Payload
	leaving    <-chan struct{}
	// progress stores a progress result for the assignment. Only a run of
	// an assignment has one, never a stop.
	progress func(phase ops.Phase, evidence any) error
	// activity is the run's step report, and reporter the kind that names
	// the step each journaled step begins. A stop has neither.
	activity *activity
	reporter StepReporter
	clock    func() time.Time
}

// Leaving is closed once the site process is asked to stop. A Resumer whose
// effect goes on at the server may then return ErrLeft, so the next site
// process takes the run over instead of waiting for this one.
func (w *Work) Leaving() <-chan struct{} { return w.leaving }

// ErrLeft means a Resumer left its run going at the server for the next site
// process. The runner stores no result for it.
var ErrLeft = errors.New("site: the run was left to the next site process")

// ErrNoProgress means a progress result could not be published: the work
// is a stop, or a newer fence passed the assignment.
var ErrNoProgress = errors.New("site: no progress can be published for the assignment")

// Publish stores a progress result for the running assignment, phase
// Dispatched or Verifying, with the kind's typed evidence. It reaches the
// coordinator on the same path as the final result, which replaces it. The
// coordinator records it on the active operation and copies the evidence to
// the operation's status, so a kind can tell the requester something only
// the site knows while it runs, such as where a management session is
// served. The evidence must pass the kind's evidence check, as a final
// result's must.
func (w *Work) Publish(phase ops.Phase, evidence any) error {
	if w.progress == nil {
		return ErrNoProgress
	}
	return w.progress(phase, evidence)
}

// Kind is the site worker contract for one operation kind.
type Kind interface {
	// Check runs after the site's Access has checked the credential, the
	// pin and the identity, and before anything is sent. It may read the
	// server but must not change it.
	Check(ctx context.Context, work *Work) *custody.Refusal
	// Run performs the kind's effects, each through Work.Step, and returns
	// its typed evidence.
	Run(ctx context.Context, work *Work) (any, error)
}

// Switchable is a Kind a site setting can turn off. A Kind that is not one
// always runs.
type Switchable interface {
	// Enabled reports whether the kind runs its assignments, or refuses
	// each before anything is sent.
	Enabled() bool
}

// KindReleaseWipe is the kind a release wipes a server with.
const KindReleaseWipe = "DeviceWipe"

// WipeCapable is a release wipe worker that says what it erases. Its own
// checks refuse exactly what custody.PlanErase refuses for that capability,
// so the manager binds no server whose release the worker would refuse.
type WipeCapable interface {
	WipeCapability() custody.WipeCapability
}

// OverwriteWipe is what a release wipe erases that overwrites each planned
// drive and reads it back, whatever the drive's protocol, as the simulator,
// local VM and virtual media sites do.
var OverwriteWipe = custody.WipeCapability{
	Protocols: []ops.DriveProtocol{ops.ProtocolNVMe, ops.ProtocolSATA, ops.ProtocolSAS},
	Methods:   []ops.CleaningMethod{ops.MethodOverwrite},
	MaxDrives: cleaning.MaxDrives,
}

// CheckErase refuses, with the reason given, a wipe whose planned drives the
// capability cannot erase, by the same check the manager's bind makes.
func CheckErase(capability custody.WipeCapability, drives []ops.PlannedDrive, reason string) *custody.Refusal {
	if _, err := custody.PlanErase(capability, drives); err != nil {
		return &custody.Refusal{Reason: reason, Message: err.Error()}
	}
	return nil
}

// ReleaseWipe returns what the runner's release wipe worker erases: nothing
// when it has none, when its site setting turns it off, or when it does not
// say what it erases. A site reports it, so the manager binds and offers no
// server whose release it could not wipe.
func (r *Runner) ReleaseWipe() custody.WipeCapability {
	worker, ok := r.Kinds[KindReleaseWipe]
	if !ok {
		return custody.WipeCapability{}
	}
	if switchable, ok := worker.(Switchable); ok && !switchable.Enabled() {
		return custody.WipeCapability{}
	}
	capable, ok := worker.(WipeCapable)
	if !ok {
		return custody.WipeCapability{}
	}
	return capable.WipeCapability().Clone()
}

// PublicUserDataCarrier is an installation Kind that can carry an
// installation's public user-data to the installed OS. One that is not would
// ignore the field.
type PublicUserDataCarrier interface {
	// CarriesPublicUserData reports whether the kind runs installs now and
	// carries the data in them.
	CarriesPublicUserData() bool
}

// CarriesPublicUserData reports whether the runner's installation worker says
// it carries public user-data. A worker that does not say, such as the
// simulator's, does not.
func (r *Runner) CarriesPublicUserData() bool {
	carrier, ok := r.Kinds["DeviceInstallation"].(PublicUserDataCarrier)
	return ok && carrier.CarriesPublicUserData()
}

// InputChecker is a Kind that can refuse an assignment from its admitted
// inputs alone. The runner asks it before Access reads a credential.
type InputChecker interface {
	CheckInputs(assignment Assignment) *custody.Refusal
}

// Step is one effect a kind sends to the server.
type Step struct {
	// Name is unique within the operation.
	Name string
	// Payload is the kind's bounded record of the step, journaled before it
	// is sent, such as the send time or the power state before it.
	Payload any
	Send    func(context.Context) error
	// Observe decides, from the server and the journaled payload, whether a
	// step found journaled but not done took effect.
	Observe func(ctx context.Context, payload json.RawMessage) (bool, error)
	// Idempotent marks a step that is safe to send again after a crash,
	// such as powering off before a boot of this phase was requested.
	Idempotent bool
}

// Beginnings is the site's record, kept where it outlives the process, that
// it began an assignment. The runner writes the record before a kind runs,
// which is before the first effect on a server or a boot endpoint, and reads
// it when it finds an assignment its store holds no journal of. An absent
// record then proves that no site process sent anything for the assignment,
// unless Began says that it may have been lost; a record with no journal
// means an earlier process began it and what it did is not known.
type Beginnings interface {
	// Began reports whether a record exists for exactly this assignment: its
	// operation and its fence. A record of another fence or another
	// operation is not one. It reads the record's authoritative copy, never
	// one that may be behind. When there is no record but one may have been
	// lost, it returns an error that wraps ErrRecordInDoubt.
	Began(ctx context.Context, assignment Assignment) (bool, error)
	// Begin writes the record and returns nil only once the write is
	// confirmed. It is safe to call again for the same assignment.
	Begin(ctx context.Context, assignment Assignment) error
}

// ProcessBeginnings keeps the records in the process's memory. It suits a
// site that reaches no real server, such as the simulator, and tests: a
// restart forgets every record, so an assignment delivered again runs from
// its first step. It has no copy of a handoff to compare, so it never returns
// ErrRecordInDoubt.
type ProcessBeginnings struct {
	mu    sync.Mutex
	began map[string]bool
}

func (b *ProcessBeginnings) Began(_ context.Context, assignment Assignment) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.began[assignment.Device+"/"+assignment.Key()], nil
}

func (b *ProcessBeginnings) Begin(ctx context.Context, assignment Assignment) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.began == nil {
		b.began = map[string]bool{}
	}
	b.began[assignment.Device+"/"+assignment.Key()] = true
	return nil
}

// Recoverer is a kind that must not be run a second time once it has begun,
// such as an install that arms a boot override in a server's firmware and
// opens a window at the boot endpoint, or a power command. The site store
// does not outlive the process, so an assignment found with a begun record
// and no journal was begun by an earlier site process that lost its journal.
// The runner then calls Recover in place of Run, with RecoverWithin to
// finish in, whatever the operation's deadline. It also calls Recover for a
// run stopped in this process that starts again after the deadline.
//
// Recover looks for what an earlier process left, undoes what it finds and
// returns the failure to report. It never begins or resumes the operation.
// The outcome it reports is always unknown: with a begun record, nothing
// read from the server now can show that nothing ran. refused, when set, is
// why the framework's checks could not prepare the server's connection;
// Connection is then unset and Recover sends the server nothing.
//
// A kind that is not a Recoverer is written to run again from its first
// step, and does so when it is found begun with no journal.
type Recoverer interface {
	RecoverWithin() time.Duration
	Recover(ctx context.Context, work *Work, refused *custody.Refusal) error
}

// Resumer is a Recoverer whose effect goes on at the server without the site
// process, such as an erase of a server's drives that runs for days. Before
// the deadline, the runner calls Resume in place of Recover for a run an
// earlier site process began and lost its journal of.
//
// Resume finds the run that goes on and follows it to its end. It must prove
// that what it found is this assignment's own run, and it must not begin the
// effect a second time. A run it cannot find or cannot prove is undone and
// reported failed, as Recover does.
//
// A server whose BMC does not answer is asked again, further and further
// apart, for up to ResumeWithin and never past the deadline. The operation
// holds the Device meanwhile, and with it the reset that could bring the BMC
// back. Then, and for any other refusal of the framework's checks, the
// refusal goes to Recover.
type Resumer interface {
	Recoverer
	ResumeWithin() time.Duration
	Resume(ctx context.Context, work *Work) (any, error)
}

// WindowCloser is a kind that serves its run from a window at the site's boot
// endpoint, which outlives the site process and keeps the Device's other
// operations out while it is open.
//
// CloseLeftWindow closes the window an earlier run, in this site process or
// another, may have opened for this assignment, and no other. It has no
// connection and sends the server nothing. It returns what staff should read
// of the window, also when it could not be shown closed.
type WindowCloser interface {
	CloseLeftWindow(ctx context.Context, work *Work) string
}

// Stopper is the site worker of a stoppable kind. For a stop assignment the
// runner never calls Check or Run. Once the run has stopped, it observes each
// step the run journaled and did not mark done, through ObserveStep, and
// stores the result built from what Stopped returns.
//
// A kind that serves until its deadline, such as a management session's
// gateway, returns its evidence with a nil error once DeadlinePassed(ctx)
// reports the deadline, and its result is stored as a success.
type Stopper interface {
	// ObserveStep decides whether a step the stopped run journaled but did
	// not mark done took effect, as Step.Observe does, from the server and
	// the journaled payload. Work.Connection is prepared, and Work is the
	// stop assignment's; Work.Run() is the run's.
	ObserveStep(ctx context.Context, work *Work, step string, payload json.RawMessage) (bool, error)
	// Stopped returns the run's typed evidence from its settled steps, in
	// the order they were journaled. It must not reach the server.
	Stopped(work *Work, steps []SettledStep) (any, error)
}

// SettledStep is one step a stopped run journaled.
type SettledStep struct {
	Name    string
	Payload json.RawMessage
	// At is when the step was journaled, or marked done.
	At time.Time
	// Proven is set for a step journaled done, and for one whose
	// observation showed it took effect.
	Proven bool
}

// DefaultSettleWithin bounds how long a stop assignment waits for the run
// to stop and settles its journal, whatever the operation's deadline.
const DefaultSettleWithin = time.Minute

// Store is the site's store, for a kind's per-operation records.
func (w *Work) Store() *Store { return w.store }

// Journaled reports whether a step of this operation is journaled done.
func (w *Work) Journaled(step string) bool {
	_, done := w.JournaledAt(step)
	return done
}

// JournaledAt returns when a step of this operation was journaled done.
func (w *Work) JournaledAt(step string) (time.Time, bool) {
	journal, err := w.store.Journal(w.Device)
	if err != nil {
		return time.Time{}, false
	}
	for _, entry := range journal {
		if entry.Operation == w.Key() && entry.Step == step && entry.State == StepDone {
			return entry.At, true
		}
	}
	return time.Time{}, false
}

// Step journals a step, then sends it, then records it done. A step found
// journaled but not done, because an earlier run of the same assignment was
// stopped, is observed instead of sent again, unless it is Idempotent; if the
// observation cannot show it took effect, the step fails. A step below the
// stored fence is refused.
func (w *Work) Step(ctx context.Context, step Step) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	var payload json.RawMessage
	if step.Payload != nil {
		data, err := json.Marshal(step.Payload)
		if err != nil {
			return err
		}
		payload = data
	}
	name := step.Name
	prior, recorded, err := w.store.IntendWithPayload(w.Device, w.Fence, w.Key(), name, payload)
	switch {
	case errors.Is(err, ErrStaleFence):
		return errSuperseded
	case errors.Is(err, ErrStepReplayed) && step.Idempotent:
		w.sent = true
		w.stepped(name)
		if err := step.Send(ctx); err != nil {
			return err
		}
	case errors.Is(err, ErrStepReplayed):
		w.sent = true
		if step.Observe == nil {
			return fmt.Errorf("%w: %s", errStepUnobserved, name)
		}
		done, err := step.Observe(ctx, recorded)
		if err != nil {
			return err
		}
		if !done {
			return fmt.Errorf("%w: %s", errStepUnobserved, name)
		}
	case err != nil:
		return err
	case prior == StepDone:
		return nil
	default:
		w.sent = true
		w.stepped(name)
		// The fence is checked again just before the send, so a newer
		// admission stored after the step was journaled stops it.
		if beforeSend != nil {
			beforeSend()
		}
		if fence, err := w.store.Current(w.Device); err != nil {
			return err
		} else if fence > w.Fence {
			return errSuperseded
		}
		if err := step.Send(ctx); err != nil {
			return err
		}
	}
	if err := w.store.Done(w.Device, w.Fence, w.Key(), name); errors.Is(err, ErrStaleFence) {
		return errSuperseded
	} else if err != nil {
		return err
	}
	return nil
}

// beforeSend runs between journaling a step and re-checking the fence. Only
// tests set it.
var beforeSend func()

var (
	errSuperseded     = errors.New("a newer operation was admitted for the Device")
	errStepUnobserved = errors.New("a journaled step's outcome could not be observed")
)

// Runner runs assignments at one site.
type Runner struct {
	Site    string
	Store   *Store
	Results *Results
	// Access checks that it is safe to reach the Device's server and opens
	// the connection kinds use. Redfish sites use RedfishAccess; the local
	// VM and simulator executors add their own in Increment C.
	Access Access
	Kinds  map[string]Kind
	// Begun is the site's record that it began an assignment. A runner
	// without one runs nothing.
	Begun Beginnings
	Holds Holds
	// Payloads holds delivered bootstrap payloads. A site without it
	// refuses any operation that carries bootstrap data.
	Payloads Payloads
	// InternetSSH is the site's setting that staff tested SSH from the
	// internet to its servers. The runner does not use it; the site reports
	// it.
	InternetSSH bool
	// Poll is how often a worker checks for a newer fence and for the run
	// lock. It defaults to one second.
	Poll time.Duration
	Now  func() time.Time
	// Raised, when set, is called once an assignment's fence is stored for
	// its Device, before the worker waits for the run lock. The site uses
	// it to report the new fence while the worker runs.
	Raised func(Assignment)
	// Progressed, when set, is called once a worker stored a progress
	// result through Work.Publish, so the site reports it while the worker
	// runs.
	Progressed func(Assignment)
	// Logger receives one record for each Failed result the runner stores,
	// with the error the result's message leaves out. It defaults to
	// slog.Default().
	Logger *slog.Logger
	// SettleWithin bounds a stop assignment. It defaults to
	// DefaultSettleWithin.
	SettleWithin time.Duration
	// ResumeRetry is the first wait before a resumed run asks a BMC that did
	// not answer again. Each later wait is twice as long, up to 30 times the
	// first. It defaults to one minute.
	ResumeRetry time.Duration

	leaveOnce, leftOnce sync.Once
	left                chan struct{}
	// waiting, when set, is called each time a worker waits for the run
	// lock. Tests use it to know a copy is waiting.
	waiting func()
	// watchStopped, when set, is called as a worker's fence watcher stops.
	// Tests use it to know the watcher no longer reads the store.
	watchStopped func()
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) leaving() chan struct{} {
	r.leftOnce.Do(func() { r.left = make(chan struct{}) })
	return r.left
}

// Leave tells every running and later run that the site process is asked to
// stop. Only a Resumer acts on it.
func (r *Runner) Leave() {
	left := r.leaving()
	r.leaveOnce.Do(func() { close(left) })
}

func (r *Runner) resumeRetry() time.Duration {
	if r.ResumeRetry > 0 {
		return r.ResumeRetry
	}
	return time.Minute
}

const resumeRetryCap = 30

func unanswered(refusal *custody.Refusal) bool {
	return refusal != nil && (refusal.Reason == ReasonBMCUnavailable || refusal.Reason == ReasonSystemUnanswered)
}

// prepareResume prepares the connection of a resumed run. It asks a BMC that
// does not answer again until within has passed since the first request it did
// not answer, and once more then.
func (r *Runner) prepareResume(ctx context.Context, work *Work, within time.Duration) *custody.Refusal {
	var until time.Time
	for wait := r.resumeRetry(); ; wait = min(2*wait, resumeRetryCap*r.resumeRetry()) {
		refusal := r.prepare(ctx, work, false)
		if !unanswered(refusal) || ctx.Err() != nil {
			return refusal
		}
		if until.IsZero() {
			until = time.Now().Add(within)
		}
		left := time.Until(until)
		if left <= 0 {
			return refusal
		}
		select {
		case <-ctx.Done():
			return refusal
		case <-work.Leaving():
			return refusal
		case <-time.After(min(wait, left)):
		}
	}
}

func (r *Runner) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

func (r *Runner) poll() time.Duration {
	if r.Poll > 0 {
		return r.Poll
	}
	return time.Second
}

func (r *Runner) settleWithin() time.Duration {
	if r.SettleWithin > 0 {
		return r.SettleWithin
	}
	return DefaultSettleWithin
}

// lockUntil is how long an assignment waits for the run lock: until its
// deadline, and a stop assignment for at least SettleWithin, since the run
// it stops may have reached the deadline already.
func (r *Runner) lockUntil(assignment Assignment) time.Time {
	until := assignment.Deadline
	if settle := r.now().Add(r.settleWithin()); assignment.Stop != nil && settle.After(until) {
		until = settle
	}
	return until
}

// acquire raises the fence and waits for the run lock until lockUntil. A
// higher fence cancels the older worker, which releases the lock as it stops.
func (r *Runner) acquire(ctx context.Context, assignment Assignment) (*runLock, error) {
	if err := r.Store.Raise(assignment.Device, assignment.Fence); err != nil {
		return nil, err
	}
	if r.Raised != nil {
		r.Raised(assignment)
	}
	// Nothing below the new fence may run, so no payload below it is read
	// again: a newer operation removes them.
	if r.Payloads != nil {
		if err := r.Payloads.Prune(ctx, assignment.Device); err != nil {
			return nil, err
		}
	}
	if err := r.scrub(assignment.Device, assignment.Fence); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithDeadline(ctx, r.lockUntil(assignment))
	defer cancel()
	for {
		if lock := r.Store.tryRunLock(assignment.Device, assignment.Key()); lock != nil {
			return lock, nil
		}
		if r.waiting != nil {
			r.waiting()
		}
		select {
		case <-ctx.Done():
			return nil, errWorkerRunning
		case <-time.After(r.poll()):
		}
	}
}

var errWorkerRunning = errors.New("an older worker did not stop before the deadline")

// ErrAlreadyRunning means another worker already runs this same assignment.
// No result is stored; that worker reports it.
var ErrAlreadyRunning = errors.New("site: another worker runs this assignment")

// Run executes one assignment and stores its result. It returns
// ErrStaleFence, and stores nothing, for an assignment below the Device's
// stored fence.
func (r *Runner) Run(ctx context.Context, assignment Assignment) (custody.SiteResult, error) {
	result, err := r.run(ctx, assignment)
	// Once a result is stored, or a newer fence passed the assignment, no
	// worker reads the payload again. A worker stopped from outside keeps it
	// for its replacement.
	if err == nil || errors.Is(err, ErrStaleFence) {
		r.dropPayload(ctx, assignment)
	}
	return result, err
}

func (r *Runner) run(ctx context.Context, assignment Assignment) (custody.SiteResult, error) {
	if err := assignment.Validate(); err != nil {
		return custody.SiteResult{}, err
	}
	if r.Begun == nil {
		return custody.SiteResult{}, errors.New("site: a runner needs its record of begun assignments")
	}
	// A redelivered assignment that already has a result returns it.
	if stored, found, err := r.Results.Get(assignment.Device, assignment.Operation, assignment.Fence); err != nil || found {
		return stored, err
	}
	result := custody.SiteResult{Site: r.Site, Device: deviceName(assignment.Device), Operation: assignment.Operation, Fence: assignment.Fence}
	prepared := ""
	// work is the run's, and unbegun is set only once the begun record
	// proved that no site process began the assignment. A record in doubt,
	// or any path that never read it, leaves it false: unsent is a proof,
	// never a default. Neither applies to a stop.
	var work *Work
	unbegun, runStarted := false, r.now()
	finish := func(phase ops.Phase, reason, message string, evidence []byte) (custody.SiteResult, error) {
		message = joinNotes(message, prepared)
		result.Phase, result.Reason, result.Message, result.Evidence = phase, reason, custody.BoundMessage(message), evidence
		if work != nil {
			result.StoppedAt = work.reached()
			result.FinalPower = finalPower(work, runStarted)
			result.Unsent = phase == ops.PhaseFailed && unbegun && reason != ReasonStale && !r.journaled(assignment)
		}
		return r.Results.Put(assignment.Device, result)
	}
	// failWith stores a Failed result and logs it at the site. The stored
	// message never quotes a BMC response or endpoint; cause, the error
	// behind it, goes only to the site's own log.
	failWith := func(reason, message string, cause error, evidence []byte) (custody.SiteResult, error) {
		attrs := []any{"device", assignment.Device, "kind", assignment.Operation.Kind, "operation", assignment.Operation.Name,
			"fence", assignment.Fence, "reason", reason, "message", message}
		if cause != nil {
			attrs = append(attrs, "error", cause.Error())
		}
		r.logger().ErrorContext(ctx, "site operation failed", attrs...)
		// A passed deadline is the coordinator's to name: whatever the
		// step saw last is not why the run ended.
		if reason != custody.ReasonDeadlineExceeded {
			result.Cause = observedCause(cause)
		}
		return finish(ops.PhaseFailed, reason, message, evidence)
	}
	fail := func(reason, message string, cause error) (custody.SiteResult, error) {
		return failWith(reason, message, cause, nil)
	}
	lock, err := r.acquire(ctx, assignment)
	switch {
	case err != nil && ctx.Err() != nil:
		// Stopped from outside while waiting: store nothing.
		return custody.SiteResult{}, context.Cause(ctx)
	case errors.Is(err, ErrStaleFence):
		return custody.SiteResult{}, err
	case errors.Is(err, errWorkerRunning):
		// A worker for this same assignment holds the run lock: it will
		// report the result.
		if r.Store.running(assignment.Device) == assignment.Key() {
			return custody.SiteResult{}, ErrAlreadyRunning
		}
		return fail(ReasonWorkerRunning, err.Error(), err)
	case err != nil:
		return custody.SiteResult{}, err
	}
	defer lock.release()
	// A worker for this same assignment may have stored its result while
	// this one waited for the lock. Return that result; running the kind
	// again could send to the server after the outcome was recorded.
	if stored, found, err := r.Results.Get(assignment.Device, assignment.Operation, assignment.Fence); err != nil || found {
		return stored, err
	}
	if assignment.Stop != nil {
		return r.settle(ctx, assignment, finish, failWith)
	}
	work = &Work{Assignment: assignment, store: r.Store, holds: r.Holds, leaving: r.leaving(), clock: r.Now}
	work.activity = &activity{report: func(report Activity) { r.reportActivity(ctx, assignment, report) }}
	work.reporter, _ = r.Kinds[assignment.Operation.Kind].(StepReporter)
	work.progress = func(phase ops.Phase, evidence any) error {
		if fence, err := r.Store.Current(assignment.Device); err != nil {
			return err
		} else if fence != assignment.Fence {
			return ErrNoProgress
		}
		data, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		progress := result
		progress.Phase, progress.Evidence = phase, data
		if err := r.Results.Progress(assignment.Device, progress); err != nil {
			return err
		}
		if r.Progressed != nil {
			r.Progressed(assignment)
		}
		return nil
	}
	// An earlier run of this same assignment, stopped from outside, may have
	// journaled steps in this process.
	journal, err := r.Store.Journal(assignment.Device)
	if err != nil {
		return custody.SiteResult{}, err
	}
	work.sent = slices.ContainsFunc(journal, func(entry Entry) bool { return entry.Operation == assignment.Key() })
	kind := r.Kinds[assignment.Operation.Kind]
	past := !r.now().Before(assignment.Deadline)
	// With no journal here, the begun record says whether any site process
	// began this assignment. lost is a record with no journal: an earlier
	// process began the assignment and what it did is not known.
	lost := false
	if !work.sent {
		began, err := r.Begun.Began(ctx, assignment)
		switch {
		case err != nil && ctx.Err() != nil:
			return custody.SiteResult{}, context.Cause(ctx)
		case errors.Is(err, ErrRecordInDoubt):
			// An earlier process may have begun it, so it is not run, and
			// Stale would claim too much. It is not recovered either: a
			// recovery can change the server. A window it left is closed,
			// or it would keep the Device's next operation out.
			reason := ReasonStep
			if past {
				reason = ReasonDeadline
			}
			note := closeLeftWindow(ctx, kind, work)
			if ctx.Err() != nil {
				return custody.SiteResult{}, context.Cause(ctx)
			}
			return fail(reason, joinNotes("the operation's begun record may have been lost, so an earlier site process may have run it; this process sent the server nothing and the outcome is unknown", note), err)
		case err != nil:
			// Without the record nothing can be decided. The worker stops
			// with no result and is started again.
			return custody.SiteResult{}, fmt.Errorf("site: the begun record could not be read; nothing was sent: %w", err)
		case !began && past:
			// No site process began it, so nothing ran, and it is too late
			// to begin.
			return fail(ReasonStale, "the operation's deadline passed before any site process began it; nothing was sent", nil)
		}
		lost, unbegun = began, !began
	}
	// A step of this run sets work.sent too.
	earlier := work.sent || lost
	// A kind that must not run twice is recovered, not run, when an earlier
	// process began it, and when a run stopped here starts after the
	// deadline. Any other kind runs again from its first step.
	recoverer, _ := kind.(Recoverer)
	resumer, _ := kind.(Resumer)
	if !lost || past {
		resumer = nil
	}
	if (!lost && !past) || resumer != nil {
		recoverer = nil
	}
	// A stoppable kind's evidence must cover everything its run sent, and
	// what an earlier process sent is lost with its journal, so a stoppable
	// kind is never run again. One that is not a Recoverer ends here, with
	// nothing sent by this process.
	if _, stoppable := kind.(Stopper); stoppable && lost && recoverer == nil {
		return fail(ReasonStep, "an earlier site process began the operation and its journal is lost; the outcome is unknown", nil)
	}
	parent := ctx
	// The worker stops at its deadline exactly, and as soon as a newer fence
	// is stored for the Device. A recovery gets its own bound instead: the
	// deadline may already have passed.
	var cancel context.CancelFunc
	if recoverer != nil {
		ctx, cancel = context.WithTimeout(ctx, recoverer.RecoverWithin())
	} else {
		ctx, cancel = context.WithDeadlineCause(ctx, assignment.Deadline, errDeadline)
	}
	defer cancel()
	ctx, stop := context.WithCancelCause(ctx)
	// Run waits for the watcher before it returns and before the run lock is
	// released, so nothing this worker started touches the store after it.
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		r.watch(ctx, assignment, stop)
	}()
	defer func() {
		stop(nil)
		<-watching
	}()

	if recoverer == nil && past {
		return fail(ReasonDeadline, errDeadline.Error(), nil)
	}
	var refusal *custody.Refusal
	if resumer != nil {
		refusal = r.prepareResume(ctx, work, resumer.ResumeWithin())
		select {
		case <-work.Leaving():
			if unanswered(refusal) {
				return custody.SiteResult{}, ErrLeft
			}
		default:
		}
		if refusal != nil {
			recoverer, work.Connection = resumer, nil
		}
	} else {
		refusal = r.prepare(ctx, work, recoverer == nil && !work.sent && !lost)
	}
	if noted, ok := work.Connection.(interface{ Note() string }); ok {
		prepared = noted.Note()
	}
	if refusal != nil && parent.Err() != nil {
		return custody.SiteResult{}, context.Cause(parent)
	}
	if recoverer != nil {
		err := recoverer.Recover(ctx, work, refusal)
		if parent.Err() != nil {
			return custody.SiteResult{}, context.Cause(parent)
		}
		// A recovery never proves that nothing ran: whatever it returns, a
		// refusal included, is reported as unknown.
		var proven *custody.Refusal
		if err == nil || errors.As(err, &proven) {
			err = &Cause{Message: "an earlier site process began the operation and its recovery could not tell what ran; the outcome is unknown", Err: err, Outcome: ops.CauseInterrupted}
		}
		if observedCause(err) == ops.CauseServerUnreachable {
			err = &Cause{Message: sanitize(err), Err: err, Outcome: ops.CauseUnknown}
		}
		reason, message := outcomeReason(ctx, err), sanitize(err)
		if past && reason == ReasonStep {
			reason, message = ReasonDeadline, errDeadline.Error()+"; "+message
		}
		return fail(reason, message, err)
	}
	if refusal != nil {
		note := ""
		if earlier {
			// This failure ends the operation, so nothing later closes the
			// window the earlier run opened.
			note = closeLeftWindow(ctx, kind, work)
			if parent.Err() != nil {
				return custody.SiteResult{}, context.Cause(parent)
			}
		}
		message := joinNotes(refusal.Message, note)
		if work.sent && unanswered(refusal) {
			// What the earlier run sent is not known to have ended.
			return fail(refusal.Reason, message, &Cause{Message: refusal.Message, Err: refusal.Cause, Outcome: ops.CauseUnknown})
		}
		return fail(refusal.Reason, message, refusal.Cause)
	}
	var evidence any
	if resumer != nil {
		evidence, err = resumer.Resume(ctx, work)
	} else {
		// The record is written and confirmed before the kind runs, so before
		// its first effect. A worker that cannot confirm it sends nothing and
		// stores no result: it is started again.
		if err := r.Begun.Begin(ctx, assignment); err != nil {
			if parent.Err() != nil {
				return custody.SiteResult{}, context.Cause(parent)
			}
			return custody.SiteResult{}, fmt.Errorf("site: the begun record could not be written; nothing was sent: %w", err)
		}
		// A stop of this run then knows its journal is this process's whole
		// record of it.
		r.Store.markBegun(assignment.Device, assignment.Key())
		evidence, err = kind.Run(ctx, work)
	}
	if errors.Is(err, ErrLeft) {
		return custody.SiteResult{}, ErrLeft
	}
	// A worker stopped from outside, such as a Pod being shut down, stores
	// no result.
	if err != nil && parent.Err() != nil {
		return custody.SiteResult{}, context.Cause(parent)
	}
	if err != nil {
		if diagnosed, ok := work.Connection.(interface{ Diagnose(context.Context) string }); ok {
			prepared = joinNotes(prepared, diagnosed.Diagnose(parent))
		}
		// A failure keeps the evidence the kind returned with it, such as
		// the commands a session sent before a refusal ended it.
		var evidence []byte
		var failed *FailedWith
		if errors.As(err, &failed) && failed.Evidence != nil {
			if data, encodeErr := json.Marshal(failed.Evidence); encodeErr == nil {
				evidence = data
			}
		}
		var refusal *custody.Refusal
		if errors.As(err, &refusal) {
			return failWith(refusal.Reason, refusal.Message, err, evidence)
		}
		return failWith(outcomeReason(ctx, err), sanitize(err), err, evidence)
	}
	message := ""
	if noted, ok := evidence.(Noted); ok {
		evidence, message = noted.Evidence, noted.Message
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return fail(ReasonStep, "the evidence could not be encoded", err)
	}
	if custody.BoundMessage(message) != message {
		r.logger().WarnContext(ctx, "site operation note truncated", "device", assignment.Device, "kind", assignment.Operation.Kind,
			"operation", assignment.Operation.Name, "fence", assignment.Fence, "message", message)
	}
	return finish(ops.PhaseSucceeded, "", message, data)
}

// Noted is evidence a kind returns with something staff should read beside
// a success, such as a cleanup that could not be shown done. Message is
// stored as the result's message; it never quotes a BMC response.
type Noted struct {
	Evidence any
	Message  string
}

type FailedWith struct {
	Err      error
	Evidence any
}

func (f *FailedWith) Error() string { return f.Err.Error() }
func (f *FailedWith) Unwrap() error { return f.Err }

var errDeadline = errors.New("the operation's deadline passed")

// DeadlinePassed reports whether ctx ended because the operation's deadline
// passed.
func DeadlinePassed(ctx context.Context) bool { return errors.Is(context.Cause(ctx), errDeadline) }

func outcomeReason(ctx context.Context, err error) string {
	switch cause := context.Cause(ctx); {
	case errors.Is(err, errSuperseded) || errors.Is(cause, errSuperseded):
		return ReasonSuperseded
	case errors.Is(cause, errDeadline):
		return ReasonDeadline
	}
	return ReasonStep
}

// Cause is an error a kind names in fixed words that never quote a BMC
// response or endpoint, so the operation's status can say why its outcome is
// unknown. Err, if any, is the error it names and stays out of the status.
type Cause struct {
	Message string
	Err     error
	// Outcome is the cause the kind observed, from the causes its outcome
	// family declares. It is empty when the kind cannot tell, and the
	// coordinator then places the result by its reason.
	Outcome ops.CauseReason
}

func (c *Cause) Error() string {
	if c.Err == nil {
		return c.Message
	}
	return c.Message + ": " + c.Err.Error()
}

func (c *Cause) Unwrap() error { return c.Err }

// observedCause is the cause the site observed for a failure: the one a
// kind named, ServerUnreachable when the kind named none and a BMC that did
// not answer ended the run, Interrupted when the site could not tell what ran
// or the worker stopped on an error no kind named, and none otherwise, so the
// coordinator places the result by its reason. A site never names a cause
// it did not observe.
func observedCause(err error) ops.CauseReason {
	var cause *Cause
	var refusal *custody.Refusal
	switch {
	case err == nil, errors.As(err, &refusal):
		return ""
	case errors.As(err, &cause) && (cause.Outcome != "" || !redfish.Unanswered(err)):
		return cause.Outcome
	case errors.Is(err, errStepUnobserved), errors.Is(err, ErrRecordInDoubt):
		return ops.CauseInterrupted
	case errors.Is(err, errSuperseded), errors.Is(err, context.DeadlineExceeded), errors.Is(err, errDeadline):
		return ""
	case redfish.Unanswered(err):
		return ops.CauseServerUnreachable
	}
	return ops.CauseInterrupted
}

// journaled reports whether the site's journal holds any step of the
// assignment.
func (r *Runner) journaled(assignment Assignment) bool {
	journal, err := r.Store.Journal(assignment.Device)
	return err != nil || slices.ContainsFunc(journal, func(entry Entry) bool { return entry.Operation == assignment.Key() })
}

// PowerReader is a connection that remembers the server's power state as it
// last read it, and forgets it on every command that may change it.
type PowerReader interface {
	LastPower() (state string, at time.Time, ok bool)
}

// finalPower is the run's last read of the server's power, taken after its
// last command. A run that read none since its last command, or whose BMC
// did not answer, reports none. It is a reading, never evidence.
func finalPower(work *Work, since time.Time) *ops.PowerObservation {
	reader, ok := work.Connection.(PowerReader)
	if !ok {
		return nil
	}
	state, at, ok := reader.LastPower()
	if !ok || state == "" || len(state) > 32 || at.Before(since) {
		return nil
	}
	return &ops.PowerObservation{State: ops.ObservedPowerState(state), ObservedAt: metav1.NewTime(at.UTC())}
}

// sanitize keeps a result's message free of BMC responses and endpoints.
func sanitize(err error) string {
	var cause *Cause
	switch {
	case errors.Is(err, errSuperseded):
		return errSuperseded.Error()
	case errors.As(err, &cause):
		return cause.Message
	case errors.Is(err, errStepUnobserved):
		return errStepUnobserved.Error()
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, errDeadline):
		return errDeadline.Error()
	}
	return "the worker stopped before the operation finished"
}

// watch cancels the worker when a newer fence is stored for the Device.
func (r *Runner) watch(ctx context.Context, assignment Assignment, stop context.CancelCauseFunc) {
	if r.watchStopped != nil {
		defer r.watchStopped()
	}
	ticker := time.NewTicker(r.poll())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if fence, err := r.Store.Current(assignment.Device); err == nil && fence > assignment.Fence {
				stop(errSuperseded)
				return
			}
		}
	}
}

// prepare runs every check the framework owns before a kind runs. Each
// refuses with a named reason and sends nothing.
func (r *Runner) prepare(ctx context.Context, work *Work, first bool) *custody.Refusal {
	assignment := work.Assignment
	kind, ok := r.Kinds[assignment.Operation.Kind]
	if !ok {
		return &custody.Refusal{Reason: ReasonUnsupportedKind, Message: "this site runs no worker for the kind"}
	}
	if sum := sha256.Sum256(assignment.Inputs); "sha256:"+hex.EncodeToString(sum[:]) != assignment.InputDigest {
		return &custody.Refusal{Reason: ReasonInputMismatch, Message: "the inputs do not match the admitted digest"}
	}
	if checker, ok := kind.(InputChecker); ok {
		if refusal := checker.CheckInputs(assignment); refusal != nil {
			return refusal
		}
	}
	payload, refusal := r.payload(ctx, assignment)
	if refusal != nil {
		return refusal
	}
	work.payload = payload
	var connection any
	if _, manager := kind.(ManagerKind); manager {
		access, ok := r.Access.(ManagerAccess)
		if !ok {
			return &custody.Refusal{Reason: ReasonUnsupportedKind, Message: "this site does not reach the server's BMC over Redfish"}
		}
		connection, refusal = access.PrepareManager(ctx, assignment, first)
	} else if access, ok := r.Access.(FirstRunAccess); ok && first {
		connection, refusal = access.PrepareFirstRun(ctx, assignment)
	} else {
		connection, refusal = r.Access.Prepare(ctx, assignment)
	}
	if refusal != nil {
		return refusal
	}
	work.Connection = connection
	return kind.Check(ctx, work)
}

// closeLeftWindow is CloseLeftWindow for a kind that serves its run from a
// window, and "" for any other.
func closeLeftWindow(ctx context.Context, kind Kind, work *Work) string {
	closer, ok := kind.(WindowCloser)
	if !ok {
		return ""
	}
	return closer.CloseLeftWindow(ctx, work)
}

func joinNotes(notes ...string) string {
	joined := ""
	for _, note := range notes {
		switch {
		case note == "":
		case joined == "":
			joined = note
		default:
			joined += "; " + note
		}
	}
	return joined
}

func deviceName(device string) string {
	_, name, _ := strings.Cut(device, "/")
	return name
}
