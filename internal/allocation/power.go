package allocation

import (
	"context"
	"fmt"
	"slices"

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
}

// Pending returns the newest operation that custody has not ended, or nil.
func (r *PowerRequest) Pending() *ops.DevicePowerOperation { return pendingPower(r.Operations) }

// Newest returns the operation of the latest Machine generation, or nil.
func (r *PowerRequest) Newest() *ops.DevicePowerOperation {
	var newest *ops.DevicePowerOperation
	for _, operation := range r.Operations {
		if newest == nil || newest.Spec.MachineGeneration < operation.Spec.MachineGeneration {
			newest = operation
		}
	}
	return newest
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
// power intent or its restart request, when one is due, and returns where the
// request stands. Owner is the Machine's identity, whose allocation is the
// one given. It is create-only: a retry finds the same operation by name.
//
// An operation is named from the allocation and the Machine generation, so
// a refused one is not created again until the generation changes, and a
// generation runs at most one power operation.
//
// A restart request comes first. Each value of spec.restartRequest asks for
// one restart: it is due unless the allocation recorded it when it was
// made, its status records it as the last one served, or an operation of
// this allocation already carries it, in any phase. The status is written,
// with the version read, before the operation is created, so deleting old
// operations never makes a served token look new. A crash between the two
// writes loses that restart, which its owner asks for again with a new
// token, and never repeats one on the server. The restart is created whatever the observed power, and the site
// refuses one for a server that is off. In the generation that runs a
// restart, powerState asks for nothing more.
//
// Otherwise the operation is due only when powerState differs from the
// Machine's observed power, which the power projector alone writes, or when
// a request for another action has not run yet. An unset powerState leaves
// the Machine's power unmanaged, so nothing is created whatever the
// server's state. A request created before powerState was cleared still
// runs: clearing it creates nothing to replace that request. Power not yet
// observed, or Unknown, differs from nothing, so a server is not forced to a
// state before its power is known. Unknown power still lets a newer
// powerState replace one that has not run, or the older request would undo
// it once the server is read again. Power that drifts after a generation's
// operation succeeded, as after a crash, is not corrected until the
// generation changes. A power operation that failed is not repeated either:
// the Machine's owner changes powerState to ask again.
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
	operation := a.powerOperation(allocation, machine, action)
	// This generation ran its one operation as a restart.
	if slices.ContainsFunc(operations, func(existing *ops.DevicePowerOperation) bool {
		return existing.Name == operation.Name && existing.Spec.RestartRequest != ""
	}) {
		return out, nil
	}
	observed := machine.Status.Power
	known := observed != nil && (observed.State == "On" || observed.State == "Off")
	if !known || observed.State == machine.Spec.PowerState {
		// A request for another action that has not run yet would undo the
		// intent the Machine now states, so a newer one replaces it.
		pending := pendingPower(operations)
		if pending == nil || pending.Spec.Action == action || (!known && pending.Spec.RestartRequest != "") {
			return out, nil
		}
	}
	if err := a.createOnce(ctx, a.Provider, operation, &ops.DevicePowerOperation{}); err != nil {
		return nil, err
	}
	return out.due(operation), nil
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
