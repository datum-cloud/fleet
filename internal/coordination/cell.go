package coordination

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// ErrNotDelivered means the handoff is not an assignment delivered to this
// cell under its own name, or it is being deleted. The worker sends nothing.
var ErrNotDelivered = errors.New("coordination: the handoff is not an assignment for this cell")

// ErrPayloadPending means the assignment's payload object has not reached
// the cell yet. The worker sends nothing and is retried.
var ErrPayloadPending = errors.New("coordination: the bootstrap payload has not reached the cell")

// ErrNotServing means the site process is stopping or has lost its lease. It
// writes no begun record, so the worker sends nothing.
var ErrNotServing = errors.New("coordination: the site process is stopping or does not hold its lease")

// ErrResultPublished means the handoff already carries the assignment's
// result, which the site's cache has not shown yet. The worker sends nothing
// and the result stands.
var ErrResultPublished = fmt.Errorf("coordination: the handoff already carries the assignment's result, or its answer (%w)", site.ErrBegun)

// firstDelivery is how long after its admission an assignment's handoff can
// be created at the cell and still count as its first delivery.
const firstDelivery = 2 * time.Minute

var errRecordInDoubt = fmt.Errorf("coordination: the handoff was created more than %s after the admission, which was before this site process took the lease (%w)", firstDelivery, site.ErrRecordInDoubt)

// ErrBegunElsewhere means the handoff carries a begun record this process
// did not write: another site process began the assignment. The worker stops
// without running, and its next start finds the record and recovers.
var ErrBegunElsewhere = errors.New("coordination: another site process recorded that it began the assignment")

// DefaultRetryInterval is how long the site waits before it looks again at
// an assignment it could not start.
const DefaultRetryInterval = 10 * time.Second

// burnInInterval is how often the site asks its boot endpoint which burn-in
// image it serves. The endpoint is a process of its own, so its image changes
// without a restart of the site.
const burnInInterval = time.Minute

// SiteLease is the site's leader lease. A cell cluster runs one cell's site,
// so the lease in the site's namespace is that cell's.
const SiteLease = "fleet-site.fleet.datumapis.com"

// CacheOptions restricts a site's cache to its own cell's handoffs in the
// coordination namespace, so the site holds no other cell's objects.
func CacheOptions(namespace, cell string) cache.Options {
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&MachineAllocationHandoff{}: {
			Namespaces: map[string]cache.Config{namespace: {}},
			Label:      labels.SelectorFromSet(labels.Set{CellLabel: cell}),
		},
	}}
}

// SiteReconciler is one cell's site. One site process per cell owns the
// site store: it runs every delivered assignment in that process and is the
// only writer of handoff status, where it reports what its store holds and
// keeps the record of each assignment it began.
//
// It is the runner's site.Beginnings. The begun record is the Began of the
// assignment's own handoff status: the site writes it through the status
// subresource before the assignment's first effect, and a later site process
// reads it from the API server to learn whether an earlier one began the
// assignment.
//
// Each handoff is reconciled when it is delivered or relabelled, when its
// worker stops, and when a file the site reads its configuration from
// changes. Its status is written only when what the site holds changed.
type SiteReconciler struct {
	// BootstrapPayloads lets the site run an assignment whose bootstrap
	// payload federation delivers beside it. Off, such an assignment is
	// not run.
	BootstrapPayloads bool

	// Client reads handoffs from the cell's cache and writes their status.
	Client client.Client
	// Reader reads one handoff from the API server, never a cache, when a
	// worker asks whether its assignment was begun: a cache that is behind
	// would show no record for an assignment an earlier process began.
	Reader    client.Reader
	Namespace string
	Cell      string
	Runner    *site.Runner
	// Dispatch reports whether the site starts delivered assignments now.
	// Nil always starts them. It is asked on every reconcile of an
	// assignment that waits to start, so a change needs no restart.
	Dispatch func() bool
	// Delivery reads the site enrollment's delivery declaration. An error
	// publishes no declaration.
	Delivery func() ([]custody.OfferedMethod, error)
	// Relay reads the site's relay endpoint, where a management session's
	// client reaches the site's gateway. Nil, "" or an error reports none;
	// an endpoint that is not valid is not reported.
	Relay func() (string, error)
	// ReleaseWipe reports what the site's release wipe erases. Nil, or a
	// capability that erases nothing, reports that it does not wipe.
	ReleaseWipe func() custody.WipeCapability
	// BurnInDigest asks the site's boot endpoint for the digest of the
	// burn-in image it serves, or "" for none. Nil reports none. It is asked
	// every burnInInterval, never in a reconcile. When it fails, the site
	// keeps reporting what it last read.
	BurnInDigest func(ctx context.Context) (string, error)
	// PublicUserData reports whether the site's installs carry public
	// user-data to the installed OS. Nil reports that they do not.
	PublicUserData func() bool
	// InternetSSH reports whether staff tested SSH from the internet to the
	// site's servers. Nil reports that they did not.
	InternetSSH func() bool
	// ConfigFiles are the files Dispatch and Delivery read. A change in
	// one of their directories reconciles every handoff, so a new
	// declaration is published and a held assignment starts without a
	// restart.
	ConfigFiles []string
	// RetryInterval is how long an assignment that could not start waits.
	// It defaults to DefaultRetryInterval.
	RetryInterval time.Duration
	Now           func() time.Time
	// Writer names this site process in each begun record it writes; see
	// NewWriter. A record that names it is this process's, also when the
	// answer to its write was lost.
	Writer string

	once sync.Once
	// started is when this process first held the site's lease.
	started  time.Time
	base     context.Context
	stop     context.CancelFunc
	finished chan event.GenericEvent

	mu      sync.Mutex
	stopped bool
	// burnIn is the last answer of BurnInDigest, or nil before the first.
	burnIn *string
	// draining is set once the site was asked to stop: no worker starts,
	// and the ones running finish.
	draining bool
	running  map[string]bool
	// settling holds each handoff whose worker stopped and whose status
	// has not been reconciled since, with the count of the stop. A drain
	// waits for it, so a result the worker stored is published before the
	// store is lost with the process.
	settling map[string]int64
	stops    int64
	// changed wakes a drain when running or settling changed.
	changed chan struct{}
	// rejected holds each handoff refused once and never started again: one
	// that is not this cell's, or is below the Device's stored fence.
	rejected map[string]types.UID
	// retryAt is when a worker that stopped without a result may start
	// again.
	retryAt map[string]time.Time
	// published holds the published entry of each handoff: the observation
	// that the site last wrote to it. A status that no longer carries it was
	// changed by another writer.
	published map[string]Observation
	// began holds the begun record this process confirmed for each handoff.
	// seen is the record of an earlier process that this one read when its
	// worker started, and so has already acted on.
	began, seen map[string]Began
	// starts counts the workers started.
	starts  atomic.Int64
	workers sync.WaitGroup
}

func (r *SiteReconciler) init() {
	r.once.Do(func() {
		r.base, r.stop = context.WithCancel(context.Background())
		r.finished = make(chan event.GenericEvent, 1024)
		r.running, r.rejected, r.retryAt = map[string]bool{}, map[string]types.UID{}, map[string]time.Time{}
		r.settling, r.changed = map[string]int64{}, make(chan struct{}, 1)
		r.published = map[string]Observation{}
		r.began, r.seen = map[string]Began{}, map[string]Began{}
		if r.Runner != nil && r.Runner.Begun == nil {
			r.Runner.Begun = r
		}
		if r.Runner != nil && r.Runner.Holds == nil {
			r.Runner.Holds = r
		}
		// A worker stores its fence before it runs anything. Its handoff
		// and the Device's report are woken then, so both carry the new
		// fence while the worker runs.
		if r.Runner != nil && r.Runner.Raised == nil {
			r.Runner.Raised = func(assignment site.Assignment) {
				r.wake(AssignmentName(assignment))
				r.wakeReport(assignment.Device)
			}
		}
		// A worker's progress is published on its handoff while it runs.
		if r.Runner != nil && r.Runner.Progressed == nil {
			r.Runner.Progressed = func(assignment site.Assignment) { r.wake(AssignmentName(assignment)) }
		}
	})
}

// leads records when this process first held the site's lease, and returns
// it. The manager starts neither shutdown nor a reconcile before that.
func (r *SiteReconciler) leads() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started.IsZero() {
		r.started = r.now()
	}
	return r.started
}

func (r *SiteReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *SiteReconciler) retryInterval() time.Duration {
	if r.RetryInterval > 0 {
		return r.RetryInterval
	}
	return DefaultRetryInterval
}

// SetupWithManager registers the handoff controller: an informer on this
// cell's handoffs, and the channel a stopped worker wakes its handoff
// through. It also registers the shutdown that stops every worker and waits
// for it, so the manager returns only once no worker runs. A site that lets
// running operations finish calls Drain before it stops the manager.
func (r *SiteReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if !r.complete() {
		return errors.New("coordination: the site reconciler needs a client, an API reader, a runner, a namespace, a cell and a writer")
	}
	r.init()
	if err := mgr.Add(manager.RunnableFunc(r.shutdown)); err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(r.watchFiles)); err != nil {
		return err
	}
	if r.BurnInDigest != nil {
		if err := mgr.Add(manager.RunnableFunc(r.watchBurnIn)); err != nil {
			return err
		}
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("site-handoff").
		For(&MachineAllocationHandoff{}, builder.WithPredicates(r.handoffChanged())).
		WatchesRawSource(source.Channel(r.finished, &handler.EnqueueRequestForObject{})).
		// A reconcile only reads the cache and writes one status, so a
		// minute bounds an API server that stopped answering.
		WithOptions(controller.Options{ReconciliationTimeout: time.Minute}).
		Complete(r)
}

// complete reports whether the reconciler has what a site process needs. A
// site with no writer would take a record that names none, an older
// build's, for its own.
func (r *SiteReconciler) complete() bool {
	return r.Client != nil && r.Reader != nil && r.Runner != nil && r.Runner.Store != nil && r.Runner.Results != nil && r.Namespace != "" && r.Cell != "" && r.Writer != ""
}

// handoffChanged passes every event but an update that leaves the site
// nothing to do. A handoff's spec is immutable, so an update matters when
// its labels change (the coordinator answered it), when it starts being
// deleted, when the informer resyncs, or when its status no longer carries
// the observation the site wrote. The site's own status write carries that
// observation, so it wakes nothing.
func (r *SiteReconciler) handoffChanged() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, after := e.ObjectOld, e.ObjectNew
		return before.GetResourceVersion() == after.GetResourceVersion() ||
			before.GetGeneration() != after.GetGeneration() ||
			!maps.Equal(before.GetLabels(), after.GetLabels()) ||
			before.GetDeletionTimestamp().IsZero() != after.GetDeletionTimestamp().IsZero() ||
			r.overwritten(after)
	}}
}

// overwritten reports whether the handoff's status differs from the
// observation the site last wrote to it.
func (r *SiteReconciler) overwritten(object client.Object) bool {
	handoff, ok := object.(*MachineAllocationHandoff)
	if !ok {
		return false
	}
	r.mu.Lock()
	wrote, known := r.published[handoff.Name]
	r.mu.Unlock()
	current := handoff.Status.Observation
	if !known || current == nil {
		return known || current != nil
	}
	return !sameWrite(*current, wrote)
}

// Drain stops the site starting workers and returns once every worker that
// was running has stopped and its handoff was reconciled since, so a result
// it stored is published before the process ends and its store is lost. The
// manager must keep running meanwhile: the workers, the status writes and
// the site's lease all need it. Drain returns ctx's error when ctx ends
// first; stopping the manager then cancels the workers that are left, and
// they store no result.
//
// A worker that waits for a retry, for dispatch or for its payload is not
// running, and is not started: the next site process starts it. A stop
// assignment is the exception: it is started, and the drain waits for it. A
// run that goes on at the server without the site is left to the next site
// process, so the drain does not wait hours for it.
func (r *SiteReconciler) Drain(ctx context.Context) error {
	r.init()
	r.mu.Lock()
	r.draining = true
	r.mu.Unlock()
	if r.Runner != nil {
		r.Runner.Leave()
	}
	for {
		r.mu.Lock()
		busy := len(r.running) + len(r.settling)
		r.mu.Unlock()
		if busy == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.changed:
		}
	}
}

// notify wakes a drain. The caller may hold mu.
func (r *SiteReconciler) notify() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

// settled records that the handoff was reconciled after the worker stop
// counted stop, unless its worker has stopped again since.
func (r *SiteReconciler) settled(name string, stop int64) {
	r.mu.Lock()
	if current, ok := r.settling[name]; ok && current == stop {
		delete(r.settling, name)
		r.notify()
	}
	r.mu.Unlock()
}

// shutdown runs until the manager stops, then stops every worker and waits
// for it. No worker starts afterwards.
func (r *SiteReconciler) shutdown(ctx context.Context) error {
	r.leads()
	<-ctx.Done()
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.stop()
	r.workers.Wait()
	return nil
}

// Reconcile brings one handoff's status to what the site store holds, and
// starts its assignment's worker if it has none.
func (r *SiteReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	r.init()
	r.leads()
	// A worker that had stopped before this reconcile began has stored its
	// result, if it has one, so this reconcile publishes it.
	r.mu.Lock()
	stop, stoppedWorker := r.settling[request.Name]
	stoppedWorker = stoppedWorker && !r.running[request.Name]
	r.mu.Unlock()
	handoff, err := r.read(ctx, request.NamespacedName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			r.mu.Lock()
			delete(r.rejected, request.Name)
			delete(r.retryAt, request.Name)
			delete(r.published, request.Name)
			delete(r.began, request.Name)
			delete(r.seen, request.Name)
			r.mu.Unlock()
			if stoppedWorker {
				r.settled(request.Name, stop)
			}
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	result, err := r.reconcileHandoff(ctx, handoff)
	if stoppedWorker && (err == nil || errors.Is(err, ErrNotDelivered)) {
		r.settled(request.Name, stop)
	}
	if errors.Is(err, ErrNotDelivered) {
		// Nothing the site does changes this handoff; it is not retried.
		log.FromContext(ctx).Info("handoff refused", "outcome", Outcome(err))
		return reconcile.Result{}, nil
	}
	return result, err
}

// read reads a handoff from the cache, or from the API server when the cache
// does not show what the site last wrote to it. The cache is then behind,
// or another writer changed the status. From a cache that is behind, the
// site would write the same observation twice, or take off the handoff a
// begun record or a result that the cache does not show.
func (r *SiteReconciler) read(ctx context.Context, key client.ObjectKey) (*MachineAllocationHandoff, error) {
	handoff := &MachineAllocationHandoff{}
	if err := r.Client.Get(ctx, key, handoff); err != nil || !r.overwritten(handoff) {
		return handoff, err
	}
	return r.readLive(ctx, key)
}

// readLive reads a handoff from the API server.
func (r *SiteReconciler) readLive(ctx context.Context, key client.ObjectKey) (*MachineAllocationHandoff, error) {
	handoff := &MachineAllocationHandoff{}
	return handoff, r.Reader.Get(ctx, key, handoff)
}

// reconcileHandoff brings the handoff's status to what the site holds. A
// status write conflicts when the handoff changed after the read (see
// writeStatus). Each try after a conflict reads the handoff from the API
// server and decides again. client-go's default retry allows five tries in
// all. After the last one, the reconcile returns the conflict, and
// controller-runtime reconciles the handoff again with backoff.
func (r *SiteReconciler) reconcileHandoff(ctx context.Context, handoff *MachineAllocationHandoff) (reconcile.Result, error) {
	var result reconcile.Result
	tried := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if tried {
			// The cache may not show the change that conflicted yet.
			live, err := r.readLive(ctx, client.ObjectKeyFromObject(handoff))
			if err != nil {
				return err
			}
			handoff = live
		}
		tried = true
		var err error
		switch handoff.Labels[RoleLabel] {
		case RoleAssignment:
			result, err = r.reconcileAssignment(ctx, handoff)
		case RoleReport:
			result, err = r.reconcileReport(ctx, handoff)
		default:
			return ErrNotDelivered
		}
		return err
	})
	return result, err
}

// assignment validates one delivered assignment handoff.
func (r *SiteReconciler) assignment(handoff *MachineAllocationHandoff) (site.Assignment, error) {
	spec := handoff.Spec
	if spec.Cell != r.Cell || handoff.Labels[CellLabel] != r.Cell || handoff.Labels[RoleLabel] != RoleAssignment || !handoff.DeletionTimestamp.IsZero() {
		return site.Assignment{}, ErrNotDelivered
	}
	var assignment site.Assignment
	if err := json.Unmarshal([]byte(spec.AssignmentJSON), &assignment); err != nil || assignment.Device != spec.Device || handoff.Name != AssignmentName(assignment) {
		return site.Assignment{}, ErrNotDelivered
	}
	// The handoff names a payload object exactly when the admitted inputs
	// name a payload, and only under its derived name.
	want := ""
	if assignment.Sealed() != nil {
		want = PayloadName(assignment)
	}
	if spec.Payload != want {
		return site.Assignment{}, ErrNotDelivered
	}
	return assignment, nil
}

func (r *SiteReconciler) reconcileAssignment(ctx context.Context, handoff *MachineAllocationHandoff) (reconcile.Result, error) {
	assignment, err := r.assignment(handoff)
	if err != nil {
		return reconcile.Result{}, err
	}
	observation := Observation{Cell: r.Cell, AssignmentDigest: Digest(handoff.Spec.AssignmentJSON)}
	// The begun record stays on the handoff through every later write.
	observation.Began = r.recorded(handoff, assignment)
	wait, err := r.reconcileResult(ctx, handoff, assignment, &observation)
	if err != nil {
		return reconcile.Result{}, err
	}
	r.stepReport(handoff, assignment, &observation)
	if err := r.publish(ctx, handoff, assignment.Device, observation); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: wait}, nil
}

// reconcileResult sets the result or the progress that the handoff's status
// carries for the assignment. It also brings the site's store and worker in
// line. After the coordinator answered, the status carries neither, and the
// site deletes its copy of the result. Before the answer, the status carries
// the standing result, or else the site's own result. With neither, the site
// starts the worker, and the status carries the worker's progress until its
// final result replaces it. wait is how long the site waits before it
// reconciles the handoff again.
func (r *SiteReconciler) reconcileResult(ctx context.Context, handoff *MachineAllocationHandoff, assignment site.Assignment, observation *Observation) (time.Duration, error) {
	result, found, err := r.Runner.Results.Get(assignment.Device, assignment.Operation, assignment.Fence)
	if err != nil {
		return 0, err
	}
	var own *custody.SiteResult
	if found {
		own = &result
	}
	standing := standingResult(handoff, r.Cell, assignment, observation.AssignmentDigest)
	switch {
	case answered(handoff):
		if own != nil {
			return 0, r.Runner.Results.Forget(assignment.Device, *own)
		}
		return 0, nil
	case standing != nil:
		// Put stores the standing result only when the store holds none. A
		// store that holds its own result keeps it until the coordinator
		// answers.
		observation.Result = standing
		_, err = r.Runner.Results.Put(assignment.Device, *standing)
		return 0, err
	case own != nil:
		observation.Result = own
		return 0, nil
	}
	wait := r.start(ctx, handoff, assignment)
	progress, found, err := r.Runner.Results.Progressed(assignment.Device, assignment.Operation, assignment.Fence)
	if err != nil {
		return 0, err
	}
	if found {
		observation.Progress = &progress
	}
	return wait, nil
}

// stepReport sets the step report the handoff's status carries, and the
// number of the last one written. The number is carried forward on every
// write, with or without a report. A report is written only while the site
// holds no result: it then takes the number after the last, unless it says
// what the handoff's report already says. The handoff's creation time is the
// report's series, so a recreated handoff, numbered from 1 again, orders
// after the old one. The status write is conditional on the handoff read,
// so two site processes cannot give two reports one number. Once the site
// holds the result, the write that carries it carries the run's final step
// list instead of a report.
func (r *SiteReconciler) stepReport(handoff *MachineAllocationHandoff, assignment site.Assignment, observation *Observation) {
	var current *Observation
	if held := handoff.Status.Observation; held != nil && held.Cell == r.Cell && held.AssignmentDigest == observation.AssignmentDigest {
		current = held
		observation.StepSequence = held.StepSequence
	}
	if answered(handoff) {
		return
	}
	activity, found := r.Runner.Results.Activity(assignment.Device, assignment.Operation, assignment.Fence)
	if observation.Result != nil {
		// The final step list goes with the result, in the same write. A
		// process that restarted since keeps the list the handoff holds.
		switch {
		case found && len(activity.Steps) > 0:
			final := activity.SiteSteps(assignment)
			observation.FinalSteps = &final
		case current != nil && current.FinalSteps != nil:
			kept := *current.FinalSteps
			observation.FinalSteps = &kept
		}
		return
	}
	if !found {
		return
	}
	report := activity.SiteActivity(assignment)
	report.Series = handoff.CreationTimestamp.UTC()
	if current != nil && current.StepReport != nil && site.SameReport(*current.StepReport, report) && current.StepReport.Series.Equal(report.Series) {
		kept := *current.StepReport
		observation.StepReport = &kept
		return
	}
	observation.StepSequence++
	report.Sequence = observation.StepSequence
	observation.StepReport = &report
}

// answered reports whether the coordinator answered the handoff.
func answered(handoff *MachineAllocationHandoff) bool {
	return handoff.Labels[AnsweredLabel] == "true"
}

// standingResult is the result that the handoff's status already carries for
// this exact assignment, or nil. That result stands, as custody keeps the
// first final result of an operation. An earlier site process can have
// written it and lost its store. A new run could then repeat the effects of
// the assignment on the server. Or a site process that overlaps this one
// wrote it first. A write of this process's result would then report a
// second outcome.
func standingResult(handoff *MachineAllocationHandoff, cell string, assignment site.Assignment, digest string) *custody.SiteResult {
	prior := handoff.Status.Observation
	if prior == nil || prior.Result == nil || prior.Cell != cell || prior.AssignmentDigest != digest {
		return nil
	}
	if prior.Result.Operation != assignment.Operation || prior.Result.Fence != assignment.Fence {
		return nil
	}
	result := *prior.Result
	return &result
}

// concluded reports whether the assignment has ended for every site process:
// the handoff carries its result, or the coordinator answered it. An answered
// handoff no longer carries the result.
func concluded(handoff *MachineAllocationHandoff, cell string, assignment site.Assignment) bool {
	return answered(handoff) || standingResult(handoff, cell, assignment, Digest(handoff.Spec.AssignmentJSON)) != nil
}

// begunRecord is the begun record the handoff's status carries for exactly
// this assignment, or nil. A record of another cell, another assignment,
// another operation or another fence is not one.
func begunRecord(handoff *MachineAllocationHandoff, cell string, assignment site.Assignment) *Began {
	prior := handoff.Status.Observation
	if prior == nil || prior.Began == nil || prior.Cell != cell || prior.AssignmentDigest != Digest(handoff.Spec.AssignmentJSON) {
		return nil
	}
	if prior.Began.Operation != assignment.Operation || prior.Began.Fence != assignment.Fence {
		return nil
	}
	began := *prior.Began
	return &began
}

// recorded is the begun record to keep on the handoff: the one its status
// carries, or the one this process confirmed and the cache has not shown.
func (r *SiteReconciler) recorded(handoff *MachineAllocationHandoff, assignment site.Assignment) *Began {
	if began := begunRecord(handoff, r.Cell, assignment); began != nil {
		return began
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if began, ok := r.began[handoff.Name]; ok {
		return &began
	}
	return nil
}

// live reads the assignment's handoff from the API server and checks that
// it still carries exactly this assignment.
func (r *SiteReconciler) live(ctx context.Context, assignment site.Assignment) (*MachineAllocationHandoff, error) {
	handoff := &MachineAllocationHandoff{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: AssignmentName(assignment)}, handoff); err != nil {
		return nil, err
	}
	delivered, err := r.assignment(handoff)
	if err != nil {
		return nil, err
	}
	if left, err := delivered.Digest(); err != nil {
		return nil, err
	} else if right, err := assignment.Digest(); err != nil || left != right {
		return nil, ErrNotDelivered
	}
	return handoff, nil
}

// Began reports whether an earlier site process recorded that it began the
// assignment. It reads the handoff from the API server. A record this
// process wrote itself is not an earlier process's: the runner asks only
// when this process holds no journal of the assignment, and a process that
// journaled nothing sent nothing.
func (r *SiteReconciler) Began(ctx context.Context, assignment site.Assignment) (bool, error) {
	r.init()
	handoff, err := r.live(ctx, assignment)
	if err != nil {
		return false, err
	}
	if concluded(handoff, r.Cell, assignment) {
		return false, ErrResultPublished
	}
	began := begunRecord(handoff, r.Cell, assignment)
	if began == nil {
		if r.recordInDoubt(handoff, assignment) {
			return false, errRecordInDoubt
		}
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if began.Writer == r.Writer {
		// The write reached the API server though its answer did not come
		// back. It is confirmed now.
		r.began[handoff.Name] = *began
		return false, nil
	}
	r.seen[handoff.Name] = *began
	return true, nil
}

// recordInDoubt reports whether a handoff with no begun record may have lost
// one. The record goes with the cell's copy of the handoff, and a copy
// created again looks like a first one, except that it is created long after
// the admission. An assignment admitted since this process took the site's
// lease is not in doubt: no earlier process had it.
//
// Three clocks meet here: the coordinator's for the admission, the cell API
// server's for the copy, and this process's for its lease.
func (r *SiteReconciler) recordInDoubt(handoff *MachineAllocationHandoff, assignment site.Assignment) bool {
	return assignment.AdmittedAt.Before(r.leads()) && handoff.CreationTimestamp.Sub(assignment.AdmittedAt) > firstDelivery
}

func sameBegan(a, b Began) bool {
	return a.Operation == b.Operation && a.Fence == b.Fence && a.At.Equal(b.At) && a.Writer == b.Writer
}

// Begin writes the assignment's begun record to its handoff's status and
// returns nil only once the API server has confirmed the write. A site
// process that is stopping its workers, as one that lost its lease does,
// writes nothing. A draining process still writes: it keeps its lease and
// its workers until the drain ends.
func (r *SiteReconciler) Begin(ctx context.Context, assignment site.Assignment) error {
	r.init()
	name := AssignmentName(assignment)
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	if stopped || r.base.Err() != nil {
		return ErrNotServing
	}
	// A record this process confirmed before does not decide: the handoff may
	// have been answered since. So each call reads the handoff from the API
	// server, and one that cannot be read begins nothing.
	// Another status write between the read and the record's own write is a
	// conflict. That write can be the record of another process, so each try
	// of begin reads the handoff again. Begin uses the same retry as
	// reconcileHandoff. After the last try, the worker stops with the
	// conflict, and starts again after its retry interval.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error { return r.begin(ctx, name, assignment) })
}

// begin reads the handoff from the API server and writes the begun record
// unless one is there.
func (r *SiteReconciler) begin(ctx context.Context, name string, assignment site.Assignment) error {
	handoff, err := r.live(ctx, assignment)
	if err != nil {
		return err
	}
	if concluded(handoff, r.Cell, assignment) {
		return ErrResultPublished
	}
	if began := begunRecord(handoff, r.Cell, assignment); began != nil {
		// A record is already there. It lets this worker go on in two
		// cases: it is the one this process sent, or it is an earlier
		// process's that this worker read when it started and has acted
		// on. Any other was written since by another site process, which
		// may be running the assignment now.
		r.mu.Lock()
		earlier, read := r.seen[name]
		known := began.Writer == r.Writer || (read && sameBegan(earlier, *began))
		if known {
			r.began[name] = *began
		}
		r.mu.Unlock()
		if !known {
			return ErrBegunElsewhere
		}
		return nil
	}
	began := Began{Operation: assignment.Operation, Fence: assignment.Fence, At: r.now().Truncate(time.Second), Writer: r.Writer}
	observation := Observation{Cell: r.Cell, AssignmentDigest: Digest(handoff.Spec.AssignmentJSON), Began: &began, ObservedAt: r.now()}
	seen, err := r.Runner.Store.Peek(assignment.Device)
	if err != nil {
		return err
	}
	observation.Fence = FenceReport{Seen: seen}
	r.mu.Lock()
	stopped := r.stopped
	r.mu.Unlock()
	if stopped {
		return ErrNotServing
	}
	if err := r.writeStatus(ctx, handoff, observation); err != nil {
		return err
	}
	r.mu.Lock()
	r.began[name] = began
	r.mu.Unlock()
	return nil
}

func (r *SiteReconciler) reconcileReport(ctx context.Context, handoff *MachineAllocationHandoff) (reconcile.Result, error) {
	spec := handoff.Spec
	if spec.Cell != r.Cell || handoff.Labels[CellLabel] != r.Cell || spec.AssignmentJSON != "" || (handoff.Name != ReportName(spec.Device) && handoff.Name != MovedReportName(r.Cell, spec.Device)) {
		return reconcile.Result{}, ErrNotDelivered
	}
	observation := Observation{Cell: r.Cell}
	declared, err := r.declaration()
	if err != nil {
		log.FromContext(ctx).Info("the site publishes no delivery declaration", "reason", err.Error())
	}
	observation.Delivery = declared
	relay, err := r.relay()
	if err != nil {
		log.FromContext(ctx).Info("the site publishes no relay endpoint", "reason", err.Error())
	}
	observation.Relay = relay
	observation.ReleaseWipe = r.releaseWipe()
	observation.PublicUserData = r.PublicUserData != nil && r.PublicUserData()
	observation.InternetSSH = r.InternetSSH != nil && r.InternetSSH()
	var reported string
	if current := handoff.Status.Observation; current != nil {
		observation.Holds = slices.Clone(current.Holds)
		reported = current.BurnInImageDigest
	}
	observation.BurnInImageDigest = r.burnInDigest(reported)
	return reconcile.Result{}, r.publish(ctx, handoff, spec.Device, observation)
}

// burnInDigest is the burn-in digest the site reports: the endpoint's last
// answer, or what the report already says while this process has none. A
// restarted site then does not clear every report until its first read.
func (r *SiteReconciler) burnInDigest(reported string) string {
	if r.BurnInDigest == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.burnIn == nil {
		return reported
	}
	return *r.burnIn
}

// readBurnIn asks the boot endpoint once, and reconciles every handoff when
// its answer changed.
func (r *SiteReconciler) readBurnIn(ctx context.Context) error {
	digest, err := r.BurnInDigest(ctx)
	if err != nil {
		return err
	}
	if digest != "" && !httpsboot.ValidDigest(digest) {
		return errors.New("coordination: the burn-in digest is not sha256:<hex>")
	}
	r.mu.Lock()
	changed := r.burnIn == nil || *r.burnIn != digest
	r.burnIn = &digest
	r.mu.Unlock()
	if !changed {
		return nil
	}
	if err := r.wakeAll(ctx); err != nil {
		// The next read wakes them.
		r.mu.Lock()
		r.burnIn = nil
		r.mu.Unlock()
		return err
	}
	return nil
}

// watchBurnIn asks the boot endpoint every burnInInterval until ctx ends.
func (r *SiteReconciler) watchBurnIn(ctx context.Context) error {
	ticker := time.NewTicker(burnInInterval)
	defer ticker.Stop()
	for {
		if err := r.readBurnIn(ctx); err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Info("the site keeps the burn-in digest it last read", "reason", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// relay reads the relay endpoint, or nil when the site reports none.
func (r *SiteReconciler) relay() (*RelayDeclaration, error) {
	if r.Relay == nil {
		return nil, nil
	}
	endpoint, err := r.Relay()
	if err != nil || endpoint == "" {
		return nil, err
	}
	if err := site.ValidRelayEndpoint(endpoint); err != nil {
		return nil, err
	}
	return &RelayDeclaration{Endpoint: endpoint}, nil
}

// report reads the Device's report handoff from the API server, under the
// name that the hub uses for this cell.
func (r *SiteReconciler) report(ctx context.Context, device string) (*MachineAllocationHandoff, error) {
	handoff, err := r.readLive(ctx, client.ObjectKey{Namespace: r.Namespace, Name: ReportName(device)})
	if apierrors.IsNotFound(err) || (err == nil && handoff.Spec.Cell != r.Cell) {
		handoff, err = r.readLive(ctx, client.ObjectKey{Namespace: r.Namespace, Name: MovedReportName(r.Cell, device)})
	}
	if err != nil {
		return nil, err
	}
	spec := handoff.Spec
	if spec.Cell != r.Cell || handoff.Labels[CellLabel] != r.Cell || handoff.Labels[RoleLabel] != RoleReport || spec.Device != device || spec.AssignmentJSON != "" {
		return nil, ErrNotDelivered
	}
	return handoff, nil
}

func (r *SiteReconciler) Held(ctx context.Context, device, name string) (site.Hold, bool, error) {
	handoff, err := r.report(ctx, device)
	switch {
	case apierrors.IsNotFound(err):
		return site.Hold{}, false, nil
	case err != nil:
		return site.Hold{}, false, err
	case handoff.Status.Observation == nil:
		return site.Hold{}, false, nil
	}
	for _, hold := range handoff.Status.Observation.Holds {
		if hold.Name == name {
			return hold, true, nil
		}
	}
	return site.Hold{}, false, nil
}

func (r *SiteReconciler) Hold(ctx context.Context, device string, hold site.Hold) error {
	return r.changeHolds(ctx, device, func(holds []site.Hold) []site.Hold {
		holds = slices.DeleteFunc(holds, func(h site.Hold) bool { return h.Name == hold.Name })
		return append(holds, hold)
	})
}

func (r *SiteReconciler) Release(ctx context.Context, device, name string) error {
	err := r.changeHolds(ctx, device, func(holds []site.Hold) []site.Hold {
		return slices.DeleteFunc(holds, func(h site.Hold) bool { return h.Name == name })
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *SiteReconciler) changeHolds(ctx context.Context, device string, change func([]site.Hold) []site.Hold) error {
	r.init()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		handoff, err := r.report(ctx, device)
		if err != nil {
			return err
		}
		observation := Observation{Cell: r.Cell}
		if current := handoff.Status.Observation; current != nil {
			observation = *current.deepCopy()
		} else {
			if declared, err := r.declaration(); err == nil {
				observation.Delivery = declared
			}
			if relay, err := r.relay(); err == nil {
				observation.Relay = relay
			}
			observation.ReleaseWipe = r.releaseWipe()
			observation.BurnInImageDigest = r.burnInDigest("")
			observation.PublicUserData = r.PublicUserData != nil && r.PublicUserData()
			observation.InternetSSH = r.InternetSSH != nil && r.InternetSSH()
		}
		holds := change(slices.Clone(observation.Holds))
		if len(holds) == 0 {
			holds = nil
		}
		if equality.Semantic.DeepEqual(holds, observation.Holds) {
			return nil
		}
		observation.Holds = holds
		return r.publish(ctx, handoff, device, observation)
	})
}

// declaration reads the delivery declaration, or nil.
func (r *SiteReconciler) declaration() (*DeliveryDeclaration, error) {
	if r.Delivery == nil {
		return nil, errors.New("coordination: the cell has no delivery declaration")
	}
	methods, err := r.Delivery()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(methods)
	if err != nil {
		return nil, err
	}
	return &DeliveryDeclaration{Methods: string(data)}, nil
}

// publish writes the observation with the Device's stored fence, through
// the status subresource, only when it differs from the one the handoff
// carries.
func (r *SiteReconciler) publish(ctx context.Context, handoff *MachineAllocationHandoff, device string, observation Observation) error {
	seen, err := r.Runner.Store.Peek(device)
	if err != nil {
		return err
	}
	observation.Fence = FenceReport{Seen: seen}
	current := handoff.Status.Observation
	if current != nil && sameObservation(*current, observation) {
		// The site adopts an equal observation as its own, for example
		// one a site process before this one wrote.
		r.setPublished(handoff.Name, *current)
		return nil
	}
	observation.ObservedAt = r.now()
	return r.writeStatus(ctx, handoff, observation)
}

// writeStatus writes the observation to the handoff's status. The write
// names the version that the site read. If the handoff changed after the
// read, the API server refuses the write with a conflict. The coordinator's
// answer is such a change.
//
// The site sets the published entry before the write, because the write's
// event can arrive before its answer. The entry has no time-to-live, so the
// outcome of the write decides if it stays. If the API server refuses the
// write, the write did not land, and the site puts back the entry that it
// replaced. If the outcome is unknown, the write can have landed, so the
// entry stays until a read shows the status. An entry that the status does
// not show sends the next read to the API server (see read). So an entry
// that stays after a write that did not land costs at most one live read.
func (r *SiteReconciler) writeStatus(ctx context.Context, handoff *MachineAllocationHandoff, observation Observation) error {
	replaced := r.setPublished(handoff.Name, observation)
	updated := handoff.DeepCopy()
	updated.Status.Observation = observation.deepCopy()
	err := r.Client.Status().Patch(ctx, updated, client.MergeFromWithOptions(handoff, client.MergeFromWithOptimisticLock{}))
	if refused(err) {
		r.restorePublished(handoff.Name, observation, replaced)
	}
	return err
}

// refused reports whether the API server refused a write, so that the write
// did not land. A refusal is a client error, such as Conflict, Invalid,
// NotFound or Forbidden. After a timeout, a server error or a lost answer,
// the outcome is unknown.
func refused(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError
}

// setPublished sets the published entry of the named handoff. It returns the
// entry that it replaced, or nil.
func (r *SiteReconciler) setPublished(name string, observation Observation) (replaced *Observation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.published[name]; ok {
		replaced = &entry
	}
	r.published[name] = *observation.deepCopy()
	return replaced
}

// restorePublished puts back the entry that the observation replaced, unless
// a later write replaced the observation in turn.
func (r *SiteReconciler) restorePublished(name string, observation Observation, replaced *Observation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.published[name]; !ok || !sameWrite(entry, observation) {
		return
	}
	if replaced == nil {
		delete(r.published, name)
		return
	}
	r.published[name] = *replaced
}

// sameWrite reports whether two observations are one write: equal, and made
// at the same time.
func sameWrite(a, b Observation) bool {
	return a.ObservedAt.Equal(b.ObservedAt) && sameObservation(a, b)
}

// sameObservation compares two observations apart from when they were made.
// It compares their JSON values, because an API server may reorder the keys
// of a result's evidence.
func sameObservation(a, b Observation) bool {
	a.ObservedAt, b.ObservedAt = time.Time{}, time.Time{}
	var left, right any
	for _, pair := range []struct {
		from Observation
		into *any
	}{{a, &left}, {b, &right}} {
		data, err := json.Marshal(pair.from)
		if err != nil || json.Unmarshal(data, pair.into) != nil {
			return false
		}
	}
	return equality.Semantic.DeepEqual(left, right)
}

// start starts the assignment's worker unless it already runs, was refused,
// or must wait: for dispatch to turn on, or for the retry interval after a
// worker stopped without a result. It returns how long the handoff waits
// before it is reconciled again, or zero when a stopped worker will wake it.
func (r *SiteReconciler) start(ctx context.Context, handoff *MachineAllocationHandoff, assignment site.Assignment) time.Duration {
	name, uid := handoff.Name, handoff.UID
	dispatching := r.Dispatch == nil || r.Dispatch()
	r.mu.Lock()
	defer r.mu.Unlock()
	// A drain still starts a stop: it sends nothing, and it ends a worker
	// that may otherwise serve until its deadline, past the drain's limit.
	if r.stopped || (r.draining && assignment.Stop == nil) || r.running[name] {
		return 0
	}
	if refused, ok := r.rejected[name]; ok && refused == uid {
		return 0
	}
	if !dispatching {
		return r.retryInterval()
	}
	if wait := r.retryAt[name].Sub(r.now()); wait > 0 {
		return wait
	}
	r.running[name] = true
	r.starts.Add(1)
	r.workers.Add(1)
	logger := log.FromContext(ctx)
	go func() {
		defer r.workers.Done()
		err := r.work(r.base, assignment)
		r.mu.Lock()
		delete(r.running, name)
		delete(r.retryAt, name)
		r.stops++
		r.settling[name] = r.stops
		r.notify()
		switch {
		case err == nil:
		case errors.Is(err, ErrNotDelivered) || errors.Is(err, site.ErrStaleFence):
			r.rejected[name] = uid
		default:
			r.retryAt[name] = r.now().Add(r.retryInterval())
		}
		r.mu.Unlock()
		if err != nil && !errors.Is(err, site.ErrAlreadyRunning) && r.base.Err() == nil {
			// The outcome names no handoff or journal contents.
			logger.Info("worker stopped without a result", "outcome", Outcome(err))
		}
		// The stopped worker wakes its handoff, so the result is published
		// now, and the Device's report.
		r.wake(name)
		r.wakeReport(assignment.Device)
	}()
	return 0
}

// watchFiles reconciles every handoff when a directory holding one of
// ConfigFiles changes. It watches directories, because a mounted ConfigMap
// is replaced by renaming a link beside the file.
func (r *SiteReconciler) watchFiles(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("site-config")
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer watcher.Close()
	watched := map[string]bool{}
	for _, file := range r.ConfigFiles {
		if file == "" || watched[filepath.Dir(file)] {
			continue
		}
		directory := filepath.Dir(file)
		watched[directory] = true
		// A site may run without one of its files; it then reads none.
		if err := watcher.Add(directory); err != nil {
			logger.Info("a configuration directory is not watched", "directory", directory, "reason", err.Error())
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, open := <-watcher.Events:
			if !open {
				return nil
			}
			if err := r.wakeAll(ctx); err != nil {
				logger.Error(err, "could not reconcile the handoffs after a configuration change")
			}
		case err, open := <-watcher.Errors:
			if !open {
				return nil
			}
			logger.Error(err, "the configuration watch reported an error")
		}
	}
}

// wakeAll reconciles every handoff the cache holds.
func (r *SiteReconciler) wakeAll(ctx context.Context) error {
	list := &MachineAllocationHandoffList{}
	if err := r.Client.List(ctx, list, client.InNamespace(r.Namespace)); err != nil {
		return err
	}
	for index := range list.Items {
		r.wake(list.Items[index].Name)
	}
	return nil
}

func (r *SiteReconciler) wake(name string) {
	object := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: name}}
	select {
	case r.finished <- event.GenericEvent{Object: object}:
	case <-r.base.Done():
	}
}

// wakeReport reconciles the Device's report handoff, under either name.
func (r *SiteReconciler) wakeReport(device string) {
	r.wake(ReportName(device))
	r.wake(MovedReportName(r.Cell, device))
}

// work runs one validated assignment through the site runner and returns
// when it stored a result or stopped. It never writes status.
func (r *SiteReconciler) work(ctx context.Context, assignment site.Assignment) error {
	r.init()
	if !r.BootstrapPayloads && assignment.Sealed() != nil {
		return ErrBootstrapUnsupported
	}
	// Federation can deliver the handoff before the payload object. The
	// worker stops to be started again, and stores no result, until it
	// arrives.
	if assignment.Sealed() != nil {
		if r.Runner.Payloads == nil {
			return ErrNotDelivered
		}
		payload, err := r.Runner.Payloads.Get(ctx, assignment)
		if err != nil {
			return err
		}
		if payload == nil {
			return ErrPayloadPending
		}
	}
	_, err := r.Runner.Run(ctx, assignment)
	return err
}

// Outcome names why a handoff has no result, without its contents.
func Outcome(err error) string {
	switch {
	case errors.Is(err, site.ErrAlreadyRunning):
		return "another worker runs this assignment"
	case errors.Is(err, site.ErrStaleFence):
		return "fenced: a newer operation was admitted for the Device"
	case errors.Is(err, ErrNotDelivered):
		return "invalid: not an assignment or report for this cell"
	default:
		return "pending: " + err.Error()
	}
}

// HandoffPayloads reads an assignment's payload from the one
// MachineAllocationPayload federation delivered for it. The site gets
// exactly that object, and lists, watches, changes or deletes none, so
// Reader must read the API server and not a cache. The cell keeps the
// payload only until the coordinator answers the result: the hub then
// deletes its object, and federation deletes the cell's copy. So Delete and
// Prune have nothing the site can do.
type HandoffPayloads struct {
	Reader    client.Reader
	Namespace string
	Cell      string
}

var _ site.Payloads = HandoffPayloads{}

func (s HandoffPayloads) Get(ctx context.Context, assignment site.Assignment) (*site.Payload, error) {
	object := &MachineAllocationPayload{}
	err := s.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: PayloadName(assignment)}, object)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if object.Spec.Cell != s.Cell || object.Labels[CellLabel] != s.Cell || object.Labels[RoleLabel] != RolePayload {
		return nil, ErrNotDelivered
	}
	// A payload that does not decode was not delivered by the hub; the
	// worker refuses the handoff rather than retry it.
	data, err := base64.StdEncoding.DecodeString(object.Spec.Payload)
	if err != nil {
		return nil, ErrNotDelivered
	}
	var payload site.Payload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, ErrNotDelivered
	}
	return &payload, nil
}

func (HandoffPayloads) Delete(context.Context, site.Assignment) error { return nil }

func (HandoffPayloads) Prune(context.Context, string) error { return nil }

// releaseWipe is the capability the report handoff carries: none for a site
// that erases nothing.
func (r *SiteReconciler) releaseWipe() *custody.WipeCapability {
	if r.ReleaseWipe == nil {
		return nil
	}
	capability := r.ReleaseWipe().Clone()
	if !capability.Wipes() {
		return nil
	}
	return &capability
}
