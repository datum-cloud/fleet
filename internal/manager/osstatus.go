package manager

import (
	"context"
	"reflect"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
)

// OSProjector is the only writer of Machine status.operatingSystem. It reads
// the Machine, the Machine's Installations, the customer's MachineImage for an
// attempt not yet admitted, and, past the cache, the provider's
// MachineAllocation and its installation operations. Provider events wake
// every Machine, and a change of an Installation's phase, result or resolved
// image wakes its Machine (RouteInstallationMachine), so it lists nothing on a
// timer. It writes only a change, with the Machine's resource version, and
// reads again on a conflict.
//
// It never derives success on its own: when custody's current installation
// and the Machine's currentInstallationRef, which the Installation controller
// writes, name different Installations, it writes nothing. The controller
// names the Machine's current installation before the Installation reports
// Ready, and that Ready write wakes the Machine again. Only a current install
// that nothing can name any more is reported without its name.
type OSProjector struct {
	Client client.Client
	// Live reads the consumer project past the cache. Nil reads through
	// Client.
	Live    client.Reader
	Project controller.ProjectIdentity
	// Provider reads the provider project. It must read through.
	Provider client.Reader
	// Namespace is the Devices' namespace in the provider project.
	Namespace string
}

// Installation phases the projector reads. A final one never changes.
var finalInstallationPhases = []string{"Ready", "Failed", "Replaced"}

func (p OSProjector) ReconcileEvent(ctx context.Context, request ProjectRequest) Outcome {
	if p.Client == nil || p.Provider == nil || p.Namespace == "" || !p.Project.Valid() || !request.Valid() || !request.SameProject(p.Project.AuthorityID, p.Project.UID) {
		return Outcome{RetryError: ErrEventWiringUnavailable}
	}
	reader := p.Live
	if reader == nil {
		reader = p.Client
	}
	current := &fleetv1.Machine{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Name}, current); apierrors.IsNotFound(err) {
		return Outcome{}
	} else if err != nil {
		return Outcome{RetryError: err}
	}
	if current.UID != request.UID {
		return Outcome{}
	}
	consumer := ProjectConsumer(p.Project, p.Client)
	machine := allocation.Machine{Consumer: consumer.Ref, ConsumerUID: consumer.UID, Namespace: request.Namespace, Name: request.Name, UID: request.UID}
	want, decided, err := p.project(ctx, current, machine)
	if err != nil || !decided {
		return Outcome{RetryError: err}
	}
	if reflect.DeepEqual(current.Status.OperatingSystem, want) {
		return Outcome{}
	}
	updated := current.DeepCopyObject().(*fleetv1.Machine)
	updated.Status.OperatingSystem = want
	if err := p.Client.Status().Update(ctx, updated); err != nil {
		return Outcome{RetryError: client.IgnoreNotFound(err)}
	}
	if from, to := osState(current.Status.OperatingSystem), osState(want); from != to {
		log.FromContext(ctx).Info("machine OS state changed", "namespace", current.Namespace, "machine", current.Name, "from", from, "to", to, "installation", osInstallation(want))
	}
	return Outcome{}
}

func osState(status *fleetv1.OperatingSystemStatus) string {
	if status == nil {
		return ""
	}
	return status.State
}

// osInstallation is the Installation the state names: the attempt, else the
// current install.
func osInstallation(status *fleetv1.OperatingSystemStatus) string {
	switch {
	case status == nil:
		return ""
	case status.Attempt != nil:
		return status.Attempt.InstallationRef.Name
	case status.Current != nil:
		return status.Current.InstallationRef.Name
	}
	return ""
}

// osAttempt is one install of the Machine after its current one, or since
// the Machine got its server when there is none.
type osAttempt struct {
	installation *fleetv1.Installation
	operation    *ops.DeviceInstallation
	endedAt      time.Time
	// changed: the attempt may have changed the disk.
	changed bool
}

// project decides the OS status by the first rule that holds. It reports
// false when it must not write yet.
func (p OSProjector) project(ctx context.Context, current *fleetv1.Machine, machine allocation.Machine) (*fleetv1.OperatingSystemStatus, bool, error) {
	held := &fleetv1.MachineAllocation{}
	if err := p.Provider.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: allocation.Name(machine)}, held); apierrors.IsNotFound(err) {
		held = nil
	} else if err != nil {
		return nil, false, err
	}
	if held != nil && (held.Labels[fleetv1.LabelMachineUID] != string(machine.UID) || held.Labels[fleetv1.LabelConsumerUID] != string(machine.ConsumerUID)) {
		held = nil
	}
	lost := held == nil || allocation.Reclaimed(held) || allocation.Recovered(held)
	if current.DeletionTimestamp != nil {
		// A deleted Machine erases while its allocation still holds the
		// server, and while the release path reports the erase it runs.
		erasing := current.Status.Release != nil && current.Status.Release.Erase != nil
		if erasing || !lost && (held.Status.Phase == fleetv1.AllocationActive || held.Status.Phase == fleetv1.AllocationReleasing) {
			return &fleetv1.OperatingSystemStatus{State: fleetv1.OSErasing}, true, nil
		}
		return nil, true, nil
	}
	if lost || held.Status.Phase != fleetv1.AllocationActive || held.Spec.AllocationOnly {
		return nil, true, nil
	}
	if recovering, err := p.recovering(ctx, held); err != nil || recovering {
		return nil, err == nil, err
	}
	var list ops.DeviceInstallationList
	if err := p.Provider.List(ctx, &list, client.InNamespace(p.Namespace), client.MatchingLabels{ops.LabelDeviceUID: held.Labels[fleetv1.LabelDeviceUID]}); err != nil {
		return nil, false, err
	}
	operations := slices.DeleteFunc(list.Items, func(operation ops.DeviceInstallation) bool {
		reference := operation.Spec.Authority.AllocationRef
		return reference == nil || reference.Name != held.Name
	})
	succeeded := custody.CurrentInstallation(operations, held.Name)
	ref := current.Status.CurrentInstallationRef
	switch {
	case succeeded == nil && ref != nil:
		return nil, false, nil
	case succeeded != nil && ref == nil:
		// The Installation controller has not named it yet, or never can.
		if nameless, err := p.nameless(ctx, current.Namespace, succeeded); err != nil || !nameless {
			return nil, false, err
		}
	case succeeded != nil && succeeded.Annotations[ops.AnnotationInstallationName] != "" && ref.Name != succeeded.Annotations[ops.AnnotationInstallationName]:
		return nil, false, nil
	}
	var installations fleetv1.InstallationList
	if err := p.Client.List(ctx, &installations, client.InNamespace(current.Namespace)); err != nil {
		return nil, false, err
	}
	mine := map[string]*fleetv1.Installation{}
	for index := range installations.Items {
		if item := &installations.Items[index]; item.Status.MachineUID == string(current.UID) {
			mine[string(item.UID)] = item
		}
	}
	status := &fleetv1.OperatingSystemStatus{}
	var currentFence int64
	var currentEnd time.Time
	if succeeded != nil {
		currentFence = osFence(succeeded)
		if succeeded.Status.FinishedAt != nil {
			currentEnd = succeeded.Status.FinishedAt.Time
		}
		installedAt := succeeded.Status.FinishedAt
		if installation := mine[succeeded.Labels[ops.LabelInstallationUID]]; installation != nil && installation.Status.CompletedAt != nil {
			installedAt = installation.Status.CompletedAt
		}
		// Current names its Installation. Without a name there is no
		// current, and only the state says that an OS is installed.
		if ref != nil {
			status.Current = &fleetv1.OperatingSystemInstall{InstallationRef: *ref, Image: osImage(allocation.ResolvedImage(succeeded)), InstalledAt: osTime(installedAt)}
		}
	}
	var running *ops.DeviceInstallation
	operated, started := map[string]bool{}, map[string]bool{}
	var attempts []osAttempt
	for index := range operations {
		operation := &operations[index]
		uid, admitted := operation.Labels[ops.LabelInstallationUID], admittedOperation(operation.Status)
		operated[uid] = true
		started[uid] = started[uid] || admitted
		if !operation.Status.Phase.Ended() {
			if admitted && (running == nil || osFence(operation) > osFence(running)) {
				running = operation
			}
			continue
		}
		if operation.Status.Phase == ops.PhaseSucceeded {
			// The current install, or one it replaced.
			continue
		}
		var ended time.Time
		if operation.Status.FinishedAt != nil {
			ended = operation.Status.FinishedAt.Time
		}
		// Custody raises the fence at each admission, so the fence orders
		// the installs as they ran. One custody refused has none.
		if succeeded != nil && (admitted && osFence(operation) <= currentFence || !admitted && !ended.After(currentEnd)) {
			continue
		}
		attempts = append(attempts, osAttempt{installation: mine[uid], operation: operation, endedAt: ended, changed: diskMayHaveChanged(operation.Status.Outcome)})
	}
	var waiting *fleetv1.Installation
	for _, installation := range mine {
		uid := string(installation.UID)
		if !slices.Contains(finalInstallationPhases, installation.Status.Phase) {
			if !started[uid] && installation.DeletionTimestamp == nil && (waiting == nil || installation.CreationTimestamp.Before(&waiting.CreationTimestamp)) {
				waiting = installation
			}
			continue
		}
		// One the Installation controller refused has no operation, and no
		// fence: it counts when it ended after the current install. One
		// whose operation is gone counts the same way.
		ended := installation.Status.CompletedAt
		if operated[uid] || installation.Status.Phase != "Failed" || ended == nil || succeeded != nil && !ended.After(currentEnd) {
			continue
		}
		outcome := installation.Status.Outcome
		attempts = append(attempts, osAttempt{installation: installation, endedAt: ended.Time,
			changed: outcome == nil || outcome.DiskEffect != string(ops.DiskNothingSent) && outcome.DiskEffect != string(ops.DiskUnchanged)})
	}
	unknown := slices.ContainsFunc(attempts, func(attempt osAttempt) bool { return attempt.changed })
	status.LastFailure = lastFailure(attempts)
	if unknown {
		status.Current = nil
	}
	switch {
	case running != nil:
		status.State = fleetv1.OSInstalling
		installation := mine[running.Labels[ops.LabelInstallationUID]]
		if replaces(installation, succeeded != nil) {
			status.State = fleetv1.OSReinstalling
		}
		name := running.Annotations[ops.AnnotationInstallationName]
		if installation != nil {
			name = installation.Name
		}
		if name != "" {
			status.Attempt = &fleetv1.OperatingSystemInstall{InstallationRef: fleetv1.LocalReference{Name: name}, Image: osImage(allocation.ResolvedImage(running))}
		}
	case waiting != nil:
		status.State = fleetv1.OSWaiting
		image, err := p.waitingImage(ctx, waiting)
		if err != nil {
			return nil, false, err
		}
		status.Attempt = &fleetv1.OperatingSystemInstall{InstallationRef: fleetv1.LocalReference{Name: waiting.Name}, Image: image}
	case unknown:
		status.State = fleetv1.OSUnknown
	case succeeded != nil:
		status.State = fleetv1.OSInstalled
	case held.Spec.Adopted():
		status.State = fleetv1.OSExistingSystem
	default:
		status.State = fleetv1.OSNotInstalled
	}
	return status, true, nil
}

// nameless reports whether nothing can name the Installation of a succeeded
// operation any more: the operation was made before names were recorded, and
// the Installation is gone. It reads past the cache, because a cache that has
// not caught up must not hide an Installation that still gives the name.
func (p OSProjector) nameless(ctx context.Context, namespace string, succeeded *ops.DeviceInstallation) (bool, error) {
	if succeeded.Annotations[ops.AnnotationInstallationName] != "" {
		return false, nil
	}
	reader := p.Live
	if reader == nil {
		reader = p.Client
	}
	var list fleetv1.InstallationList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return false, err
	}
	return !slices.ContainsFunc(list.Items, func(installation fleetv1.Installation) bool {
		return string(installation.UID) == succeeded.Labels[ops.LabelInstallationUID]
	}), nil
}

// recovering reports whether a recovery holds the allocation's server, which
// it takes just before it marks the allocation.
func (p OSProjector) recovering(ctx context.Context, held *fleetv1.MachineAllocation) (bool, error) {
	state := &ops.DeviceCustody{}
	if err := p.Provider.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: held.Spec.DeviceRef.Name}, state); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	holder := state.Spec.Holder
	return holder.Recovery != nil && holder.AllocationRef != nil && holder.AllocationRef.Name == held.Name, nil
}

// waitingImage is the image of an install not yet admitted: its resolved
// image when it had an operation, else the customer's MachineImage it names,
// with the labels the catalog gives it.
func (p OSProjector) waitingImage(ctx context.Context, installation *fleetv1.Installation) (*fleetv1.OperatingSystemImage, error) {
	if resolved := installation.Status.ResolvedImage; resolved != nil {
		return osImage(resolved), nil
	}
	image := &fleetv1.OperatingSystemImage{Name: installation.Spec.ImageRef.Name}
	var found fleetv1.MachineImage
	if err := p.Client.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: installation.Spec.ImageRef.Name}, &found); err != nil {
		return image, client.IgnoreNotFound(err)
	}
	if resolved := found.Status.Resolved; resolved != nil {
		image.DisplayName, image.BuildDate = resolved.DisplayName, resolved.BuildDate
	}
	return image, nil
}

// replaces reports whether an install replaces what is on the disk: an
// installation or a workload. Without the Installation, a current install
// says it does.
func replaces(installation *fleetv1.Installation, current bool) bool {
	if installation == nil {
		return current
	}
	kind := installation.Spec.ExpectedPredecessor.Type
	return kind == "Installation" || kind == fleetv1.PredecessorExistingWorkload
}

// lastFailure is the newest attempt that ended without success and was not
// cancelled. An attempt whose Installation is gone has no name to show.
func lastFailure(attempts []osAttempt) *fleetv1.OperatingSystemFailure {
	var newest *osAttempt
	for index := range attempts {
		attempt := &attempts[index]
		outcome := attempt.installation
		if outcome == nil || outcome.Status.Outcome == nil || outcome.Status.Outcome.Result == fleetv1.InstallResultCancelled || outcome.Status.Outcome.Result == fleetv1.InstallResultInstalled {
			continue
		}
		if newest == nil || attempt.endedAt.After(newest.endedAt) {
			newest = attempt
		}
	}
	if newest == nil {
		return nil
	}
	installation := newest.installation
	failure := &fleetv1.OperatingSystemFailure{InstallationRef: fleetv1.LocalReference{Name: installation.Name}, Outcome: installation.Status.Outcome.Result}
	if newest.operation != nil {
		failure.Image = osImage(allocation.ResolvedImage(newest.operation))
	} else if resolved := installation.Status.ResolvedImage; resolved != nil {
		failure.Image = osImage(resolved)
	} else {
		failure.Image = &fleetv1.OperatingSystemImage{Name: installation.Spec.ImageRef.Name}
	}
	ended := metav1.NewTime(newest.endedAt)
	failure.EndedAt = osTime(&ended)
	return failure
}

// diskMayHaveChanged reports whether an ended operation may have changed the
// disk. One with no outcome may have.
func diskMayHaveChanged(outcome *ops.Outcome) bool {
	return outcome == nil || outcome.DiskEffect != ops.DiskNothingSent && outcome.DiskEffect != ops.DiskUnchanged
}

func admittedOperation(status ops.OperationStatus) bool {
	switch status.Phase {
	case ops.PhaseAdmitted, ops.PhaseDispatched, ops.PhaseVerifying:
		return true
	}
	return status.AdmittedAt != nil || status.Admission != nil
}

// osFence is the fence custody admitted an operation at, which orders the
// installs as they ran, whatever order they were created or reported in.
func osFence(operation *ops.DeviceInstallation) int64 {
	fence := operation.Status.Fence
	if admission := operation.Status.Admission; admission != nil && admission.Fence > fence {
		fence = admission.Fence
	}
	return fence
}

func osImage(resolved *fleetv1.ResolvedImage) *fleetv1.OperatingSystemImage {
	if resolved == nil {
		return nil
	}
	return &fleetv1.OperatingSystemImage{Name: resolved.Name, DisplayName: resolved.DisplayName, BuildDate: resolved.BuildDate}
}

// osTime is a time in whole seconds.
func osTime(at *metav1.Time) *metav1.Time {
	if at == nil || at.IsZero() {
		return nil
	}
	whole := metav1.NewTime(at.UTC().Truncate(time.Second))
	return &whole
}
