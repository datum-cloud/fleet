package staging

import (
	"context"
	"errors"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
)

// Installation phases a consumer reads.
const (
	InstallationPending    = "Pending"
	InstallationInstalling = "Installing"
	InstallationReady      = "Ready"
	InstallationFailed     = "Failed"
)

// InstallationHandler serves one engaged consumer project's Installations.
// It creates the one DeviceInstallation an Installation asks for, on the
// server its Machine's allocation holds, and reports that operation's
// result. It never selects a server: a Machine that is not bound gets no
// installation. The operation's name derives from the allocation and the
// Installation's UID, so a retry finds the same operation, and a second
// Installation for the Machine must name the current one as its predecessor.
type InstallationHandler struct {
	Handler
	// Images resolves the Installation's image to the provider image its
	// publication record entitles this project to.
	Images *catalog.Catalog
}

func (h InstallationHandler) ReconcileEvent(ctx context.Context, request manager.ProjectRequest) manager.Outcome {
	if h.Public == nil || h.Provider == nil || h.Allocator == nil || h.Images == nil || !h.Project.Valid() || !request.Valid() || !request.SameProject(h.Project.AuthorityID, h.Project.UID) {
		return manager.Outcome{RetryError: manager.ErrEventWiringUnavailable}
	}
	if !h.ProviderProject.Valid() || h.ProviderProject.SameLifetime(h.Project) || h.ProviderProject.RouteName == h.Project.RouteName {
		return manager.Outcome{RetryError: manager.ErrEventWiringUnavailable}
	}
	var installation fleetv1.Installation
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Name}, &installation); apierrors.IsNotFound(err) {
		return manager.Outcome{}
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if installation.UID != request.UID || installation.DeletionTimestamp != nil {
		return manager.Outcome{}
	}
	// A result is final: the operation it reports is retained, and the
	// request is immutable.
	if installation.Status.Phase == InstallationReady || installation.Status.Phase == InstallationFailed {
		return manager.Outcome{}
	}
	var machine fleetv1.Machine
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name}, &machine); apierrors.IsNotFound(err) {
		return h.waiting(ctx, &installation, "MachineNotFound", "The Machine this Installation names does not exist.")
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	held, err := h.Allocator.Get(ctx, h.machine(&machine))
	if errors.Is(err, allocation.ErrConflict) {
		return h.refused(ctx, &installation, "MachineConflict", "The Machine's allocation belongs to another Machine.")
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if held == nil {
		return h.waiting(ctx, &installation, "MachineNotBound", "The Machine holds no server yet.")
	}
	operation := &ops.DeviceInstallation{}
	key := client.ObjectKey{Namespace: h.Allocator.Namespace, Name: custody.InstallationName(held.Name, string(installation.UID))}
	if err := h.Provider.Get(ctx, key, operation); apierrors.IsNotFound(err) {
		// An operation that already exists is reported whatever became of
		// the allocation since. Only a new one needs the server held.
		if held.Status.Phase != fleetv1.AllocationActive {
			return h.waiting(ctx, &installation, "MachineNotBound", "The Machine holds no server yet.")
		}
		previous := ""
		if ref := machine.Status.CurrentInstallationRef; ref != nil {
			previous = ref.Name
		}
		image, err := h.Images.Resolve(ctx, manager.ProjectConsumer(h.Project, h.Public), &installation)
		if err == nil {
			operation, err = h.Allocator.Install(ctx, held, allocation.Installation{Installation: &installation, Consumer: h.consumerReader(), Current: previous, Image: image})
		}
		if refusal := (*catalog.Refusal)(nil); errors.As(err, &refusal) {
			if !refusal.Wait {
				return h.refused(ctx, &installation, refusal.Reason, refusal.Message)
			}
			outcome := h.waiting(ctx, &installation, refusal.Reason, refusal.Message)
			if outcome.RetryError == nil && refusal.Reason == catalog.ReasonAuthorizationUnavailable {
				outcome.RetryError = manager.InProgressError{Reason: refusal.Message}
			}
			return outcome
		}
		switch {
		case errors.Is(err, allocation.ErrPredecessor):
			return h.predecessorMismatch(ctx, &installation, &machine)
		case errors.Is(err, allocation.ErrConflict):
			return h.refused(ctx, &installation, "InstallationConflict", "Another installation exists under this Installation's name with other inputs.")
		case allocation.IsCreatedBeforeAdoption(err):
			return h.refused(ctx, &installation, "CreatedBeforeAdoption", "This Installation was created before the Machine was bound to its server, which runs an existing workload, so Fleet does not install it. Create a new Installation, with a new name, to install on this Machine.")
		case errors.Is(err, allocation.ErrAllocationOnly):
			return h.refused(ctx, &installation, "AllocationOnly", "Fleet does not install on this Machine's server.")
		case errors.Is(err, allocation.ErrUnsupported), errors.Is(err, allocation.ErrPhysicalInputs), errors.Is(err, allocation.ErrNoDeliveryMethod):
			return h.refused(ctx, &installation, "UnsupportedInstallation", err.Error())
		case err != nil:
			return manager.Outcome{RetryError: err}
		}
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	return h.report(ctx, &installation, &machine, operation)
}

// consumerReader reads the consumer project past any cache.
func (h InstallationHandler) consumerReader() client.Reader {
	if h.Live != nil {
		return h.Live
	}
	return h.Public
}

// report writes the operation's state on the Installation and, once it
// succeeded, names the Installation as the Machine's current one.
func (h InstallationHandler) report(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine, operation *ops.DeviceInstallation) manager.Outcome {
	accepted := condition("Accepted", metav1.ConditionTrue, installation.Generation, "InstallationAdmitted", "Fleet created the installation for the Machine's server.")
	status := fleetv1.InstallationStatus{
		Phase:         InstallationInstalling,
		ResolvedImage: &fleetv1.ResolvedImage{Name: operation.Spec.Image.Name, Digest: operation.Spec.Image.Digest},
	}
	var ready metav1.Condition
	switch phase := operation.Status.Phase; {
	case phase == ops.PhaseSucceeded:
		status.Phase = InstallationReady
		status.CompletedAt = operation.Status.FinishedAt
		ready = condition("Ready", metav1.ConditionTrue, installation.Generation, "FirstBootVerified", "The installed OS reported its first boot from the target disk.")
	case phase.Ended():
		status.Phase = InstallationFailed
		status.CompletedAt = operation.Status.FinishedAt
		ready = condition("Ready", metav1.ConditionFalse, installation.Generation, orDefault(operation.Status.Reason, "InstallationFailed"), orDefault(operation.Status.Message, "The installation ended "+string(phase)+"."))
	case phase == ops.PhasePending || phase == "":
		// The coordinator may still refuse it; a refusal ends the operation.
		ready = condition("Ready", metav1.ConditionFalse, installation.Generation, "AwaitingAdmission", orDefault(operation.Status.Message, "The installation is waiting for the server."))
	default:
		ready = condition("Ready", metav1.ConditionFalse, installation.Generation, "Installing", "The server is installing the image.")
	}
	status.Conditions = []metav1.Condition{accepted, ready}
	// The Machine names its current installation before the Installation
	// reports Ready, so a retry after either write failed repeats both.
	if ref := machine.Status.CurrentInstallationRef; status.Phase == InstallationReady && (ref == nil || ref.Name != installation.Name) {
		updated := machine.DeepCopyObject().(*fleetv1.Machine)
		updated.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: installation.Name}
		if err := h.Public.Status().Patch(ctx, updated, client.MergeFromWithOptions(machine, client.MergeFromWithOptimisticLock{})); err != nil {
			return manager.Outcome{RetryError: err}
		}
	}
	return manager.Outcome{RetryError: h.write(ctx, installation, status)}
}

func (h InstallationHandler) predecessorMismatch(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine) manager.Outcome {
	expected := installation.Spec.ExpectedPredecessor
	mismatch := func() manager.Outcome {
		return h.refused(ctx, installation, "PredecessorMismatch", "expectedPredecessor does not name the Machine's current installation.")
	}
	if expected.Type != "Installation" || expected.Name == "" || expected.Name == installation.Name {
		return mismatch()
	}
	var predecessor fleetv1.Installation
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: expected.Name}, &predecessor); apierrors.IsNotFound(err) {
		return mismatch()
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if predecessor.Spec.MachineRef.Name != installation.Spec.MachineRef.Name || predecessor.DeletionTimestamp != nil || predecessor.Status.Phase == InstallationFailed {
		return mismatch()
	}
	if predecessor.Status.Phase == InstallationReady {
		var reader client.Reader = h.Public
		if h.Live != nil {
			reader = h.Live
		}
		var live fleetv1.Machine
		if err := reader.Get(ctx, client.ObjectKeyFromObject(machine), &live); err != nil {
			return manager.Outcome{RetryError: err}
		}
		if ref := live.Status.CurrentInstallationRef; ref == nil || ref.Name != predecessor.Name {
			return mismatch()
		}
		return manager.Outcome{RetryError: manager.InProgressError{Reason: "the Machine names the expected predecessor as current, and the cache has not caught up"}}
	}
	return h.waiting(ctx, installation, "PredecessorInstalling", "Waiting for Installation "+predecessor.Name+", the expected predecessor, to finish installing.")
}

// waiting reports an Installation whose Machine cannot be installed yet. A
// Machine event wakes it.
func (h InstallationHandler) waiting(ctx context.Context, installation *fleetv1.Installation, reason, message string) manager.Outcome {
	return manager.Outcome{RetryError: h.write(ctx, installation, fleetv1.InstallationStatus{Phase: InstallationPending, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionUnknown, installation.Generation, reason, message),
		condition("Ready", metav1.ConditionFalse, installation.Generation, reason, message),
	}})}
}

// refused reports an Installation Fleet will not perform. The request is
// immutable, so the refusal is final.
func (h InstallationHandler) refused(ctx context.Context, installation *fleetv1.Installation, reason, message string) manager.Outcome {
	return manager.Outcome{RetryError: h.write(ctx, installation, fleetv1.InstallationStatus{Phase: InstallationFailed, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionFalse, installation.Generation, reason, message),
		condition("Ready", metav1.ConditionFalse, installation.Generation, reason, message),
	}})}
}

func (h InstallationHandler) write(ctx context.Context, installation *fleetv1.Installation, status fleetv1.InstallationStatus) error {
	for index := range status.Conditions {
		if current := apiMeta.FindStatusCondition(installation.Status.Conditions, status.Conditions[index].Type); current != nil && current.Status == status.Conditions[index].Status {
			status.Conditions[index].LastTransitionTime = current.LastTransitionTime
		}
	}
	if reflect.DeepEqual(installation.Status, status) {
		return nil
	}
	installation.Status = status
	return h.Public.Status().Update(ctx, installation)
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
