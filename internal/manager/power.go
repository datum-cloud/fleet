package manager

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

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
)

// PowerProjector is the only writer of Machine status.power. It reads the
// custody of the Machine's allocation in the provider project. Power is the
// newer of the power state the Device's last discovery observed and the
// state custody's last succeeded power operation proved. When an operation
// finished after discovery's read and proved no power state, as a failed
// one does, power is Unknown until discovery reads it again. A Machine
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
}

func (p PowerProjector) ReconcileEvent(ctx context.Context, request ProjectRequest) Outcome {
	if p.Client == nil || p.Provider == nil || !p.Project.Valid() || !request.Valid() || !request.SameProject(p.Project.AuthorityID, p.Project.UID) {
		return Outcome{RetryError: ErrEventWiringUnavailable}
	}
	consumer := ProjectConsumer(p.Project, p.Client)
	machine := allocation.Machine{Consumer: consumer.Ref, ConsumerUID: consumer.UID, Namespace: request.Namespace, Name: request.Name, UID: request.UID}
	current, err := projectPower(ctx, p.Client, p.Provider, p.Namespace, machine)
	if err != nil || current == nil || p.Requests == nil {
		return Outcome{RetryError: err}
	}
	return Outcome{RetryError: requestPower(ctx, p.Requests, machine, current)}
}

// requestPower asks the allocator for the Machine's power intent and its
// restart request. The allocator decides whether an operation is due. A
// Machine that is being deleted, asks for neither, holds no active
// allocation, or holds a server Fleet does no work on asks for nothing.
func requestPower(ctx context.Context, allocator *allocation.Allocator, machine allocation.Machine, current *fleetv1.Machine) error {
	if current.DeletionTimestamp != nil {
		return nil
	}
	// A Machine that states nothing asks for nothing, except that an adopted
	// allocation of an earlier build records the powerState its Machine first
	// carried, empty included, so the owner's first request is a change from
	// it. Only a Machine already reported adopted reads its allocation then.
	idle := current.Spec.PowerState == "" && current.Spec.RestartRequest == ""
	if idle && !reportedAdopted(current) {
		return nil
	}
	held, err := allocator.Get(ctx, machine)
	if errors.Is(err, allocation.ErrConflict) || (err == nil && held == nil) {
		return nil
	} else if err != nil {
		return err
	}
	if idle && !allocation.AwaitsFirstPowerRead(held) {
		return nil
	}
	_, err = allocator.Power(ctx, held, machine, current)
	switch {
	case err == nil, errors.Is(err, allocation.ErrReleased):
		return nil
	case errors.Is(err, allocation.ErrUnsupported), errors.Is(err, allocation.ErrConflict), apierrors.IsForbidden(err), apierrors.IsInvalid(err):
		// ErrUnsupported covers an allocation-only server, and a conflict is
		// a request this generation already made with other inputs. A denied
		// or invalid create is the provider's configuration. A retry changes
		// none of them, and a retry error would repeat the whole project's
		// provider replay, so the refusal is logged and the next event for
		// the Machine asks again.
		log.FromContext(ctx).Error(err, "power request refused", "namespace", current.Namespace, "machine", current.Name, "generation", current.Generation, "powerState", current.Spec.PowerState, "restartRequest", current.Spec.RestartRequest)
		return nil
	}
	return err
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
	_, err := projectPower(ctx, consumer, provider, namespace, machine)
	return err
}

// projectPower writes one Machine's status.power and returns the Machine as
// written, or nil when this Machine no longer exists.
func projectPower(ctx context.Context, consumer client.Client, provider client.Reader, namespace string, machine allocation.Machine) (*fleetv1.Machine, error) {
	if consumer == nil || provider == nil || namespace == "" || !machine.Valid() {
		return nil, errors.New("power projection requires both projects and an exact Machine")
	}
	current := &fleetv1.Machine{}
	if err := consumer.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: machine.Name}, current); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if current.UID != machine.UID {
		return nil, nil
	}
	want, err := power(ctx, provider, namespace, machine)
	if err != nil {
		return nil, err
	}
	if samePower(current.Status.Power, want) {
		return current, nil
	}
	updated := current.DeepCopyObject().(*fleetv1.Machine)
	updated.Status.Power = want
	if err := consumer.Status().Update(ctx, updated); err != nil {
		return nil, err
	}
	return updated, nil
}

func samePower(a, b *fleetv1.PowerStatus) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

var unknown = &fleetv1.PowerStatus{State: "Unknown"}

func power(ctx context.Context, provider client.Reader, namespace string, machine allocation.Machine) (*fleetv1.PowerStatus, error) {
	current := &fleetv1.MachineAllocation{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: allocation.Name(machine)}, current); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if current.Labels[fleetv1.LabelMachineUID] != string(machine.UID) || current.Labels[fleetv1.LabelConsumerUID] != string(machine.ConsumerUID) || current.Status.Phase != fleetv1.AllocationActive {
		return nil, nil
	}
	state := &ops.DeviceCustody{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: current.Spec.DeviceRef.Name}, state); apierrors.IsNotFound(err) {
		return unknown, nil
	} else if err != nil {
		return nil, err
	}
	if state.Labels[ops.LabelDeviceUID] != current.Labels[fleetv1.LabelDeviceUID] {
		return unknown, nil
	}
	device := &inventory.Device{}
	if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: current.Spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return unknown, nil
	} else if err != nil {
		return nil, err
	}
	if device.UID != types.UID(current.Labels[fleetv1.LabelDeviceUID]) {
		return unknown, nil
	}
	var observed metav1.Time
	result := unknown
	if discovery := device.Status.Discovery; discovery != nil && discovery.Inventory != nil {
		for _, system := range discovery.Inventory.Systems {
			if strings.EqualFold(system.UUID, device.Spec.Identity.SystemUUID) {
				switch system.PowerState {
				case "On", "Off":
					observed, result = discovery.Inventory.ObservedAt, &fleetv1.PowerStatus{State: system.PowerState}
				}
			}
		}
	}
	// A tie favors the operation's proven state: a discovery read stamped in
	// the same second cannot be shown to be later.
	if after := provenPower(state); after != nil && (result == unknown || !after.ObservedAt.Before(&observed)) {
		return &fleetv1.PowerStatus{State: string(after.State)}, nil
	}
	// An operation that finished after discovery's read, and proved no power
	// state, may have changed power since: discovery no longer shows it. A
	// tie in the one-second timestamps cannot be ordered, so it counts too.
	if last := state.Spec.LastResult; last != nil && !last.FinishedAt.Before(&observed) {
		return unknown, nil
	}
	return result, nil
}

// provenPower returns the power state custody's last result proved, when
// that result is a succeeded power operation with a settled state.
func provenPower(state *ops.DeviceCustody) *ops.PowerObservation {
	last := state.Spec.LastResult
	if last == nil || last.Kind != "DevicePowerOperation" || last.Phase != ops.PhaseSucceeded || last.Evidence == nil {
		return nil
	}
	var evidence ops.PowerEvidence
	if json.Unmarshal(last.Evidence.Raw, &evidence) != nil || evidence.Power == nil || evidence.Power.After == nil || !evidence.Power.After.State.Settled() {
		return nil
	}
	return evidence.Power.After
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
