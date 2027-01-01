package allocation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
)

// maxWipeSteps bounds the wipes one release creates after wipes that ended
// Failed. A wipe refused because discovery changed between planning and
// admission (PlanMismatch) does not count toward it, but every release
// stops at maxPlanSteps steps in all.
const (
	maxWipeSteps = 3
	maxPlanSteps = 16
)

// ConditionCleaning is the MachineAllocation condition the release sets False
// while it cannot go on, with the reason.
const ConditionCleaning = custody.ConditionCleaning

// ErrWipeFailed means the release created its last wipe step and it failed.
// The Cleaning gate stays open, and the Device stays in Release.
var ErrWipeFailed = errors.New("every wipe step of the release failed")

// ErrCleaningBlocked means a drive cannot be cleaned now: discovery does not
// report a pinned drive, or reports one no method covers. For the
// allocator's CleaningGrace no wipe is created, so a brief gap in discovery
// spends no wipe step; after it the wipe is created and admission fails it,
// so the Cleaning gate stays open.
var ErrCleaningBlocked = errors.New("a drive cannot be cleaned")

// DefaultCleaningGrace is how long release waits for a drive it cannot clean
// to reappear before it creates a wipe that will fail.
const DefaultCleaningGrace = custody.DefaultCleaningGrace

// Release advances the release of an allocation by one step and reports
// whether it is Released. Callers repeat it while the custody coordinator
// runs. The holder moves to Release, the release controller closes each
// gate with evidence, the coordinator returns the Device to None, and only
// then is the allocation Released.
func (a *Allocator) Release(ctx context.Context, allocation *fleetv1.MachineAllocation, machine Machine) (bool, error) {
	if allocation.Status.Phase == fleetv1.AllocationReleased {
		return true, nil
	}
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, state); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	holder := state.Spec.Holder
	ours := holder.AllocationRef != nil && holder.AllocationRef.Name == allocation.Name && (holder.Type == ops.HolderAllocation || holder.Type == ops.HolderRelease)
	// An allocation-only allocation pins no boot interface, so no wipe can
	// clean its server. Its release is refused before anything changes
	// unless nothing ran under it; the allocation then stays Active, and its
	// Cleaning condition says why. An
	// adopted allocation never takes this path: its server ran a workload
	// Fleet did not install, so its release always wipes.
	if ours && allocation.Spec.AllocationOnly && !allocation.Spec.Adopted() && holder.Type == ops.HolderAllocation {
		if _, err := a.untouched(ctx, state, allocation); err != nil {
			return false, a.unproven(ctx, allocation, err)
		}
	}
	if !ours {
		lost := false
		switch {
		case allocation.Status.Phase != fleetv1.AllocationActive && allocation.Status.Phase != fleetv1.AllocationReleasing:
			// The allocation never held the Device: nothing ran under it.
			// It is deleted instead of Released when custody shows that: a
			// Released allocation is a record that the server was used.
			if allocation.Spec.Adopted() || a.neverClaimed(ctx, state, allocation) {
				if err := a.releaseQuota(ctx, allocation, machine); err != nil {
					return false, err
				}
				if gone, err := a.releaseBootAddresses(ctx, allocation, true); err != nil || !gone {
					return false, err
				}
				if holds, err := a.beforeEnd(ctx, allocation); err != nil || holds {
					return false, err
				}
				uid, version := allocation.UID, allocation.ResourceVersion
				if err := a.Provider.Delete(ctx, allocation, client.Preconditions{UID: &uid, ResourceVersion: &version}); apierrors.IsConflict(err) {
					return false, nil
				} else if err != nil && !apierrors.IsNotFound(err) {
					return false, err
				}
				return a.released(ctx, allocation)
			}
		case allocation.Status.Phase == fleetv1.AllocationReleasing:
			// Custody returned the Device after every gate closed, unless it
			// was lost. The release then waits for the coordinator to create it
			// again, or ends because there is no Device to hold.
			standing, err := a.standingWithoutCustody(ctx, state, allocation)
			if err != nil {
				return false, err
			}
			if standing == custodyAwaited {
				log.FromContext(ctx).Info("the release waits for the coordinator to create custody again", "allocation", allocation.Name, "device", allocation.Spec.DeviceRef.Name)
				return false, nil
			}
			if standing == deviceGone {
				cleaned, err := a.wiped(ctx, allocation)
				if err != nil {
					return false, err
				}
				lost = !cleaned
			}
		default:
			// Custody no longer names an Active allocation, so nothing
			// shows its server was cleaned. The release reports it, and ends
			// only when there is no Device that custody could name again.
			standing, err := a.standingWithoutCustody(ctx, state, allocation)
			if err != nil {
				return false, err
			}
			if standing == deviceGone {
				lost = true
				break
			}
			return false, a.stopped(ctx, allocation, custody.ReasonCustodyLost, "custody no longer names the allocation, so nothing shows that its server was cleaned", ErrCustodyLost)
		}
		if lost {
			// Nothing will close the gates now, so the release does what they
			// stand for and records that nothing shows the server cleaned.
			if err := a.stopped(ctx, allocation, custody.ReasonCustodyLost, releaseLostCustody, ErrCustodyLost); !ReleaseStopped(err) {
				return false, err
			}
			if err := a.setPhase(ctx, allocation, fleetv1.AllocationReleasing); err != nil {
				return false, err
			}
			if gone, err := a.releaseNetwork(ctx, allocation); err != nil || !gone {
				return false, err
			}
		}
		if err := a.releaseQuota(ctx, allocation, machine); err != nil {
			return false, err
		}
		if gone, err := a.releaseBootAddresses(ctx, allocation, true); err != nil || !gone {
			return false, err
		}
		if holds, err := a.beforeEnd(ctx, allocation); err != nil || holds {
			return false, err
		}
		if !lost {
			apiMeta.RemoveStatusCondition(&allocation.Status.Conditions, ConditionCleaning)
		}
		if err := a.setPhase(ctx, allocation, fleetv1.AllocationReleased); err != nil {
			return false, err
		}
		return a.released(ctx, allocation)
	}
	if _, err := a.releaseBootAddresses(ctx, allocation, false); err != nil {
		return false, err
	}
	if err := a.resumed(ctx, allocation, custody.ReasonCustodyLost, custody.ReasonReleaseUnproven); err != nil {
		return false, err
	}
	if err := a.setPhase(ctx, allocation, fleetv1.AllocationReleasing); err != nil {
		return false, err
	}
	if holder.Type == ops.HolderAllocation {
		return false, a.Custody.BeginRelease(ctx, state.Name, allocation.Name)
	}
	// No mode provisions access for a Machine, so that gate has nothing to
	// release.
	if slices.Contains(holder.OpenGates, ops.GateAccess) {
		return false, a.Custody.CloseGate(ctx, state.Name, allocation.Name, ops.GateAccess)
	}
	// The network owner keeps each interface claim until it detached the
	// port and returned or retained the addresses, so absence closes both
	// gates.
	if slices.Contains(holder.OpenGates, ops.GateNetwork) || slices.Contains(holder.OpenGates, ops.GateAddress) {
		gone, err := a.releaseNetwork(ctx, allocation)
		if err != nil || !gone {
			return false, err
		}
		for _, gate := range []ops.ReleaseGate{ops.GateNetwork, ops.GateAddress} {
			if slices.Contains(holder.OpenGates, gate) {
				return false, a.Custody.CloseGate(ctx, state.Name, allocation.Name, gate)
			}
		}
	}
	if slices.Contains(holder.OpenGates, ops.GateOperations) {
		running, err := a.installing(ctx, state, allocation)
		if err != nil || running {
			return false, err
		}
		return false, a.Custody.CloseGate(ctx, state.Name, allocation.Name, ops.GateOperations)
	}
	if slices.Contains(holder.OpenGates, ops.GateCleaning) {
		// A DeviceReleaseRecovery holds the release: its own wipes clean
		// the server, and only it closes the gate. The release's stop is
		// resolved by that, so it no longer says the release stopped.
		if holder.Recovery != nil {
			return false, a.resumed(ctx, allocation, custody.ReasonWipeFailed, custody.ReasonWipeUnproven)
		}
		cleaned, err := a.clean(ctx, state, allocation)
		if err != nil || !cleaned {
			return false, err
		}
		return false, a.Custody.CloseGate(ctx, state.Name, allocation.Name, ops.GateCleaning)
	}
	if slices.Contains(holder.OpenGates, ops.GateQuota) {
		if err := a.releaseQuota(ctx, allocation, machine); err != nil {
			return false, err
		}
		return false, a.Custody.CloseGate(ctx, state.Name, allocation.Name, ops.GateQuota)
	}
	return false, nil
}

const releaseLostCustody = "Fleet lost its custody record and the Device is gone, so nothing shows that the server was cleaned"

// custodyStanding is what it means that custody does not name an allocation.
type custodyStanding int

const (
	// custodyReturned: custody of the allocation's own Device exists.
	custodyReturned custodyStanding = iota
	// custodyAwaited: custody is missing and the Device exists, so the
	// coordinator creates custody again, held for the allocation.
	custodyAwaited
	// deviceGone: the Device is gone, or recorded again, and no custody for the
	// allocation can come back.
	deviceGone
)

// standingWithoutCustody reads the Device to tell why custody, as state was
// read, does not name the allocation. Reads go to the API server, so a Device
// that is not found is gone.
func (a *Allocator) standingWithoutCustody(ctx context.Context, state *ops.DeviceCustody, allocation *fleetv1.MachineAllocation) (custodyStanding, error) {
	incarnation := allocation.Labels[fleetv1.LabelDeviceUID]
	if state.UID != "" && (incarnation == "" || state.Labels[ops.LabelDeviceUID] == incarnation) {
		return custodyReturned, nil
	}
	device := &inventory.Device{}
	err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, device)
	switch {
	case apierrors.IsNotFound(err):
		return deviceGone, nil
	case err != nil:
		return custodyReturned, err
	case incarnation != "" && string(device.UID) != incarnation:
		return deviceGone, nil
	case state.UID == "":
		return custodyAwaited, nil
	}
	return custodyReturned, nil
}

// wiped reports whether the allocation's release wipe succeeded and shows its
// server clean.
func (a *Allocator) wiped(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	if allocation.Status.Wipe == nil {
		return false, nil
	}
	wipe := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Status.Wipe.Name}, wipe); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return wipe.Status.Phase == ops.PhaseSucceeded && a.wipeUnproven(allocation, wipe) == nil, nil
}

// wipeUnproven is why the evidence of a succeeded release wipe does not show
// that the allocation's server is clean, or nil.
func (a *Allocator) wipeUnproven(allocation *fleetv1.MachineAllocation, wipe *ops.DeviceWipe) error {
	if allocation.Spec.HTTPSInstall == nil && !(a.PhysicalHTTPS && allocation.Spec.Adopted()) {
		return nil
	}
	return custody.PhysicalWipeProven(wipe, wipe.Status.Evidence)
}

// beforeEnd reads custody just before a release ends and reports whether the
// allocation holds the Device after all, because a claim made from an earlier
// read of the allocation landed since the release began. The release then goes
// on as one that holds the Device.
func (a *Allocator) beforeEnd(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, state); client.IgnoreNotFound(err) != nil {
		return false, err
	}
	holder := state.Spec.Holder.AllocationRef
	return holder != nil && holder.Name == allocation.Name, nil
}

// released ends a release whose allocation is now Released or deleted, and
// reports that it is done. A claim can still have landed between beforeEnd's
// read and the change, so a claim that holds the Device for this allocation is
// undone. With no such claim there is nothing to undo. It returns an error
// only for a claim that custody cannot show to be safe to undo, and the
// Device then stays held; the Reclaimer tries the undo again whenever custody
// or the allocation changes.
func (a *Allocator) released(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	if err := a.Custody.Unclaim(ctx, allocation.Spec.DeviceRef.Name, allocation.Name); err != nil {
		return false, err
	}
	return true, nil
}

// releaseBootAddresses releases the boot addresses, then detaches the boot
// NICs, of the allocation's ended operations, each with its requester's
// client and through the source of its claim's kind, and reports whether
// none remain of any kind. An operation's claims count as gone only once
// both are verified. The operations come from the claims that remain and
// from the allocation's record of the claims it made, so a release is
// verified again after its claim, or its operation, is gone; a record is
// removed only once its release is verified. An operation that has not
// ended keeps its claim, and so does one not yet created. With all, it
// deletes every claim: the Device left the allocation, so no operation of
// it can still be created. When custody was lost, nothing shows that the
// operations are over, so a claim then stays until its operation's deadline.
func (a *Allocator) releaseBootAddresses(ctx context.Context, allocation *fleetv1.MachineAllocation, all bool) (bool, error) {
	return a.releaseClaims(ctx, allocationRecord{a, allocation}, all, slices.Concat(a.installRequesters(), a.wipeRequesters()))
}

// claimRequester is one requester's source of boot claims for one operation
// kind, with the requester's own client.
type claimRequester struct {
	claimer  bootaddress.Source
	implicit bool
	api      client.Client
	kind     string
	new      func() ops.Operation
}

func (a *Allocator) installRequesters() []claimRequester {
	var pairs []claimRequester
	for _, known := range a.releaseSources(a.Provider, "DeviceInstallation") {
		pairs = append(pairs, claimRequester{known.source, known.implicit, a.Provider, "DeviceInstallation", func() ops.Operation { return &ops.DeviceInstallation{} }})
	}
	return pairs
}

func (a *Allocator) wipeRequesters() []claimRequester {
	var pairs []claimRequester
	for _, known := range a.releaseSources(a.Releaser, "DeviceWipe") {
		pairs = append(pairs, claimRequester{known.source, known.implicit, a.Releaser, "DeviceWipe", func() ops.Operation { return &ops.DeviceWipe{} }})
	}
	return pairs
}

// releaseClaims is releaseBootAddresses for the claims kept in one record and
// made by the given requesters. Only the operations the record owns are
// released through it.
func (a *Allocator) releaseClaims(ctx context.Context, record claimRecord, all bool, pairs []claimRequester) (bool, error) {
	none := true
	var verified []fleetv1.BootClaimRecord
	for _, pair := range pairs {
		operations, err := pair.claimer.Operations(ctx, record.owner())
		if pair.implicit && absentAPI(err) {
			// No IPAM API, so no IPAM claim to release.
			continue
		}
		if err != nil {
			return false, err
		}
		operations = slices.DeleteFunc(operations, func(name string) bool { return !record.owns(pair.kind, name) })
		surviving := slices.Clone(operations)
		for _, name := range recordedBootClaims(record.records(), pair.kind, pair.claimer.ClaimKind()) {
			if !slices.Contains(operations, name) {
				operations = append(operations, name)
			}
		}
		for _, name := range operations {
			recordOnly := false
			if all {
				if serves, err := a.mayStillServe(ctx, pair, record.device(), name); err != nil {
					return false, err
				} else if serves {
					none = false
					continue
				}
			} else {
				operation := pair.new()
				err := pair.api.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: name}, operation)
				switch {
				case apierrors.IsNotFound(err) && slices.Contains(surviving, name):
					// A claim whose operation does not exist yet stays: its
					// requester may still create the operation.
					none = false
					continue
				case apierrors.IsNotFound(err):
					// A record with neither a claim nor an operation, such as
					// one whose attach failed before any claim was made, is
					// verified now and cleared once verified. Its requester
					// may be creating the claim, so this only reads.
					recordOnly = true
				case err != nil:
					return false, err
				default:
					if !operation.OperationStatus().Phase.Ended() {
						none = false
						continue
					}
					unwithdrawn, err := a.unwithdrawn(ctx, record.device(), operation)
					if err != nil {
						return false, err
					}
					if unwithdrawn {
						none = false
						continue
					}
				}
			}
			claimKind := pair.claimer.ClaimKind()
			record := fleetv1.BootClaimRecord{OperationKind: pair.kind, Operation: name,
				Claim: fleetv1.TypedReference{APIGroup: claimKind.Group, Kind: claimKind.Kind, Name: bootaddress.ClaimName(name)}}
			if recordOnly {
				lingering, ok := pair.claimer.(bootaddress.Lingering)
				if !ok {
					none = false
					continue
				}
				released, err := lingering.Released(ctx, name)
				if err != nil {
					return false, err
				}
				if !released {
					none = false
					continue
				}
				verified = append(verified, record)
				continue
			}
			released, err := pair.claimer.Release(ctx, name)
			if err != nil {
				return false, err
			}
			if !released {
				none = false
				continue
			}
			detached, err := pair.claimer.Detach(ctx, name)
			if err != nil {
				return false, err
			}
			none = none && detached
			if detached {
				verified = append(verified, record)
			}
		}
	}
	if kept := slices.DeleteFunc(slices.Clone(record.records()), func(entry fleetv1.BootClaimRecord) bool {
		return slices.Contains(verified, entry)
	}); len(kept) != len(record.records()) {
		if err := record.save(ctx, kept); err != nil {
			return false, err
		}
	}
	return none, nil
}

// unwithdrawn reports an ended operation whose boot reservation may still
// be served: it failed without proof that nothing ran, and no later
// operation on the Device has succeeded since. A success proves every
// earlier reservation for the Device withdrawn. Until then the operation
// keeps its boot address and boot NIC claims, so no DHCP instance serves an
// address that was handed to someone else. Missing custody shows no success, so
// the claims then stay until the operation's own deadline.
func (a *Allocator) unwithdrawn(ctx context.Context, device string, operation ops.Operation) (bool, error) {
	status := operation.OperationStatus()
	if !custody.Unproven(*status) {
		return false, nil
	}
	state := &ops.DeviceCustody{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: device}, state); apierrors.IsNotFound(err) {
		return a.beforeDeadline(*status), nil
	} else if err != nil {
		return false, err
	}
	last := state.Spec.LastResult
	return last == nil || last.Phase != ops.PhaseSucceeded || last.Fence <= status.Fence, nil
}

// beforeDeadline reports whether a site may still work on the operation, going
// by the deadline its admission recorded and the clock skew.
func (a *Allocator) beforeDeadline(status ops.OperationStatus) bool {
	return status.Deadline != nil && a.now().Before(status.Deadline.Add(a.Custody.SkewMargin()))
}

// mayStillServe reports an operation whose boot reservation may still be served
// although its allocation no longer holds the Device. Custody of the operation's
// own Device returned the Device only after the operation was over. When that
// custody is missing, or is for the Device as it was recorded again, an operation
// that has not ended, or that ended without proof, counts until its deadline.
func (a *Allocator) mayStillServe(ctx context.Context, pair claimRequester, device, name string) (bool, error) {
	operation := pair.new()
	if err := pair.api.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: name}, operation); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	status := operation.OperationStatus()
	if !status.Phase.Running() && !custody.Unproven(*status) || !a.beforeDeadline(*status) {
		return false, nil
	}
	state := &ops.DeviceCustody{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: device}, state); apierrors.IsNotFound(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return state.Labels[ops.LabelDeviceUID] != operation.GetLabels()[ops.LabelDeviceUID], nil
}

func (a *Allocator) releaseQuota(ctx context.Context, _ *fleetv1.MachineAllocation, machine Machine) error {
	if a.Quota == nil {
		return nil
	}
	return a.Quota.Release(ctx, machine)
}

// ReleaseMachine releases whatever a deleted Machine holds and reports
// whether nothing remains. A Machine deleted before its allocation existed,
// such as one still waiting for capacity, may hold a quota claim; it is
// released by the Machine's name for it.
func (a *Allocator) ReleaseMachine(ctx context.Context, machine Machine) (bool, error) {
	current, err := a.Get(ctx, machine)
	if err != nil {
		return false, err
	}
	if current == nil {
		return true, a.releaseQuota(ctx, nil, machine)
	}
	return a.Release(ctx, current, machine)
}

// stop is why a release cannot go on until something outside it changes, once
// that is recorded. It is never joined with another error, which would need a
// retry of its own.
type stop struct{ cause error }

func (s *stop) Error() string { return s.cause.Error() }
func (s *stop) Unwrap() error { return s.cause }

// ReleaseStopped reports whether err, exactly as Release, ReleaseMachine or
// Reclaim returned it, only repeats a stop that is already recorded. The caller
// then need not retry it as an error: it waits for a change of custody, the
// allocation or the Device, and asks again now and then for what it does not
// watch.
func ReleaseStopped(err error) bool {
	_, ok := err.(*stop)
	return ok
}

// stopped records why the release cannot go on, and returns cause as a
// recorded stop. A failed write is returned with cause instead, so the release
// is tried, and recorded, again.
func (a *Allocator) stopped(ctx context.Context, allocation *fleetv1.MachineAllocation, reason, message string, cause error) error {
	condition := metav1.Condition{Type: ConditionCleaning, Status: metav1.ConditionFalse, Reason: reason, Message: custody.BoundMessage(message), LastTransitionTime: metav1.NewTime(a.now())}
	if apiMeta.SetStatusCondition(&allocation.Status.Conditions, condition) {
		if err := a.Provider.Status().Update(ctx, allocation); err != nil {
			return errors.Join(cause, err)
		}
	}
	return &stop{cause}
}

// unproven records a refusal, ErrEffectsUnproven, as a stop. It returns any
// other error, or nil, as it is.
func (a *Allocator) unproven(ctx context.Context, allocation *fleetv1.MachineAllocation, err error) error {
	if !errors.Is(err, ErrEffectsUnproven) {
		return err
	}
	return a.stopped(ctx, allocation, custody.ReasonReleaseUnproven, err.Error(), err)
}

// resumed removes the Cleaning condition when it gives one of the reasons, or
// any reason when none is named.
func (a *Allocator) resumed(ctx context.Context, allocation *fleetv1.MachineAllocation, reasons ...string) error {
	current := apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionCleaning)
	if current == nil || (len(reasons) != 0 && !slices.Contains(reasons, current.Reason)) {
		return nil
	}
	apiMeta.RemoveStatusCondition(&allocation.Status.Conditions, ConditionCleaning)
	return a.Provider.Status().Update(ctx, allocation)
}

// ReleaseBlocked reports whether the allocation's release cannot go on, by
// custody.StandingOf. An error says that this is not known.
func (a *Allocator) ReleaseBlocked(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, state); client.IgnoreNotFound(err) != nil {
		return false, err
	}
	switch custody.StandingOf(state.Spec.Holder, allocation, a.cleaningGrace(), a.now()) {
	case custody.ReleaseHeldByRecovery:
		return a.recoveryFailed(ctx, state.Spec.Holder.Recovery.Name)
	case custody.ReleaseStopped:
		return true, nil
	}
	return false, nil
}

// recoveryFailed reports whether the DeviceReleaseRecovery failed or is gone.
func (a *Allocator) recoveryFailed(ctx context.Context, name string) (bool, error) {
	recovery := &ops.DeviceReleaseRecovery{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: name}, recovery); apierrors.IsNotFound(err) {
		recovery = nil
	} else if err != nil {
		return false, err
	}
	return custody.RecoveryBlocks(recovery), nil
}

// installing reports whether an installation of this allocation is active
// or has not ended. A pending one ends once admission refuses it, because
// installations are admitted only while the allocation holds the Device.
func (a *Allocator) installing(ctx context.Context, state *ops.DeviceCustody, allocation *fleetv1.MachineAllocation) (bool, error) {
	if active := state.Spec.ActiveOperation; active != nil && active.Kind == "DeviceInstallation" {
		return true, nil
	}
	var installations ops.DeviceInstallationList
	if err := a.Provider.List(ctx, &installations, client.InNamespace(a.Namespace)); err != nil {
		return false, err
	}
	for _, installation := range installations.Items {
		reference := installation.Spec.Authority.AllocationRef
		if reference != nil && reference.Name == allocation.Name && !installation.Status.Phase.Ended() {
			return true, nil
		}
	}
	return false, nil
}

// clean drives the release's wipes and reports whether one succeeded. After
// a wipe that ended Failed a new step follows, up to maxWipeSteps. Until a
// wipe succeeds the cleaning gate stays open, so the server is not reused.
func (a *Allocator) clean(ctx context.Context, state *ops.DeviceCustody, allocation *fleetv1.MachineAllocation) (bool, error) {
	// An adopted server holds a workload Fleet did not install, so it is
	// never "untouched": it is always wiped.
	if allocation.Spec.AllocationOnly && !allocation.Spec.Adopted() {
		// Nothing ran on the server, so there is nothing to clean and no
		// wipe is created.
		done, err := a.untouched(ctx, state, allocation)
		return done, a.unproven(ctx, allocation, err)
	}
	current := allocation.Status.Wipe
	if current == nil {
		return a.startWipe(ctx, allocation, fleetv1.WipeReference{Name: custody.WipeName(allocation.Name, 1), Step: 1})
	}
	wipe := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: current.Name}, wipe); apierrors.IsNotFound(err) {
		// The status was written but the create was lost.
		return a.startWipe(ctx, allocation, *current)
	} else if err != nil {
		return false, err
	}
	switch wipe.Status.Phase {
	case ops.PhaseSucceeded:
		if err := a.wipeUnproven(allocation, wipe); err != nil {
			return false, a.stopped(ctx, allocation, custody.ReasonWipeUnproven, fmt.Sprintf("wipe %s: %v", wipe.Name, err), fmt.Errorf("%w: %v", ErrWipeFailed, err))
		}
		return true, nil
	case ops.PhaseFailed, ops.PhaseCancelled:
		names := make([]string, 0, current.Step)
		for n := int32(1); n <= current.Step; n++ {
			names = append(names, custody.WipeName(allocation.Name, n))
		}
		failed, err := a.failedSteps(ctx, names)
		if err != nil {
			return false, err
		}
		if failed >= maxWipeSteps || current.Step >= maxPlanSteps {
			message := fmt.Sprintf("wipe %s, the last of %d, ended %s: %s", wipe.Name, current.Step, wipe.Status.Reason, wipe.Status.Message)
			if wipe.Status.Reason == custody.ReasonDriveUncovered {
				device := &inventory.Device{}
				if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, device); client.IgnoreNotFound(err) != nil {
					return false, err
				}
				if why := noErasePath(allocation, device); why != "" {
					message = why
				}
			}
			return false, a.stopped(ctx, allocation, custody.ReasonWipeFailed, message,
				fmt.Errorf("%w: %s: %s", ErrWipeFailed, wipe.Status.Reason, wipe.Status.Message))
		}
		step := current.Step + 1
		return a.startWipe(ctx, allocation, fleetv1.WipeReference{Name: custody.WipeName(allocation.Name, step), Step: step})
	}
	return false, nil
}

// noErasePath says which drive behind a RAID controller the allocation's pinned
// cleaning policy has no method for, and what staff can do, or nothing. A
// recovery plans its wipes from the same policy, unless custody's
// ReplacementPolicy lets it use the capacity's.
func noErasePath(allocation *fleetv1.MachineAllocation, device *inventory.Device) string {
	pin, storage := allocation.Spec.CleaningPolicy, cleaning.StorageOf(device)
	plan, err := cleaning.Plan(pin.Spec, allocation.Spec.Drives, storage, nil)
	if err != nil {
		return ""
	}
	why := noControllerMethod(plan, storage, pin)
	if why == "" {
		return ""
	}
	return why + ", so the release cannot erase it there. Keep the server out of use until the drive is in a bay that the host reaches directly, or its capacity names a cleaning policy that adds only a rule for such drives, then create a DeviceReleaseRecovery"
}

// noControllerMethod names the planned drive behind a RAID controller that the
// policy has no method for, or nothing.
func noControllerMethod(plan []ops.PlannedDrive, storage *inventory.ObservedStorage, policy ops.PinnedCleaningPolicy) string {
	drive := cleaning.NoControllerMethod(policy.Spec, plan, storage)
	if drive == nil {
		return ""
	}
	return fmt.Sprintf("cleaning policy %s has no method for drive %s (%s), which is behind a RAID controller", policy.Name, drive.Name, drive.SerialNumber)
}

// neverClaimed reports whether custody shows that the allocation never held
// its Device. A claim writes its mark with the holder, so custody that has no
// mark, is for the same Device incarnation and is no newer than the
// allocation was never claimed by it. Anything unread or unclear counts as a
// claim.
func (a *Allocator) neverClaimed(ctx context.Context, state *ops.DeviceCustody, allocation *fleetv1.MachineAllocation) bool {
	if state.UID == "" || state.Spec.Held != nil || state.Labels[ops.LabelDeviceUID] != allocation.Labels[fleetv1.LabelDeviceUID] || state.CreationTimestamp.After(allocation.CreationTimestamp.Time) {
		return false
	}
	_, err := a.untouched(ctx, state, allocation)
	return err == nil
}

// untouched reports whether nothing ran on an allocation-only allocation's
// server, so its release may close the Cleaning gate without a wipe. It
// returns ErrEffectsUnproven when the allocation records a boot claim, a
// wipe or an attached interface, or when any operation under its authority
// was admitted. It reports false, with no error, while such an operation
// has not ended or an operation is active on the Device.
func (a *Allocator) untouched(ctx context.Context, state *ops.DeviceCustody, allocation *fleetv1.MachineAllocation) (bool, error) {
	status := allocation.Status
	if len(status.BootClaims) != 0 || status.Wipe != nil || (status.Network != nil && len(status.Network.Interfaces) != 0) {
		return false, fmt.Errorf("%w: it records boot, cleaning or network state", ErrEffectsUnproven)
	}
	var installations ops.DeviceInstallationList
	var powers ops.DevicePowerOperationList
	var wipes ops.DeviceWipeList
	for _, list := range []struct {
		api   client.Client
		items client.ObjectList
	}{{a.Provider, &installations}, {a.Provider, &powers}, {a.Releaser, &wipes}} {
		// An unread list proves nothing: without it the release is refused.
		if list.api == nil {
			return false, errors.New("the allocator cannot read every operation kind, so it cannot show the server is untouched")
		}
		if err := list.api.List(ctx, list.items, client.InNamespace(a.Namespace)); err != nil {
			return false, err
		}
	}
	var operations []ops.Operation
	for index := range installations.Items {
		operations = append(operations, &installations.Items[index])
	}
	for index := range powers.Items {
		operations = append(operations, &powers.Items[index])
	}
	for index := range wipes.Items {
		operations = append(operations, &wipes.Items[index])
	}
	settled := state.Spec.ActiveOperation == nil
	for _, operation := range operations {
		reference := operation.Envelope().Authority.AllocationRef
		if reference == nil || reference.Name != allocation.Name {
			continue
		}
		status := operation.OperationStatus()
		if status.Admission != nil || status.Phase.Running() || status.Phase == ops.PhaseSucceeded {
			return false, fmt.Errorf("%w: operation %s", ErrEffectsUnproven, operation.GetName())
		}
		settled = settled && status.Phase.Ended()
	}
	return settled, nil
}

// startWipe creates the next wipe and reports whether cleaning is done
// without one: the plan covers no drive.
func (a *Allocator) startWipe(ctx context.Context, allocation *fleetv1.MachineAllocation, reference fleetv1.WipeReference) (bool, error) {
	err := a.wipe(ctx, allocation, reference)
	if errors.Is(err, errNothingToClean) {
		// An adopted or physical allocation pinned at least one drive, so a
		// plan that covers none proves nothing was wiped.
		if allocation.Spec.Adopted() || allocation.Spec.HTTPSInstall != nil {
			return false, a.stopped(ctx, allocation, custody.ReasonNoDriveToWipe, "the plan for the server covers no drive, so a wipe would prove nothing", fmt.Errorf("%w: the plan for the server covers no drive", ErrCleaningBlocked))
		}
		return true, nil
	}
	return false, err
}

// errNothingToClean means the plan covers no drive.
var errNothingToClean = errors.New("the plan covers no drive")

// failedSteps counts the named wipes that ended Failed or Cancelled for a
// reason other than PlanMismatch. A release names its wipes up to its current
// step; a recovery names the wipes it recorded, so it gets its own tries.
func (a *Allocator) failedSteps(ctx context.Context, names []string) (int, error) {
	failed := 0
	for _, name := range names {
		wipe := &ops.DeviceWipe{}
		if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: name}, wipe); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return 0, err
		}
		if (wipe.Status.Phase == ops.PhaseFailed || wipe.Status.Phase == ops.PhaseCancelled) && wipe.Status.Reason != custody.ReasonPlanMismatch {
			failed++
		}
	}
	return failed, nil
}

// wipe records the wipe in status, then creates it, so a crash between the
// two creates the same wipe again. Its plan comes from the shared planner:
// the allocation's pinned policy and manifest, and the drives discovery
// reports now. Until discovery reports the server's drives, no wipe is
// created.
func (a *Allocator) wipe(ctx context.Context, allocation *fleetv1.MachineAllocation, reference fleetv1.WipeReference) error {
	if allocation.Spec.AllocationOnly {
		return ErrAllocationOnly
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, device); err != nil {
		return err
	}
	// The allocation's device-uid label records the incarnation it holds;
	// a Device recreated under the same name is not that server.
	if string(device.UID) != allocation.Labels[fleetv1.LabelDeviceUID] {
		return a.stopped(ctx, allocation, custody.ReasonDeviceRecreated, "the Device was deleted and recorded again, so it is not shown to be the server the allocation held", fmt.Errorf("%w: the Device is another incarnation", ErrCustodyLost))
	}
	pin := allocation.Spec.CleaningPolicy
	storage := cleaning.StorageOf(device)
	plan, err := cleaning.Plan(pin.Spec, allocation.Spec.Drives, storage, nil)
	if err != nil {
		return fmt.Errorf("plan the wipe: %w", err)
	}
	if len(plan) == 0 {
		return errNothingToClean
	}
	// A wipe network-boots, the only method it has. Where the site offers
	// no network boot, or has not reported what it offers, nothing claims a
	// boot address and no wipe is made.
	offered, reason := a.offersNetworkBoot(ctx, allocation), ""
	if current := apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionCleaning); current != nil {
		reason = current.Reason
	}
	switch blocked := blockedReason(plan, storage, pin); {
	case errors.Is(offered, ErrNoWipeMethod):
		return a.stopped(ctx, allocation, custody.ReasonNoWipeMethod, "the site offers no network boot, the only method a wipe uses", offered)
	case offered != nil && reason == custody.ReasonNoWipeMethod:
		// What the site offers is not known to have changed.
		return offered
	case blocked != nil:
		// The grace runs on the allocator's clock from when the plan first
		// blocked.
		if reason != custody.ReasonDriveMissing && reason != custody.ReasonDriveUncovered {
			apiMeta.RemoveStatusCondition(&allocation.Status.Conditions, ConditionCleaning)
		}
		blocked.LastTransitionTime = metav1.NewTime(a.now())
		if changed := apiMeta.SetStatusCondition(&allocation.Status.Conditions, *blocked); changed {
			if err := a.Provider.Status().Update(ctx, allocation); err != nil {
				return err
			}
		}
		since := apiMeta.FindStatusCondition(allocation.Status.Conditions, ConditionCleaning).LastTransitionTime.Time
		if a.now().Sub(since) < a.cleaningGrace() {
			return fmt.Errorf("%w: %s", ErrCleaningBlocked, blocked.Message)
		}
		// The drive has stayed uncleanable past the grace: create the wipe,
		// and admission fails it.
	default:
		if err := a.resumed(ctx, allocation); err != nil {
			return err
		}
	}
	if offered != nil {
		return offered
	}
	if current := allocation.Status.Wipe; current == nil || *current != reference {
		allocation.Status.Wipe = &reference
		if err := a.Provider.Status().Update(ctx, allocation); err != nil {
			return err
		}
	}
	wipe := &ops.DeviceWipe{
		ObjectMeta: metav1.ObjectMeta{Name: reference.Name, Namespace: a.Namespace, Labels: operationLabels(allocation)},
		Spec: ops.DeviceWipeSpec{
			OperationEnvelope: a.envelope(allocation, a.ReleaseCreator),
			Step:              reference.Step,
			Policy:            pin.CleaningPolicyReference,
			Assurance:         pin.Spec.Assurance,
			Drives:            plan,
			BootInterface:     allocation.Spec.BootInterface,
		},
	}
	// An existing wipe keeps the boot address it was created with, which may
	// already be released.
	existing := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKeyFromObject(wipe), existing); err == nil {
		wipe.Spec.BootNetwork = existing.Spec.BootNetwork
		wipe.Spec.Drives = existing.Spec.Drives
		return matchExisting(wipe, existing)
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	network, err := a.bootNetwork(ctx, a.wipeClaims(), allocation, "DeviceWipe", reference.Name)
	if err != nil {
		return err
	}
	wipe.Spec.BootNetwork = network
	return a.createOnce(ctx, a.Releaser, wipe, &ops.DeviceWipe{})
}

// blockedReason is the Cleaning condition for a plan with a drive that
// cannot be cleaned, or nil. storage and policy are what the plan was made from.
func blockedReason(plan []ops.PlannedDrive, storage *inventory.ObservedStorage, policy ops.PinnedCleaningPolicy) *metav1.Condition {
	for _, d := range plan {
		reason := ""
		switch d.State {
		case ops.DriveMissing:
			reason = custody.ReasonDriveMissing
		case ops.DriveUncovered:
			reason = custody.ReasonDriveUncovered
		default:
			continue
		}
		message := fmt.Sprintf("drive %s (%s) cannot be cleaned", d.Name, d.SerialNumber)
		if why := noControllerMethod(plan, storage, policy); why != "" && reason == custody.ReasonDriveUncovered {
			message = why
		}
		return &metav1.Condition{Type: ConditionCleaning, Status: metav1.ConditionFalse, Reason: reason, Message: message}
	}
	return nil
}

func (a *Allocator) cleaningGrace() time.Duration {
	if a.CleaningGrace != nil {
		return *a.CleaningGrace
	}
	return DefaultCleaningGrace
}

func (a *Allocator) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// offersNetworkBoot reports ErrNoWipeMethod unless every site serving the
// allocation's Device offers network boot, and ErrDeliveryUnknown while a
// serving site has no current declaration.
func (a *Allocator) offersNetworkBoot(ctx context.Context, allocation *fleetv1.MachineAllocation) error {
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, device); err != nil {
		return err
	}
	return a.networkBootOffered(ctx, device)
}

// networkBootOffered is offersNetworkBoot for a Device already read.
func (a *Allocator) networkBootOffered(ctx context.Context, device *inventory.Device) error {
	offered, known, err := custody.Offered(ctx, a.Sites, device)
	switch {
	case err != nil:
		return err
	case !known:
		return ErrDeliveryUnknown
	case !custody.NetworkBootOffered(offered):
		return ErrNoWipeMethod
	}
	return nil
}
