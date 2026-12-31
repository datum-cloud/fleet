package allocation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// PowerAction maps a Machine's powerState to the power action that applies
// it, as #173 defines: On is On, and Off is ForceOff.
func PowerAction(state string) (ops.PowerAction, error) {
	switch state {
	case "On":
		return ops.PowerOn, nil
	case "Off":
		return ops.PowerForceOff, nil
	}
	return "", fmt.Errorf("%w: powerState %q is neither On nor Off", ErrUnsupported, state)
}

// PowerRequest is where a Machine's power request stands after one pass.
type PowerRequest struct {
	// Operation is the one this pass created or found under the Machine's
	// generation, or nil when none was due.
	Operation *ops.DevicePowerOperation
	// Operations are the allocation's power operations in any phase,
	// Operation included.
	Operations []*ops.DevicePowerOperation
	// Asked reports that powerState is a request of the Machine's owner.
	Asked bool
	// Busy reports that another operation holds the server, so the setting
	// waits for it to end.
	Busy bool
	// Retry is when the setting may be tried again, after the last attempt
	// ended without the setting shown or the server left it again. Zero
	// means at once, or never.
	Retry time.Time
	// Exhausted reports that the last attempt showed that the server does
	// not offer the action, so nothing is tried until the setting changes.
	Exhausted bool
	// Last is the newest ended attempt to apply the current powerState, or
	// nil.
	Last *ops.DevicePowerOperation
}

// Pending returns the newest operation that custody has not ended, or nil.
func (r *PowerRequest) Pending() *ops.DevicePowerOperation { return pendingPower(r.Operations) }

// Restart returns the operation that carries the restart token, or nil.
func (r *PowerRequest) Restart(token string) *ops.DevicePowerOperation {
	for _, operation := range r.Operations {
		if operation.Spec.RestartRequest == token {
			return operation
		}
	}
	return nil
}

func (r *PowerRequest) due(operation *ops.DevicePowerOperation) *PowerRequest {
	r.Operation = operation
	if !slices.ContainsFunc(r.Operations, func(existing *ops.DevicePowerOperation) bool { return existing.Name == operation.Name }) {
		r.Operations = append(r.Operations, operation)
	}
	return r
}

// Power is RequestPower for a caller that needs only the operation.
func (a *Allocator) Power(ctx context.Context, allocation *fleetv1.MachineAllocation, owner Machine, machine *fleetv1.Machine) (*ops.DevicePowerOperation, error) {
	request, err := a.RequestPower(ctx, allocation, owner, machine)
	if request == nil {
		return nil, err
	}
	return request.Operation, err
}

// RequestPower creates the DevicePowerOperation that applies a Machine's
// power setting or its restart request, when one is due, and returns where
// the request stands. Owner is the Machine's identity, whose allocation is
// the one given. It is create-only: a retry finds the same operation by
// name.
//
// A restart request comes first. Each value of spec.restartRequest asks for
// one restart: it is due unless the allocation recorded it when it was
// made, its status records it as the last one served, or an operation of
// this allocation already carries it, in any phase. The status is written,
// with the version read, before the operation is created, so deleting old
// operations never makes a served token look new. A crash between the two
// writes loses that restart, which its owner asks for again with a new
// token, and never repeats one on the server. The restart is named from the
// Machine generation, and is created whatever the observed power: the site
// refuses one for a server that is off.
//
// powerState is a lasting setting. Every decision needs a current reading,
// the power the projector wrote with its time: a stale reading or Unknown
// starts nothing, so no server is forced to a state before its power is
// known. A current reading that differs from the setting creates an
// operation unless one is pending or running, another operation holds the
// server, or the retry wait has not passed. The operation is named from the
// reading that showed the difference, so one reading never sends two
// commands. After an attempt ends, failed or not, the next waits for a newer
// current reading that differs and a wait that doubles from a minute to an
// hour, counted from this generation's attempts in a row. See retryAt for
// what ends a row.
// An attempt that never ran is tried again at once, and one that showed the
// server does not offer the action is not tried again until the setting
// changes. An unset powerState leaves the Machine's power unmanaged.
//
// A newer setting replaces a pending operation for another action through
// the power kind's supersede rule, even on a reading that is not current,
// or the older request would undo it once it ran.
//
// An adopted allocation serves powerState only once the Machine's owner has
// changed it from the value it carried at the bind, so a server that runs a
// workload is never powered to match a value nobody asked for after the
// bind. A restart, or any later generation that leaves powerState alone,
// does not make that value a request.
func (a *Allocator) RequestPower(ctx context.Context, allocation *fleetv1.MachineAllocation, owner Machine, machine *fleetv1.Machine) (*PowerRequest, error) {
	if allocation.Status.Phase != fleetv1.AllocationActive {
		return nil, ErrReleased
	}
	// The allocation belongs to this Machine only if its name is the one the
	// Machine's incarnation derives, and it records the same Machine and
	// consumer. A same-name Machine never inherits it.
	if owner.UID != machine.UID || owner.Namespace != machine.Namespace || owner.Name != machine.Name || allocation.Name != Name(owner) ||
		allocation.Spec.ConsumerRef != owner.Consumer || allocation.Spec.MachineRef != owner.reference() ||
		allocation.Labels[fleetv1.LabelMachineUID] != string(owner.UID) || allocation.Labels[fleetv1.LabelConsumerUID] != string(owner.ConsumerUID) {
		return nil, ErrConflict
	}
	// An adopted allocation made before the bind-time value was recorded
	// keeps the first value read, empty or not, so a request that follows an
	// empty first read is still a change from it.
	if AwaitsFirstPowerRead(allocation) {
		recorded, err := a.recordFirstSeenPower(ctx, allocation, machine)
		if err != nil {
			return nil, err
		}
		allocation = recorded
	}
	if machine.Spec.PowerState == "" && machine.Spec.RestartRequest == "" {
		return &PowerRequest{}, nil
	}
	if allocation.Spec.AllocationOnly {
		return nil, ErrAllocationOnly
	}
	operations, err := a.PowerOperations(ctx, allocation)
	if err != nil {
		return nil, err
	}
	out := &PowerRequest{Operations: operations}
	if request := machine.Spec.RestartRequest; request != "" && request != allocation.Spec.InitialRestartRequest && request != allocation.Status.LastRestartRequest &&
		!slices.ContainsFunc(operations, func(operation *ops.DevicePowerOperation) bool { return operation.Spec.RestartRequest == request }) {
		operation, err := a.restart(ctx, allocation, machine)
		if err != nil {
			return nil, err
		}
		return out.due(operation), nil
	}
	if machine.Spec.PowerState == "" {
		return out, nil
	}
	if allocation.Spec.Adopted() {
		asked, err := a.adoptedPowerAsked(ctx, allocation, machine)
		if err != nil {
			return nil, err
		}
		if !asked {
			return out, nil
		}
	}
	out.Asked = true
	action, err := PowerAction(machine.Spec.PowerState)
	if err != nil {
		return nil, err
	}
	out.Last = lastAttempt(operations, machine.Generation, action)
	reading := a.reading(machine)
	if pending := pendingPower(operations); pending != nil {
		// A request for another action that has not run yet would undo the
		// setting the Machine now states, so a newer one replaces it. A
		// restart of this generation runs first.
		if pending.Spec.Action == action && pending.Spec.RestartRequest == "" {
			return out.due(pending), nil
		}
		if pending.Spec.Action == action || pending.Spec.RestartRequest != "" && (pending.Spec.MachineGeneration == machine.Generation || !reading.current) || reading.at.IsZero() {
			return out, nil
		}
		return a.applySetting(ctx, out, allocation, machine, action, reading.at)
	}
	if !reading.current || reading.state == machine.Spec.PowerState {
		return out, nil
	}
	busy, err := a.serverBusy(ctx, allocation)
	if err != nil {
		return nil, err
	}
	if out.Busy = busy; busy {
		return out, nil
	}
	if out.Last != nil {
		switch retryClass(out.Last) {
		case RetryNever:
			out.Exhausted = true
			return out, nil
		case RetryAfterWait:
			out.Retry = retryAt(operations, machine.Generation, action, machine.Status.Power.PendingSince)
			// Only a reading taken after the last attempt ended, and after
			// the wait, asks again.
			if reading.at.Before(out.Retry) {
				return out, nil
			}
			out.Retry = time.Time{}
		}
	}
	return a.applySetting(ctx, out, allocation, machine, action, reading.at)
}

// applySetting creates the operation that applies the setting for the
// reading taken at the time given, or finds the one already made for it.
func (a *Allocator) applySetting(ctx context.Context, out *PowerRequest, allocation *fleetv1.MachineAllocation, machine *fleetv1.Machine, action ops.PowerAction, at time.Time) (*PowerRequest, error) {
	operation := a.powerOperation(allocation, machine, action)
	readingAt := metav1.NewTime(at.UTC().Truncate(time.Second))
	operation.Name = custody.PowerSettingName(allocation.Name, machine.Generation, readingAt.Time)
	operation.Spec.ReadingAt = &readingAt
	if existing := slices.IndexFunc(out.Operations, func(existing *ops.DevicePowerOperation) bool { return existing.Name == operation.Name }); existing >= 0 {
		// This reading already sent its one command.
		return out, nil
	}
	if err := a.createOnce(ctx, a.Provider, operation, &ops.DevicePowerOperation{}); err != nil {
		return nil, err
	}
	return out.due(operation), nil
}

// powerReading is the Machine's projected power, and whether it is current.
type powerReading struct {
	state   string
	at      time.Time
	current bool
}

// reading reads the power the projector wrote. A reading time ahead of the
// allocator's clock counts as current.
func (a *Allocator) reading(machine *fleetv1.Machine) powerReading {
	power := machine.Status.Power
	if power == nil || (power.State != "On" && power.State != "Off") || power.ObservedAt == nil {
		return powerReading{}
	}
	return powerReading{state: power.State, at: power.ObservedAt.Time, current: a.now().Sub(power.ObservedAt.Time) <= fleetv1.PowerReadingStaleAfter}
}

// serverBusy reports that custody runs an operation that is not one of this
// allocation's power operations, such as an installation, a wipe or a
// management session. The setting waits for it to end; its final reading
// then decides.
func (a *Allocator) serverBusy(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, state); apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	active := state.Spec.ActiveOperation
	if active == nil {
		return false, nil
	}
	return active.Kind != "DevicePowerOperation" || !strings.HasPrefix(active.Name, allocation.Name+"-power-"), nil
}

// SettingRetryClass is when an attempt to apply powerState that ended
// without the setting shown is tried again.
type SettingRetryClass int

const (
	// RetryAfterWait: after the doubling wait and a newer current reading.
	RetryAfterWait SettingRetryClass = iota
	// RetryNow: the attempt never ran, so the next current reading asks
	// again.
	RetryNow
	// RetryNever: the server does not offer the action. Nothing is tried
	// until the setting changes.
	RetryNever
)

// SettingRetry classifies how an attempt ended by its reason.
func SettingRetry(reason string) SettingRetryClass {
	switch reason {
	case custody.ReasonUnsupportedKind, custody.ReasonResetTypeNotOffered:
		return RetryNever
	case custody.ReasonOperationInProgress, custody.ReasonDiscoveryNotCurrent, custody.ReasonDeviceUnplaced, custody.ReasonWorkerRunning,
		custody.ReasonStale, custody.ReasonExpired, custody.ReasonSuperseded, custody.ReasonWithdrawn, custody.ReasonStopped:
		return RetryNow
	}
	return RetryAfterWait
}

// retryClass is SettingRetry for an ended attempt. One that succeeded waits
// as a failed one does, because it is asked for again only when the server
// has left the setting.
func retryClass(attempt *ops.DevicePowerOperation) SettingRetryClass {
	if attempt.Status.Phase == ops.PhaseSucceeded {
		return RetryAfterWait
	}
	return SettingRetry(attempt.Status.Reason)
}

// Setting retry waits double from the first to the last.
const (
	FirstSettingRetry = time.Minute
	LastSettingRetry  = time.Hour
	// settingRowGap is the time between the end of one attempt and the
	// reading that asked for the next that can end a row of attempts. A
	// server that leaves its setting at once is asked again after at most
	// the last wait and one hourly discovery read, so it stays under this.
	settingRowGap = 2 * LastSettingRetry
)

// lastAttempt is the newest ended operation that applied this action in this
// generation, or nil.
func lastAttempt(operations []*ops.DevicePowerOperation, generation int64, action ops.PowerAction) *ops.DevicePowerOperation {
	var last *ops.DevicePowerOperation
	for _, operation := range operations {
		if !isAttempt(operation, generation, action) || !operation.Status.Phase.Ended() {
			continue
		}
		if last == nil || endedAt(last).Before(endedAt(operation)) || endedAt(last).Equal(endedAt(operation)) && last.Name < operation.Name {
			last = operation
		}
	}
	return last
}

func isAttempt(operation *ops.DevicePowerOperation, generation int64, action ops.PowerAction) bool {
	return operation.Spec.RestartRequest == "" && operation.Spec.MachineGeneration == generation && operation.Spec.Action == action
}

// retryAt is when the next attempt may start: a minute after the first
// attempt of a row ended, doubling for each further one, to at most an hour.
// An attempt that never ran does not count. No counter is stored, so deleted
// operations shorten the wait.
//
// Succeeded and failed attempts count alike, so a server that reaches its
// setting and leaves it again backs off. A gap of settingRowGap or more
// between an attempt's end and the reading that asked for the next one ends
// the row, if a reading in that gap showed the setting met. A succeeded
// attempt ended with such a reading. After a failed one only pendingSince
// proves it: it is the first reading of the present difference, or nil when
// the reading being decided is that one, and the setting was met right
// before it. No record is kept of earlier gaps after a failed attempt, so
// they do not end the row, and the wait is then longer rather than shorter.
func retryAt(operations []*ops.DevicePowerOperation, generation int64, action ops.PowerAction, pendingSince *metav1.Time) time.Time {
	var attempts []*ops.DevicePowerOperation
	for _, operation := range operations {
		if isAttempt(operation, generation, action) && operation.Status.Phase.Ended() && retryClass(operation) == RetryAfterWait {
			attempts = append(attempts, operation)
		}
	}
	slices.SortFunc(attempts, func(a, b *ops.DevicePowerOperation) int { return endedAt(a).Compare(endedAt(b)) })
	var ended time.Time
	wait := FirstSettingRetry
	for index, attempt := range attempts {
		asked := askedAt(attempt)
		met := index > 0 && attempts[index-1].Status.Phase == ops.PhaseSucceeded ||
			pendingSince != nil && pendingSince.After(ended) && !pendingSince.After(asked)
		if index == 0 || met && asked.Sub(ended) >= settingRowGap {
			wait = FirstSettingRetry
		} else {
			wait = min(2*wait, LastSettingRetry)
		}
		ended = endedAt(attempt)
	}
	return ended.Add(wait)
}

// askedAt is the time of the reading that asked for an attempt, or when it
// was created if it records none.
func askedAt(operation *ops.DevicePowerOperation) time.Time {
	if reading := operation.Spec.ReadingAt; reading != nil {
		return reading.Time
	}
	return operation.CreationTimestamp.Time
}

// endedAt is when an operation ended, or when it was created if custody
// recorded no time.
func endedAt(operation *ops.DevicePowerOperation) time.Time {
	if finished := operation.Status.FinishedAt; finished != nil {
		return finished.Time
	}
	return operation.CreationTimestamp.Time
}

// AwaitsFirstPowerRead reports an adopted allocation of an earlier build
// that has not yet recorded the powerState its Machine first carried. Power
// must see its Machine once even when the Machine states nothing.
func AwaitsFirstPowerRead(allocation *fleetv1.MachineAllocation) bool {
	return allocation.Spec.Adopted() && allocation.Spec.MachineGeneration == 0 && allocation.Status.FirstSeenPowerState == nil && !allocation.Status.PowerStateChanged
}

// adoptedPowerAsked reports whether the Machine's powerState is a request
// of its owner rather than a value it carried at the bind. It is a request
// once Fleet has read it differing from the bind-time value. That is
// recorded on the allocation's status, so the owner who set a different
// value and then the bind-time one again asks for that state, and Fleet
// never reads a request into a restart or any other update that leaves
// powerState alone.
//
// An adopted allocation made before the bind-time value was recorded has
// none. The first value Fleet reads from its Machine, including an empty
// one, stands in for it, is written to the status before anything else
// happens, and asks for nothing.
func (a *Allocator) adoptedPowerAsked(ctx context.Context, allocation *fleetv1.MachineAllocation, machine *fleetv1.Machine) (bool, error) {
	if allocation.Status.PowerStateChanged {
		return true, nil
	}
	initial := allocation.Spec.InitialPowerState
	if allocation.Spec.MachineGeneration == 0 {
		if allocation.Status.FirstSeenPowerState == nil {
			if _, err := a.recordFirstSeenPower(ctx, allocation, machine); err != nil {
				return false, err
			}
			return false, nil
		}
		initial = *allocation.Status.FirstSeenPowerState
	}
	if machine.Spec.PowerState == initial {
		return false, nil
	}
	record := allocation.DeepCopyObject().(*fleetv1.MachineAllocation)
	record.Status.PowerStateChanged = true
	return true, a.Provider.Status().Patch(ctx, record, client.MergeFrom(allocation))
}

// recordFirstSeenPower writes the powerState the Machine carries as the
// value an adopted allocation of an earlier build never recorded, and
// returns the allocation as written. The write carries the resource version
// it was decided on, so a stale read cannot replace a value another pass
// recorded, and a conflict is returned to be retried against a fresh read.
func (a *Allocator) recordFirstSeenPower(ctx context.Context, allocation *fleetv1.MachineAllocation, machine *fleetv1.Machine) (*fleetv1.MachineAllocation, error) {
	record := allocation.DeepCopyObject().(*fleetv1.MachineAllocation)
	value := machine.Spec.PowerState
	record.Status.FirstSeenPowerState = &value
	if err := a.Provider.Status().Patch(ctx, record, client.MergeFromWithOptions(allocation, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, err
	}
	// The caller's allocation with the value and the version just written,
	// so its next write is checked against what is stored.
	recorded := allocation.DeepCopyObject().(*fleetv1.MachineAllocation)
	recorded.Status.FirstSeenPowerState, recorded.ResourceVersion = &value, record.ResourceVersion
	return recorded, nil
}

// RestartAction is the action a customer restart sends to a server: a
// graceful restart when discovery observed that the BMC offers one, and
// otherwise a forced restart. Graceful lets the operating system shut down
// first. A BMC whose reset types discovery could not read gets the forced
// restart, which every BMC Fleet has met offers, and the site's live check
// refuses it if this one does not. A graceful restart the operating system
// ignores ends Failed; Fleet does not follow it with a forced one, because
// the request asked for one restart.
func RestartAction(device *inventory.Device) ops.PowerAction {
	if system := custody.DiscoveredSystem(device); system != nil && system.ResetTypesObserved && slices.Contains(system.ResetTypes, string(ops.PowerGracefulRestart)) {
		return ops.PowerGracefulRestart
	}
	return ops.PowerForceRestart
}

// restart creates the operation that carries out the Machine's restart
// request in this generation. An operation that already exists under the
// name is returned as it is: the action is chosen from discovery when the
// operation is first created, and a retry does not choose it again.
func (a *Allocator) restart(ctx context.Context, allocation *fleetv1.MachineAllocation, machine *fleetv1.Machine) (*ops.DevicePowerOperation, error) {
	existing := &ops.DevicePowerOperation{}
	key := client.ObjectKey{Namespace: a.Namespace, Name: custody.PowerName(allocation.Name, machine.Generation)}
	if err := a.Provider.Get(ctx, key, existing); err == nil {
		if existing.Spec.RestartRequest != machine.Spec.RestartRequest || existing.Labels[ops.LabelDeviceUID] != allocation.Labels[fleetv1.LabelDeviceUID] {
			return nil, fmt.Errorf("%w: %s exists with other inputs", ErrConflict, existing.Name)
		}
		return existing, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, device); err != nil {
		return nil, err
	}
	if string(device.UID) != allocation.Labels[fleetv1.LabelDeviceUID] {
		return nil, fmt.Errorf("%w: the Device is another incarnation", ErrCustodyLost)
	}
	operation := a.powerOperation(allocation, machine, RestartAction(device))
	operation.Spec.RestartRequest = machine.Spec.RestartRequest
	// The token is recorded as served before anything is created. A write
	// that lost the race returns its conflict and the retry reads again.
	record := allocation.DeepCopyObject().(*fleetv1.MachineAllocation)
	record.Status.LastRestartRequest = machine.Spec.RestartRequest
	if err := a.Provider.Status().Patch(ctx, record, client.MergeFromWithOptions(allocation, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, err
	}
	if err := a.createOnce(ctx, a.Provider, operation, &ops.DevicePowerOperation{}); err != nil {
		// Nothing was created, so the token was not served: give it back
		// where that can be done. When it cannot, the restart is lost and
		// its owner asks again with a new token.
		if apierrors.IsNotFound(a.Provider.Get(ctx, client.ObjectKeyFromObject(operation), &ops.DevicePowerOperation{})) {
			undo := record.DeepCopyObject().(*fleetv1.MachineAllocation)
			undo.Status.LastRestartRequest = allocation.Status.LastRestartRequest
			_ = a.Provider.Status().Patch(ctx, undo, client.MergeFrom(record))
		}
		return nil, err
	}
	return operation, nil
}

// powerOperation is the provider operation for the Machine's generation.
func (a *Allocator) powerOperation(allocation *fleetv1.MachineAllocation, machine *fleetv1.Machine, action ops.PowerAction) *ops.DevicePowerOperation {
	return &ops.DevicePowerOperation{
		ObjectMeta: metav1.ObjectMeta{Name: custody.PowerName(allocation.Name, machine.Generation), Namespace: a.Namespace, Labels: operationLabels(allocation)},
		Spec: ops.DevicePowerOperationSpec{
			OperationEnvelope: a.envelope(allocation, a.ProviderCreator),
			Action:            action,
			MachineGeneration: machine.Generation,
		},
	}
}

// PowerOperations returns every power operation of this allocation, in
// any phase.
func (a *Allocator) PowerOperations(ctx context.Context, allocation *fleetv1.MachineAllocation) ([]*ops.DevicePowerOperation, error) {
	var list ops.DevicePowerOperationList
	if err := a.Provider.List(ctx, &list, client.InNamespace(a.Namespace)); err != nil {
		return nil, err
	}
	var out []*ops.DevicePowerOperation
	for index := range list.Items {
		operation := &list.Items[index]
		if reference := operation.Spec.Authority.AllocationRef; reference != nil && reference.Name == allocation.Name {
			out = append(out, operation)
		}
	}
	return out, nil
}

// pendingPower returns the newest power request that custody has not
// ended, or nil.
func pendingPower(operations []*ops.DevicePowerOperation) *ops.DevicePowerOperation {
	var newest *ops.DevicePowerOperation
	for _, operation := range operations {
		if operation.Status.Phase.Ended() {
			continue
		}
		if newest == nil || newest.Spec.MachineGeneration < operation.Spec.MachineGeneration {
			newest = operation
		}
	}
	return newest
}
