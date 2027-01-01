package allocation

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// ReleaseErase is what a releasing Machine shows of the erase of its disks:
// the customer step and each drive's erase, read from the release wipe at the
// fence custody names. It is progress, never proof. Only a succeeded wipe
// whose Cleaning gate custody closed marks the drives erased.
type ReleaseErase struct {
	// Keep leaves what the Machine shows as it is, because nothing read
	// changes it: the wipe cannot be found, or custody has ended the fence
	// the wipe's status still describes and its result is not copied yet.
	Keep bool
	// Step is the customer step, or empty when the wipe reported none at the
	// fence custody names.
	Step string
	// Drives is each planned drive's erase, by manifest name. A drive that
	// is not in it shows none.
	Drives map[string]fleetv1.DriveErase
	// Erased marks every planned drive Erased: the wipe succeeded and custody
	// closed the Cleaning gate on its evidence. Each drive keeps the times
	// the Machine shows, and one with no erased time takes FinishedAt.
	Erased     bool
	Planned    []string
	FinishedAt *metav1.Time
}

// ReleaseErase reads how the erase of the allocation's server stands. A
// release that has made no wipe erases nothing, so it shows none.
func (a *Allocator) ReleaseErase(ctx context.Context, allocation *fleetv1.MachineAllocation) (ReleaseErase, error) {
	current := allocation.Status.Wipe
	if current == nil {
		return ReleaseErase{}, nil
	}
	wipe := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: current.Name}, wipe); apierrors.IsNotFound(err) {
		// The release creates it again, or a deleted one wakes no one: the
		// Machine says what it said.
		return ReleaseErase{Keep: true}, nil
	} else if err != nil {
		return ReleaseErase{}, err
	}
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, state); apierrors.IsNotFound(err) {
		// Without custody nothing shows which fence counts or that the
		// Cleaning gate closed, so the Machine says what it said.
		return ReleaseErase{Keep: true}, nil
	} else if err != nil {
		return ReleaseErase{}, err
	}
	holder := state.Spec.Holder
	ours := holder.AllocationRef != nil && holder.AllocationRef.Name == allocation.Name && (holder.Type == ops.HolderAllocation || holder.Type == ops.HolderRelease)
	// The Cleaning gate is closed while the release holds the Device without
	// it, and once custody returned the Device after every gate closed.
	// A release that ended without its custody closed no gate.
	stop := apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionCleaning)
	stopped := stop != nil && stop.Status == metav1.ConditionFalse
	cleaned := (ours && holder.Type == ops.HolderRelease && !slices.Contains(holder.OpenGates, ops.GateCleaning)) ||
		(!ours && !(stopped && stop.Reason == custody.ReasonCustodyLost) && (allocation.Status.Phase == fleetv1.AllocationReleasing || allocation.Status.Phase == fleetv1.AllocationReleased))
	var active *ops.ActiveOperation
	if named := state.Spec.ActiveOperation; named != nil && named.Kind == "DeviceWipe" && named.Name == wipe.Name {
		active = named
	}
	return EraseOf(wipe, active, cleaned, stopped), nil
}

// EraseOf is what a Machine shows of one release wipe. active is custody's
// active operation when it names the wipe, cleaned says custody closed the
// Cleaning gate, and stopped that the release recorded why it cannot go on.
func EraseOf(wipe *ops.DeviceWipe, active *ops.ActiveOperation, cleaned, stopped bool) ReleaseErase {
	status := wipe.Status
	planned := make([]string, 0, len(wipe.Spec.Drives))
	for _, drive := range wipe.Spec.Drives {
		planned = append(planned, drive.Name)
	}
	switch {
	case status.Phase == ops.PhaseSucceeded && cleaned:
		return ReleaseErase{Erased: true, Planned: planned, FinishedAt: status.FinishedAt}
	case status.Phase == ops.PhaseSucceeded && stopped:
		// The release did not accept the wipe's evidence: no drive is shown
		// erased.
		return ReleaseErase{}
	case status.Phase == ops.PhaseSucceeded:
		// The release checks the result next; until then the drives show
		// what they last showed.
		return ReleaseErase{Keep: true}
	case status.Phase.Ended():
		// No wipe result names the drive whose erase failed, so a failed or
		// cancelled wipe shows no drive's erase.
		return ReleaseErase{}
	}
	pending := ReleaseErase{Drives: map[string]fleetv1.DriveErase{}}
	for _, name := range planned {
		pending.Drives[name] = fleetv1.DriveErase{State: fleetv1.DriveErasePending}
	}
	switch {
	case status.Fence != 0 && active == nil:
		// Custody no longer runs the fence the status describes, and its
		// result is not copied yet.
		return ReleaseErase{Keep: true}
	case active != nil && status.Fence != active.Fence, status.Progress == nil:
		// A new fence starts without the last one's drives, and shows them
		// Pending until its first report.
		return pending
	}
	view := ReleaseErase{Step: eraseStep(status.Progress.Step, status.Progress.StepStartedAt, status.Steps), Drives: pending.Drives}
	for _, drive := range status.Progress.Drives {
		if _, ok := view.Drives[drive.Name]; ok {
			view.Drives[drive.Name] = driveErase(drive)
		}
	}
	return view
}

// driveErase is the Machine's view of one drive's progress.
func driveErase(drive ops.DriveProgress) fleetv1.DriveErase {
	switch drive.State {
	case ops.DriveErasing:
		erase := fleetv1.DriveErase{State: fleetv1.DriveErasing, StartedAt: drive.StartedAt}
		// A drive the BMC erases reports no percentage.
		if drive.ErasedPercent > 0 {
			percent := min(drive.ErasedPercent, 100)
			erase.Percent = &percent
		}
		return erase
	case ops.DriveVerifying:
		return fleetv1.DriveErase{State: fleetv1.DriveErasing, StartedAt: drive.StartedAt}
	case ops.DriveComplete:
		return fleetv1.DriveErase{State: fleetv1.DriveErased, StartedAt: drive.StartedAt, ErasedAt: drive.CompletedAt}
	}
	return fleetv1.DriveErase{State: fleetv1.DriveErasePending}
}

// customerSteps maps each wipe step to the step a customer reads. Resuming
// and Undoing are resolved from the steps before them.
var customerSteps = map[string]string{
	ops.StepPoweringOff:       fleetv1.EraseStepPreparing,
	ops.StepArmingBoot:        fleetv1.EraseStepPreparing,
	ops.StepPoweringOn:        fleetv1.EraseStepPreparing,
	ops.StepAwaitingInstaller: fleetv1.EraseStepStartingEraser,
	ops.StepInstallerRunning:  fleetv1.EraseStepStartingEraser,
	ops.StepBMCErasing:        fleetv1.EraseStepErasing,
	ops.StepErasing:           fleetv1.EraseStepErasing,
	ops.StepVerifying:         fleetv1.EraseStepVerifying,
	ops.StepCheckingEvidence:  fleetv1.EraseStepVerifying,
}

// eraseStep is the customer step of the wipe's current step. A resumed run
// stays in the customer step it resumed, and an undo shows under the step
// that failed: both read the latest earlier step in the kept record. A run
// resumed before any other step is Preparing.
func eraseStep(step string, started metav1.Time, record []ops.OperationStep) string {
	if customer, ok := customerSteps[step]; ok {
		return customer
	}
	if step != ops.StepResuming && step != ops.StepUndoing {
		return ""
	}
	customer, latest := fleetv1.EraseStepPreparing, metav1.Time{}
	for _, entry := range record {
		mapped, ok := customerSteps[entry.Step]
		if !ok || entry.StartedAt.After(started.Time) || entry.StartedAt.Before(&latest) {
			continue
		}
		customer, latest = mapped, entry.StartedAt
	}
	return customer
}

// Apply writes the erase into a deleted Machine's status and reports whether
// it changed. Only drives the Machine already lists are touched; their other
// fields belong to the drive summary.
func (e ReleaseErase) Apply(status *fleetv1.MachineStatus) bool {
	if e.Keep {
		return false
	}
	// Each erase is replaced, never changed in place, so a shallow copy
	// keeps what the status held.
	release := status.Release
	var drives []fleetv1.MachineDrive
	if status.Storage != nil {
		drives = slices.Clone(status.Storage.Drives)
	}
	status.Release = nil
	if e.Step != "" {
		status.Release = &fleetv1.MachineReleaseStatus{Erase: &fleetv1.MachineReleaseErase{Step: e.Step}}
	}
	if status.Storage != nil {
		for index := range status.Storage.Drives {
			drive := &status.Storage.Drives[index]
			switch erase, ok := e.Drives[drive.Name]; {
			case e.Erased && slices.Contains(e.Planned, drive.Name):
				erased := fleetv1.DriveErase{State: fleetv1.DriveErased, ErasedAt: e.FinishedAt}
				if drive.Erase != nil {
					erased.StartedAt = drive.Erase.StartedAt
					if drive.Erase.ErasedAt != nil {
						erased.ErasedAt = drive.Erase.ErasedAt
					}
				}
				drive.Erase = &erased
			case ok:
				drive.Erase = &erase
			default:
				drive.Erase = nil
			}
		}
	}
	var after []fleetv1.MachineDrive
	if status.Storage != nil {
		after = status.Storage.Drives
	}
	return !equality.Semantic.DeepEqual(release, status.Release) || !equality.Semantic.DeepEqual(drives, after)
}
