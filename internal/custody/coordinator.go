package custody

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/sealed"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Sites reports what each site serving a Device has stored. The site
// framework's Report implements it for one site; tests supply a fake.
type Sites interface {
	// Serving returns the sites configured to serve the Device.
	Serving(device *inventory.Device) []string
	// Fence returns the site's fence report for the Device, and false if
	// the site has not reported one.
	Fence(ctx context.Context, site string, device *inventory.Device) (SiteFence, bool, error)
	// DeliveryMethods returns the boot delivery methods the site's
	// enrollment declares, in its order of preference, as the site reports
	// them for the Device. It returns false when the site has not reported
	// a current declaration: the coordinator then decides nothing on it.
	DeliveryMethods(ctx context.Context, site string, device *inventory.Device) ([]OfferedMethod, bool, error)
	// ReleaseWipe returns what the site says its release wipe erases for
	// the Device. The zero value erases nothing. A site that has not
	// reported on the Device yet is ErrReleaseWipeNotReported.
	ReleaseWipe(ctx context.Context, site string, device *inventory.Device) (WipeCapability, error)
	// PublicUserData reports whether the site says its installs carry an
	// installation's public user-data to the Device. A site that has not
	// said does not carry it.
	PublicUserData(ctx context.Context, site string, device *inventory.Device) (bool, error)
	// InternetSSH reports whether the site says that staff tested SSH from
	// the internet to its servers. A site that has not said was not tested.
	InternetSSH(ctx context.Context, site string, device *inventory.Device) (bool, error)
}

// PayloadCarriers is implemented by Sites that can tell whether every site
// serving a Device can receive bootstrap payloads. Admission refuses an
// operation with bootstrap data for a Device one of them cannot serve, so
// it never holds the Device only to fail at its deadline.
type PayloadCarriers interface {
	CarriesPayloads(device *inventory.Device) bool
}

// PlacedSites is implemented by Sites that place each Device by its
// inventory while the coordinator runs. Unplaced reports that no site serves
// the Device now and that a later pass can place it. An operation for it
// waits. Where routing never changes, a Device that no site serves is not
// unplaced.
type PlacedSites interface {
	Unplaced(device *inventory.Device) bool
}

// ConfiguredSites is implemented by Sites that can tell whether a site is
// configured now. An operation stays with the site that admitted it, also
// after that site was removed from the configuration or renamed.
type ConfiguredSites interface {
	Configured(site string) bool
}

// SiteFence is one site's fence report for one Device.
type SiteFence struct {
	// Seen is the highest fence the site has stored. Admission sets the new
	// fence above it.
	Seen int64
}

// Config holds the coordinator's tunable values. Zero values take the
// documented defaults.
type Config struct {
	// Namespace is the Device namespace in the provider project.
	Namespace  string
	Principals Principals
	// StaffExpiry is how long a staff operation may wait for admission.
	StaffExpiry time.Duration
	// SkewMargin is added to a deadline before the coordinator fails the
	// operation, so a site whose clock runs behind still stops first.
	SkewMargin time.Duration
	// DiscoveryInterval is how often BMC discovery reads each BMC. Kind
	// checks receive it.
	DiscoveryInterval time.Duration
	// DiscoveryMaxAge is how old the last complete discovery may be for
	// identity to count as current. It defaults to twice DiscoveryInterval.
	DiscoveryMaxAge time.Duration
	// AdmitBootstrapSecrets lets an installation that names a bootstrap
	// Secret be admitted once the Secret resolves. Off, the installation is
	// refused BootstrapUnsupported and the Secret is not read. The
	// manager's --bootstrap-payloads sets it.
	AdmitBootstrapSecrets bool
	// UnverifiedHandoff admits a physical HTTPS installation for an
	// allocation that records no clean handoff, while no record shows that
	// the server had an earlier holder. It matches the allocator's setting
	// of the same name.
	UnverifiedHandoff bool
}

const (
	DefaultStaffExpiry = 5 * time.Minute
	DefaultSkewMargin  = 2 * time.Minute
	// DefaultDiscoveryInterval matches BMC discovery's default interval.
	DefaultDiscoveryInterval = time.Hour
	DefaultDiscoveryMaxAge   = 2 * DefaultDiscoveryInterval
)

func (c Config) withDefaults() Config {
	if c.Namespace == "" {
		c.Namespace = "default"
	}
	if c.StaffExpiry == 0 {
		c.StaffExpiry = DefaultStaffExpiry
	}
	if c.SkewMargin == 0 {
		c.SkewMargin = DefaultSkewMargin
	}
	if c.DiscoveryInterval == 0 {
		c.DiscoveryInterval = DefaultDiscoveryInterval
	}
	if c.DiscoveryMaxAge == 0 {
		c.DiscoveryMaxAge = 2 * c.DiscoveryInterval
	}
	return c
}

// Coordinator admits operations by updating custody. It is the only writer
// of custody and of operation status.
type Coordinator struct {
	// Client must read through to the API server: decisions are made on the
	// resourceVersion just read, never on a cache.
	Client   client.Client
	Registry *Registry
	Sites    Sites
	Config   Config
	// BootstrapKey is the digest key for bootstrap Secrets. Without one, an
	// installation that names a Secret is refused before the Secret is read.
	BootstrapKey *sealed.DigestKey
	// Now is the clock. Tests inject one.
	Now func() time.Time
	// eventTimeout replaces defaultEventTimeout when set. Tests set one.
	eventTimeout time.Duration

	unheld sync.Map
	// undecided is, by Device name, what the last undecided check logged.
	undecided sync.Map
	earlier   earlierCache
}

func (c *Coordinator) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Coordinator) config() Config { return c.Config.withDefaults() }

// SkewMargin is how far apart the coordinator allows two clocks to be.
func (c *Coordinator) SkewMargin() time.Duration { return c.config().SkewMargin }

// StaffExpiry is how long a staff request may wait to be admitted or accepted.
func (c *Coordinator) StaffExpiry() time.Duration { return c.config().StaffExpiry }

// Outcome reports what one reconcile did.
type Outcome struct {
	// Changed is set when the reconcile wrote anything. Call again.
	Changed bool
	// RequeueAfter is when a time-based decision next falls due.
	RequeueAfter time.Duration
	// WaitingForSite is how many operations wait only because no site
	// serves the Device.
	WaitingForSite int
	// WaitingSince is when the first of those could have been admitted, from
	// the API objects' own times, so a restart does not reset it.
	WaitingSince time.Time
}

// Reconcile makes at most one custody write for the named Device and copies
// operation status from custody. Callers repeat it while Changed is set.
func (c *Coordinator) Reconcile(ctx context.Context, name string) (Outcome, error) {
	cfg := c.config()
	device, err := c.device(ctx, name)
	if err != nil {
		return Outcome{}, err
	}
	custody := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: name}, custody); apierrors.IsNotFound(err) {
		if device == nil {
			c.undecided.Delete(name)
			return Outcome{}, nil
		}
		return c.create(ctx, device)
	} else if err != nil {
		return Outcome{}, err
	}
	// Custody whose Device is gone, or whose holder is Retired, has nothing
	// left to protect once no operation runs. A service hold with nothing active
	// was created for an operation that the coordinator no longer decides once
	// the Device is gone.
	holder := custody.Spec.Holder.Type
	done := custody.Spec.ActiveOperation == nil && (holder == ops.HolderRetired || (device == nil && (holder == ops.HolderNone || holder == ops.HolderService)))
	// Deleting custody only removes the finalizer once it is done. Until
	// then custody keeps working, so deadlines still pass.
	//
	// Custody of a server an allocation held is kept, whoever deletes it: it
	// is what shows that the server was used once it is registered again.
	if !custody.DeletionTimestamp.IsZero() && done {
		if outcome, err := c.markHeld(ctx, custody, device); err != nil || outcome.Changed {
			return outcome, err
		}
	}
	if !custody.DeletionTimestamp.IsZero() && done && custody.Spec.Held == nil {
		if slices.Contains(custody.Finalizers, ops.CustodyFinalizer) {
			custody.Finalizers = slices.DeleteFunc(custody.Finalizers, func(f string) bool { return f == ops.CustodyFinalizer })
			return c.writeCustody(ctx, custody)
		}
		return Outcome{}, nil
	}
	if changed, err := c.copyStatus(ctx, custody, device); err != nil || changed {
		return Outcome{Changed: changed}, err
	}
	if custody.Spec.ActiveOperation != nil {
		if outcome, err := c.expireActive(ctx, custody); err != nil || outcome.Changed {
			return outcome, err
		}
		if outcome, err := c.stopActive(ctx, custody); err != nil || outcome.Changed || device == nil {
			return outcome, err
		}
	}
	if device == nil {
		if done {
			if outcome, err := c.markHeld(ctx, custody, device); err != nil || outcome.Changed || custody.Spec.Held != nil {
				return outcome, err
			}
			if err := c.Client.Delete(ctx, custody, client.Preconditions{UID: &custody.UID, ResourceVersion: &custody.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return Outcome{}, err
			}
			return Outcome{Changed: true}, nil
		}
		return Outcome{}, nil
	}
	// Custody follows the Device incarnation of its name once no operation
	// admitted against the earlier one still runs.
	if custody.Spec.ActiveOperation == nil && custody.Labels[ops.LabelDeviceUID] != string(device.UID) {
		setDeviceUID(custody, device)
		// The new Device may be another server, so nothing recorded of
		// the earlier one's disk holds.
		custody.Spec.OperatingSystem = diskRecreated(c.now())
		// A Device registered again under a retired one's name finds the
		// custody that was kept for its mark, and its server is in service.
		if custody.Spec.Holder.Type == ops.HolderRetired && custody.Spec.Held != nil && inventory.LifecycleOf(device) != inventory.DeviceRetired {
			custody.Spec.Holder = ops.Holder{Type: ops.HolderNone}
		}
		return c.writeCustody(ctx, custody)
	}
	var settled Outcome
	steps := []func() (Outcome, error){
		func() (Outcome, error) {
			if active := custody.Spec.ActiveOperation; active != nil {
				return Outcome{RequeueAfter: active.Deadline.Add(cfg.SkewMargin).Sub(c.now())}, nil
			}
			return Outcome{}, nil
		},
		func() (Outcome, error) { return c.settleHolder(ctx, custody, device) },
		func() (Outcome, error) { return c.admit(ctx, custody, device) },
		func() (Outcome, error) { return c.markHeld(ctx, custody, device) },
	}
	for _, step := range steps {
		outcome, err := step()
		if outcome.WaitingForSite > 0 {
			settled.WaitingForSite, settled.WaitingSince = outcome.WaitingForSite, outcome.WaitingSince
		}
		if err != nil || outcome.Changed {
			outcome.WaitingForSite, outcome.WaitingSince = settled.WaitingForSite, settled.WaitingSince
			return outcome, err
		}
		settled.RequeueAfter = earliest(settled.RequeueAfter, outcome.RequeueAfter)
	}
	return settled, nil
}

// create makes missing custody for a Device. A Device no allocation names
// is held by nobody and usable at once, unless an operation that was admitted
// for it with no allocation has not ended. It is then created held for service,
// so no allocation claims the server before the next pass admits that operation
// again to hold it. Custody lost under an allocation
// that is not Released is created held for that allocation, so the server
// is never offered again before its release wiped it: a releasing
// allocation gets the Release holder with every gate open. Admission raises
// the fence above every fence a site has seen, so starting at zero reuses
// none.
func (c *Coordinator) create(ctx context.Context, device *inventory.Device) (Outcome, error) {
	holder, err := c.lostHolder(ctx, device)
	if err != nil {
		return Outcome{}, err
	}
	held, err := c.heldMark(ctx, device.Name, holder, device)
	if err != nil {
		return Outcome{}, err
	}
	custody := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: device.Name, Namespace: device.Namespace, Finalizers: []string{ops.CustodyFinalizer}},
		Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: device.Name}, Holder: holder, Held: held}}
	setDeviceUID(custody, device)
	if holder.Type == ops.HolderNone {
		candidates, err := c.candidates(ctx, custody)
		if err != nil {
			return Outcome{}, err
		}
		if slices.ContainsFunc(candidates, func(candidate candidate) bool {
			operation := candidate.operation
			return ranBefore(operation.OperationStatus()) && operation.Envelope().Authority.AllocationRef == nil && operation.GetLabels()[ops.LabelDeviceUID] == string(device.UID)
		}) {
			custody.Spec.Holder = ops.Holder{Type: ops.HolderService}
		}
	}
	if err := c.Client.Create(ctx, custody); err != nil && !apierrors.IsAlreadyExists(err) {
		return Outcome{}, err
	}
	return Outcome{Changed: true}, nil
}

// lostHolder is the holder of custody created for a Device: the allocation
// that still names this Device incarnation and is not Released, or nobody.
// A releasing allocation comes first, then an active one, then the oldest,
// so every reconcile picks the same one.
func (c *Coordinator) lostHolder(ctx context.Context, device *inventory.Device) (ops.Holder, error) {
	var allocations metal.MachineAllocationList
	if err := c.Client.List(ctx, &allocations, client.InNamespace(device.Namespace)); err != nil {
		return ops.Holder{}, err
	}
	rank := func(allocation *metal.MachineAllocation) int {
		switch allocation.Status.Phase {
		case metal.AllocationReleasing:
			return 0
		case metal.AllocationActive:
			return 1
		}
		return 2
	}
	var found *metal.MachineAllocation
	for index := range allocations.Items {
		allocation := &allocations.Items[index]
		if allocation.Status.Phase == metal.AllocationReleased || allocation.Spec.DeviceRef.Name != device.Name || allocation.Labels[metal.LabelDeviceUID] != string(device.UID) {
			continue
		}
		if found == nil || rank(allocation) < rank(found) || (rank(allocation) == rank(found) &&
			(allocation.CreationTimestamp.Before(&found.CreationTimestamp) || (allocation.CreationTimestamp.Equal(&found.CreationTimestamp) && allocation.Name < found.Name))) {
			found = allocation
		}
	}
	switch {
	case found == nil:
		return ops.Holder{Type: ops.HolderNone}, nil
	case found.Status.Phase == metal.AllocationReleasing:
		return ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: found.Name}, OpenGates: slices.Clone(ops.ReleaseGates)}, nil
	}
	return ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: found.Name}}, nil
}

// Occupant returns the name of an Active or Releasing MachineAllocation that
// names this Device incarnation, or "". Such an allocation has held the
// server, so nothing but its own release may free it, whatever custody
// says.
func Occupant(ctx context.Context, reader client.Reader, device *inventory.Device) (string, error) {
	var allocations metal.MachineAllocationList
	if err := reader.List(ctx, &allocations, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	occupant := ""
	for index := range allocations.Items {
		allocation := &allocations.Items[index]
		phase := allocation.Status.Phase
		if (phase != metal.AllocationActive && phase != metal.AllocationReleasing) || allocation.Spec.DeviceRef.Name != device.Name || allocation.Labels[metal.LabelDeviceUID] != string(device.UID) {
			continue
		}
		if occupant == "" || allocation.Name < occupant {
			occupant = allocation.Name
		}
	}
	return occupant, nil
}

// earliest returns the sooner of two requeue delays; zero means none.
func earliest(a, b time.Duration) time.Duration {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

func (c *Coordinator) device(ctx context.Context, name string) (*inventory.Device, error) {
	device := &inventory.Device{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: name}, device); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return device, nil
}

// writeCustody is the only custody write. It carries the resourceVersion the
// caller read. A conflict is not an error: the next reconcile reads again and
// decides again.
func (c *Coordinator) writeCustody(ctx context.Context, custody *ops.DeviceCustody) (Outcome, error) {
	if err := c.Client.Update(ctx, custody); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return Outcome{Changed: true}, nil
		}
		return Outcome{}, err
	}
	return Outcome{Changed: true}, nil
}

// settleHolder moves a holder whose work is done back to None, and retires a
// free Device that inventory retired.
func (c *Coordinator) settleHolder(ctx context.Context, custody *ops.DeviceCustody, device *inventory.Device) (Outcome, error) {
	spec := &custody.Spec
	if spec.ActiveOperation != nil {
		return Outcome{}, nil
	}
	// Custody created again for an operation that was admitted before is held
	// for service with nothing active. It is not freed before that operation.
	if spec.Holder.Type == ops.HolderService {
		candidates, err := c.candidates(ctx, custody)
		if err != nil {
			return Outcome{}, err
		}
		if outcome, err := c.holdLostRun(ctx, custody, device, candidates); err != nil || outcome.Changed {
			return outcome, err
		}
	}
	switch {
	case spec.Holder.Type == ops.HolderService,
		spec.Holder.Type == ops.HolderRelease && len(spec.Holder.OpenGates) == 0:
		spec.Holder = ops.Holder{Type: ops.HolderNone}
		return c.writeCustody(ctx, custody)
	case spec.Holder.Type == ops.HolderNone && inventory.LifecycleOf(device) == inventory.DeviceRetired:
		spec.Holder = ops.Holder{Type: ops.HolderRetired}
		return c.writeCustody(ctx, custody)
	}
	return Outcome{}, nil
}

// get reads the operation custody admitted at fence. It returns nil if the
// operation does not exist or is a different incarnation. No spec holds an
// object UID, so the incarnation is the admission record the coordinator
// wrote to the operation's status before custody named it: a same-name
// operation created later has none, and never inherits the admission or its
// result.
func (c *Coordinator) get(ctx context.Context, reference ops.OperationReference, fence int64) (ops.Operation, *Kind, error) {
	kind := c.Registry.Kind(reference.Kind)
	if kind == nil {
		return nil, nil, fmt.Errorf("custody names unregistered kind %s", reference.Kind)
	}
	operation := kind.New()
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: reference.Name}, operation); apierrors.IsNotFound(err) {
		return nil, kind, nil
	} else if err != nil {
		return nil, kind, err
	}
	if !admittedAt(operation, fence) {
		return nil, kind, nil
	}
	return operation, kind, nil
}

// admittedAt reports whether operation is the incarnation custody admitted
// at fence: its status carries that admission.
func admittedAt(operation ops.Operation, fence int64) bool {
	admission := operation.OperationStatus().Admission
	return admission != nil && admission.Fence == fence
}

// finalStatus reports an ended status that a result of the phase must not
// rewrite.
func finalStatus(current *ops.OperationStatus, phase ops.Phase) bool {
	return current.Phase.Ended() && (current.Phase != phase || current.Outcome != nil)
}

// admissionFence is the fence an operation records it was admitted at, or 0.
func admissionFence(operation ops.Operation) int64 {
	if admission := operation.OperationStatus().Admission; admission != nil {
		return admission.Fence
	}
	return 0
}

// copyStatus copies the active operation and the last result from custody to
// operation status. Custody is written first, so after a crash this copies
// again. A missing operation is skipped. device is nil when it is gone.
func (c *Coordinator) copyStatus(ctx context.Context, custody *ops.DeviceCustody, device *inventory.Device) (bool, error) {
	for _, result := range []*ops.OperationResult{custody.Spec.LastResult, custody.Spec.LastBMCResult} {
		if result == nil {
			continue
		}
		operation, _, err := c.get(ctx, result.OperationReference, result.Fence)
		if err != nil {
			return false, err
		}
		// An ended status is final. It differs from the result only when a
		// racing refusal or lost custody ended an operation before custody
		// recorded its result. One with an outcome is never rewritten: the
		// API server refuses a changed outcome, and a reason copied under
		// the older outcome would contradict it.
		if operation != nil && !finalStatus(operation.OperationStatus(), result.Phase) {
			want := resultStatus(*result, operation.OperationStatus())
			want.Steps = CloseSteps(want.Steps, endedStepState(*result), result.FinishedAt)
			// A kind that reports steps records how it ended, before the
			// status that says so, as a step's Event is.
			if kind := c.Registry.Kind(result.Kind); kind != nil && (len(kind.Steps) != 0 || kind.Outcome != "") && !operation.OperationStatus().Phase.Ended() && !statusEqual(*operation.OperationStatus(), want) {
				c.endEvent(ctx, operation, custody, *result)
			}
			if changed, err := c.writeStatus(ctx, operation, want); err != nil || changed {
				return changed, err
			}
		}
	}
	active := custody.Spec.ActiveOperation
	if active == nil {
		return false, nil
	}
	operation, _, err := c.get(ctx, active.OperationReference, active.Fence)
	if err != nil {
		return false, err
	}
	// Delivery waits for the Admitted status, so an operation whose status
	// ended before its admission was copied has been delivered nowhere.
	// Withdraw it. Any other operation, also one whose object is gone or no
	// longer records its admission, stays active until the site's result or
	// its deadline.
	if active.Phase == ops.PhaseAdmitted && operation != nil && operation.OperationStatus().Phase.Ended() && !admissionCopied(operation.OperationStatus(), *active) {
		message := "the operation ended before its admission was recorded"
		if operation.OperationStatus().Reason == ReasonWithdrawn {
			message = operation.OperationStatus().Message
		}
		custody.Spec.ActiveOperation = nil
		withdrawn := &ops.OperationResult{OperationReference: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseCancelled, Reason: ReasonWithdrawn, Message: message, FinishedAt: metav1.NewTime(c.now())}
		c.recordOutcome(ctx, custody, *active, withdrawn, nil)
		c.recordDisk(&custody.Spec, *withdrawn, nil, nil)
		*c.resultSlot(&custody.Spec, active.Kind) = withdrawn
		_, err := c.writeCustody(ctx, custody)
		return true, err
	}
	// An ended status is final, so nothing more is copied to it.
	if operation == nil || operation.OperationStatus().Phase.Ended() {
		return false, nil
	}
	another := device != nil && active.Stop == nil && AdmittedForAnother(custody, operation, device)
	// Delivery waits for the Admitted status, so an operation that never had
	// it, for this admission or an earlier one whose custody was lost, was
	// delivered nowhere. Its status ends first, on the resourceVersion just
	// read, so no other coordinator can still copy the admission and deliver
	// it. The next reconcile then withdraws it above.
	if status := operation.OperationStatus(); another && active.Phase == ops.PhaseAdmitted && !admissionCopied(status, *active) {
		finished := metav1.NewTime(c.now())
		want := ops.OperationStatus{Admission: status.Admission, Phase: ops.PhaseCancelled, Reason: ReasonWithdrawn, Message: withdrawnForAnother, FinishedAt: &finished,
			Outcome: unadmittedOutcome(c.Registry.Kind(active.Kind), operation, ops.PhaseCancelled, ReasonWithdrawn, false)}
		c.unadmittedEvent(ctx, operation, custody, want)
		return c.writeStatus(ctx, operation, want)
	}
	if LostRun(operation.OperationStatus(), *active) {
		return c.writeStatus(ctx, operation, lostRunStatus(*operation.OperationStatus(), *active))
	}
	want := activeStatus(*active)
	if another {
		want.Reason, want.Message = ReasonDeviceIdentityMismatch, heldForAnother
	}
	// Progress has no copy in custody: its only source is the site's
	// handoff, and only AcceptActivity changes it. It is kept while the
	// operation runs, and resultStatus drops it once the operation ends. A
	// new fence starts without it: a step belongs to the run that reported it.
	// The kept step record and the waiting reason have no copy in custody
	// either, and the record outlives a new fence.
	current := operation.OperationStatus()
	if copiedAtFence(current, *active) {
		want.Progress = current.Progress
	}
	want.Steps, want.OmittedSteps = carriedSteps(current, *active)
	if kind := c.Registry.Kind(active.Kind); kind != nil && len(kind.Steps) != 0 {
		want.Waiting = admittedWaiting(current, *active, want.Progress)
	}
	if sites, ok := c.Sites.(ConfiguredSites); ok && active.Stop != nil && active.Site != "" && !sites.Configured(active.Site) {
		want.Message += fmt.Sprintf("; site %s, where the operation was admitted, is not configured, so the stop waits until that site is configured again or the operation's deadline passes", active.Site)
	}
	return c.writeStatus(ctx, operation, want)
}

const heldForLostRun = "Fleet lost its custody record after the operation was admitted, so what it did is unknown and it is not sent again; the server stays in use until the operation's deadline, and a stop cannot end it earlier"

// LostRun reports whether the operation ran under an earlier admission, whose
// custody was lost, than the one custody records now. Its status says that it
// was admitted, at another fence or in a later phase than custody does: custody
// is written before the status, so nothing else leaves them apart. Nothing is
// delivered before the status says so, and a site may have taken the operation
// since. It is never delivered for the new admission,
// nor is a stop of it, because no site ran that admission. The admission only
// holds the server until the deadline.
func LostRun(status *ops.OperationStatus, active ops.ActiveOperation) bool {
	return status.Phase.Running() && (status.Fence != active.Fence || progressRank(status.Phase) > progressRank(active.Phase))
}

// ranBefore reports whether the status of an operation that custody does not
// name shows that its admission was delivered or could have been, so its custody
// was lost. The status takes a running phase before the first delivery, and the
// API never moves it back, so any other phase shows that no site was handed the
// operation, also when it holds the record of an admission.
func ranBefore(status *ops.OperationStatus) bool {
	return status.Phase.Running()
}

// lostRunStatus is the status of an operation whose run lost its custody. It
// keeps the phase and the record of the admission that ran, because a phase
// never moves back. It drops the site's progress, which nothing confirms any
// more: a session's connection would still read as ready.
func lostRunStatus(current ops.OperationStatus, active ops.ActiveOperation) ops.OperationStatus {
	want := current
	want.Reason, want.Message = ReasonCustodyLost, heldForLostRun
	want.Steps, want.OmittedSteps = CloseSteps(current.Steps, ops.StepUnknown, active.AdmittedAt), current.OmittedSteps
	want.Progress, want.Evidence, want.Waiting, want.Conditions = nil, nil, nil, nil
	return want
}

const (
	withdrawnForAnother = "the Device was recorded again after the operation was admitted and before it was delivered, so it did not run"
	heldForAnother      = "the Device was recorded again after the operation was admitted, so the operation is not delivered any more; a site may already run it, so the server stays in use until the site's result or the deadline"
)

// AdmittedForAnother reports whether custody's active operation was admitted
// for another Device than the one now recorded under its name: the UID that
// custody and the operation carry is not the Device's.
func AdmittedForAnother(custody *ops.DeviceCustody, operation ops.Operation, device *inventory.Device) bool {
	uid := string(device.UID)
	return custody.Labels[ops.LabelDeviceUID] != uid || operation.GetLabels()[ops.LabelDeviceUID] != uid
}

// admissionCopied reports whether status ever showed an admission of the active
// operation, this one or an earlier one whose custody was lost, after which the
// courier may have delivered it. Admission alone does not show that: it is
// written before custody names the operation.
func admissionCopied(status *ops.OperationStatus, active ops.ActiveOperation) bool {
	return status.Fence == active.Fence || status.AdmittedAt != nil
}

// copiedAtFence reports whether status is a copy of the active operation at
// its current fence, so any progress it holds is that fence's. The status
// records the admission's fence, and a stop's fence only as ReasonStopping.
func copiedAtFence(status *ops.OperationStatus, active ops.ActiveOperation) bool {
	return status.Fence == active.Fence && (status.Reason == ReasonStopping) == (active.Stop != nil)
}

func activeStatus(active ops.ActiveOperation) ops.OperationStatus {
	snapshot := active.Snapshot
	admitted, deadline := active.AdmittedAt, active.Deadline
	status := ops.OperationStatus{Admission: &ops.OperationAdmission{Fence: active.Fence}, Phase: active.Phase, Fence: active.Fence, AdmittedAt: &admitted, Deadline: &deadline, InputDigest: active.InputDigest, Snapshot: &snapshot}
	// The site's progress evidence, such as where a session is served.
	if active.Progress != nil {
		status.Evidence = active.Progress.DeepCopy()
	}
	if active.Stop != nil {
		status.Reason, status.Message = ReasonStopping, stopMessage(active.Stop.Reason)
	}
	// The record of public user-data names no Secret, because none was resolved.
	if record := sealed.RecordFromSnapshot(&snapshot); record != nil && record.SecretName != "" {
		record.ResolvedAt = admitted
		status.ResolvedBootstrap = record
	}
	return status
}

func resultStatus(result ops.OperationResult, current *ops.OperationStatus) ops.OperationStatus {
	finished := result.FinishedAt
	status := ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, Message: BoundMessage(result.Message), Fence: result.Fence, FinishedAt: &finished, Evidence: result.Evidence,
		Outcome: result.Outcome, FinalPower: result.FinalPower}
	// Keep what admission recorded.
	status.Admission, status.AdmittedAt, status.Deadline, status.InputDigest, status.Snapshot = current.Admission, current.AdmittedAt, current.Deadline, current.InputDigest, current.Snapshot
	status.ResolvedBootstrap = current.ResolvedBootstrap
	// The kept step record stays; the caller closes its open entry.
	status.Steps, status.OmittedSteps = current.Steps, current.OmittedSteps
	return status
}

// writeStatus is the only operation status write. It carries the
// resourceVersion read with the operation.
func (c *Coordinator) writeStatus(ctx context.Context, operation ops.Operation, want ops.OperationStatus) (bool, error) {
	want.Message = BoundMessage(want.Message)
	if statusEqual(*operation.OperationStatus(), want) {
		return false, nil
	}
	*operation.OperationStatus() = want
	if err := c.Client.Status().Update(ctx, operation); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	return true, nil
}

const MaxMessageRunes = 1024

const truncatedMarker = " [truncated] "

func BoundMessage(message string) string {
	if utf8.RuneCountInString(message) <= MaxMessageRunes {
		return message
	}
	runes := []rune(message)
	kept := MaxMessageRunes - utf8.RuneCountInString(truncatedMarker)
	tail := kept / 2
	return string(runes[:kept-tail]) + truncatedMarker + string(runes[len(runes)-tail:])
}

func statusEqual(left, right ops.OperationStatus) bool {
	normalize := func(status ops.OperationStatus) ops.OperationStatus {
		for _, value := range []**metav1.Time{&status.AdmittedAt, &status.Deadline, &status.FinishedAt} {
			if *value != nil {
				truncated := metav1.NewTime((*value).Time.UTC().Truncate(time.Second))
				*value = &truncated
			}
		}
		if status.ResolvedBootstrap != nil {
			resolved := *status.ResolvedBootstrap
			resolved.ResolvedAt = metav1.NewTime(resolved.ResolvedAt.UTC().Truncate(time.Second))
			status.ResolvedBootstrap = &resolved
		}
		if status.Evidence != nil {
			status.Evidence = status.Evidence.DeepCopy()
			status.Evidence.Object = nil
		}
		if status.FinalPower != nil {
			power := *status.FinalPower
			power.ObservedAt = metav1.NewTime(power.ObservedAt.UTC().Truncate(time.Second))
			status.FinalPower = &power
		}
		if status.Progress != nil {
			progress := *status.Progress
			for _, value := range []*metav1.Time{&progress.StepStartedAt, &progress.ReportedAt, &progress.Series} {
				*value = metav1.NewTime(value.Time.UTC().Truncate(time.Second))
			}
			for _, value := range []**metav1.Time{&progress.StepDeadline, &progress.LastReportAt} {
				if *value != nil {
					truncated := metav1.NewTime((*value).Time.UTC().Truncate(time.Second))
					*value = &truncated
				}
			}
			progress.Drives = slices.Clone(progress.Drives)
			for index := range progress.Drives {
				drive := &progress.Drives[index]
				drive.StartedAt, drive.CompletedAt = secondPointer(drive.StartedAt), secondPointer(drive.CompletedAt)
			}
			status.Progress = &progress
		}
		status.Steps = slices.Clone(status.Steps)
		for index := range status.Steps {
			step := &status.Steps[index]
			step.StartedAt, step.EndedAt = second(step.StartedAt), secondPointer(step.EndedAt)
		}
		if status.Waiting != nil {
			waiting := *status.Waiting
			waiting.Since = second(waiting.Since)
			status.Waiting = &waiting
		}
		return status
	}
	return reflect.DeepEqual(normalize(left), normalize(right))
}

func second(at metav1.Time) metav1.Time {
	return metav1.NewTime(at.UTC().Truncate(time.Second))
}

func secondPointer(at *metav1.Time) *metav1.Time {
	if at == nil {
		return nil
	}
	truncated := second(*at)
	return &truncated
}

// expireActive fails an active operation whose deadline has passed. Its
// result, if any, is lost; the caller submits a new operation.
func (c *Coordinator) expireActive(ctx context.Context, custody *ops.DeviceCustody) (Outcome, error) {
	active := *custody.Spec.ActiveOperation
	if c.now().Before(active.Deadline.Add(c.config().SkewMargin)) {
		return Outcome{}, nil
	}
	c.failActive(ctx, custody, active, ReasonDeadlineExceeded, "the deadline passed without a result; submit a new operation", nil)
	return c.writeCustody(ctx, custody)
}

// stopActive stops an active operation of a stoppable kind when its
// requester asked, when the operation is gone or being deleted, or when the
// holder no longer admits it, such as after its allocation began releasing.
// One custody update marks the operation stopping and raises the fence; the
// deadline does not change and nothing new is admitted. The courier then
// delivers the same operation at the new fence as a stop assignment, the
// site stops the running worker and settles its journal, and custody accepts
// the site's result at the new fence. A site that never answers fails the
// operation at its deadline plus the clock-skew margin, as for any kind.
func (c *Coordinator) stopActive(ctx context.Context, custody *ops.DeviceCustody) (Outcome, error) {
	active := custody.Spec.ActiveOperation
	kind := c.Registry.Kind(active.Kind)
	if active.Stop != nil || kind == nil || !kind.Stoppable {
		return Outcome{}, nil
	}
	operation, _, err := c.get(ctx, active.OperationReference, active.Fence)
	if err != nil {
		return Outcome{}, err
	}
	// No site ran a lost run's new admission, so a stop of it would reach
	// nothing.
	if operation != nil && LostRun(operation.OperationStatus(), *active) {
		return Outcome{}, nil
	}
	var reason ops.StopReason
	switch {
	case operation == nil || !operation.GetDeletionTimestamp().IsZero():
		reason = ops.StopRequested
	default:
		if _, admits := c.rowFor(kind, operation, custody); !admits {
			reason = ops.StopHolderChanged
		} else if stoppable, ok := operation.(ops.Stoppable); ok && stoppable.StopRequested() {
			reason = ops.StopRequested
		}
	}
	if reason == "" {
		return Outcome{}, nil
	}
	// No site has seen a fence above custody's: admission raised it above
	// every fence a site reported, and only custody's fences are delivered.
	custody.Spec.Fence++
	active.Stop = &ops.OperationStop{Fence: custody.Spec.Fence, Reason: reason, At: metav1.NewTime(c.now())}
	return c.writeCustody(ctx, custody)
}

func stopMessage(reason ops.StopReason) string {
	if reason == ops.StopHolderChanged {
		return "stopped because the holder no longer matches the operation's authority"
	}
	return "stopped because the requester asked"
}

// siteSeen returns the highest fence any serving site reports having seen.
func (c *Coordinator) siteSeen(ctx context.Context, device *inventory.Device) (int64, error) {
	var highest int64
	for _, site := range c.Sites.Serving(device) {
		report, reported, err := c.Sites.Fence(ctx, site, device)
		if err != nil {
			return 0, err
		}
		if reported {
			highest = max(highest, report.Seen)
		}
	}
	return highest, nil
}

// finishActive ends the active operation with the site's result. A staff
// holder returns to None. report is the site result custody accepts, or nil
// when the coordinator ends the operation alone.
//
// operation is the operation the result is for, as the coordinator read it to
// check the evidence, or nil.
//
// device is the Device as read for a success, or nil. The boot disk record
// keeps the drives discovery last read in it.
func (c *Coordinator) finishActive(ctx context.Context, custody *ops.DeviceCustody, active ops.ActiveOperation, phase ops.Phase, reason, message string, evidence []byte, report *SiteResult, operation ops.Operation, device *inventory.Device) {
	spec := &custody.Spec
	spec.ActiveOperation = nil
	result := &ops.OperationResult{OperationReference: active.OperationReference, Fence: active.Fence, Phase: phase, Reason: reason, Message: BoundMessage(message), FinishedAt: metav1.NewTime(c.now())}
	if evidence != nil {
		result.Evidence = &runtime.RawExtension{Raw: append([]byte(nil), evidence...)}
	}
	c.recordOutcome(ctx, custody, active, result, report)
	c.recordDisk(spec, *result, operation, device)
	*c.resultSlot(spec, active.Kind) = result
	if spec.Holder.Type == ops.HolderService {
		spec.Holder = ops.Holder{Type: ops.HolderNone}
	}
}

// recordOutcome decides how the active operation ended, from custody's
// record of its end, the site's accepted result and the kind's tables, and
// records it with the site's final power reading on the result custody
// keeps. It is called before the holder changes, so it sees who held the
// server while the operation ran.
func (c *Coordinator) recordOutcome(ctx context.Context, custody *ops.DeviceCustody, active ops.ActiveOperation, result *ops.OperationResult, report *SiteResult) {
	// The site bounds its reading too, but one the schema would refuse
	// must not keep the result from custody.
	if power := report.finalPower(); power != nil {
		result.FinalPower = power
	}
	kind := c.Registry.Kind(active.Kind)
	if kind == nil || kind.Outcome == "" {
		return
	}
	holder := custody.Spec.Holder.Type
	outcome, notes := decideOutcome(outcomeEnd{family: kind.Outcome, steps: kind.Steps, phase: result.Phase, reason: result.Reason, admitted: true, site: report,
		evidence: rawBytes(result.Evidence), stop: active.Stop, customer: holder == ops.HolderAllocation || holder == ops.HolderRelease,
		staffRequest: c.config().Principals.Classify(active.Creator) == CreatorStaff, networkBoot: active.Snapshot.Extra[ExtraDeliveryMethod] != string(ops.DeliveryVirtualMedia)})
	for _, note := range notes {
		log.FromContext(ctx).Info("the outcome records a weaker effect than the site claimed", "device", custody.Name, "kind", active.Kind, "operation", active.Name,
			"fence", active.Fence, "field", note.what, "site", note.siteSaid, "recorded", note.recorded)
	}
	result.Outcome = outcome
}

func (c *Coordinator) resultSlot(spec *ops.DeviceCustodySpec, kind string) **ops.OperationResult {
	if entry := c.Registry.Kind(kind); entry != nil && entry.BMCOnly {
		return &spec.LastBMCResult
	}
	return &spec.LastResult
}

func CurrentResult(spec *ops.DeviceCustodySpec) *ops.OperationResult {
	last, bmc := spec.LastResult, spec.LastBMCResult
	if last == nil || last.Fence == spec.Fence {
		return last
	}
	if bmc != nil && bmc.Fence > last.Fence && (bmc.Fence == spec.Fence || bmc.Phase == ops.PhaseFailed && bmc.Fence+1 == spec.Fence) {
		return last
	}
	return nil
}

// failActive ends the active operation Failed when the coordinator has no
// result it can accept: the deadline passed, or the evidence is invalid. It
// raises the fence, so nothing the old worker sends later matches.
func (c *Coordinator) failActive(ctx context.Context, custody *ops.DeviceCustody, active ops.ActiveOperation, reason, message string, report *SiteResult) {
	c.finishActive(ctx, custody, active, ops.PhaseFailed, reason, message, nil, report, nil, nil)
	custody.Spec.Fence++
}

func rawBytes(extension *runtime.RawExtension) []byte {
	if extension == nil {
		return nil
	}
	return extension.Raw
}

// candidate is one operation that has not ended, with its kind.
type candidate struct {
	operation ops.Operation
	kind      *Kind
}

// candidates returns the operations for the Device that have not ended and
// that custody does not name as active, oldest first. Ties break on kind,
// name, then UID, so every coordinator orders them the same way.
func (c *Coordinator) candidates(ctx context.Context, custody *ops.DeviceCustody) ([]candidate, error) {
	var out []candidate
	for _, kind := range c.Registry.Kinds() {
		list := kind.NewList()
		if err := c.Client.List(ctx, list, client.InNamespace(c.config().Namespace)); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, err
		}
		for _, operation := range kind.Items(list) {
			if operation.Envelope().DeviceRef.Name != custody.Name || operation.OperationStatus().Phase.Ended() || !operation.GetDeletionTimestamp().IsZero() {
				continue
			}
			if active := custody.Spec.ActiveOperation; active != nil && active.Kind == kind.GVK.Kind && active.Name == operation.GetName() && admittedAt(operation, active.Fence) {
				continue
			}
			out = append(out, candidate{operation: operation, kind: kind})
		}
	}
	orderCandidates(out)
	return out, nil
}

// orderCandidates sorts oldest first. Ties break on kind, name, then UID.
func orderCandidates(out []candidate) {
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		at, bt := a.operation.GetCreationTimestamp(), b.operation.GetCreationTimestamp()
		if !at.Equal(&bt) {
			return at.Before(&bt)
		}
		if a.kind.GVK.Kind != b.kind.GVK.Kind {
			return a.kind.GVK.Kind < b.kind.GVK.Kind
		}
		if a.operation.GetName() != b.operation.GetName() {
			return a.operation.GetName() < b.operation.GetName()
		}
		return a.operation.GetUID() < b.operation.GetUID()
	})
}

// decision is what admission decided for one candidate.
type decision struct {
	phase   ops.Phase // Pending, Failed or Cancelled; empty to admit
	reason  string
	message string
	row     Rule
	extra   map[string]string
	// site is the one site that serves the Device and runs the operation.
	site string
	// retry means a check could not decide; the operation waits and is
	// checked again.
	retry bool
	// bootstrap is the bootstrap Secret a check resolved, admitted or not.
	bootstrap *sealed.Resolved
}

// queuedAhead is the oldest operation that waits, and why. Later queued
// operations wait behind it.
type queuedAhead struct{ kind, reason string }

// undecidedRetry is how soon a check that could not decide runs again.
const undecidedRetry = 5 * time.Second

// admit evaluates pending candidates and admits at most one with a single
// conditional custody update.
func (c *Coordinator) admit(ctx context.Context, custody *ops.DeviceCustody, device *inventory.Device) (Outcome, error) {
	candidates, err := c.candidates(ctx, custody)
	if err != nil {
		return Outcome{}, err
	}
	// Decide only on custody that is still current after the list. A holder
	// change that landed between the custody read and the list, such as a
	// claim followed by its installation's create, is then seen before any
	// refusal is written.
	fresh := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(custody), fresh); err != nil {
		return Outcome{}, err
	}
	if fresh.ResourceVersion != custody.ResourceVersion {
		return Outcome{Changed: true}, nil
	}
	// An operation that was admitted when its custody was lost comes before every other
	// one: a site may still run it, so nothing else takes the server until its
	// deadline.
	if outcome, err := c.holdLostRun(ctx, custody, device, candidates); err != nil || outcome.Changed {
		return outcome, err
	}
	superseded := c.superseded(candidates, custody)
	var ahead *queuedAhead
	var result Outcome
	for _, candidate := range candidates {
		operation, kind := candidate.operation, candidate.kind
		var d decision
		if superseded[operation.GetUID()] {
			d = decision{phase: ops.PhaseCancelled, reason: ReasonSuperseded, message: "a newer pending operation for the same authority replaced it"}
		} else {
			d = c.decide(ctx, kind, operation, custody, device, ahead)
		}
		if d.phase == "" {
			// Every precondition holds on the custody just read.
			outcome, err := c.admitOne(ctx, custody, device, kind, operation, d)
			outcome.Changed = true
			return outcome, err
		}
		if d.phase == ops.PhasePending && ahead == nil {
			ahead = &queuedAhead{kind: kind.GVK.Kind, reason: d.reason}
		}
		if d.reason == ReasonDeviceUnplaced {
			if since := waitingSince(operation, custody); result.WaitingForSite == 0 || since.Before(result.WaitingSince) {
				result.WaitingSince = since
			}
			result.WaitingForSite++
		}
		wrote, err := c.mark(ctx, operation, d)
		if err != nil {
			return Outcome{}, err
		}
		result.Changed = result.Changed || wrote
		if d.retry {
			result.RequeueAfter = undecidedRetry
		}
	}
	return result, nil
}

// holdLostRun admits the oldest candidate whose custody was lost and that
// custody can hold the server for. It reports no change when there is none.
func (c *Coordinator) holdLostRun(ctx context.Context, custody *ops.DeviceCustody, device *inventory.Device, candidates []candidate) (Outcome, error) {
	for _, candidate := range candidates {
		if operation := candidate.operation; ranBefore(operation.OperationStatus()) && c.holdsLostRun(candidate.kind, operation, custody, device) {
			d := decision{site: c.onlySite(device)}
			d.row, _ = c.rowFor(candidate.kind, operation, custody)
			outcome, err := c.admitOne(ctx, custody, device, candidate.kind, operation, d)
			outcome.Changed = true
			return outcome, err
		}
	}
	return Outcome{}, nil
}

// holdsLostRun reports whether custody can hold the server for an operation
// that was admitted when its custody was lost: nothing else runs, the Device is
// the one it was made for, and the holder admits it, is its own allocation,
// whose release waits for it, or is the service hold custody was created with.
// No other admission check applies, because nothing is sent. Any other such
// operation is decided as usual.
func (c *Coordinator) holdsLostRun(kind *Kind, operation ops.Operation, custody *ops.DeviceCustody, device *inventory.Device) bool {
	if custody.Spec.ActiveOperation != nil || operation.GetLabels()[ops.LabelDeviceUID] != string(device.UID) {
		return false
	}
	_, admits := c.rowFor(kind, operation, custody)
	own, holder := operation.Envelope().Authority.AllocationRef, custody.Spec.Holder.AllocationRef
	return admits || (own != nil && holder != nil && own.Name == holder.Name) || (own == nil && custody.Spec.Holder.Type == ops.HolderService)
}

// superseded returns pending operations replaced by a newer one of the same
// superseding kind and authority.
func (c *Coordinator) superseded(candidates []candidate, custody *ops.DeviceCustody) map[types.UID]bool {
	out := map[types.UID]bool{}
	newest := map[string]ops.Operation{}
	for _, candidate := range candidates {
		operation, kind := candidate.operation, candidate.kind
		// Only an operation that passes the creator, authority and holder
		// checks on a queue row takes part: staff rows never queue, so
		// staff requests never replace one another, and a request naming
		// another's allocation replaces nothing.
		row, ok := c.rowFor(kind, operation, custody)
		if !kind.Supersedes || !ok || !row.Queue {
			continue
		}
		key := kind.GVK.Kind + "/" + authorityKey(operation.Envelope().Authority)
		if previous, ok := newest[key]; ok {
			out[previous.GetUID()] = true
		}
		newest[key] = operation
	}
	return out
}

// rowFor returns the row that admits the operation from the current holder,
// if its creator, authority and allocation match.
func (c *Coordinator) rowFor(kind *Kind, operation ops.Operation, custody *ops.DeviceCustody) (Rule, bool) {
	envelope := operation.Envelope()
	rows := c.Registry.matchRows(kind, operation, c.config().Principals.Classify(envelope.Creator))
	holder := custody.Spec.Holder
	rows = slices.DeleteFunc(rows, func(rule Rule) bool {
		return !rule.admitsHolder(holder.Type)
	})
	if len(rows) == 0 || (envelope.Authority.AllocationRef != nil && (holder.AllocationRef == nil || holder.AllocationRef.Name != envelope.Authority.AllocationRef.Name)) {
		return Rule{}, false
	}
	return rows[0], true
}

func authorityKey(authority ops.Authority) string {
	if authority.AllocationRef != nil {
		return "allocation:" + authority.AllocationRef.Name
	}
	return "service"
}

// mark records a decision that is not an admission. It never writes custody.
// It reports a change only for a new phase or reason: a check's message can
// quote an error that differs at every read, and an older definition drops the
// condition, so neither may ask for another reconcile.
func (c *Coordinator) mark(ctx context.Context, operation ops.Operation, d decision) (bool, error) {
	current := operation.OperationStatus()
	want := ops.OperationStatus{Phase: d.phase, Reason: d.reason, Message: d.message}
	if d.phase.Ended() {
		finished := metav1.NewTime(c.now())
		want.FinishedAt = &finished
		if kind := c.Registry.Kind(c.gvkOf(operation).Kind); current.AdmittedAt != nil {
			want.Outcome = lostOutcome(kind, operation, d.phase, d.reason, c.now())
		} else {
			want.Outcome = unadmittedOutcome(kind, operation, d.phase, d.reason, false)
		}
		// An operation whose custody was lost while it ran is a candidate
		// again, and it may have run. admittedAt shows that: it is copied from
		// custody, and nothing is delivered before that. Admission alone does
		// not, because it is written before the custody update that admits,
		// which can fail. It is dropped, so such a refusal never counts as a
		// run.
		if current.AdmittedAt != nil {
			want.Admission, want.AdmittedAt = current.Admission, current.AdmittedAt
			// What it was given may be the only record left of the run.
			want.Conditions = custodyLost(operation, d.reason, finished)
			want.Fence, want.Deadline, want.InputDigest, want.Snapshot = current.Fence, current.Deadline, current.InputDigest, current.Snapshot
			// It may have run, so it keeps the steps it took, and nobody saw
			// the last one end.
			want.Steps, want.OmittedSteps = CloseSteps(current.Steps, ops.StepUnknown, finished), current.OmittedSteps
		}
		if d.bootstrap != nil {
			record := d.bootstrap.Record
			record.ResolvedAt = finished
			want.ResolvedBootstrap = &record
		}
	} else {
		// An operation whose custody was lost while it ran has a running phase,
		// and a phase never moves back. It waits in that phase, and keeps what
		// its admission recorded, because it may have run.
		if current.Phase.Running() {
			want = *current
			want.Reason, want.Message = d.reason, d.message
		}
		want.Admission = current.Admission
		want.Waiting = pendingWaiting(current, d.reason, c.now())
		want.Conditions = slices.Clone(current.Conditions)
		meta.SetStatusCondition(&want.Conditions, metav1.Condition{Type: ops.ConditionWaiting, Status: metav1.ConditionTrue, ObservedGeneration: operation.GetGeneration(),
			LastTransitionTime: metav1.NewTime(c.now()), Reason: d.reason, Message: BoundMessage(d.message)})
	}
	decided := current.Phase != want.Phase || current.Reason != d.reason
	if want.Phase.Ended() && !current.Phase.Ended() {
		c.unadmittedEvent(ctx, operation, nil, want)
	}
	wrote, err := c.writeStatus(ctx, operation, want)
	return wrote && decided, err
}

// decide evaluates the admission preconditions for one candidate in order.
// The first that fails decides. Queue rows wait in Pending for conditions
// that can clear; staff rows and everything else end.
func (c *Coordinator) decide(ctx context.Context, kind *Kind, operation ops.Operation, custody *ops.DeviceCustody, device *inventory.Device, ahead *queuedAhead) decision {
	cfg := c.config()
	now := c.now()
	envelope := operation.Envelope()
	class := cfg.Principals.Classify(envelope.Creator)
	pending := operation.OperationStatus().Phase == ops.PhasePending
	if class == CreatorStaff && !now.Before(operation.GetCreationTimestamp().Add(cfg.StaffExpiry)) {
		message := "a staff operation must be admitted within " + cfg.StaffExpiry.String()
		if current := operation.OperationStatus(); pending && current.Reason != "" {
			message += "; it was still pending with " + current.Reason + ": " + current.Message
		}
		return decision{phase: ops.PhaseCancelled, reason: ReasonExpired, message: BoundMessage(message)}
	}
	if stoppable, ok := operation.(ops.Stoppable); ok && kind.Stoppable && stoppable.StopRequested() {
		return decision{phase: ops.PhaseCancelled, reason: ReasonStopped, message: "the requester asked to stop it before it was admitted"}
	}
	if kind.AdmitWithin > 0 && !now.Before(operation.GetCreationTimestamp().Add(kind.AdmitWithin)) {
		return decision{phase: ops.PhaseCancelled, reason: ReasonExpired, message: "a " + kind.GVK.Kind + " must be admitted within " + kind.AdmitWithin.String()}
	}
	rows := c.Registry.matchRows(kind, operation, class)
	if len(rows) == 0 {
		return fail(ReasonCreatorNotPermitted, "no row admits %s from a %s creator with this authority", kind.GVK.Kind, class)
	}
	if operation.GetLabels()[ops.LabelDeviceUID] != string(device.UID) {
		return fail(ReasonDeviceIdentityMismatch, "the "+ops.LabelDeviceUID+" label does not match the Device")
	}
	// Preconditions 2 and 3: holder and allocation.
	holder := custody.Spec.Holder
	rows = slices.DeleteFunc(rows, func(rule Rule) bool { return !rule.admitsHolder(holder.Type) })
	if len(rows) == 0 || (envelope.Authority.AllocationRef != nil && (holder.AllocationRef == nil || holder.AllocationRef.Name != envelope.Authority.AllocationRef.Name)) {
		d := fail(ReasonHolderMismatch, "the holder is %s; this operation needs a different holder or allocation", holder.Type)
		if pending {
			d.phase = ops.PhaseCancelled
		}
		return d
	}
	row := rows[0]
	if row.Expires && !now.Before(operation.GetCreationTimestamp().Add(cfg.StaffExpiry)) {
		message := "a " + kind.GVK.Kind + " made for a staff request must be admitted within " + cfg.StaffExpiry.String()
		if current := operation.OperationStatus(); pending && current.Reason != "" {
			message += "; it was still pending with " + current.Reason + ": " + current.Message
		}
		return decision{phase: ops.PhaseCancelled, reason: ReasonExpired, message: BoundMessage(message)}
	}
	// Nothing staff ask for reaches the host of a server that a record says
	// runs an external workload. That includes the wipes the release
	// controller makes for staff, of a free server or for a recovery, even
	// when the request was accepted before the workload was recorded.
	forStaff := class == CreatorStaff || row.Authority == AuthorityService
	if (forStaff || holder.Recovery != nil) && !kind.BMCOnly {
		if d := c.externalWorkloadFence(ctx, device); d != nil {
			return *d
		}
	}
	// A staff operation never runs on a server that adopted capacity
	// protects, before its Machine binds it or after. Neither does a free
	// server's wipe, which the release controller makes for staff.
	if forStaff && !kind.BMCOnly {
		if d := c.adoptionFence(ctx, device); d != nil {
			return *d
		}
	}
	// Names follow the row's rule, or the kind's.
	naming, name := kind.Naming, kind.Name
	if row.Naming != KindNaming {
		naming, name = row.Naming, row.Name
	}
	switch {
	case naming == DeterministicName:
		if want := name(operation); operation.GetName() != want {
			return fail(ReasonNameMismatch, "the operation must be named %s", want)
		}
	case naming == GeneratedName:
		if operation.GetGenerateName() == "" {
			return fail(ReasonNameMismatch, "this operation must be created with a generated name")
		}
	}
	// Precondition 4: one active operation.
	if custody.Spec.ActiveOperation != nil || (row.Queue && ahead != nil && !kind.BMCOnly) {
		if row.Queue && custody.Spec.ActiveOperation == nil {
			// An older queued operation is waiting, such as for discovery.
			return decision{phase: ops.PhasePending, reason: ReasonOperationInProgress, message: "waiting for an older queued operation: a " + ahead.kind + " that waits with " + ahead.reason}
		}
		if row.Queue {
			return decision{phase: ops.PhasePending, reason: ReasonOperationInProgress, message: "waiting for the running operation"}
		}
		return fail(ReasonOperationInProgress, "another operation is running, and staff operations never wait")
	}
	admission := &Admission{Operation: operation, Custody: custody.DeepCopy(), Device: device, Row: row, Registry: c.Registry, Reader: c.Client, Sites: c.Sites, Now: now, DiscoveryInterval: cfg.DiscoveryInterval, SkewMargin: cfg.SkewMargin,
		DigestKey: c.BootstrapKey, AdmitBootstrapSecrets: cfg.AdmitBootstrapSecrets, UnverifiedHandoff: cfg.UnverifiedHandoff}
	// A declaration that cannot be read counts as not current: a check that
	// needs it waits instead of deciding.
	if offers, known, err := Offered(ctx, c.Sites, device); err == nil {
		admission.Offered, admission.OfferedKnown = offers, known
	}
	d := c.check(ctx, kind, admission)
	d.bootstrap = admission.Bootstrap
	return d
}

// check runs the kind's own checks and the shared identity and key checks
// for an operation every row and holder precondition admits.
func (c *Coordinator) check(ctx context.Context, kind *Kind, admission *Admission) decision {
	operation, custody, device, row, now := admission.Operation, admission.Custody, admission.Device, admission.Row, admission.Now
	// Only the site recorded at admission runs the operation, so it waits
	// while the Device has no site yet. What that site offers is not known
	// before then either.
	if placed, ok := c.Sites.(PlacedSites); ok && placed.Unplaced(device) {
		return decision{phase: ops.PhasePending, reason: ReasonDeviceUnplaced, message: "waiting for a site to serve the Device: its DeviceClaim, Rack or Facility is missing, could not be read, or names no site", retry: true}
	}
	// Rule 7, the kind's own checks, runs before the shared identity and
	// key checks, so a kind's more specific reason, such as a system UUID
	// that is not recorded, is the one reported.
	if kind.Check != nil {
		refusal := c.Registry.declaredRefusal(kind.GVK.Kind, kind.Check(ctx, admission))
		if refusal == nil || !refusal.Retry || refusal.Detail == "" {
			c.undecided.Delete(device.Name)
		}
		if refusal != nil {
			if refusal.Detail != "" && c.unlogged(device, operation, refusal) {
				log.FromContext(ctx).Info("the operation is not admitted", "device", device.Name, "kind", kind.GVK.Kind, "operation", operation.GetName(),
					"reason", refusal.Reason, "detail", refusal.Detail, "undecided", refusal.Retry)
			}
			// An undecided check is not a refusal: every row waits for
			// it, and a staff operation still expires if it is never
			// admitted.
			if refusal.Retry {
				return decision{phase: ops.PhasePending, reason: refusal.Reason, message: refusal.Message, retry: true}
			}
			if since := waitingSince(operation, custody); row.Queue && refusal.Wait > 0 && now.Before(since.Add(refusal.Wait)) {
				return decision{phase: ops.PhasePending, reason: refusal.Reason, message: "waiting: " + refusal.Message}
			}
			return fail(refusal.Reason, "%s", refusal.Message)
		}
	}
	// Preconditions 5 and 6: current discovery and a unique BMC key.
	if refusal := c.identityCurrent(kind, device, now); refusal != nil {
		if row.Queue || refusal.Retry {
			return decision{phase: ops.PhasePending, reason: refusal.Reason, message: refusal.Message, retry: refusal.Retry && !row.Queue}
		}
		return fail(refusal.Reason, "%s", refusal.Message)
	}
	if refusal := c.sharedKey(ctx, device); refusal != nil {
		if refusal.Retry {
			return decision{phase: ops.PhasePending, reason: refusal.Reason, message: refusal.Message, retry: true}
		}
		return fail(refusal.Reason, "%s", refusal.Message)
	}
	// Custody of the Device names no operation, but one admitted for an earlier
	// record of its server may still run. A BMC reset runs nothing on the host,
	// and its own check decides when Fleet may order one.
	if !kind.BMCOnly {
		earlier, err := c.earlierRun(ctx, device)
		switch {
		case err != nil:
			return decision{phase: ops.PhasePending, reason: ReasonOperationInProgress, message: "waiting: whether an operation still runs for an earlier record of this server could not be read", retry: true}
		case earlier != nil && row.Queue:
			return decision{phase: ops.PhasePending, reason: ReasonOperationInProgress, message: "waiting: " + earlier.String(), retry: true}
		case earlier != nil:
			return fail(ReasonOperationInProgress, "%s, and this operation never waits; submit a new one then", earlier)
		}
	}
	// Kind fields for the snapshot come from the same Device and clock the
	// checks saw.
	var extra map[string]string
	if kind.SnapshotExtra != nil {
		extra = kind.SnapshotExtra(admission)
		if err := validExtra(extra); err != nil {
			return fail(ReasonSnapshotInvalid, "%s", err.Error())
		}
	}
	return decision{row: row, extra: extra, site: c.onlySite(device)}
}

// onlySite is the one site that serves the Device, or "".
func (c *Coordinator) onlySite(device *inventory.Device) string {
	if serving := c.Sites.Serving(device); len(serving) == 1 {
		return serving[0]
	}
	return ""
}

// unlogged reports whether the refusal is not the one last logged for the
// Device. An undecided check runs every few seconds and mostly finds the same.
func (c *Coordinator) unlogged(device *inventory.Device, operation ops.Operation, refusal *Refusal) bool {
	if !refusal.Retry {
		return true
	}
	found := string(operation.GetUID()) + "/" + refusal.Reason + "/" + refusal.Detail
	last, _ := c.undecided.Swap(device.Name, found)
	return last != found
}

// fail is a decision that ends the operation Failed.
func fail(reason, format string, args ...any) decision {
	return decision{phase: ops.PhaseFailed, reason: reason, message: fmt.Sprintf(format, args...)}
}

// waitingSince is when the operation could first have been admitted: when it
// was created, or when the Device's last operation finished, if later. A
// Check refusal that waits counts its bound from here, so time spent queued
// behind another operation does not use the bound up.
func waitingSince(operation ops.Operation, custody *ops.DeviceCustody) time.Time {
	since := operation.GetCreationTimestamp().Time
	for _, last := range []*ops.OperationResult{custody.Spec.LastResult, custody.Spec.LastBMCResult} {
		if last != nil && last.FinishedAt.After(since) {
			since = last.FinishedAt.Time
		}
	}
	return since
}

// identityCurrent is precondition 5's discovery half. Identity is current when
// BMC discovery matched the recorded identity against this Device
// generation, completed an inventory read within DiscoveryMaxAge, and
// recorded the BMC key at the current endpoint.
func (c *Coordinator) identityCurrent(kind *Kind, device *inventory.Device, now time.Time) *Refusal {
	maxAge := c.config().DiscoveryMaxAge
	if kind.BMCOnly {
		maxAge = math.MaxInt64
	}
	return identityRefusal(device, now, maxAge)
}

// DiscoveryCurrent reports whether discovery evidence for the Device is
// current, by the same rule admission uses.
func DiscoveryCurrent(device *inventory.Device, now time.Time, maxAge time.Duration) bool {
	return identityRefusal(device, now, maxAge) == nil
}

// IdentityMismatched reports that discovery found the BMC reporting another
// identity than the Device records at its current generation.
func IdentityMismatched(device *inventory.Device) bool {
	condition := inventory.CurrentCondition(device, inventory.ConditionIdentityMatched)
	return condition != nil && condition.Status == metav1.ConditionFalse
}

func identityRefusal(device *inventory.Device, now time.Time, maxAge time.Duration) *Refusal {
	if device.Spec.BMC == nil || device.Spec.Identity.SystemUUID == "" {
		return refuse(ReasonDeviceIdentityMismatch, "the Device records no BMC endpoint or system UUID")
	}
	if IdentityMismatched(device) {
		return refuse(ReasonDeviceIdentityMismatch, "discovery found that the BMC reports another identity than the Device records")
	}
	// An edit to spec.addresses alone keeps the match current.
	condition := inventory.CurrentCondition(device, inventory.ConditionIdentityMatched)
	if condition == nil || condition.Status != metav1.ConditionTrue {
		return undecided(ReasonDiscoveryNotCurrent, "waiting for discovery to match the Device identity at its current generation")
	}
	discovery := device.Status.Discovery
	if discovery == nil || discovery.Inventory == nil || now.Sub(discovery.Inventory.ObservedAt.Time) > maxAge {
		if stuck := meta.FindStatusCondition(device.Status.Conditions, inventory.ConditionDiscovered); stuck != nil && stuck.Status == metav1.ConditionFalse && stuck.Reason == ReasonBMCRedfishStuck {
			return undecided(ReasonDiscoveryNotCurrent, "waiting for the BMC's Redfish service, which refuses every request including the anonymous service root, so discovery cannot read the BMC; reset the BMC out of band, for example with an IPMI cold reset")
		}
		if last := meta.FindStatusCondition(device.Status.Conditions, inventory.ConditionDiscovered); last != nil && last.Status != metav1.ConditionTrue && last.Message != "" {
			return undecided(ReasonDiscoveryNotCurrent, "waiting for discovery to read the BMC again: discovery is older than %s; its last read failed (%s): %s", maxAge, last.Reason, last.Message)
		}
		return undecided(ReasonDiscoveryNotCurrent, "waiting for discovery to read the BMC again: discovery is older than %s", maxAge)
	}
	if discovery.TLS == nil || discovery.TLS.PublicKeySHA256 == "" || discovery.TLS.Endpoint != device.Spec.BMC.Endpoint {
		return undecided(ReasonDiscoveryNotCurrent, "waiting for discovery to record the BMC key at the current endpoint")
	}
	return nil
}

func undecided(reason, format string, args ...any) *Refusal {
	refusal := refuse(reason, format, args...)
	refusal.Retry = true
	return refusal
}

// sharedKey is precondition 6: no other Device that is not retired records
// the same BMC key digest.
func (c *Coordinator) sharedKey(ctx context.Context, device *inventory.Device) *Refusal {
	digest := device.Status.Discovery.TLS.PublicKeySHA256
	var devices inventory.DeviceList
	if err := c.Client.List(ctx, &devices); err != nil {
		return undecided(ReasonSharedPublicKey, "waiting: the other Devices could not be read, so the BMC key cannot be shown unique")
	}
	for index := range devices.Items {
		other := &devices.Items[index]
		if other.UID == device.UID || inventory.LifecycleOf(other) == inventory.DeviceRetired {
			continue
		}
		if discovery := other.Status.Discovery; discovery != nil && discovery.TLS != nil && discovery.TLS.PublicKeySHA256 == digest {
			return refuse(ReasonSharedPublicKey, "another Device records the same BMC key")
		}
	}
	return nil
}

// admitOne writes the admission: one conditional custody update that names
// the operation, raises the fence, sets the deadline and retains the exact
// inputs and Device snapshot. Status is copied on the next reconcile.
func (c *Coordinator) admitOne(ctx context.Context, custody *ops.DeviceCustody, device *inventory.Device, kind *Kind, operation ops.Operation, d decision) (Outcome, error) {
	digest, err := kind.Digest(operation)
	if err != nil {
		return Outcome{}, err
	}
	// The Device must not change between the checks and the custody update.
	// If it did, discovery may have moved, so decide again.
	current := &inventory.Device{}
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(device), current); err != nil {
		return Outcome{}, err
	}
	if current.ResourceVersion != device.ResourceVersion {
		return Outcome{Changed: true}, nil
	}
	now := c.now()
	spec := &custody.Spec
	// The fence rises above every fence a site has seen, so a site never
	// takes this admission for one it already stored.
	seen, err := c.siteSeen(ctx, device)
	if err != nil {
		return Outcome{}, err
	}
	spec.Fence = max(spec.Fence, seen) + 1
	deadline := kind.Deadline
	if kind.DeadlineFor != nil {
		if d := kind.DeadlineFor(operation); d > 0 {
			deadline = d
		}
	}
	deadlineAt := metav1.NewTime(now.Add(deadline))
	recorded := snapshot(kind, operation, device, d.extra)
	// An operation that was admitted when its custody was lost is not sent again.
	// Its new admission takes a fence the run never had, so no late result
	// counts, keeps what the run was given, and holds the server until the
	// run's own deadline.
	if status := operation.OperationStatus(); ranBefore(status) {
		spec.Fence = max(spec.Fence, status.Fence+1)
		if status.Deadline != nil {
			deadlineAt = *status.Deadline
		}
		if status.InputDigest != "" && status.Snapshot != nil {
			digest, recorded = status.InputDigest, *status.Snapshot
		}
	}
	active := &ops.ActiveOperation{
		OperationReference: ops.OperationReference{Kind: kind.GVK.Kind, Name: operation.GetName()},
		Fence:              spec.Fence,
		Phase:              ops.PhaseAdmitted,
		AdmittedAt:         metav1.NewTime(now),
		Deadline:           deadlineAt,
		InputDigest:        digest,
		Snapshot:           recorded,
		Creator:            operation.Envelope().Creator,
		Site:               d.site,
	}
	spec.ActiveOperation = active
	// The sealed copy exists before custody names the operation, so the
	// courier never delivers an admission whose payload is missing.
	if d.bootstrap != nil {
		if ready, err := c.seal(ctx, operation, d.bootstrap.Payload); err != nil || !ready {
			return Outcome{Changed: true}, err
		}
	}
	// The operation records the admission before custody names it, so
	// custody never names an object that cannot prove it is the one
	// admitted. A conflict here admits nothing; the next pass decides again.
	if !admittedAt(operation, spec.Fence) {
		operation.OperationStatus().Admission = &ops.OperationAdmission{Fence: spec.Fence}
		if err := c.Client.Status().Update(ctx, operation); apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return Outcome{Changed: true}, nil
		} else if err != nil {
			return Outcome{}, err
		}
	}
	// A staff operation, and a free server's wipe that a service request
	// authorizes, hold a free server for the run, so no allocation claims it.
	if (d.row.Creator == CreatorStaff || d.row.Authority == AuthorityService || kind.BMCOnly) && spec.Holder.Type == ops.HolderNone {
		spec.Holder = ops.Holder{Type: ops.HolderService}
	}
	// A wipe a request made is not admitted for a Device that changed, was
	// deleted or was recorded again since the read above, such as one that is
	// being deleted now. The next pass decides it again.
	if wipe, ok := operation.(*ops.DeviceWipe); ok && wipe.Spec.WipeRequest != nil {
		if latest, err := c.device(ctx, device.Name); err != nil {
			return Outcome{}, err
		} else if latest == nil || latest.ResourceVersion != device.ResourceVersion {
			return Outcome{Changed: true}, nil
		}
	}
	outcome, err := c.writeCustody(ctx, custody)
	outcome.RequeueAfter = 0
	return outcome, err
}

func snapshot(kind *Kind, operation ops.Operation, device *inventory.Device, extra map[string]string) ops.DeviceSnapshot {
	out := ops.DeviceSnapshot{SystemUUID: device.Spec.Identity.SystemUUID, DeviceGeneration: device.Generation, Extra: extra}
	if device.Spec.BMC != nil {
		out.BMCEndpoint = device.Spec.BMC.Endpoint
	}
	if discovery := device.Status.Discovery; discovery != nil {
		if discovery.TLS != nil {
			out.BMCPublicKeySHA256 = discovery.TLS.PublicKeySHA256
		}
		if discovery.Inventory != nil {
			out.DiscoveryObservedAt = discovery.Inventory.ObservedAt.UTC().Format(time.RFC3339)
		}
	}
	if kind.BootInterface != nil {
		name := kind.BootInterface(operation)
		for _, iface := range device.Spec.Interfaces {
			if iface.Name == name {
				out.BootMACAddress = iface.MACAddress
			}
		}
	}
	return out
}

var extraKey = regexp.MustCompile(`^[a-z][A-Za-z0-9]{0,62}$`)

// validExtra bounds the fields a kind adds to the snapshot.
func validExtra(extra map[string]string) error {
	if len(extra) > 16 {
		return errors.New("a kind adds at most 16 snapshot fields")
	}
	for key, value := range extra {
		if !extraKey.MatchString(key) || len(value) > 256 {
			return fmt.Errorf("snapshot field %q is not a camelCase name with a value of at most 256 bytes", key)
		}
	}
	return nil
}

// setDeviceUID records the Device incarnation custody is for. Only the
// coordinator writes custody, so its label is written with custody's spec.
func setDeviceUID(custody *ops.DeviceCustody, device *inventory.Device) {
	labels := custody.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ops.LabelDeviceUID] = string(device.UID)
	custody.SetLabels(labels)
}
