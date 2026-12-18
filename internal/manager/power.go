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
// PowerRequestFulfilled condition. It reads the custody of the Machine's allocation in the provider project. Power is the
// newer of the power state the Device's last discovery observed and the
// state custody's last succeeded power operation proved. When an operation
// finished after discovery's read and proved no power state, as a failed
// one does, power is Unknown until discovery reads it again. A reading older
// than MaxAge is not reported either: power is then Unknown. A Machine
// without an active allocation reports no power.
type PowerProjector struct {
	Client  client.Client
	Project controller.ProjectIdentity
	// Provider reads the provider project. It must read through.
	Provider client.Reader
	// Namespace is the Devices' namespace in the provider project.
	Namespace string
	// Requests, when set, asks for the power the Machine's spec.powerState
	// states, after each projection and against the power just projected.
	// Nil serves no power request.
	Requests *allocation.Allocator
	// MaxAge is how old a power reading may be. It defaults to the age
	// custody accepts before it admits a power operation.
	MaxAge time.Duration
	Now    func() time.Time
}

func (p PowerProjector) clock() powerClock { return powerClock{now: p.Now, maxAge: p.MaxAge} }

// powerClock decides whether a power reading is current.
type powerClock struct {
	now    func() time.Time
	maxAge time.Duration
}

func (c powerClock) current(at time.Time) bool {
	now, maxAge := c.now, c.maxAge
	if now == nil {
		now = time.Now
	}
	if maxAge <= 0 {
		maxAge = custody.DefaultDiscoveryMaxAge
	}
	return now().Sub(at) <= maxAge
}

func (p PowerProjector) ReconcileEvent(ctx context.Context, request ProjectRequest) Outcome {
	if p.Client == nil || p.Provider == nil || !p.Project.Valid() || !request.Valid() || !request.SameProject(p.Project.AuthorityID, p.Project.UID) {
		return Outcome{RetryError: ErrEventWiringUnavailable}
	}
	consumer := ProjectConsumer(p.Project, p.Client)
	machine := allocation.Machine{Consumer: consumer.Ref, ConsumerUID: consumer.UID, Namespace: request.Namespace, Name: request.Name, UID: request.UID}
	current, device, err := projectPower(ctx, p.Client, p.Provider, p.Namespace, machine, p.clock())
	if err != nil || current == nil {
		return Outcome{RetryError: err}
	}
	var want *metav1.Condition
	if p.Requests != nil {
		if want, err = requestPower(ctx, p.Requests, machine, current, device); err != nil {
			return Outcome{RetryError: err}
		}
	}
	return Outcome{RetryError: writePowerCondition(ctx, p.Client, current, want)}
}

// writePowerCondition records where the Machine's power request stands, or
// removes the condition when it asks for nothing. It writes only a change.
func writePowerCondition(ctx context.Context, consumer client.Client, current *fleetv1.Machine, want *metav1.Condition) error {
	updated := current.DeepCopyObject().(*fleetv1.Machine)
	changed := false
	if want == nil {
		changed = apimeta.RemoveStatusCondition(&updated.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled)
	} else {
		want.ObservedGeneration = current.Generation
		changed = apimeta.SetStatusCondition(&updated.Status.Conditions, *want)
	}
	if !changed {
		return nil
	}
	return consumer.Status().Update(ctx, updated)
}

// requestPower asks the allocator for the Machine's power intent and its
// restart request, and returns the condition that says where they stand. The
// allocator decides whether an operation is due. A Machine that is being
// deleted, asks for neither, holds no active allocation, or holds a server
// Fleet does no work on asks for nothing.
func requestPower(ctx context.Context, allocator *allocation.Allocator, machine allocation.Machine, current *fleetv1.Machine, device *inventory.Device) (*metav1.Condition, error) {
	if current.DeletionTimestamp != nil {
		return nil, nil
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
		return nil, nil
	}
	held, err := allocator.Get(ctx, machine)
	if errors.Is(err, allocation.ErrConflict) || (err == nil && held == nil) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if idle && !withdrawn && !allocation.AwaitsFirstPowerRead(held) {
		return nil, nil
	}
	request := &allocation.PowerRequest{}
	if !idle || allocation.AwaitsFirstPowerRead(held) {
		request, err = allocator.RequestPower(ctx, held, machine, current)
	}
	if err == nil && withdrawn {
		if request.Operations, err = allocator.PowerOperations(ctx, held); err != nil {
			return nil, err
		}
	}
	switch {
	case err == nil:
		return powerCondition(current, held, request, device), nil
	case errors.Is(err, allocation.ErrReleased):
		return nil, nil
	case errors.Is(err, allocation.ErrUnsupported), errors.Is(err, allocation.ErrConflict), apierrors.IsForbidden(err), apierrors.IsInvalid(err):
		// ErrUnsupported covers an allocation-only server, and a conflict is
		// a request this generation already made with other inputs. A denied
		// or invalid create is the provider's configuration. A retry changes
		// none of them, and a retry error would repeat the whole project's
		// provider replay, so the refusal is logged and shown on the Machine,
		// and the next event for the Machine asks again.
		log.FromContext(ctx).Error(err, "power request refused", "namespace", current.Namespace, "machine", current.Name, "generation", current.Generation, "powerState", current.Spec.PowerState, "restartRequest", current.Spec.RestartRequest)
		if errors.Is(err, allocation.ErrUnsupported) {
			return powerNotSupported.condition(), nil
		}
		return powerRefused.condition(), nil
	}
	return nil, err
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
// it for their fixtures, so this stays the only power writer.
func ProjectPower(ctx context.Context, consumer client.Client, provider client.Reader, namespace string, machine allocation.Machine) error {
	_, _, err := projectPower(ctx, consumer, provider, namespace, machine, powerClock{})
	return err
}

// projectPower writes one Machine's status.power. It returns the Machine as
// written, or nil when this Machine no longer exists, and the Device its
// allocation holds, or nil when there is none to read.
func projectPower(ctx context.Context, consumer client.Client, provider client.Reader, namespace string, machine allocation.Machine, clock powerClock) (*fleetv1.Machine, *inventory.Device, error) {
	if consumer == nil || provider == nil || namespace == "" || !machine.Valid() {
		return nil, nil, errors.New("power projection requires both projects and an exact Machine")
	}
	current := &fleetv1.Machine{}
	if err := consumer.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: machine.Name}, current); apierrors.IsNotFound(err) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if current.UID != machine.UID {
		return nil, nil, nil
	}
	want, device, err := power(ctx, provider, namespace, machine, clock)
	if err != nil {
		return nil, nil, err
	}
	if samePower(current.Status.Power, want) {
		return current, device, nil
	}
	updated := current.DeepCopyObject().(*fleetv1.Machine)
	updated.Status.Power = want
	if err := consumer.Status().Update(ctx, updated); err != nil {
		return nil, nil, err
	}
	return updated, device, nil
}

func samePower(a, b *fleetv1.PowerStatus) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

var unknown = &fleetv1.PowerStatus{State: "Unknown"}

func power(ctx context.Context, provider client.Reader, namespace string, machine allocation.Machine, clock powerClock) (*fleetv1.PowerStatus, *inventory.Device, error) {
	current := &fleetv1.MachineAllocation{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: allocation.Name(machine)}, current); apierrors.IsNotFound(err) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if current.Labels[fleetv1.LabelMachineUID] != string(machine.UID) || current.Labels[fleetv1.LabelConsumerUID] != string(machine.ConsumerUID) || current.Status.Phase != fleetv1.AllocationActive {
		return nil, nil, nil
	}
	state := &ops.DeviceCustody{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: current.Spec.DeviceRef.Name}, state); apierrors.IsNotFound(err) {
		return unknown, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if state.Labels[ops.LabelDeviceUID] != current.Labels[fleetv1.LabelDeviceUID] {
		return unknown, nil, nil
	}
	device := &inventory.Device{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: current.Spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return unknown, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if device.UID != types.UID(current.Labels[fleetv1.LabelDeviceUID]) {
		return unknown, nil, nil
	}
	if read, at := custody.PowerReading(device, state); read != "" && clock.current(at.Time) {
		return &fleetv1.PowerStatus{State: string(read)}, device, nil
	}
	return unknown, device, nil
}

// Chain runs projectors in order and stops at the first that must retry.
func Chain(handlers ...Handler) Handler {
	return HandlerFunc(func(ctx context.Context, request ProjectRequest) Outcome {
		for _, handler := range handlers {
			if outcome := handler.ReconcileEvent(ctx, request); outcome.RetryError != nil {
				return outcome
			}
		}
		return Outcome{}
	})
}
