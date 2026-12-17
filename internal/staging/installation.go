package staging

import (
	"context"
	"errors"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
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
// It waits while another installation of the Machine has not ended. It is for
// the first Machine found under the name it gives, and never installs on one
// recreated under that name.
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
	if recorded := installation.Status.MachineUID; recorded != "" {
		// An operation that exists is reported whatever became of the
		// Machine since.
		identity := h.machine(&fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name, UID: types.UID(recorded)}})
		operation, err := h.operation(ctx, allocation.Name(identity), &installation)
		if err != nil {
			return h.retrying(ctx, &installation, err)
		}
		if operation != nil {
			return h.report(ctx, &installation, operation)
		}
	}
	// The request is immutable, so waiting for a Machine would not help.
	if installation.Spec.BootstrapConfigRef != nil {
		return h.refused(ctx, &installation, custody.ReasonBootstrapUnsupported, "Fleet does not support first-boot data on Machines yet, so it did not read the Secret in spec.bootstrapConfigRef or install anything. Create a new Installation without spec.bootstrapConfigRef.")
	}
	var machine fleetv1.Machine
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name}, &machine); apierrors.IsNotFound(err) {
		return h.waiting(ctx, &installation, "MachineNotFound", "The Machine this Installation names does not exist.")
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if recorded := installation.Status.MachineUID; recorded != string(machine.UID) {
		// The cache may still show an earlier Machine of this name.
		var live fleetv1.Machine
		if err := h.consumerReader().Get(ctx, client.ObjectKeyFromObject(&machine), &live); client.IgnoreNotFound(err) != nil {
			return manager.Outcome{RetryError: err}
		} else if err != nil || live.UID != machine.UID {
			return manager.Outcome{RetryError: manager.InProgressError{Reason: "the cache has not caught up with the Machine"}}
		}
		if recorded != "" {
			return h.machineReplaced(ctx, &installation)
		}
		// One created after its Machine's deletion began is for the next
		// Machine of that name.
		if deleted := live.DeletionTimestamp; deleted != nil && installation.CreationTimestamp.After(deleted.Time) {
			return h.waiting(ctx, &installation, "MachineDeleting", "The Machine this Installation names is being deleted. Waiting for a new one with its name.")
		}
	}
	held, err := h.Allocator.Get(ctx, h.machine(&machine))
	if errors.Is(err, allocation.ErrConflict) {
		return h.refused(ctx, &installation, "MachineConflict", "The Machine's allocation belongs to another Machine.")
	} else if err != nil {
		return h.retrying(ctx, &installation, err)
	}
	var operation *ops.DeviceInstallation
	if installation.Status.MachineUID == "" {
		if held != nil {
			if operation, err = h.operation(ctx, held.Name, &installation); err != nil {
				return h.retrying(ctx, &installation, err)
			}
		}
		// An Installation admitted before Fleet recorded its Machine has a
		// resolved image. Its operation is for an earlier Machine.
		if operation == nil && installation.Status.ResolvedImage != nil {
			return h.machineReplaced(ctx, &installation)
		}
		installation.Status.MachineUID = string(machine.UID)
		if err := h.Public.Status().Update(ctx, &installation); err != nil {
			return manager.Outcome{RetryError: err}
		}
	}
	if held == nil {
		return h.waiting(ctx, &installation, "MachineNotBound", "The Machine holds no server yet.")
	}
	if operation == nil {
		// An operation that already exists is reported whatever became of
		// the allocation since. Only a new one needs the server held.
		if held.Status.Phase != fleetv1.AllocationActive {
			return h.waiting(ctx, &installation, "MachineNotBound", "The Machine holds no server yet.")
		}
		// An API server whose Installation schema is older than this manager
		// drops the field without an error.
		if installation.Status.MachineUID == "" {
			outcome := h.waiting(ctx, &installation, "MachineNotRecorded", "Fleet cannot record which Machine this Installation is for yet.")
			if outcome.RetryError == nil {
				outcome.RetryError = errMachineNotRecorded
			}
			return outcome
		}
		if err := h.recordCurrent(ctx, &machine, held.Name); err != nil {
			return h.retrying(ctx, &installation, err)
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
		case errors.Is(err, allocation.ErrInstalling):
			return h.waiting(ctx, &installation, "InstallationInProgress", "Waiting for another installation on this Machine to finish. This one runs only if that one fails.")
		case errors.Is(err, allocation.ErrConflict):
			return h.refused(ctx, &installation, "InstallationConflict", "Another installation exists under this Installation's name with other inputs.")
		case allocation.IsCreatedBeforeAdoption(err):
			return h.refused(ctx, &installation, "CreatedBeforeAdoption", "This Installation was created before the Machine was bound to its server, which runs an existing workload, so Fleet does not install it. Create a new Installation, with a new name, to install on this Machine.")
		case errors.Is(err, allocation.ErrAllocationOnly):
			return h.refused(ctx, &installation, "AllocationOnly", "Fleet does not install on this Machine's server.")
		case errors.Is(err, allocation.ErrUnsupported), errors.Is(err, allocation.ErrPhysicalInputs), errors.Is(err, allocation.ErrNoDeliveryMethod):
			return h.refused(ctx, &installation, "UnsupportedInstallation", err.Error())
		case err != nil:
			return h.retrying(ctx, &installation, err)
		}
	}
	return h.report(ctx, &installation, operation)
}

// errMachineNotRecorded is retried: the Installation schema the consumer
// project serves has no status.machineUID.
var errMachineNotRecorded = errors.New("the Installation API does not store status.machineUID; update its CRD")

// operation returns the DeviceInstallation made for the Installation under
// the named allocation, or nil.
func (h InstallationHandler) operation(ctx context.Context, held string, installation *fleetv1.Installation) (*ops.DeviceInstallation, error) {
	operation := &ops.DeviceInstallation{}
	key := client.ObjectKey{Namespace: h.Allocator.Namespace, Name: custody.InstallationName(held, string(installation.UID))}
	if err := h.Provider.Get(ctx, key, operation); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return operation, nil
}

func (h InstallationHandler) machineReplaced(ctx context.Context, installation *fleetv1.Installation) manager.Outcome {
	return h.refused(ctx, installation, "MachineReplaced", "The Machine this Installation was for was deleted, and another now has its name. Create a new Installation to install on that Machine.")
}

// recordCurrent names, on the Machine, the Installation its server runs. It
// reads that from the operations, in the order custody ran them, so an
// Installation reported late, or deleted before it was reported, leaves the
// right one named.
func (h InstallationHandler) recordCurrent(ctx context.Context, machine *fleetv1.Machine, held string) error {
	current, err := h.Allocator.Installed(ctx, held)
	if err != nil || current == nil {
		return err
	}
	name := current.Annotations[ops.AnnotationInstallationName]
	if name == "" {
		// Made before the name was recorded.
		var list fleetv1.InstallationList
		if err := h.Public.List(ctx, &list, client.InNamespace(machine.Namespace)); err != nil {
			return err
		}
		for index := range list.Items {
			if string(list.Items[index].UID) == current.Labels[ops.LabelInstallationUID] {
				name = list.Items[index].Name
			}
		}
	}
	if ref := machine.Status.CurrentInstallationRef; name == "" || (ref != nil && ref.Name == name) {
		return nil
	}
	updated := machine.DeepCopyObject().(*fleetv1.Machine)
	updated.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: name}
	if err := h.Public.Status().Patch(ctx, updated, client.MergeFromWithOptions(machine, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	*machine = *updated
	return nil
}

// consumerReader reads the consumer project past any cache.
func (h InstallationHandler) consumerReader() client.Reader {
	if h.Live != nil {
		return h.Live
	}
	return h.Public
}

// report writes the operation's state on the Installation and, once it
// succeeded, names the Machine's current installation. A Machine that is gone,
// or recreated since, has none to name.
func (h InstallationHandler) report(ctx context.Context, installation *fleetv1.Installation, operation *ops.DeviceInstallation) manager.Outcome {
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
	if status.Phase == InstallationReady {
		var machine fleetv1.Machine
		if err := h.Public.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name}, &machine); client.IgnoreNotFound(err) != nil {
			return manager.Outcome{RetryError: err}
		} else if recorded := installation.Status.MachineUID; err == nil && (recorded == "" || recorded == string(machine.UID)) {
			if err := h.recordCurrent(ctx, &machine, operation.Spec.Authority.AllocationRef.Name); client.IgnoreNotFound(err) != nil {
				return manager.Outcome{RetryError: err}
			}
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

// retrying reports why an Installation whose operation does not exist yet is
// being tried again, and returns the error that schedules the retry. The
// error itself can name internal addresses and objects, so the customer reads
// a fixed message for its kind, which a repeated error leaves unchanged. An
// Installation that was admitted keeps its status.
func (h InstallationHandler) retrying(ctx context.Context, installation *fleetv1.Installation, err error) manager.Outcome {
	if apierrors.IsConflict(err) || installation.Status.ResolvedImage != nil {
		return manager.Outcome{RetryError: err}
	}
	reason, message := "InstallationDelayed", "Fleet could not start this installation yet. It keeps trying."
	switch {
	case errors.Is(err, allocation.ErrSiteUnreachable), errors.Is(err, allocation.ErrDeliveryUnknown):
		reason, message = "SiteUnavailable", "Fleet has no answer from the site of this Machine's server. It keeps trying."
	case errors.Is(err, allocation.ErrNoReportAddress):
		reason, message = "AddressUnavailable", "The site of this Machine's server has no way to give it the network address an installation needs. Fleet keeps trying."
	case errors.Is(err, bootaddress.ErrPending), errors.Is(err, bootaddress.ErrUnreachable), errors.Is(err, bootaddress.ErrExhausted):
		reason, message = "AddressUnavailable", "Fleet is waiting for the network address this installation needs. It keeps trying."
	case errors.Is(err, allocation.ErrBootNICBusy), errors.Is(err, allocation.ErrBootClaimsFull):
		reason, message = "ServerBusy", "Fleet is still finishing earlier work on this Machine's server. It keeps trying."
	}
	if written := h.waiting(ctx, installation, reason, message); written.RetryError != nil {
		return manager.Outcome{RetryError: errors.Join(err, written.RetryError)}
	}
	return manager.Outcome{RetryError: err}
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
	status.MachineUID = installation.Status.MachineUID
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
