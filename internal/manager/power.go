package manager

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
)

// PowerProjector is the only writer of Machine status.power and of the
// PowerRequestFulfilled condition. It reads the custody of the Machine's
// allocation in the provider project. Power is the newest reading that
// counts, whatever its age, with the time it was taken: the final reading of
// custody's last operation, discovery's power-only read or its full read.
// When an operation that may change power finished after the newest reading
// with no final reading of its own, power is Unknown until it is read again.
// A Machine without an active allocation reports no power.
//
// A reading older than fleetv1.PowerReadingStaleAfter is stale. It keeps
// its value, and nothing is decided on it: the projector wakes the Machine
// when its reading turns stale, so the condition says so then.
type PowerProjector struct {
	Client client.Client
	// Live reads the consumer project past any cache. The projector reads
	// each power Event by name through it before it creates the Event. Nil
	// skips the read.
	Live    client.Reader
	Project controller.ProjectIdentity
	// Provider reads the provider project. It must read through.
	Provider client.Reader
	// Namespace is the Devices' namespace in the provider project.
	Namespace string
	// Requests, when set, applies the Machine's spec.powerState and its
	// restart request after each projection, against the power just
	// projected. Nil serves no power request.
	Requests *allocation.Allocator
	Now      func() time.Time
}

func (p PowerProjector) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p PowerProjector) ReconcileEvent(ctx context.Context, request ProjectRequest) Outcome {
	if p.Client == nil || p.Provider == nil || !p.Project.Valid() || !request.Valid() || !request.SameProject(p.Project.AuthorityID, p.Project.UID) {
		return Outcome{RetryError: ErrEventWiringUnavailable}
	}
	consumer := ProjectConsumer(p.Project, p.Client)
	machine := allocation.Machine{Consumer: consumer.Ref, ConsumerUID: consumer.UID, Namespace: request.Namespace, Name: request.Name, UID: request.UID}
	now := p.now()
	current, read, err := readMachinePower(ctx, p.Client, p.Provider, p.Namespace, machine)
	if err != nil || current == nil {
		return Outcome{RetryError: err}
	}
	updated := current.DeepCopyObject().(*fleetv1.Machine)
	updated.Status.Power = read.status(current.Status.Power)
	fresh := read.current(now)
	var want *metav1.Condition
	var served *servedPower
	if p.Requests != nil && updated.Status.Power != nil {
		if served, want, err = requestPower(ctx, p.Requests, machine, updated, read.device); err != nil {
			return Outcome{RetryError: err}
		}
		if served != nil {
			want = powerCondition(updated, served.held, served.PowerRequest, read.device, fresh)
		}
		updated.Status.Power.PendingSince = pendingSince(current, updated, served, fresh, read)
		if served == nil && want != nil {
			updated.Status.Power.PendingSince = keptPendingSince(current, updated, fresh)
		}
	} else if updated.Status.Power != nil && current.Status.Power != nil {
		updated.Status.Power.PendingSince = nil
	}
	if want == nil {
		apimeta.RemoveStatusCondition(&updated.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled)
	} else {
		want.ObservedGeneration, want.LastTransitionTime = current.Generation, metav1.NewTime(now.UTC().Truncate(time.Second))
		apimeta.SetStatusCondition(&updated.Status.Conditions, *want)
	}
	if !samePower(current.Status.Power, updated.Status.Power) || !sameCondition(apimeta.FindStatusCondition(current.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled), want) {
		if err := p.Client.Status().Update(ctx, updated); err != nil {
			return Outcome{RetryError: err}
		}
	}
	powerEvents(ctx, p.Live, p.Client, current, updated, served, read, now)
	return Outcome{WakeAfter: powerWake(updated, served, read, now)}
}

// sameCondition reports whether the stored condition already says what want
// says. A nil want matches only no condition.
func sameCondition(stored, want *metav1.Condition) bool {
	if stored == nil || want == nil {
		return stored == nil && want == nil
	}
	return stored.Status == want.Status && stored.Reason == want.Reason && stored.Message == want.Message && stored.ObservedGeneration == want.ObservedGeneration
}

// servedPower is a power request with the allocation it was read from.
type servedPower struct {
	*allocation.PowerRequest
	held *fleetv1.MachineAllocation
}

// requestPower asks the allocator for the Machine's power setting and its
// restart request. It returns the request, or the condition alone when the
// request was refused. A Machine that is being deleted, asks for neither,
// holds no active allocation, or holds a server Fleet does no work on asks
// for nothing.
func requestPower(ctx context.Context, allocator *allocation.Allocator, machine allocation.Machine, current *fleetv1.Machine, device *inventory.Device) (*servedPower, *metav1.Condition, error) {
	if current.DeletionTimestamp != nil {
		return nil, nil, nil
	}
	// A Machine that states nothing asks for nothing, except that an adopted
	// allocation of an earlier build records the powerState its Machine first
	// carried, empty included, so the owner's first request is a change from
	// it. Only a Machine already reported adopted reads its allocation then.
	// One that withdrew a request keeps its condition until the operation
	// that still carries the request ends.
	idle := current.Spec.PowerState == "" && current.Spec.RestartRequest == ""
	withdrawn := idle && apimeta.FindStatusCondition(current.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled) != nil
	if idle && !withdrawn && !reportedAdopted(current) {
		return nil, nil, nil
	}
	held, err := allocator.Get(ctx, machine)
	if errors.Is(err, allocation.ErrConflict) || (err == nil && held == nil) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if idle && !withdrawn && !allocation.AwaitsFirstPowerRead(held) {
		return nil, nil, nil
	}
	request := &allocation.PowerRequest{}
	if !idle || allocation.AwaitsFirstPowerRead(held) {
		request, err = allocator.RequestPower(ctx, held, machine, current)
	}
	if err == nil && withdrawn {
		if request.Operations, err = allocator.PowerOperations(ctx, held); err != nil {
			return nil, nil, err
		}
	}
	switch {
	case err == nil:
		return &servedPower{PowerRequest: request, held: held}, nil, nil
	case errors.Is(err, allocation.ErrReleased):
		return nil, nil, nil
	case errors.Is(err, allocation.ErrUnsupported), errors.Is(err, allocation.ErrConflict), apierrors.IsForbidden(err), apierrors.IsInvalid(err):
		// ErrUnsupported covers an allocation-only server, and a conflict is
		// a request this generation already made with other inputs. A denied
		// or invalid create is the provider's configuration. A retry error
		// would repeat the whole project's provider replay, so the refusal
		// is logged and shown on the Machine, and the next event for the
		// Machine, such as the next reading, asks again.
		log.FromContext(ctx).Error(err, "power request refused", "namespace", current.Namespace, "machine", current.Name, "generation", current.Generation, "powerState", current.Spec.PowerState, "restartRequest", current.Spec.RestartRequest)
		if errors.Is(err, allocation.ErrUnsupported) {
			return nil, powerNotSupported.condition(), nil
		}
		return nil, powerRefused.condition(), nil
	}
	return nil, nil, err
}

// pendingSince is set on the first current reading that differs from the
// setting while no other operation holds the server, at that reading's time.
// It is kept through retries, waits and Unknown, and cleared by a current
// reading that matches, a cleared setting, or a new Machine generation,
// which is how a changed setting shows.
func pendingSince(previous, updated *fleetv1.Machine, served *servedPower, fresh bool, read machinePower) *metav1.Time {
	if served == nil || !served.Asked || updated.Spec.PowerState == "" || updated.DeletionTimestamp != nil {
		return nil
	}
	power := updated.Status.Power
	if fresh && power.State == updated.Spec.PowerState {
		return nil
	}
	if kept := keptPendingSince(previous, updated, fresh); kept != nil {
		return kept
	}
	if !fresh || served.Busy {
		return nil
	}
	at := read.reading.At
	return &at
}

// keptPendingSince is the stored pendingSince where it still holds: for this
// generation, with no current reading that shows the setting. A refused
// request keeps it too, because a refusal does not show the setting met.
func keptPendingSince(previous, updated *fleetv1.Machine, fresh bool) *metav1.Time {
	kept := previous.Status.Power
	if kept == nil || updated.Spec.PowerState == "" || fresh && updated.Status.Power.State == updated.Spec.PowerState {
		return nil
	}
	stated := apimeta.FindStatusCondition(previous.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled)
	if stated == nil || stated.ObservedGeneration != updated.Generation {
		return nil
	}
	return kept.PendingSince
}

// powerWake is when the Machine must be handled again with no event to
// announce it: when its reading turns stale, and when its setting earns the
// PowerPending warning.
func powerWake(machine *fleetv1.Machine, served *servedPower, read machinePower, now time.Time) time.Duration {
	var wake time.Duration
	earliest := func(at time.Time) {
		if wait := at.Sub(now); wait > 0 && (wake == 0 || wait < wake) {
			wake = wait
		}
	}
	if read.current(now) {
		earliest(read.reading.At.Add(fleetv1.PowerReadingStaleAfter + time.Second))
	}
	if power := machine.Status.Power; power != nil && power.PendingSince != nil {
		earliest(powerWarningAt(served, power.PendingSince.Time))
	}
	return wake
}

// reportedAdopted reports a Machine whose Ready condition carries a reason
// the staging handler writes for a Machine bound to an adopted server.
func reportedAdopted(machine *fleetv1.Machine) bool {
	ready := apimeta.FindStatusCondition(machine.Status.Conditions, "Ready")
	if ready == nil {
		return false
	}
	switch ready.Reason {
	case "Adopted", "AdoptedUnobserved", "AdoptedNetworkNotAttached":
		return true
	}
	return false
}

// ProjectPower writes one Machine's status.power. The harness runners call
// it for their fixtures, so this stays the only power writer. They serve no
// power request, so no setting is pending.
func ProjectPower(ctx context.Context, consumer client.Client, provider client.Reader, namespace string, machine allocation.Machine) error {
	current, read, err := readMachinePower(ctx, consumer, provider, namespace, machine)
	if err != nil || current == nil {
		return err
	}
	want := read.status(nil)
	if samePower(current.Status.Power, want) {
		return nil
	}
	updated := current.DeepCopyObject().(*fleetv1.Machine)
	updated.Status.Power = want
	return consumer.Status().Update(ctx, updated)
}

// machinePower is the reading behind one Machine's power, or none when the
// Machine has no active allocation.
type machinePower struct {
	// held reports an active allocation, so the Machine has power.
	held    bool
	reading custody.Reading
	// device is the Device the allocation holds, or nil when there is none
	// to read.
	device *inventory.Device
	// lastFinished is when custody's last operation ended, of any kind.
	lastFinished *metav1.Time
}

// status is status.power for this reading, with the pendingSince given
// carried over.
func (m machinePower) status(previous *fleetv1.PowerStatus) *fleetv1.PowerStatus {
	if !m.held {
		return nil
	}
	out := &fleetv1.PowerStatus{State: "Unknown"}
	if previous != nil {
		out.PendingSince = previous.PendingSince
	}
	if m.reading.State == "" {
		return out
	}
	at := metav1.NewTime(m.reading.At.UTC().Truncate(time.Second))
	out.State, out.ObservedAt = string(m.reading.State), &at
	out.BootOverride = bootOverride(m.reading.BootOverride)
	return out
}

// bootOverride is the boot override a Machine reports, or nil when the BMC
// reported none or a value the Machine API does not accept. The API server
// would refuse the whole status for such a value. The Device keeps it as
// read.
func bootOverride(read *inventory.ObservedBootOverride) *fleetv1.BootOverrideStatus {
	if read == nil {
		return nil
	}
	switch read.Enabled {
	case "Disabled", "Once", "Continuous":
		return &fleetv1.BootOverrideStatus{Enabled: read.Enabled, Target: read.Target}
	}
	return nil
}

// current reports a reading no older than the stale limit. A reading time
// ahead of the clock counts as current.
func (m machinePower) current(now time.Time) bool {
	return m.reading.State != "" && now.Sub(m.reading.At.Time) <= fleetv1.PowerReadingStaleAfter
}

// readMachinePower reads one Machine and the reading behind its power. It
// returns a nil Machine when this Machine no longer exists.
func readMachinePower(ctx context.Context, consumer client.Client, provider client.Reader, namespace string, machine allocation.Machine) (*fleetv1.Machine, machinePower, error) {
	if consumer == nil || provider == nil || namespace == "" || !machine.Valid() {
		return nil, machinePower{}, errors.New("power projection requires both projects and an exact Machine")
	}
	current := &fleetv1.Machine{}
	if err := consumer.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: machine.Name}, current); apierrors.IsNotFound(err) {
		return nil, machinePower{}, nil
	} else if err != nil {
		return nil, machinePower{}, err
	}
	if current.UID != machine.UID {
		return nil, machinePower{}, nil
	}
	read, err := power(ctx, provider, namespace, machine)
	return current, read, err
}

func samePower(a, b *fleetv1.PowerStatus) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.State == b.State && sameTime(a.ObservedAt, b.ObservedAt) && sameTime(a.PendingSince, b.PendingSince) &&
		(a.BootOverride == nil) == (b.BootOverride == nil) && (a.BootOverride == nil || *a.BootOverride == *b.BootOverride)
}

func sameTime(a, b *metav1.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(b)
}

func power(ctx context.Context, provider client.Reader, namespace string, machine allocation.Machine) (machinePower, error) {
	current := &fleetv1.MachineAllocation{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: allocation.Name(machine)}, current); apierrors.IsNotFound(err) {
		return machinePower{}, nil
	} else if err != nil {
		return machinePower{}, err
	}
	if current.Labels[fleetv1.LabelMachineUID] != string(machine.UID) || current.Labels[fleetv1.LabelConsumerUID] != string(machine.ConsumerUID) || current.Status.Phase != fleetv1.AllocationActive {
		return machinePower{}, nil
	}
	held := machinePower{held: true}
	state := &ops.DeviceCustody{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: current.Spec.DeviceRef.Name}, state); apierrors.IsNotFound(err) {
		return held, nil
	} else if err != nil {
		return machinePower{}, err
	}
	if state.Labels[ops.LabelDeviceUID] != current.Labels[fleetv1.LabelDeviceUID] {
		return held, nil
	}
	device := &inventory.Device{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: current.Spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return held, nil
	} else if err != nil {
		return machinePower{}, err
	}
	if device.UID != types.UID(current.Labels[fleetv1.LabelDeviceUID]) {
		return held, nil
	}
	held.device, held.reading = device, custody.ReadPower(device, state)
	if last := state.Spec.LastResult; last != nil {
		held.lastFinished = &last.FinishedAt
	}
	return held, nil
}

// Chain runs projectors in order and stops at the first that must retry.
// It keeps the earliest wake any of them names.
func Chain(handlers ...Handler) Handler {
	return HandlerFunc(func(ctx context.Context, request ProjectRequest) Outcome {
		var out Outcome
		for _, handler := range handlers {
			outcome := handler.ReconcileEvent(ctx, request)
			if outcome.WakeAfter > 0 && (out.WakeAfter == 0 || outcome.WakeAfter < out.WakeAfter) {
				out.WakeAfter = outcome.WakeAfter
			}
			if outcome.RetryError != nil {
				out.RetryError = outcome.RetryError
				return out
			}
		}
		return out
	})
}
