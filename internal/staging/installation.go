package staging

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/sshkeys"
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
// recreated under that name. One whose Machine is missing, is being deleted or
// was created after it is refused, so it cannot wait for a later Machine.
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
		h.forgetSiteAsk(request.UID)
		return manager.Outcome{}
	} else if err != nil {
		return manager.Outcome{RetryError: err}
	}
	if installation.UID != request.UID || installation.DeletionTimestamp != nil {
		return manager.Outcome{}
	}
	// A result is final: the operation it reports is retained, and the
	// request is immutable. Only its login can still be removed.
	if installation.Status.Phase == InstallationReady || installation.Status.Phase == InstallationFailed {
		return h.recheckLogin(ctx, &installation)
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
	if installation.Spec.NamesBootstrapSecret() {
		return h.refused(ctx, &installation, custody.ReasonBootstrapUnsupported, custody.CustomerBootstrapUnsupported)
	}
	if _, err := sshkeys.ForInstallation(&installation.Spec); err != nil {
		return h.refused(ctx, &installation, sshkeys.ReasonInvalid, err.Error())
	}
	var machine fleetv1.Machine
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name}, &machine); apierrors.IsNotFound(err) {
		// The refusal is final, so a cache that has not seen the Machine yet
		// must not decide it.
		if err := h.consumerReader().Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name}, &fleetv1.Machine{}); err == nil {
			return manager.Outcome{RetryError: manager.InProgressError{Reason: "the cache has not caught up with the Machine"}}
		} else if !apierrors.IsNotFound(err) {
			return h.retrying(ctx, &installation, err)
		}
		message := "The Machine this Installation names does not exist. This Installation cannot run on one created later. Create the Machine, then create a new Installation."
		if installation.Status.MachineUID != "" || installation.Status.ResolvedImage != nil {
			message = "The Machine this Installation was for was deleted. This Installation cannot run on a new Machine of the same name. Create a new Installation for that one."
		}
		return h.admittedEarlier(ctx, &installation, func() manager.Outcome { return h.cannotStart(ctx, &installation, reasonMachineNotFound, message) })
	} else if err != nil {
		return h.retrying(ctx, &installation, err)
	}
	deleting := machine.DeletionTimestamp != nil
	if recorded := installation.Status.MachineUID; recorded != string(machine.UID) {
		// The cache may still show an earlier Machine of this name.
		var live fleetv1.Machine
		if err := h.consumerReader().Get(ctx, client.ObjectKeyFromObject(&machine), &live); client.IgnoreNotFound(err) != nil {
			return h.retrying(ctx, &installation, err)
		} else if err != nil || live.UID != machine.UID {
			return manager.Outcome{RetryError: manager.InProgressError{Reason: "the cache has not caught up with the Machine"}}
		}
		if recorded != "" {
			return h.machineReplaced(ctx, &installation)
		}
		deleting = live.DeletionTimestamp != nil
	}
	held, err := h.Allocator.Get(ctx, h.machine(&machine))
	if errors.Is(err, allocation.ErrConflict) {
		return h.refused(ctx, &installation, reasonMachineConflict, "The Machine's allocation belongs to another Machine.")
	} else if err != nil {
		return h.retrying(ctx, &installation, err)
	}
	var operation *ops.DeviceInstallation
	if installation.Status.MachineUID == "" && held != nil {
		if operation, err = h.operation(ctx, held.Name, &installation); err != nil {
			return h.retrying(ctx, &installation, err)
		}
	}
	// An Installation admitted before Fleet recorded its Machine has a
	// resolved image. Its operation is for an earlier Machine.
	if installation.Status.MachineUID == "" && operation == nil && installation.Status.ResolvedImage != nil {
		return h.admittedEarlier(ctx, &installation, func() manager.Outcome { return h.machineReplaced(ctx, &installation) })
	}
	// The Machine is never bound again, so nothing here can still run. This
	// comes before the checks that send the customer back to this Machine. The
	// refusals above are of the request itself, which would fail on any Machine.
	if operation == nil && held != nil && (allocation.Reclaimed(held) || allocation.Recovered(held)) {
		// The refusal is final and says that nothing was installed, so a
		// cache that has not caught up must not hide an operation. One
		// created after this read changes nothing: custody admits none once
		// the allocation is taken back.
		if operation, err = h.operationFrom(ctx, h.Allocator.Provider, held.Name, &installation); err != nil {
			return h.retrying(ctx, &installation, err)
		}
		if operation == nil {
			return h.takenBack(ctx, &installation, &machine)
		}
	}
	if operation == nil && deleting {
		// Recording the Machine keeps the refusal off the next one of its name.
		installation.Status.MachineUID = string(machine.UID)
		return h.cannotStart(ctx, &installation, reasonMachineDeleting, "The Machine this Installation names is being deleted. This Installation cannot run on a new Machine of the same name. Create the new Machine, then create a new Installation.")
	}
	// Both are in the consumer project, so one API server set both times. They
	// have a resolution of one second. Equal times are accepted, because one
	// manifest can create the Machine and then its Installation.
	if operation == nil && installation.CreationTimestamp.Before(&machine.CreationTimestamp) {
		return h.cannotStart(ctx, &installation, reasonMachineReplaced, "This Installation was created before the Machine that now has the name it gives, so it is not for that Machine. Create a new Installation to install on that Machine.")
	}
	var history *allocation.History
	named := ""
	if operation == nil {
		history = &allocation.History{}
		if held != nil {
			if history, err = h.Allocator.History(ctx, held, custody.InstallationName(held.Name, string(installation.UID))); err != nil {
				return h.retrying(ctx, &installation, err)
			}
		}
		if named, err = h.recordCurrent(ctx, &machine, history.Current); err != nil {
			return h.retrying(ctx, &installation, err)
		}
	}
	if done, outcome := h.record(ctx, &installation, &machine, history, named); done {
		return outcome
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
		if installation.Status.MachineUID == "" || installation.Status.LastRunUID == "" {
			outcome := h.waiting(ctx, &installation, "MachineNotRecorded", "Fleet cannot record which Machine this Installation is for yet.")
			if outcome.RetryError == nil {
				outcome.RetryError = errMachineNotRecorded
			}
			return outcome
		}
		if done, outcome := h.precedence(ctx, &installation, &machine, history, named); done {
			return outcome
		}
		previous := ""
		if ref := machine.Status.CurrentInstallationRef; ref != nil {
			previous = ref.Name
		}
		image, err := h.Images.Resolve(ctx, manager.ProjectConsumer(h.Project, h.Public), &installation)
		if err == nil {
			operation, err = h.Allocator.Install(ctx, held, allocation.Installation{Installation: &installation, Consumer: h.consumerReader(), Current: previous, History: history, Image: image})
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
			return h.predecessorMismatch(ctx, &installation, &machine, history)
		case errors.Is(err, allocation.ErrInstalling):
			return h.waiting(ctx, &installation, "InstallationInProgress", "Waiting for another installation on this Machine to end. This one runs only if that one changed nothing on the server.")
		case errors.Is(err, allocation.ErrConflict):
			return h.refused(ctx, &installation, reasonInstallationConflict, "Another installation exists under this Installation's name with other inputs.")
		case allocation.IsCreatedBeforeAdoption(err):
			return h.refused(ctx, &installation, "CreatedBeforeAdoption", "This Installation was created before the Machine was bound to its server, which runs an existing workload, so Fleet does not install it. To erase that workload and install on this Machine, create a new Installation, with a new name, whose expectedPredecessor type is ExistingWorkload.")
		case errors.Is(err, allocation.ErrWorkloadNotAcknowledged):
			return h.refused(ctx, &installation, ReasonWorkloadNotAcknowledged, workloadNotAcknowledged)
		case errors.Is(err, allocation.ErrAllocationOnly):
			return h.refused(ctx, &installation, "AllocationOnly", "Fleet does not install on this Machine's server.")
		case errors.Is(err, allocation.ErrUnsupported), errors.Is(err, allocation.ErrPhysicalInputs), errors.Is(err, allocation.ErrNoDeliveryMethod):
			log.FromContext(ctx).Error(err, "installation refused", "namespace", installation.Namespace, "installation", installation.Name, "machine", machine.Name)
			return h.refused(ctx, &installation, "UnsupportedInstallation", unsupported(err))
		case err != nil:
			return h.retrying(ctx, &installation, err)
		}
	}
	return h.report(ctx, &installation, operation)
}

// ReasonWorkloadNotAcknowledged refuses an Installation that does not say it
// may erase the workload an adopted server ran before Fleet took it over.
const ReasonWorkloadNotAcknowledged = "WorkloadNotAcknowledged"

const workloadNotAcknowledged = "This Machine's server already ran a workload that Fleet did not install, and an install would erase what is on its install disk. This Installation does not say that is intended, so nothing was installed. To replace the workload, create a new Installation, with a new name, whose expectedPredecessor type is ExistingWorkload. With datumctl metal, update it to its latest version, then run install with --replace-workload."

// Messages of an Installation whose Machine's server the provider took back.
// takenBack uses the second for one with a resolved image: it had an operation,
// whose record is gone.
const (
	takenBackMessage     = "The provider took this Machine's server back before this Installation started, so nothing was installed. This Machine will not get another server. To install, create a new Installation on another Machine."
	takenBackLostMessage = "The provider took this Machine's server back, and there is no record left of what this Installation did, so the server's disks may have been changed. This Machine will not get another server. To install, create a new Installation on another Machine."
)

// serverTakenBack reports whether the named allocation lost its server for
// good. It reads past the cache, because the result it decides is final.
func (h InstallationHandler) serverTakenBack(ctx context.Context, name string) (bool, error) {
	held := &fleetv1.MachineAllocation{}
	if err := h.Allocator.Provider.Get(ctx, client.ObjectKey{Namespace: h.Allocator.Namespace, Name: name}, held); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if allocation.Reclaimed(held) {
		return true, nil
	}
	return h.recovering(ctx, h.Allocator.Provider, held)
}

// recovering reports whether a DeviceReleaseRecovery has the allocation's
// server. A recovery takes custody just before it marks the allocation.
func (h InstallationHandler) recovering(ctx context.Context, reader client.Reader, held *fleetv1.MachineAllocation) (bool, error) {
	if allocation.Recovered(held) {
		return true, nil
	}
	state := &ops.DeviceCustody{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: h.Allocator.Namespace, Name: held.Spec.DeviceRef.Name}, state); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	holder := state.Spec.Holder
	return holder.Recovery != nil && holder.AllocationRef != nil && holder.AllocationRef.Name == held.Name, nil
}

// takenBack refuses an Installation whose Machine lost its server for good,
// and records the Machine it was for.
func (h InstallationHandler) takenBack(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine) manager.Outcome {
	message := takenBackMessage
	if installation.Status.ResolvedImage != nil {
		message = takenBackLostMessage
	}
	if installation.Status.MachineUID == "" {
		installation.Status.MachineUID = string(machine.UID)
	}
	return h.refused(ctx, installation, reasonServerTakenBack, message)
}

// unsupported is what the customer reads of an installation Fleet cannot
// perform. The error can name internal objects, so it is only logged.
func unsupported(err error) string {
	switch {
	case errors.Is(err, allocation.ErrImageUnusable):
		return "The image cannot be installed on this Machine's server, so nothing was installed. Create a new Installation with another image."
	case errors.Is(err, allocation.ErrAdoptedNoTarget):
		return "This Machine's server already ran a workload, and the provider has not said which disk Fleet may overwrite, so nothing was installed. Ask the provider to choose the disk, then create a new Installation."
	}
	return "Fleet cannot install on this Machine's server now, so nothing was installed. Ask the provider to check the server, then create a new Installation."
}

// errMachineNotRecorded is retried: the Installation schema the consumer
// project serves lacks status.machineUID or status.lastRunUID.
var errMachineNotRecorded = errors.New("the Installation API does not store status.machineUID and status.lastRunUID; update its CRD")

// record writes, once each, the Machine an Installation is for, the
// Installation it may replace and the last one that may have changed the
// server when Fleet first saw it. A request that Fleet first sees only after
// an installation that outdates it ended is refused here. It reports whether
// the event is settled, with its outcome. An Installation whose operation
// exists has no history, and records its Machine alone.
func (h InstallationHandler) record(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine, history *allocation.History, named string) (bool, manager.Outcome) {
	recorded := installation.DeepCopyObject().(*fleetv1.Installation)
	recorded.Status.MachineUID = string(machine.UID)
	if history != nil {
		later := false
		if recorded.Status.PredecessorUID == "" {
			var err error
			if recorded.Status.PredecessorUID, later, err = h.predecessor(ctx, installation, machine, history.Current, named); err != nil {
				return true, h.retrying(ctx, installation, err)
			}
		}
		if recorded.Status.LastRunUID == "" {
			recorded.Status.LastRunUID = installationUID(history.Last)
			if last := history.Last; last != nil && (later || last.Status.Phase != ops.PhaseSucceeded) && !custody.FinishedBefore(last.Status, installation.CreationTimestamp.Time, 0) {
				pending, err := h.predecessorPending(ctx, installation, recorded.Status.PredecessorUID)
				if err != nil {
					return true, h.retrying(ctx, installation, err)
				}
				if !pending {
					return true, h.overtaken(ctx, installation, machine, history)
				}
			}
		}
	}
	if recorded.Status.MachineUID == installation.Status.MachineUID && recorded.Status.PredecessorUID == installation.Status.PredecessorUID && recorded.Status.LastRunUID == installation.Status.LastRunUID {
		return false, manager.Outcome{}
	}
	if err := h.Public.Status().Update(ctx, recorded); err != nil {
		return true, manager.Outcome{RetryError: err}
	}
	// An API server whose Installation schema is older than this manager
	// drops the fields without an error, and its response clears them here.
	*installation = *recorded
	return false, manager.Outcome{}
}

// installationUID is the Installation an operation was made for, or None.
func installationUID(operation *ops.DeviceInstallation) string {
	if operation == nil {
		return custody.NoPredecessor
	}
	return operation.Labels[ops.LabelInstallationUID]
}

// predecessor resolves the Installation that expectedPredecessor names to its
// UID, None, or "" when there is none of that name. named is the name of the
// server's current installation, or "" when it is not known. A name can be
// used again: the Machine's current installation keeps its name, so it is
// meant rather than another created since, or one that can never run on this
// Machine. later reports that the one found was created after this request
// and has already run.
func (h InstallationHandler) predecessor(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine, current *ops.DeviceInstallation, named string) (uid string, later bool, err error) {
	expected := installation.Spec.ExpectedPredecessor
	if expected.Type != "Installation" {
		return custody.NoPredecessor, false, nil
	}
	running, holds := "", false
	switch ref := machine.Status.CurrentInstallationRef; {
	case current == nil:
	case named != "":
		if holds = named == expected.Name; holds {
			running = installationUID(current)
		}
	default:
		// The Machine's reference may name one that ran before, so the times
		// decide. None never matches a current installation.
		holds = ref != nil && ref.Name == expected.Name
		running = custody.NoPredecessor
		if custody.FinishedBefore(current.Status, installation.CreationTimestamp.Time, h.Allocator.SkewMargin()) {
			running = installationUID(current)
		}
	}
	if expected.Name == installation.Name {
		return running, false, nil
	}
	var found fleetv1.Installation
	if err := h.consumerReader().Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: expected.Name}, &found); apierrors.IsNotFound(err) {
		return running, false, nil
	} else if err != nil {
		return "", false, err
	}
	if string(found.UID) == installationUID(current) {
		return string(found.UID), found.CreationTimestamp.After(installation.CreationTimestamp.Time), nil
	}
	unusable := found.Status.Phase == InstallationFailed || found.DeletionTimestamp != nil || found.Spec.MachineRef.Name != installation.Spec.MachineRef.Name
	if holds && (unusable || !found.CreationTimestamp.Before(&installation.CreationTimestamp)) {
		return running, false, nil
	}
	return string(found.UID), false, nil
}

// overtaken refuses an Installation because the history's last, which may have
// changed the server, ended after it was asked for.
func (h InstallationHandler) overtaken(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine, history *allocation.History) manager.Outcome {
	if history.Last.Status.Phase != ops.PhaseSucceeded {
		return h.refused(ctx, installation, custody.ReasonPredecessorUnknown, "An earlier installation on this Machine ended without a result Fleet can rely on, so its operating system may be installed and running. This one was created before that one ended, or at about the same time, so it did not run. To overwrite the server, "+successor(machine, history))
	}
	return h.refused(ctx, installation, custody.ReasonPredecessorMismatch, "Another installation finished on this Machine after this one was asked for, or at about the same time, so this one did not run. To replace it, "+successor(machine, history))
}

// successor tells a customer how to ask for the Machine's next installation.
func successor(machine *fleetv1.Machine, history *allocation.History) string {
	if ref := machine.Status.CurrentInstallationRef; ref != nil {
		return "create a new Installation whose expectedPredecessor names " + ref.Name + "."
	}
	if history.Workload {
		return "create a new Installation whose expectedPredecessor type is ExistingWorkload. It erases what is on the install disk, including any workload that Fleet did not install."
	}
	return "create a new Installation whose expectedPredecessor is None."
}

// predecessorPending reports whether the Installation of this UID, which
// expectedPredecessor names, has not finished.
func (h InstallationHandler) predecessorPending(ctx context.Context, installation *fleetv1.Installation, uid string) (bool, error) {
	if installation.Spec.ExpectedPredecessor.Type != "Installation" || uid == "" {
		return false, nil
	}
	var named fleetv1.Installation
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.ExpectedPredecessor.Name}, &named); apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return string(named.UID) == uid && named.DeletionTimestamp == nil && named.Spec.MachineRef.Name == installation.Spec.MachineRef.Name &&
		named.Status.Phase != InstallationReady && named.Status.Phase != InstallationFailed, nil
}

// precedence decides whether an Installation may follow what ran on the
// server, by the identities it recorded rather than by name. named is the
// name of the server's current installation, or "" when it is not known. It
// reports whether the event is settled, with its outcome.
func (h InstallationHandler) precedence(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine, history *allocation.History, named string) (bool, manager.Outcome) {
	predecessor := installation.Status.PredecessorUID
	last, current := installationUID(history.Last), installationUID(history.Current)
	pending := history.Unended != nil && installationUID(history.Unended) == predecessor
	if !pending && current != predecessor {
		var err error
		if pending, err = h.predecessorPending(ctx, installation, predecessor); err != nil {
			return true, h.retrying(ctx, installation, err)
		}
	}
	if pending {
		return true, h.waiting(ctx, installation, "PredecessorInstalling", predecessorInstalling(installation.Spec.ExpectedPredecessor.Name))
	}
	if last != installation.Status.LastRunUID && (last != predecessor || history.Last.Status.Phase != ops.PhaseSucceeded) {
		return true, h.overtaken(ctx, installation, machine, history)
	}
	if current == predecessor {
		return false, manager.Outcome{}
	}
	// An installation made before its Installation's name was recorded, and
	// whose Installation is gone, cannot be named. One asked for after it
	// finished may replace it.
	if history.Current != nil && named == "" {
		if margin := h.Allocator.SkewMargin(); !custody.FinishedBefore(history.Current.Status, installation.CreationTimestamp.Time, margin) {
			after := "now"
			if finished := history.Current.Status.FinishedAt; finished != nil {
				after = finished.Add(margin).UTC().Format(time.RFC3339)
			}
			return true, h.refused(ctx, installation, custody.ReasonPredecessorMismatch, "Another installation finished on this Machine about when this one was asked for, so this one did not run. To replace it, after "+after+" "+successor(machine, history))
		}
		return false, manager.Outcome{}
	}
	return true, h.predecessorMismatch(ctx, installation, machine, history)
}

func predecessorInstalling(name string) string {
	return "Waiting for Installation " + name + ", the expected predecessor, to finish installing."
}

// operation returns the DeviceInstallation made for the Installation under
// the named allocation, or nil.
func (h InstallationHandler) operation(ctx context.Context, held string, installation *fleetv1.Installation) (*ops.DeviceInstallation, error) {
	return h.operationFrom(ctx, h.Provider, held, installation)
}

// operationFrom is operation, read through the given reader.
func (h InstallationHandler) operationFrom(ctx context.Context, reader client.Reader, held string, installation *fleetv1.Installation) (*ops.DeviceInstallation, error) {
	operation := &ops.DeviceInstallation{}
	key := client.ObjectKey{Namespace: h.Allocator.Namespace, Name: custody.InstallationName(held, string(installation.UID))}
	if err := reader.Get(ctx, key, operation); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return operation, nil
}

// admittedEarlier reports the operation of an Installation that Fleet
// admitted before it recorded machineUID, and whose Machine is gone. Without
// the Machine only the Installation's UID finds it. One that has no such
// operation gets the outcome of otherwise.
func (h InstallationHandler) admittedEarlier(ctx context.Context, installation *fleetv1.Installation, otherwise func() manager.Outcome) manager.Outcome {
	if installation.Status.MachineUID != "" || installation.Status.ResolvedImage == nil {
		return otherwise()
	}
	var list ops.DeviceInstallationList
	if err := h.Provider.List(ctx, &list, client.InNamespace(h.Allocator.Namespace), client.MatchingLabels{ops.LabelInstallationUID: string(installation.UID)}); err != nil {
		return h.retrying(ctx, installation, err)
	}
	for index := range list.Items {
		operation := &list.Items[index]
		if reference := operation.Spec.Authority.AllocationRef; reference != nil && operation.Name == custody.InstallationName(reference.Name, string(installation.UID)) {
			return h.report(ctx, installation, operation)
		}
	}
	return otherwise()
}

func (h InstallationHandler) machineReplaced(ctx context.Context, installation *fleetv1.Installation) manager.Outcome {
	return h.refused(ctx, installation, reasonMachineReplaced, "The Machine this Installation was for was deleted, and another now has its name. Create a new Installation to install on that Machine.")
}

// cannotStart refuses an Installation that can no longer start on the Machine
// it is for. The refusal is final, so an operation that the cache has not
// shown yet is looked for past it, and reported instead.
func (h InstallationHandler) cannotStart(ctx context.Context, installation *fleetv1.Installation, reason, message string) manager.Outcome {
	if recorded := installation.Status.MachineUID; recorded != "" {
		identity := h.machine(&fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: installation.Namespace, Name: installation.Spec.MachineRef.Name, UID: types.UID(recorded)}})
		operation, err := h.operationFrom(ctx, h.Allocator.Provider, allocation.Name(identity), installation)
		if err != nil {
			return h.retrying(ctx, installation, err)
		}
		if operation != nil {
			return h.report(ctx, installation, operation)
		}
	}
	return h.refused(ctx, installation, reason, message)
}

// recordCurrent names, on the Machine, the Installation its server runs, and
// returns that name, or "" when none is known. It comes from the operations,
// in the order custody ran them, so an Installation reported late, or deleted
// before it was reported, leaves the right one named.
func (h InstallationHandler) recordCurrent(ctx context.Context, machine *fleetv1.Machine, current *ops.DeviceInstallation) (string, error) {
	if current == nil {
		return "", nil
	}
	name := current.Annotations[ops.AnnotationInstallationName]
	if name == "" {
		// Made before the name was recorded.
		var list fleetv1.InstallationList
		if err := h.Public.List(ctx, &list, client.InNamespace(machine.Namespace)); err != nil {
			return "", err
		}
		for index := range list.Items {
			if string(list.Items[index].UID) == current.Labels[ops.LabelInstallationUID] {
				name = list.Items[index].Name
			}
		}
	}
	if ref := machine.Status.CurrentInstallationRef; name == "" || (ref != nil && ref.Name == name) {
		return name, nil
	}
	updated := machine.DeepCopyObject().(*fleetv1.Machine)
	updated.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: name}
	if err := h.Public.Status().Patch(ctx, updated, client.MergeFromWithOptions(machine, client.MergeFromWithOptimisticLock{})); err != nil {
		return "", err
	}
	*machine = *updated
	return name, nil
}

// consumerReader reads the consumer project past any cache.
func (h InstallationHandler) consumerReader() client.Reader {
	if h.Live != nil {
		return h.Live
	}
	return h.Public
}

// reasonInstallationAdmitted is the reason of Accepted once the operation
// exists, and of Ready while an admitted operation has no reported step.
const reasonInstallationAdmitted = "InstallationAdmitted"

// acceptedMessage holds from admission to the end of the installation, so it
// says neither that the site has started nor that it has not.
const acceptedMessage = "The installation was accepted. Progress is not shown; it may already be running."

// report writes the operation's state on the Installation and, once it
// succeeded, names the Machine's current installation. A Machine that is gone,
// or recreated since, has none to name. While the operation waits, its message
// can quote a failed read of the server, so the customer reads a fixed one. So
// does the customer of one that failed: see failureMessage. The result, the
// login and what happened to the disk are one write, because after a final
// phase only recheckLogin runs. A success that names no allocation is not
// reported: the Machine could not record it.
func (h InstallationHandler) report(ctx context.Context, installation *fleetv1.Installation, operation *ops.DeviceInstallation) manager.Outcome {
	reference := operation.Spec.Authority.AllocationRef
	if reference == nil && operation.Status.Phase == ops.PhaseSucceeded {
		return manager.Outcome{RetryError: fmt.Errorf("installation %s/%s: operation %s succeeded and names no allocation", installation.Namespace, installation.Name, operation.Name)}
	}
	accepted := condition("Accepted", metav1.ConditionTrue, installation.Generation, reasonInstallationAdmitted, "Fleet created the installation for the Machine's server.")
	status := fleetv1.InstallationStatus{
		Phase:         InstallationInstalling,
		ResolvedImage: &fleetv1.ResolvedImage{Name: operation.Spec.Image.Name, Digest: operation.Spec.Image.Digest},
	}
	var ready metav1.Condition
	switch phase := operation.Status.Phase; {
	case phase == ops.PhaseSucceeded:
		status.Phase = InstallationReady
		status.CompletedAt = operation.Status.FinishedAt
		status.Disk = fleetv1.DiskInstalled
		login, wait, err := h.login(ctx, installation, operation)
		if err != nil {
			return manager.Outcome{RetryError: err, WakeAfter: wait}
		}
		status.Login = login
		if operation.Spec.PublicUserData != "" && reportedLogin(operation) == nil {
			log.FromContext(ctx).Info("the installation carried SSH keys, and its operation does not say how to log in", "namespace", installation.Namespace, "installation", installation.Name, "operation", operation.Name)
		}
		ready = condition("Ready", metav1.ConditionTrue, installation.Generation, "FirstBootVerified", readyMessage(status.Login))
	case phase.Ended():
		status.Phase = InstallationFailed
		status.CompletedAt = operation.Status.FinishedAt
		status.Disk = diskAfter(operation.Status)
		ready = condition("Ready", metav1.ConditionFalse, installation.Generation, orDefault(operation.Status.Reason, "InstallationFailed"), failureMessage(operation.Status))
		// The advice for an operation that never ran is to try again, which
		// cannot work on a Machine whose server was taken back.
		if reference != nil && neverRan(operation.Status) {
			taken, err := h.serverTakenBack(ctx, reference.Name)
			if err != nil {
				return manager.Outcome{RetryError: err}
			}
			if taken {
				accepted = condition("Accepted", metav1.ConditionFalse, installation.Generation, reasonServerTakenBack, takenBackMessage)
				ready = condition("Ready", metav1.ConditionFalse, installation.Generation, reasonServerTakenBack, takenBackMessage)
			}
		}
	case phase == ops.PhasePending || phase == "":
		// The coordinator may still refuse it; a refusal ends the operation.
		message := "The installation is waiting for the server."
		switch status := operation.Status; {
		case status.Reason == custody.ReasonOperationInProgress:
			message = "The installation is waiting for other work on the server to finish."
		case custody.CustomerWaits(status.Message):
			message = status.Message
		}
		ready = condition("Ready", metav1.ConditionFalse, installation.Generation, "AwaitingAdmission", message)
	case operation.Status.Progress == nil:
		// Admission does not show that the site started, and a missing step
		// does not show that it did not: no install worker reports steps, so
		// this usually stays until the end.
		ready = condition("Ready", metav1.ConditionFalse, installation.Generation, reasonInstallationAdmitted, acceptedMessage)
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
		} else if err == nil && reference.Name == allocation.Name(h.machine(&machine)) {
			held := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: reference.Name, Labels: map[string]string{fleetv1.LabelDeviceUID: operation.Labels[ops.LabelDeviceUID]}}}
			history, err := h.Allocator.History(ctx, held, "")
			if err != nil {
				return manager.Outcome{RetryError: err}
			}
			if _, err := h.recordCurrent(ctx, &machine, history.Current); client.IgnoreNotFound(err) != nil {
				return manager.Outcome{RetryError: err}
			}
		}
	}
	if err := h.write(ctx, installation, status); err != nil {
		return manager.Outcome{RetryError: err}
	}
	h.forgetSiteAsk(installation.UID)
	if status.Login != nil {
		// A release that began after login's reads found no login to remove.
		return h.dropLostLogin(ctx, installation)
	}
	return manager.Outcome{}
}

func (h InstallationHandler) predecessorMismatch(ctx context.Context, installation *fleetv1.Installation, machine *fleetv1.Machine, history *allocation.History) manager.Outcome {
	expected := installation.Spec.ExpectedPredecessor
	mismatch := func() manager.Outcome {
		return h.refused(ctx, installation, "PredecessorMismatch", "expectedPredecessor is not the Machine's current installation, so this Installation did not run. To install on this Machine, "+successor(machine, history))
	}
	if expected.Type != "Installation" || expected.Name == "" || expected.Name == installation.Name {
		return mismatch()
	}
	var predecessor fleetv1.Installation
	if err := h.Public.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: expected.Name}, &predecessor); apierrors.IsNotFound(err) {
		return mismatch()
	} else if err != nil {
		return h.retrying(ctx, installation, err)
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
			return h.retrying(ctx, installation, err)
		}
		if ref := live.Status.CurrentInstallationRef; ref == nil || ref.Name != predecessor.Name {
			return mismatch()
		}
		return manager.Outcome{RetryError: manager.InProgressError{Reason: "the Machine names the expected predecessor as current, and the cache has not caught up"}}
	}
	return h.waiting(ctx, installation, "PredecessorInstalling", predecessorInstalling(predecessor.Name))
}

// waiting reports an Installation whose Machine cannot be installed yet. A
// Machine event wakes it. It keeps the image of one admitted earlier, which
// shows that it already had an operation.
func (h InstallationHandler) waiting(ctx context.Context, installation *fleetv1.Installation, reason, message string) manager.Outcome {
	return manager.Outcome{RetryError: h.write(ctx, installation, fleetv1.InstallationStatus{Phase: InstallationPending, ResolvedImage: installation.Status.ResolvedImage, Conditions: []metav1.Condition{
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
// immutable, so the refusal is final. See diskAfterRefusal for what it says of
// the disk.
func (h InstallationHandler) refused(ctx context.Context, installation *fleetv1.Installation, reason, message string) manager.Outcome {
	message, disk := diskAfterRefusal(installation, reason, message)
	return manager.Outcome{RetryError: h.write(ctx, installation, fleetv1.InstallationStatus{Phase: InstallationFailed, Disk: disk, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionFalse, installation.Generation, reason, message),
		condition("Ready", metav1.ConditionFalse, installation.Generation, reason, message),
	}})}
}

func (h InstallationHandler) write(ctx context.Context, installation *fleetv1.Installation, status fleetv1.InstallationStatus) error {
	status.MachineUID, status.PredecessorUID, status.LastRunUID = installation.Status.MachineUID, installation.Status.PredecessorUID, installation.Status.LastRunUID
	if status.Disk == "" {
		status.Disk = installation.Status.Disk
	}
	if status.Login == nil {
		status.Login = installation.Status.Login
	}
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
