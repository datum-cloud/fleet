package allocation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
)

// ConditionRecovered is the MachineAllocation condition a DeviceReleaseRecovery
// writes once it holds the allocation's server. Like ConditionReclaimed, it
// tells the Machine's handler that the server is gone for good.
const ConditionRecovered = "Recovered"

// ReasonStaffRecovery is the Recovered condition's reason.
const ReasonStaffRecovery = "StaffRecovery"

// ReasonRecoveredByStaff is the Machine's Bound and Ready reason once staff
// recovered its allocation's server.
const ReasonRecoveredByStaff = "RecoveredByStaff"

// Recovered reports whether a DeviceReleaseRecovery took the allocation's
// server. The condition is written only after custody names the recovery, so
// it holds in any phase.
func Recovered(allocation *fleetv1.MachineAllocation) bool {
	return apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionRecovered) != nil
}

// Reasons a recovery ends or waits for. Shared custody reasons, such as
// CreatorNotPermitted, OperationInProgress and Expired, keep their names.
const (
	RecoveryAuthorityInvalid    = "AuthorityInvalid"
	RecoverySystemUUIDMismatch  = "SystemUUIDMismatch"
	RecoveryAllocationMismatch  = "AllocationMismatch"
	RecoveryHolderChanged       = "HolderChanged"
	RecoveryInProgress          = "RecoveryInProgress"
	RecoveryNotStranded         = "NotStranded"
	RecoveryRecoversItself      = "RecoversItself"
	RecoveryHeldByCustomer      = "HeldByCustomer"
	RecoveryReleaseNotRequested = "ReleaseNotRequested"
	RecoveryNotRecoverable      = "NotRecoverable"
	RecoveryNothingCanWipe      = "NothingCanWipe"
	RecoveryNoCleaningPolicy    = "NoCleaningPolicy"
	RecoveryUndecided           = "Undecided"
	RecoveryReleased            = "Released"
)

// RecoveryResult is what one recovery pass did.
type RecoveryResult struct {
	// Done means nothing is left for the recovery: it ended and holds no
	// finalizer.
	Done bool
	// RequeueAfter is when a decision that waits falls due.
	RequeueAfter time.Duration
}

// Departure reports whether an allocation's project departed: it is gone, or
// was absent from the customer set on two consecutive good reads. known is
// false while that cannot be decided yet, and retry then says when to ask
// again.
type Departure func(ctx context.Context, allocation *fleetv1.MachineAllocation) (departed, known bool, retry time.Duration, err error)

// releaseRequested reports, from live reads, whether the allocation's release
// was asked for: its reservation was released under the Reclaim policy, or
// its Machine is being deleted or is gone.
func (a *Allocator) releaseRequested(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	if allocation.Spec.ReservedOnly {
		if due, err := a.reclaimDue(ctx, allocation); err != nil || due {
			return due, err
		}
	}
	if a.Machines == nil {
		return false, nil
	}
	owner := Owner(allocation)
	if !owner.Valid() {
		return false, nil
	}
	return a.Machines(ctx, owner)
}

// recoveryRetry is how soon an undecided acceptance is tried again.
const recoveryRetry = 5 * time.Second

// otherGates are the release gates that must close before a recovery wipes,
// in the order the machine lifecycle settles them: the server leaves the
// customer's networks and its installations end before it is wiped.
var otherGates = []ops.ReleaseGate{ops.GateOperations, ops.GateAccess, ops.GateNetwork, ops.GateAddress}

// Recover advances one DeviceReleaseRecovery by one step. The release
// controller is the only writer of a recovery's status. It decides only from
// live reads, records its acceptance before any effect, and changes custody
// only through the coordinator.
func (a *Allocator) Recover(ctx context.Context, key client.ObjectKey, departed Departure) (RecoveryResult, error) {
	recovery := &ops.DeviceReleaseRecovery{}
	if err := a.Releaser.Get(ctx, key, recovery); apierrors.IsNotFound(err) {
		return RecoveryResult{Done: true}, nil
	} else if err != nil {
		return RecoveryResult{}, err
	}
	switch recovery.Status.Phase {
	case "", ops.RecoveryPending:
		return a.acceptRecovery(ctx, recovery, departed)
	case ops.RecoveryAccepted:
		return RecoveryResult{}, a.takeRecovery(ctx, recovery)
	case ops.RecoveryWiping:
		return a.wipeRecovery(ctx, recovery)
	case ops.RecoveryReleasing:
		return RecoveryResult{}, a.finishRecovery(ctx, recovery)
	}
	return a.endRecovery(ctx, recovery)
}

// recoveryDecision is what acceptance decided: accept, wait, or end with a
// reason. An acceptance's message says when its policy is not the pinned one.
type recoveryDecision struct {
	acceptance *ops.RecoveryAcceptance
	wait       bool
	retry      time.Duration
	reason     string
	message    string
}

func refuseRecovery(reason, format string, args ...any) recoveryDecision {
	return recoveryDecision{reason: reason, message: fmt.Sprintf(format, args...)}
}

func waitRecovery(retry time.Duration, format string, args ...any) recoveryDecision {
	return recoveryDecision{wait: true, retry: retry, reason: RecoveryUndecided, message: fmt.Sprintf(format, args...)}
}

// acceptRecovery decides a Pending recovery. A recovery not accepted within
// the coordinator's staff expiry is Cancelled; a read that cannot decide keeps
// it Pending until then.
func (a *Allocator) acceptRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery, departed Departure) (RecoveryResult, error) {
	now, expiry := a.now(), a.Custody.StaffExpiry()
	if deadline := recovery.CreationTimestamp.Add(expiry); !now.Before(deadline) {
		message := "a recovery must be accepted within " + expiry.String()
		if status := recovery.Status; status.Phase == ops.RecoveryPending && status.Reason != "" {
			message += "; it was still pending with " + status.Reason + ": " + status.Message
		}
		return RecoveryResult{}, a.concludeRecovery(ctx, recovery, ops.RecoveryCancelled, custody.ReasonExpired, message)
	}
	decision := a.decideRecovery(ctx, recovery, departed)
	switch {
	case decision.wait:
		if err := a.pendRecovery(ctx, recovery, decision.reason, decision.message); err != nil {
			return RecoveryResult{}, err
		}
		retry := decision.retry
		if retry <= 0 {
			retry = recoveryRetry
		}
		return RecoveryResult{RequeueAfter: min(retry, recovery.CreationTimestamp.Add(expiry).Sub(now)+time.Second)}, nil
	case decision.acceptance == nil:
		return RecoveryResult{}, a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, decision.reason, decision.message)
	}
	// The finalizer comes first: a crash before the acceptance is written
	// leaves a Pending recovery that is decided again.
	if !slices.Contains(recovery.Finalizers, ops.RecoveryFinalizer) {
		recovery.Finalizers = append(recovery.Finalizers, ops.RecoveryFinalizer)
		if err := a.Releaser.Update(ctx, recovery); err != nil {
			return RecoveryResult{}, err
		}
	}
	recovery.Status.Acceptance = decision.acceptance
	recovery.Status.Phase, recovery.Status.Reason = ops.RecoveryAccepted, ""
	recovery.Status.Message = custody.BoundMessage(fmt.Sprintf("Accepted for %s at fence %d.%s", joinStates(decision.acceptance.States), decision.acceptance.Fence, decision.message))
	return RecoveryResult{}, a.Releaser.Status().Update(ctx, recovery)
}

func joinStates(states []ops.RecoveryState) string {
	words := make([]string, 0, len(states))
	for _, state := range states {
		words = append(words, string(state))
	}
	return strings.Join(words, " and ")
}

// pendRecovery records why a recovery waits, when that changed.
func (a *Allocator) pendRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery, reason, message string) error {
	message = custody.BoundMessage(message)
	status := &recovery.Status
	if status.Phase == ops.RecoveryPending && status.Reason == reason && status.Message == message {
		return nil
	}
	status.Phase, status.Reason, status.Message = ops.RecoveryPending, reason, message
	return a.Releaser.Status().Update(ctx, recovery)
}

// concludeRecovery ends a recovery with a phase and a reason.
func (a *Allocator) concludeRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery, phase ops.RecoveryPhase, reason, message string) error {
	finished := metav1.NewTime(a.now())
	status := &recovery.Status
	status.Phase, status.Reason, status.Message, status.FinishedAt = phase, reason, custody.BoundMessage(message), &finished
	return a.Releaser.Status().Update(ctx, recovery)
}

// decideRecovery checks a Pending recovery against live reads of the Device,
// its custody and the allocation the recovery names, and decides the state
// the server is stranded in.
func (a *Allocator) decideRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery, departed Departure) recoveryDecision {
	spec := recovery.Spec
	if class := a.Custody.Config.Principals.Classify(spec.Creator); class != custody.CreatorStaff {
		return refuseRecovery(custody.ReasonCreatorNotPermitted, "only staff recover a server; the creator is the %s", class)
	}
	if spec.Authority.ServiceRequest == nil || strings.TrimSpace(spec.Authority.ServiceRequest.Reason) == "" || spec.Authority.AllocationRef != nil {
		return refuseRecovery(RecoveryAuthorityInvalid, "a recovery is a service request with a reason, and names its allocation in spec.allocationRef")
	}
	if spec.AllocationRef.Name == "" {
		return refuseRecovery(RecoveryAllocationMismatch, "spec.allocationRef names no allocation")
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return refuseRecovery(custody.ReasonDeviceIdentityMismatch, "Device %s does not exist", spec.DeviceRef.Name)
	} else if err != nil {
		return waitRecovery(0, "the Device could not be read: %v", err)
	}
	if recovery.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return refuseRecovery(custody.ReasonDeviceIdentityMismatch, "the %s label does not match the Device", ops.LabelDeviceUID)
	}
	if recorded := device.Spec.Identity.SystemUUID; recorded == "" || !strings.EqualFold(recorded, spec.ExpectedSystemUUID) {
		return refuseRecovery(RecoverySystemUUIDMismatch, "expectedSystemUUID %s is not the Device's recorded system UUID", spec.ExpectedSystemUUID)
	}
	// A recovery is staff asking for a wipe, so a recorded workload stops it
	// too. A customer's own release is not refused.
	if record, err := custody.ExternalWorkload(ctx, a.Provider, device); err != nil {
		return waitRecovery(0, "the Devices that may record a running workload could not be read: %v", err)
	} else if record != "" {
		return refuseRecovery(custody.ReasonExternalWorkload, "%s", custody.ExternalWorkloadMessage(record))
	}
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: device.Name}, state); apierrors.IsNotFound(err) {
		return refuseRecovery(RecoveryNotStranded, "the Device has no custody")
	} else if err != nil {
		return waitRecovery(0, "custody could not be read: %v", err)
	}
	if state.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return refuseRecovery(RecoveryNotRecoverable, "custody is for an earlier incarnation of the Device")
	}
	holder := state.Spec.Holder
	if holder.Type != spec.ExpectedHolder || state.Spec.Fence != spec.ExpectedFence {
		return refuseRecovery(RecoveryHolderChanged, "the holder is %s at fence %d, and the recovery expects %s at fence %d", holder.Type, state.Spec.Fence, spec.ExpectedHolder, spec.ExpectedFence)
	}
	if holder.AllocationRef != nil && holder.AllocationRef.Name != spec.AllocationRef.Name {
		return refuseRecovery(RecoveryHolderChanged, "custody holds the Device for allocation %s, not %s", holder.AllocationRef.Name, spec.AllocationRef.Name)
	}
	if active := state.Spec.ActiveOperation; active != nil {
		return refuseRecovery(custody.ReasonOperationInProgress, "%s %s is running on the Device", active.Kind, active.Name)
	}
	takeover := false
	if held := holder.Recovery; held != nil {
		other := &ops.DeviceReleaseRecovery{}
		if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: held.Name}, other); err == nil && other.Status.Phase != ops.RecoveryFailed {
			return refuseRecovery(RecoveryInProgress, "recovery %s holds the Device and has not failed", held.Name)
		} else if err != nil && !apierrors.IsNotFound(err) {
			return waitRecovery(0, "recovery %s could not be read: %v", held.Name, err)
		}
		takeover = true
	}
	allocation := &fleetv1.MachineAllocation{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: spec.AllocationRef.Name}, allocation); apierrors.IsNotFound(err) {
		allocation = nil
	} else if err != nil {
		return waitRecovery(0, "allocation %s could not be read: %v", spec.AllocationRef.Name, err)
	}
	if uid := recovery.Labels[ops.LabelAllocationUID]; uid != "" && (allocation == nil || string(allocation.UID) != uid) {
		return refuseRecovery(RecoveryAllocationMismatch, "the %s label does not match allocation %s", ops.LabelAllocationUID, spec.AllocationRef.Name)
	}
	if allocation != nil && allocation.Spec.AllocationOnly && !allocation.Spec.Adopted() {
		return refuseRecovery(RecoveryNothingCanWipe, "allocation %s is allocation-only: no wipe can clean its server", allocation.Name)
	}
	live := allocation != nil && allocation.Spec.DeviceRef.Name == device.Name && allocation.Labels[fleetv1.LabelDeviceUID] == string(device.UID)
	phase, stop, stopMessage := "", "", ""
	if allocation != nil {
		phase = allocation.Status.Phase
		if cleaning := apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionCleaning); cleaning != nil && cleaning.Status == metav1.ConditionFalse {
			stop, stopMessage = cleaning.Reason, cleaning.Message
		}
	}
	// departure asks once whether the allocation's project departed.
	gone := false
	departure := func() *recoveryDecision {
		if departed == nil {
			return nil
		}
		is, known, retry, err := departed(ctx, allocation)
		if err != nil {
			wait := waitRecovery(0, "whether the project departed could not be read: %v", err)
			return &wait
		}
		if !known {
			wait := waitRecovery(retry, "waiting for a second read of the customers to show whether project %s departed", allocation.Spec.ConsumerRef.Name)
			return &wait
		}
		gone = is
		return nil
	}
	var states []ops.RecoveryState
	switch holder.Type {
	case ops.HolderRelease:
		switch {
		case takeover:
			states = []ops.RecoveryState{ops.RecoveryTakeover}
		case !live || phase != fleetv1.AllocationReleasing:
			return refuseRecovery(RecoveryNotStranded, "custody releases the server for allocation %s, which is not Releasing", spec.AllocationRef.Name)
		case stop == custody.ReasonWipeFailed:
			states = []ops.RecoveryState{ops.RecoveryWipeFailed}
		case stop == custody.ReasonWipeUnproven:
			states = []ops.RecoveryState{ops.RecoveryWipeUnproven}
		case stop == custody.ReasonNoWipeMethod:
			return refuseRecovery(RecoveryRecoversItself, "the release waits for its site to offer network boot, and goes on by itself once it does")
		case stop == custody.ReasonDriveMissing, stop == custody.ReasonDriveUncovered, stop == custody.ReasonNoDriveToWipe, stop == custody.ReasonDeviceRecreated:
			return refuseRecovery(RecoveryNotRecoverable, "the release stopped with %s, which a recovery's wipe cannot resolve: %s", stop, stopMessage)
		default:
			if wait := departure(); wait != nil {
				return *wait
			}
			if !gone {
				return refuseRecovery(RecoveryNotStranded, "the release of allocation %s goes on", allocation.Name)
			}
			states = []ops.RecoveryState{ops.RecoveryNotACustomer}
		}
	case ops.HolderAllocation:
		switch {
		case allocation == nil || phase == fleetv1.AllocationReleased || allocation.Spec.DeviceRef.Name != device.Name:
			states = []ops.RecoveryState{ops.RecoveryHolderEnded}
		case phase == fleetv1.AllocationActive || phase == fleetv1.AllocationReleasing:
			if wait := departure(); wait != nil {
				return *wait
			}
			if !gone {
				return refuseRecovery(RecoveryHeldByCustomer, "allocation %s holds the server for a project that is a customer", allocation.Name)
			}
			states = []ops.RecoveryState{ops.RecoveryNotACustomer}
		default:
			return refuseRecovery(RecoveryNotStranded, "allocation %s is %s and is being bound", allocation.Name, orPhase(phase))
		}
	case ops.HolderNone, ops.HolderService:
		if !live || phase != fleetv1.AllocationActive {
			return refuseRecovery(RecoveryNotStranded, "custody holds the server for nobody, and no Active allocation %s names it", spec.AllocationRef.Name)
		}
		occupant, err := custody.Occupant(ctx, a.Provider, device)
		if err != nil {
			return waitRecovery(0, "the allocations that name the Device could not be read: %v", err)
		}
		if occupant != allocation.Name {
			return refuseRecovery(RecoveryNotStranded, "allocation %s is not the server's occupant", allocation.Name)
		}
		// The release's CustodyLost condition says a release ran once; it
		// is not read as a release asked for now. Only live reads are.
		requested, unread := a.releaseRequested(ctx, allocation)
		if !requested {
			if wait := departure(); wait != nil {
				return *wait
			}
			if !gone && unread != nil {
				return waitRecovery(0, "whether allocation %s's release was asked for could not be read: %v", allocation.Name, unread)
			}
			if !gone {
				return refuseRecovery(RecoveryReleaseNotRequested, "custody lost allocation %s, whose Machine is live and asked for no release", allocation.Name)
			}
		}
		states = []ops.RecoveryState{ops.RecoveryCustodyLost}
		if gone {
			states = append(states, ops.RecoveryNotACustomer)
		}
	default:
		return refuseRecovery(RecoveryNotStranded, "the holder is %s", holder.Type)
	}
	var pin ops.RecoveryPin
	note := ""
	if live {
		pin = ops.RecoveryPin{CleaningPolicy: allocation.Spec.CleaningPolicy, Drives: slices.Clone(allocation.Spec.Drives), BootInterface: allocation.Spec.BootInterface,
			Physical: allocation.Spec.HTTPSInstall != nil || (a.PhysicalHTTPS && allocation.Spec.Adopted())}
		// The recovery plans its wipes from the same pin, unless the
		// capacity's policy differs only by covering such drives.
		if why := noErasePath(allocation, device); why != "" {
			current, err := custody.ReplacementPolicy(ctx, a.Provider, device, allocation)
			if errors.Is(err, cleaning.ErrNotReplaceable) {
				return refuseRecovery(RecoveryNoCleaningPolicy, "%s. A recovery cannot use the capacity's policy now: %v", why, err)
			} else if err != nil {
				return waitRecovery(0, "whether the capacity's cleaning policy may replace the pinned one could not be decided: %v", err)
			}
			note = fmt.Sprintf(" Its wipes use cleaning policy %s, which the capacity names now, and not the pinned %s, which has no rule for a drive behind a RAID controller.", current.Name, pin.CleaningPolicy.Name)
			pin.CleaningPolicy = current
		}
	} else {
		var err error
		if pin, err = a.capacityPin(ctx, device); errors.Is(err, errNoPin) {
			return refuseRecovery(RecoveryNoCleaningPolicy, "%v", err)
		} else if errors.Is(err, ErrAllocationOnly) {
			return refuseRecovery(RecoveryNothingCanWipe, "the server is bound allocation-only: no wipe can clean it")
		} else if err != nil {
			return waitRecovery(0, "the server's capacity could not be read: %v", err)
		}
	}
	if pin.BootInterface == "" {
		return refuseRecovery(RecoveryNothingCanWipe, "no boot interface is pinned for the server, so no wipe can boot it")
	}
	switch err := a.pinErasable(ctx, device, pin); {
	case errors.Is(err, ErrNoReleaseWipe):
		return refuseRecovery(custody.ReasonNoReleaseWipe, "%v", err)
	case errors.Is(err, ErrDrivesNotErasable):
		return refuseRecovery(custody.ReasonDrivesNotErasable, "%v", err)
	case err != nil:
		return waitRecovery(0, "whether the site erases the server's drives could not be read: %v", err)
	}
	digest, err := custody.SpecDigest(spec)
	if err != nil {
		return waitRecovery(0, "the recovery's spec could not be digested: %v", err)
	}
	return recoveryDecision{message: note, acceptance: &ops.RecoveryAcceptance{At: metav1.NewTime(a.now()), InputDigest: digest, Fence: state.Spec.Fence, Holder: holder.Type, States: states,
		AllocationPhase: phase, Departed: gone, Pin: pin}}
}

func orPhase(phase string) string {
	if phase == "" {
		return "Pending"
	}
	return phase
}

// errNoPin means no capacity gives the server a cleaning policy and manifest.
var errNoPin = errors.New("no capacity gives the server a cleaning policy")

// capacityPin is what a wipe is planned from when the allocation that held the
// server is deleted or names another Device: the policy its capacity names,
// the manifest of the drives discovery reports now, and the boot interface the
// allocator would pin.
func (a *Allocator) capacityPin(ctx context.Context, device *inventory.Device) (ops.RecoveryPin, error) {
	var capacities fleetv1.MachineCapacityList
	if err := a.Provider.List(ctx, &capacities, client.InNamespace(a.Namespace)); err != nil {
		return ops.RecoveryPin{}, err
	}
	var found *fleetv1.MachineCapacity
	for index := range capacities.Items {
		if candidate := &capacities.Items[index]; candidate.Spec.HasDevice() && candidate.Spec.DeviceName() == device.Name {
			found = candidate
		}
	}
	if found == nil {
		return ops.RecoveryPin{}, fmt.Errorf("%w: no capacity names Device %s", errNoPin, device.Name)
	}
	if a.allocationOnly(found) && found.Spec.Adoption == nil {
		return ops.RecoveryPin{}, ErrAllocationOnly
	}
	policy, err := a.pinCleaning(ctx, found)
	if errors.Is(err, ErrCleaningUncovered) {
		return ops.RecoveryPin{}, fmt.Errorf("%w: %v", errNoPin, err)
	} else if err != nil {
		return ops.RecoveryPin{}, err
	}
	drives, err := cleaning.Manifest(policy.Spec, cleaning.StorageOf(device))
	if err != nil {
		return ops.RecoveryPin{}, fmt.Errorf("%w: capacity %s: %v", errNoPin, found.Name, err)
	}
	boot := a.BootInterface
	switch {
	case found.Spec.Adoption != nil:
		if boot, err = a.adoptedBoot(found); err != nil {
			return ops.RecoveryPin{}, fmt.Errorf("%w: %v", errNoPin, err)
		}
	case a.PhysicalHTTPS:
		boot = found.Spec.HTTPSInstall.BootInterface
	}
	return ops.RecoveryPin{CleaningPolicy: policy, Drives: drives, BootInterface: boot, Physical: a.PhysicalHTTPS}, nil
}

// takeRecovery moves custody to the recovery's release, marks the allocation,
// and starts the wipes. A refusal ends the recovery and leaves custody as it
// was.
func (a *Allocator) takeRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery) error {
	accepted := recovery.Status.Acceptance
	if accepted == nil || len(accepted.States) == 0 {
		return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, RecoveryNotRecoverable, "the recovery records no acceptance")
	}
	device, allocation := recovery.Spec.DeviceRef.Name, recovery.Spec.AllocationRef.Name
	err := a.Custody.Recover(ctx, device, custody.RecoverRequest{Recovery: recovery.Name, Allocation: allocation, DeviceUID: types.UID(recovery.Labels[ops.LabelDeviceUID]),
		Holder: accepted.Holder, Fence: accepted.Fence, State: accepted.States[0]})
	switch {
	case errors.Is(err, custody.ErrRecoveryHeld):
		return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, RecoveryInProgress, err.Error())
	case errors.Is(err, custody.ErrUnavailable):
		return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, RecoveryHolderChanged, err.Error())
	case err != nil:
		return err
	}
	if current, err := a.recoveredAllocation(ctx, recovery); err != nil {
		return err
	} else if current != nil && current.Status.Phase != fleetv1.AllocationReleased {
		condition := metav1.Condition{Type: ConditionRecovered, Status: metav1.ConditionTrue, Reason: ReasonStaffRecovery, ObservedGeneration: current.Generation, LastTransitionTime: metav1.NewTime(a.now()),
			Message: custody.BoundMessage("DeviceReleaseRecovery " + recovery.Name + " takes the server back and wipes it.")}
		if apiMeta.SetStatusCondition(&current.Status.Conditions, condition) {
			if err := a.Provider.Status().Update(ctx, current); err != nil {
				return err
			}
		}
	}
	recovery.Status.Phase, recovery.Status.Reason, recovery.Status.Message = ops.RecoveryWiping, "", custody.BoundMessage(fmt.Sprintf("The recovery holds the server and wipes it under cleaning policy %s.", accepted.Pin.CleaningPolicy.Name))
	return a.Releaser.Status().Update(ctx, recovery)
}

// recoveredAllocation reads the recovery's allocation when it still names the
// recovery's Device incarnation, or returns nil. A HolderEnded recovery never
// touches its allocation.
func (a *Allocator) recoveredAllocation(ctx context.Context, recovery *ops.DeviceReleaseRecovery) (*fleetv1.MachineAllocation, error) {
	if accepted := recovery.Status.Acceptance; accepted != nil && slices.Contains(accepted.States, ops.RecoveryHolderEnded) {
		return nil, nil
	}
	allocation := &fleetv1.MachineAllocation{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: recovery.Spec.AllocationRef.Name}, allocation); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if allocation.Spec.DeviceRef.Name != recovery.Spec.DeviceRef.Name || allocation.Labels[fleetv1.LabelDeviceUID] != recovery.Labels[ops.LabelDeviceUID] {
		return nil, nil
	}
	return allocation, nil
}

// driveRelease advances the release of the recovery's allocation by one step,
// as a reclaim does: no Machine handler releases the allocation of a project
// that departed, or one whose custody was lost. Release is safe to run beside
// the Machine's handler. Its quota is returned through the Machine the
// allocation names; a quota system returns nothing for a consumer that is gone.
func (a *Allocator) driveRelease(ctx context.Context, recovery *ops.DeviceReleaseRecovery) (*fleetv1.MachineAllocation, error) {
	allocation, err := a.recoveredAllocation(ctx, recovery)
	if err != nil || allocation == nil || allocation.Status.Phase == fleetv1.AllocationReleased {
		return allocation, err
	}
	if _, err := a.Release(ctx, allocation, Owner(allocation)); err != nil {
		return allocation, err
	}
	return allocation, nil
}

// recoveryCustody reads the recovery's Device's custody, or nil.
func (a *Allocator) recoveryCustody(ctx context.Context, recovery *ops.DeviceReleaseRecovery) (*ops.DeviceCustody, error) {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: recovery.Spec.DeviceRef.Name}, state); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return state, nil
}

// heldBy reports whether custody is a release of the recovery's allocation
// that the recovery holds.
func heldBy(state *ops.DeviceCustody, recovery *ops.DeviceReleaseRecovery) bool {
	if state == nil {
		return false
	}
	holder := state.Spec.Holder
	return holder.Type == ops.HolderRelease && holder.AllocationRef != nil && holder.AllocationRef.Name == recovery.Spec.AllocationRef.Name &&
		holder.Recovery != nil && holder.Recovery.Name == recovery.Name
}

// wipeRecovery drives the allocation's release up to its Cleaning gate, then
// the recovery's own wipes, each recorded before it is created. The recovery
// gets three tries of its own; a physical server's wipe counts only with
// physical evidence for every drive. A proven wipe closes the Cleaning gate.
func (a *Allocator) wipeRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery) (RecoveryResult, error) {
	if _, err := a.driveRelease(ctx, recovery); err != nil {
		return RecoveryResult{}, err
	}
	state, err := a.recoveryCustody(ctx, recovery)
	if err != nil {
		return RecoveryResult{}, err
	}
	if !heldBy(state, recovery) {
		// The gate may have closed just before a crash.
		if a.proven(ctx, recovery) == nil {
			return RecoveryResult{}, a.toReleasing(ctx, recovery)
		}
		return RecoveryResult{}, a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, RecoveryHolderChanged, "custody no longer names the recovery")
	}
	gates := state.Spec.Holder.OpenGates
	if !slices.Contains(gates, ops.GateCleaning) {
		return RecoveryResult{}, a.toReleasing(ctx, recovery)
	}
	for _, gate := range otherGates {
		if slices.Contains(gates, gate) {
			// The release closes the gates before Cleaning first.
			return RecoveryResult{}, nil
		}
	}
	wipes := recovery.Status.Wipes
	if len(wipes) == 0 {
		return RecoveryResult{}, a.startRecoveryWipe(ctx, recovery, ops.RecoveryWipe{Name: custody.WipeName(recovery.Name, 1), Step: 1})
	}
	current := wipes[len(wipes)-1]
	wipe := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: current.Name}, wipe); apierrors.IsNotFound(err) {
		// The record was written and the create was lost.
		return RecoveryResult{}, a.startRecoveryWipe(ctx, recovery, ops.RecoveryWipe{Name: current.Name, Step: current.Step})
	} else if err != nil {
		return RecoveryResult{}, err
	}
	if !wipe.Status.Phase.Ended() {
		return RecoveryResult{}, nil
	}
	reason := wipe.Status.Reason
	if wipe.Status.Phase == ops.PhaseSucceeded {
		if err := a.proven(ctx, recovery); err == nil {
			if err := a.Custody.CloseRecoveryGate(ctx, recovery.Spec.DeviceRef.Name, recovery.Spec.AllocationRef.Name, recovery.Name); errors.Is(err, custody.ErrUnavailable) {
				return RecoveryResult{}, a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, RecoveryHolderChanged, err.Error())
			} else if err != nil {
				return RecoveryResult{}, err
			}
			if err := a.recordWipeEnd(ctx, recovery, wipe.Status.Phase, reason); err != nil {
				return RecoveryResult{}, err
			}
			return RecoveryResult{}, a.toReleasing(ctx, recovery)
		}
		reason = custody.ReasonWipeUnproven
	}
	if err := a.recordWipeEnd(ctx, recovery, wipe.Status.Phase, reason); err != nil {
		return RecoveryResult{}, err
	}
	names := make([]string, 0, len(recovery.Status.Wipes))
	unproven := 0
	for _, recorded := range recovery.Status.Wipes {
		names = append(names, recorded.Name)
		if recorded.Phase == ops.PhaseSucceeded && recorded.Reason == custody.ReasonWipeUnproven {
			unproven++
		}
	}
	failed, err := a.failedSteps(ctx, names)
	if err != nil {
		return RecoveryResult{}, err
	}
	if failed+unproven >= maxWipeSteps || len(names) >= ops.MaxRecoveryWipes {
		final := custody.ReasonWipeFailed
		if reason == custody.ReasonWipeUnproven {
			final = custody.ReasonWipeUnproven
		}
		return RecoveryResult{}, a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, final, fmt.Sprintf("wipe %s, the last of %d, ended %s: %s", wipe.Name, len(names), orDefault(reason, string(wipe.Status.Phase)), wipe.Status.Message))
	}
	step := current.Step + 1
	return RecoveryResult{}, a.startRecoveryWipe(ctx, recovery, ops.RecoveryWipe{Name: custody.WipeName(recovery.Name, step), Step: step})
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// proven returns nil when the recovery's last recorded wipe succeeded and, on a
// physical server, its evidence proves every drive erased.
func (a *Allocator) proven(ctx context.Context, recovery *ops.DeviceReleaseRecovery) error {
	wipes := recovery.Status.Wipes
	if len(wipes) == 0 {
		return errors.New("the recovery made no wipe")
	}
	wipe := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: wipes[len(wipes)-1].Name}, wipe); err != nil {
		return err
	}
	if wipe.Status.Phase != ops.PhaseSucceeded {
		return fmt.Errorf("wipe %s is %s", wipe.Name, wipe.Status.Phase)
	}
	if accepted := recovery.Status.Acceptance; accepted != nil && accepted.Pin.Physical {
		return custody.PhysicalWipeProven(wipe, wipe.Status.Evidence)
	}
	return nil
}

// recordWipeEnd records how the recovery's last wipe ended.
func (a *Allocator) recordWipeEnd(ctx context.Context, recovery *ops.DeviceReleaseRecovery, phase ops.Phase, reason string) error {
	last := &recovery.Status.Wipes[len(recovery.Status.Wipes)-1]
	if last.Phase == phase && last.Reason == reason {
		return nil
	}
	last.Phase, last.Reason = phase, reason
	return a.Releaser.Status().Update(ctx, recovery)
}

func (a *Allocator) toReleasing(ctx context.Context, recovery *ops.DeviceReleaseRecovery) error {
	recovery.Status.Phase, recovery.Status.Reason, recovery.Status.Message = ops.RecoveryReleasing, "", "A wipe proved the server clean; the release finishes."
	return a.Releaser.Status().Update(ctx, recovery)
}

// startRecoveryWipe records the wipe in the recovery's status, then creates
// it, so a crash between the two creates the same wipe again. Its plan comes
// from the shared planner: the cleaning policy and manifest the recovery
// accepted, and the drives discovery reports now. A drive that cannot be
// cleaned, or a site that cannot boot the wipe, ends the recovery before any
// wipe is made.
func (a *Allocator) startRecoveryWipe(ctx context.Context, recovery *ops.DeviceReleaseRecovery, reference ops.RecoveryWipe) error {
	accepted := recovery.Status.Acceptance
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: recovery.Spec.DeviceRef.Name}, device); err != nil {
		return err
	}
	if string(device.UID) != recovery.Labels[ops.LabelDeviceUID] {
		return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, RecoveryNotRecoverable, "the Device was deleted and recorded again")
	}
	pin := accepted.Pin
	plan, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(device), nil)
	if err != nil {
		return fmt.Errorf("plan the recovery's wipe: %w", err)
	}
	if len(plan) == 0 {
		if pin.Physical || len(pin.Drives) != 0 {
			return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, custody.ReasonNoDriveToWipe, "the plan for the server covers no drive, so a wipe would prove nothing")
		}
		// The server had no drive when it was bound: there is nothing to
		// clean, as a release with no drive cleans nothing.
		if err := a.Custody.CloseRecoveryGate(ctx, device.Name, recovery.Spec.AllocationRef.Name, recovery.Name); errors.Is(err, custody.ErrUnavailable) {
			return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, RecoveryHolderChanged, err.Error())
		} else if err != nil {
			return err
		}
		return a.toReleasing(ctx, recovery)
	}
	if blocked := blockedReason(plan, cleaning.StorageOf(device), pin.CleaningPolicy); blocked != nil {
		return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, blocked.Reason, blocked.Message)
	}
	if err := a.networkBootOffered(ctx, device); errors.Is(err, ErrNoWipeMethod) {
		return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, custody.ReasonNoWipeMethod, "the site offers no network boot, the only method a wipe uses")
	} else if err != nil {
		return err
	}
	if len(recovery.Status.Wipes) == 0 || recovery.Status.Wipes[len(recovery.Status.Wipes)-1].Name != reference.Name {
		if len(recovery.Status.Wipes) >= ops.MaxRecoveryWipes {
			return a.concludeRecovery(ctx, recovery, ops.RecoveryFailed, custody.ReasonWipeFailed, "the recovery made its last wipe")
		}
		recovery.Status.Wipes = append(recovery.Status.Wipes, reference)
		if err := a.Releaser.Status().Update(ctx, recovery); err != nil {
			return err
		}
	}
	allocation := recovery.Spec.AllocationRef.Name
	wipe := &ops.DeviceWipe{
		ObjectMeta: metav1.ObjectMeta{Name: reference.Name, Namespace: a.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceWipeSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: a.ReleaseCreator, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation}}},
			Step:              reference.Step,
			Policy:            pin.CleaningPolicy.CleaningPolicyReference,
			Assurance:         pin.CleaningPolicy.Spec.Assurance,
			Drives:            plan,
			BootInterface:     pin.BootInterface,
			Recovery:          &ops.LocalReference{Name: recovery.Name},
		},
	}
	// An existing wipe keeps the boot address it was created with.
	existing := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKeyFromObject(wipe), existing); err == nil {
		wipe.Spec.BootNetwork = existing.Spec.BootNetwork
		wipe.Spec.Drives = existing.Spec.Drives
		return matchExisting(wipe, existing)
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	// The boot NIC source reads the allocation the wipe's authority names.
	// It may be deleted, so it is described from the recovery.
	view := &fleetv1.MachineAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: allocation, Namespace: a.Namespace, Labels: map[string]string{fleetv1.LabelDeviceUID: string(device.UID)}},
		Spec:       fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: device.Name}, BootInterface: pin.BootInterface},
	}
	network, err := a.claimBootNetwork(ctx, a.wipeClaims(), recoveryRecord{a, recovery}, view, "DeviceWipe", reference.Name)
	if err != nil {
		return err
	}
	wipe.Spec.BootNetwork = network
	return a.createOnce(ctx, a.Releaser, wipe, &ops.DeviceWipe{})
}

// finishRecovery lets the release finish once the gate closed: the Machine's
// handler, or the recovery for an allocation no handler releases, returns the
// quota and marks the allocation Released, and the coordinator returns the
// Device to None. The recovery succeeds once custody no longer names it, the
// allocation is Released or gone, and its wipes' boot claims are released.
func (a *Allocator) finishRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery) error {
	if _, err := a.driveRelease(ctx, recovery); err != nil {
		return err
	}
	state, err := a.recoveryCustody(ctx, recovery)
	if err != nil {
		return err
	}
	allocation, err := a.recoveredAllocation(ctx, recovery)
	if err != nil {
		return err
	}
	if heldBy(state, recovery) || (allocation != nil && allocation.Status.Phase != fleetv1.AllocationReleased) {
		return nil
	}
	none, err := a.releaseClaims(ctx, recoveryRecord{a, recovery}, true, a.wipeRequesters())
	if err != nil || !none {
		return err
	}
	return a.concludeRecovery(ctx, recovery, ops.RecoverySucceeded, RecoveryReleased, "The server is wiped and released.")
}

// endRecovery releases the boot claims of an ended recovery's wipes, then
// removes its finalizer. While a failed recovery still holds the Device, only
// the claims of its ended wipes are released, under the same rules as a
// release's.
func (a *Allocator) endRecovery(ctx context.Context, recovery *ops.DeviceReleaseRecovery) (RecoveryResult, error) {
	if !slices.Contains(recovery.Finalizers, ops.RecoveryFinalizer) {
		return RecoveryResult{Done: true}, nil
	}
	state, err := a.recoveryCustody(ctx, recovery)
	if err != nil {
		return RecoveryResult{}, err
	}
	none, err := a.releaseClaims(ctx, recoveryRecord{a, recovery}, !heldBy(state, recovery), a.wipeRequesters())
	if err != nil || !none {
		return RecoveryResult{}, err
	}
	recovery.Finalizers = slices.DeleteFunc(recovery.Finalizers, func(f string) bool { return f == ops.RecoveryFinalizer })
	if err := a.Releaser.Update(ctx, recovery); err != nil {
		return RecoveryResult{}, err
	}
	return RecoveryResult{Done: true}, nil
}

// recoveryRecord records boot claims in a recovery's status, with the release
// controller's client. Only the recovery's own wipes are its.
type recoveryRecord struct {
	a        *Allocator
	recovery *ops.DeviceReleaseRecovery
}

func (r recoveryRecord) owner() string  { return r.recovery.Spec.AllocationRef.Name }
func (r recoveryRecord) device() string { return r.recovery.Spec.DeviceRef.Name }

func (r recoveryRecord) records() []fleetv1.BootClaimRecord {
	out := make([]fleetv1.BootClaimRecord, 0, len(r.recovery.Status.BootClaims))
	for _, record := range r.recovery.Status.BootClaims {
		out = append(out, fleetv1.BootClaimRecord(record))
	}
	return out
}

func (r recoveryRecord) owns(kind, operation string) bool {
	return kind == "DeviceWipe" && slices.ContainsFunc(r.recovery.Status.Wipes, func(wipe ops.RecoveryWipe) bool { return wipe.Name == operation })
}

func (r recoveryRecord) save(ctx context.Context, records []fleetv1.BootClaimRecord) error {
	r.recovery.Status.BootClaims = make([]ops.BootClaimRecord, 0, len(records))
	for _, record := range records {
		r.recovery.Status.BootClaims = append(r.recovery.Status.BootClaims, ops.BootClaimRecord(record))
	}
	return r.a.Releaser.Status().Update(ctx, r.recovery)
}

func (r recoveryRecord) reread(ctx context.Context) error {
	stored := &ops.DeviceReleaseRecovery{}
	if err := r.a.Releaser.Get(ctx, client.ObjectKeyFromObject(r.recovery), stored); err != nil {
		return err
	}
	*r.recovery = *stored.DeepCopy()
	return nil
}
