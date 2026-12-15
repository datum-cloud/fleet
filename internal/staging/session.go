package staging

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/tenancy"
)

// SessionGateway is where a connector meets an admitted session's gateway,
// as the site reports it.
type SessionGateway struct {
	// Fence is the operation fence the site served this gateway at.
	Fence      int64
	Connection fleetv1.SessionConnection
}

// SessionGateways reads the connection details the site reported for a
// DeviceManagementSession it is serving. It returns false until the site
// has reported them. The site's gateway worker publishes them; this reader
// is how the Fleet provider for Metal finds them.
//
// A report belongs to the operation's current fence and the route that
// fence listens on. A reader must never return the gateway or route of an
// earlier fence of the same operation, such as one a stopped worker left;
// the handler refuses a report whose Fence is not the operation's.
type SessionGateways interface {
	Gateway(ctx context.Context, operation *ops.DeviceManagementSession) (SessionGateway, bool, error)
}

// SessionHandler serves one engaged consumer project's
// MachineManagementSessions. It admits a session, creates its
// DeviceManagementSession in the provider project, and mirrors that
// operation's phase, deadline, connection and result back. Custody does the
// rest: it queues the session behind other operations on the server, ends
// it Expired when it is not admitted in time, and stops it when its
// allocation begins releasing.
//
// A session keeps a finalizer from before its operation exists until its
// result is recorded. Deleting it asks custody to stop the operation, and
// the finalizer goes once the operation ended and the session shows how.
//
// The customer's status never names the provider project, the Device, the
// BMC or the operation. Messages come from this handler, never from custody.
type SessionHandler struct {
	Handler
	// Gateways reads the connection details the site reports. Nil leaves
	// every admitted session Pending.
	Gateways SessionGateways
	// Consumer is the tenant whose Machines the sessions name. Nil is the
	// engaged project, as fleet-manager serves it. The standalone smoke,
	// where a namespace stands in for a project, names the namespace.
	Consumer *tenancy.Consumer
}

func (h SessionHandler) consumer() tenancy.Consumer {
	if h.Consumer != nil {
		return *h.Consumer
	}
	return manager.ProjectConsumer(h.Project, h.Public)
}

// Admission refusals and status reasons a customer reads.
const (
	SessionReasonMachineNotFound     = "MachineNotFound"
	SessionReasonMachineNotAllocated = "MachineNotAllocated"
	SessionReasonUnsupported         = "SessionsUnsupported"
	SessionReasonProfileNotOffered   = "ProfileNotOffered"
	SessionReasonSessionOpen         = "SessionOpen"
	SessionReasonAwaitingAdmission   = "AwaitingAdmission"
	SessionReasonAwaitingGateway     = "AwaitingGateway"
	SessionReasonConnectable         = "Connectable"
	SessionReasonEnding              = "Ending"
)

var sessionMessages = map[string]string{
	SessionReasonMachineNotFound:     "The Machine this session names does not exist.",
	SessionReasonMachineNotAllocated: "The Machine holds no server, or is releasing it.",
	SessionReasonUnsupported:         "Fleet does not manage this Machine's server.",
	SessionReasonProfileNotOffered:   "The Machine's offering does not allow this session profile.",
	SessionReasonSessionOpen:         "The Machine has another open session.",
	SessionReasonAwaitingAdmission:   "The session waits for other work on the server to finish.",
	SessionReasonAwaitingGateway:     "The session is admitted and waits for the site's gateway.",
	SessionReasonConnectable:         "The session is ready for its connector.",
	SessionReasonEnding:              "The session is stopping.",
	custody.ReasonExpired:            "The session was not admitted in time. Open a new one.",
	custody.ReasonStopped:            "The session was stopped.",
	custody.ReasonDeadlineExceeded:   "The session reached its deadline without a result from the site.",
}

func (h SessionHandler) ReconcileEvent(ctx context.Context, request manager.ProjectRequest) manager.Outcome {
	if h.Public == nil || h.Provider == nil || h.Allocator == nil || !h.Project.Valid() || !request.Valid() || !request.SameProject(h.Project.AuthorityID, h.Project.UID) {
		return manager.Outcome{RetryError: manager.ErrEventWiringUnavailable}
	}
	if !h.ProviderProject.Valid() || h.ProviderProject.SameLifetime(h.Project) || h.ProviderProject.RouteName == h.Project.RouteName {
		return manager.Outcome{RetryError: manager.ErrEventWiringUnavailable}
	}
	session := &fleetv1.MachineManagementSession{}
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Name}, session); apierrors.IsNotFound(err) {
		return manager.Outcome{RetryError: h.stopGone(ctx, request)}
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if session.UID != request.UID {
		return manager.Outcome{RetryError: h.stopGone(ctx, request)}
	}
	deleting := session.DeletionTimestamp != nil
	// An ended session is final. Its operation, if any, is retained.
	if session.Status.Phase == fleetv1.SessionEnded {
		if deleting {
			return manager.Outcome{RetryError: h.release(ctx, session)}
		}
		return manager.Outcome{}
	}
	consumer := h.consumer()
	operation, err := h.Allocator.Session(ctx, consumer.UID, session.UID)
	if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if operation == nil && deleting {
		// The provider cache may not show an operation created just
		// before the delete. Only a live read says nothing is running.
		if h.ProviderLive != nil {
			if operation, err = h.Allocator.SessionFrom(ctx, h.ProviderLive, consumer.UID, session.UID); err != nil {
				return manager.Outcome{RetryError: err}
			}
		}
		if operation == nil {
			return manager.Outcome{RetryError: h.release(ctx, session)}
		}
	}
	if operation == nil {
		// The finalizer is on before the operation exists, so a delete
		// always waits for the result.
		if !slices.Contains(session.Finalizers, fleetv1.SessionFinalizer) {
			updated := session.DeepCopyObject().(*fleetv1.MachineManagementSession)
			updated.Finalizers = append(updated.Finalizers, fleetv1.SessionFinalizer)
			if err := h.Public.Patch(ctx, updated, client.MergeFromWithOptions(session, client.MergeFromWithOptimisticLock{})); err != nil {
				return manager.Outcome{RetryError: err}
			}
			session = updated
		}
		var refusal string
		operation, refusal, err = h.open(ctx, session)
		if err != nil {
			return manager.Outcome{RetryError: err}
		}
		if refusal != "" {
			return manager.Outcome{RetryError: h.write(ctx, session, h.refused(session, refusal))}
		}
	}
	if deleting {
		if err := h.Allocator.StopSession(ctx, operation); err != nil {
			return manager.Outcome{RetryError: err}
		}
	}
	status, err := h.report(ctx, session, operation)
	if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if err := h.write(ctx, session, status); err != nil {
		return manager.Outcome{RetryError: err}
	}
	// The result is on the session before it may go.
	if deleting && status.Phase == fleetv1.SessionEnded {
		return manager.Outcome{RetryError: h.release(ctx, session)}
	}
	return manager.Outcome{}
}

// open runs the Metal provider's admission and creates the operation. It
// returns a refusal reason instead when the session cannot be admitted. A
// refusal is final: the spec is immutable, and the customer opens a new
// session.
func (h SessionHandler) open(ctx context.Context, session *fleetv1.MachineManagementSession) (*ops.DeviceManagementSession, string, error) {
	machine := &fleetv1.Machine{}
	key := client.ObjectKey{Namespace: session.Namespace, Name: session.Spec.MachineRef.Name}
	if err := h.Public.Get(ctx, key, machine); apierrors.IsNotFound(err) {
		// Public reads through a cache, which may not hold a Machine
		// created just before the session. Only the live read is final.
		if h.Live != nil {
			if err := h.Live.Get(ctx, key, &fleetv1.Machine{}); err == nil {
				return nil, "", manager.InProgressError{Reason: "the Machine cache is behind the API server"}
			} else if !apierrors.IsNotFound(err) {
				return nil, "", err
			}
		}
		return nil, SessionReasonMachineNotFound, nil
	} else if err != nil {
		return nil, "", err
	}
	if machine.DeletionTimestamp != nil {
		return nil, SessionReasonMachineNotAllocated, nil
	}
	owner := allocation.MachineOf(h.consumer(), machine)
	held, err := h.Allocator.Get(ctx, owner)
	if errors.Is(err, allocation.ErrConflict) {
		// The Machine and its allocation disagree on identity. A cache
		// that lags either one looks the same, so retry rather than end.
		return nil, "", manager.InProgressError{Reason: err.Error()}
	} else if err == nil && held == nil {
		return nil, SessionReasonMachineNotAllocated, nil
	} else if err != nil {
		return nil, "", err
	}
	operation, err := h.Allocator.OpenSession(ctx, held, owner, machine, session)
	switch {
	case err == nil:
		return operation, "", nil
	case errors.Is(err, allocation.ErrConflict):
		return nil, "", manager.InProgressError{Reason: err.Error()}
	case errors.Is(err, allocation.ErrReleased):
		return nil, SessionReasonMachineNotAllocated, nil
	case errors.Is(err, allocation.ErrAllocationOnly):
		return nil, SessionReasonUnsupported, nil
	case errors.Is(err, allocation.ErrSessionProfile):
		return nil, SessionReasonProfileNotOffered, nil
	case errors.Is(err, allocation.ErrSessionOpen):
		return nil, SessionReasonSessionOpen, nil
	case errors.Is(err, allocation.ErrSessionRace):
		// The other session's operation now exists: the next pass sees it.
		return nil, "", manager.InProgressError{Reason: err.Error()}
	}
	return nil, "", err
}

// report is the customer's view of the operation.
func (h SessionHandler) report(ctx context.Context, session *fleetv1.MachineManagementSession, operation *ops.DeviceManagementSession) (fleetv1.MachineManagementSessionStatus, error) {
	state := operation.Status
	status := fleetv1.MachineManagementSessionStatus{Phase: fleetv1.SessionPending, ExpiresAt: state.Deadline}
	ending := session.DeletionTimestamp != nil || operation.Spec.StopRequested || state.Reason == custody.ReasonStopping
	reason := SessionReasonAwaitingAdmission
	switch phase := state.Phase; {
	case phase.Ended():
		return h.ended(session, operation), nil
	case ending:
		status.Phase, reason = fleetv1.SessionEnding, SessionReasonEnding
	case phase == ops.PhaseAdmitted || phase == ops.PhaseDispatched || phase == ops.PhaseVerifying:
		reason = SessionReasonAwaitingGateway
		if h.Gateways == nil {
			break
		}
		gateway, ok, err := h.Gateways.Gateway(ctx, operation)
		if err != nil {
			return status, err
		}
		if ok && gateway.Fence != 0 && gateway.Fence == state.Fence {
			connection := gateway.Connection
			connection.RelayURLs = slices.Clone(connection.RelayURLs)
			status.Phase, status.Connection, reason = fleetv1.SessionReady, &connection, SessionReasonConnectable
		}
	}
	ready := metav1.ConditionFalse
	if status.Phase == fleetv1.SessionReady {
		ready = metav1.ConditionTrue
	}
	status.Conditions = []metav1.Condition{condition("Ready", ready, session.Generation, reason, sessionMessages[reason])}
	return status, nil
}

// ended reports an operation that ended, with the commands its evidence
// lists. Custody's reason is a fixed code; its message may name the Device,
// so it is never copied.
func (h SessionHandler) ended(session *fleetv1.MachineManagementSession, operation *ops.DeviceManagementSession) fleetv1.MachineManagementSessionStatus {
	state := operation.Status
	result := &fleetv1.SessionResult{Outcome: fleetv1.SessionFailed, Reason: orDefault(state.Reason, "Failed"), EndedAt: state.FinishedAt}
	switch state.Phase {
	case ops.PhaseSucceeded:
		result.Outcome, result.Reason = fleetv1.SessionSucceeded, orDefault(state.Reason, "Completed")
	case ops.PhaseCancelled:
		result.Outcome, result.Reason = fleetv1.SessionCancelled, orDefault(state.Reason, "Cancelled")
	}
	result.Message = orDefault(sessionMessages[result.Reason], "The session ended "+result.Outcome+".")
	if state.Evidence != nil {
		var evidence ops.SessionEvidence
		if json.Unmarshal(state.Evidence.Raw, &evidence) == nil {
			for _, command := range evidence.Commands {
				result.Steps = append(result.Steps, fleetv1.SessionStep{Action: command.Command, SentAt: command.SentAt, Proven: command.Proven})
			}
		}
	}
	return fleetv1.MachineManagementSessionStatus{Phase: fleetv1.SessionEnded, ExpiresAt: state.Deadline, Result: result,
		Conditions: []metav1.Condition{condition("Ready", metav1.ConditionFalse, session.Generation, result.Reason, result.Message)}}
}

// refused reports a session the Metal provider did not admit.
func (h SessionHandler) refused(session *fleetv1.MachineManagementSession, reason string) fleetv1.MachineManagementSessionStatus {
	clock := h.Now
	if clock == nil {
		clock = time.Now
	}
	now := metav1.NewTime(clock())
	result := &fleetv1.SessionResult{Outcome: fleetv1.SessionCancelled, Reason: reason, Message: sessionMessages[reason], EndedAt: &now}
	return fleetv1.MachineManagementSessionStatus{Phase: fleetv1.SessionEnded, Result: result,
		Conditions: []metav1.Condition{condition("Ready", metav1.ConditionFalse, session.Generation, reason, result.Message)}}
}

func (h SessionHandler) write(ctx context.Context, session *fleetv1.MachineManagementSession, status fleetv1.MachineManagementSessionStatus) error {
	for index := range status.Conditions {
		if current := apiMeta.FindStatusCondition(session.Status.Conditions, status.Conditions[index].Type); current != nil && current.Status == status.Conditions[index].Status {
			status.Conditions[index].LastTransitionTime = current.LastTransitionTime
		}
	}
	if reflect.DeepEqual(session.Status, status) {
		return nil
	}
	session.Status = status
	return h.Public.Status().Update(ctx, session)
}

// stopGone stops the operation of a session that no longer exists, such as
// one whose finalizer was removed by hand. Nothing is left to record its
// result on, but the session must not keep its access.
func (h SessionHandler) stopGone(ctx context.Context, request manager.ProjectRequest) error {
	if h.Live != nil {
		current := &fleetv1.MachineManagementSession{}
		if err := h.Live.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Name}, current); err == nil && current.UID == request.UID {
			// The cache is behind: the session still exists.
			return manager.InProgressError{Reason: "the session cache is behind the API server"}
		} else if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	operation, err := h.Allocator.Session(ctx, h.consumer().UID, request.UID)
	if err != nil || operation == nil {
		return err
	}
	return h.Allocator.StopSession(ctx, operation)
}

// release removes the finalizer of a session being deleted.
func (h SessionHandler) release(ctx context.Context, session *fleetv1.MachineManagementSession) error {
	if !slices.Contains(session.Finalizers, fleetv1.SessionFinalizer) {
		return nil
	}
	updated := session.DeepCopyObject().(*fleetv1.MachineManagementSession)
	updated.Finalizers = slices.DeleteFunc(updated.Finalizers, func(f string) bool { return f == fleetv1.SessionFinalizer })
	err := h.Public.Patch(ctx, updated, client.MergeFromWithOptions(session, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
