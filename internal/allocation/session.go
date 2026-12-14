package allocation

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

var (
	// ErrSessionProfile refuses a session whose profile the offering, as
	// accepted at allocation or as it stands now, does not allow.
	ErrSessionProfile = errors.New("the offering does not allow this management session profile")
	// ErrSessionOpen refuses a session while another is open on the Machine.
	ErrSessionOpen = errors.New("the Machine has another open management session")
	// ErrSessionRace means another session took the next sequence number
	// first. A retry reads the sessions again.
	ErrSessionRace = errors.New("another management session was created for the Machine at the same time")
)

// Session returns the DeviceManagementSession that serves a customer
// session, or nil. The operation carries the session's UID and its
// consumer's UID as labels, so a same-name session or a session in another
// project never finds it.
func (a *Allocator) Session(ctx context.Context, consumerUID, sessionUID types.UID) (*ops.DeviceManagementSession, error) {
	return a.SessionFrom(ctx, a.Provider, consumerUID, sessionUID)
}

// SessionFrom is Session reading through the given reader, such as an
// uncached one that confirms no operation exists before a finalizer goes.
func (a *Allocator) SessionFrom(ctx context.Context, reader client.Reader, consumerUID, sessionUID types.UID) (*ops.DeviceManagementSession, error) {
	if consumerUID == "" || sessionUID == "" {
		return nil, errors.New("allocation: a session lookup needs the consumer and session UIDs")
	}
	var list ops.DeviceManagementSessionList
	if err := reader.List(ctx, &list, client.InNamespace(a.Namespace), client.MatchingLabels{fleetv1.LabelSessionUID: string(sessionUID), fleetv1.LabelConsumerUID: string(consumerUID)}); err != nil {
		return nil, err
	}
	switch len(list.Items) {
	case 0:
		return nil, nil
	case 1:
		return &list.Items[0], nil
	}
	return nil, fmt.Errorf("%w: %d operations serve one session", ErrConflict, len(list.Items))
}

// OpenSession admits a customer session on the Machine's allocation and
// creates its DeviceManagementSession. Owner is the Machine's identity,
// whose allocation is the one given. Custody then admits the operation
// like any other: it checks custody, the holder and the Device again.
//
// The Machine must hold an active allocation that is not allocation-only.
// The offering as accepted at allocation must allow the profile, and so
// must the offering now, so a provider that withdraws a profile stops new
// sessions. The Machine may have no other open session. The operation is
// named from the allocation and the next sequence number, so two sessions
// created at once collide on the name and only one is created.
func (a *Allocator) OpenSession(ctx context.Context, allocation *fleetv1.MachineAllocation, owner Machine, machine *fleetv1.Machine, session *fleetv1.MachineManagementSession) (*ops.DeviceManagementSession, error) {
	if allocation.Status.Phase != fleetv1.AllocationActive {
		return nil, ErrReleased
	}
	if owner.UID != machine.UID || owner.Namespace != machine.Namespace || owner.Name != machine.Name || allocation.Name != Name(owner) ||
		allocation.Spec.ConsumerRef != owner.Consumer || allocation.Spec.MachineRef != owner.reference() ||
		allocation.Labels[fleetv1.LabelMachineUID] != string(owner.UID) || allocation.Labels[fleetv1.LabelConsumerUID] != string(owner.ConsumerUID) ||
		session.Namespace != machine.Namespace || session.Spec.MachineRef.Name != machine.Name || session.UID == "" {
		return nil, ErrConflict
	}
	if allocation.Spec.AllocationOnly {
		return nil, ErrAllocationOnly
	}
	profile := session.Spec.Profile
	if !allocation.Spec.Accepted.Access.AllowsSession(profile) {
		return nil, ErrSessionProfile
	}
	offering := &providerv1.MachineOffering{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Name: allocation.Spec.Accepted.MachineOfferingRef.Name}, offering); apierrors.IsNotFound(err) {
		return nil, ErrSessionProfile
	} else if err != nil {
		return nil, err
	}
	if !offering.Spec.Access.AllowsSession(profile) {
		return nil, ErrSessionProfile
	}
	sessions, err := a.allocationSessions(ctx, allocation.Name)
	if err != nil {
		return nil, err
	}
	var last int64
	for index := range sessions {
		existing := &sessions[index]
		if existing.Labels[fleetv1.LabelSessionUID] == string(session.UID) {
			return existing, nil
		}
		if !existing.Status.Phase.Ended() {
			return nil, ErrSessionOpen
		}
		last = max(last, existing.Spec.Sequence)
	}
	labels := operationLabels(allocation)
	labels[fleetv1.LabelSessionUID] = string(session.UID)
	labels[fleetv1.LabelConsumerUID] = string(owner.ConsumerUID)
	sequence := last + 1
	operation := &ops.DeviceManagementSession{
		ObjectMeta: metav1.ObjectMeta{Name: custody.SessionName(allocation.Name, sequence), Namespace: a.Namespace, Labels: labels},
		Spec: ops.DeviceManagementSessionSpec{
			OperationEnvelope: a.envelope(allocation, a.ProviderCreator),
			Sequence:          sequence,
			Profile:           profile,
			ClientPublicKey:   session.Spec.ClientPublicKey,
			TTL:               metav1.Duration{Duration: session.Spec.Lifetime()},
		},
	}
	if err := a.createOnce(ctx, a.Provider, operation, &ops.DeviceManagementSession{}); errors.Is(err, ErrConflict) {
		return nil, fmt.Errorf("%w: %v", ErrSessionRace, err)
	} else if err != nil {
		return nil, err
	}
	return operation, nil
}

// StopSession asks custody to stop a session's operation: a pending one is
// cancelled, and a running one is stopped at a raised fence. It may only
// change from false to true.
func (a *Allocator) StopSession(ctx context.Context, operation *ops.DeviceManagementSession) error {
	if operation.Spec.StopRequested || operation.Status.Phase.Ended() {
		return nil
	}
	stopped := operation.DeepCopyObject().(*ops.DeviceManagementSession)
	stopped.Spec.StopRequested = true
	if err := a.Provider.Patch(ctx, stopped, client.MergeFromWithOptions(operation, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	*operation = *stopped
	return nil
}

// allocationSessions returns every DeviceManagementSession of an
// allocation, ended or not.
func (a *Allocator) allocationSessions(ctx context.Context, allocation string) ([]ops.DeviceManagementSession, error) {
	var list ops.DeviceManagementSessionList
	if err := a.Provider.List(ctx, &list, client.InNamespace(a.Namespace)); err != nil {
		return nil, err
	}
	var out []ops.DeviceManagementSession
	for _, operation := range list.Items {
		if reference := operation.Spec.Authority.AllocationRef; reference != nil && reference.Name == allocation {
			out = append(out, operation)
		}
	}
	return out, nil
}
