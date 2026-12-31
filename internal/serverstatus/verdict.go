// Package serverstatus derives and writes ServerStatus, the read-only summary
// of one physical server. Derive is a pure function of the records it joins:
// the Device, its MachineCapacity and that capacity's Prepared, Healthy and
// Available conditions, the Device's custody, the MachineAllocations that name
// the server, and its reservation. It is the server-side port of the staff
// UI's former verdict code (capacityState, discoveryCause and deviceUsage,
// removed from ui/provider when the pages switched to this summary): the same
// conditions are read in the same order, so a server read the same here as
// on the Servers page, folded into the nine lifecycle stages. The staff UI
// now shows this summary as written.
//
// The verdict is advisory. The allocator, the coordinator and admission keep
// deciding from live inputs and never read a ServerStatus.
package serverstatus

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	api "go.datum.net/fleet/internal/api"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ProjectGroup is the API group of a Milo Project consumer.
const ProjectGroup = "resourcemanager.miloapis.com"

// PoolLabel is the label that puts capacity in a pool
// (internal/registration.PoolLabel).
const PoolLabel = "fleet.datumapis.com/capacity-pool"

// Reservation is the consumer a server is set aside for and the record that
// says so.
type Reservation struct {
	Consumer api.TypedReference
	// Source names the record kind: MachineCapacity today,
	// MachineAssignment once fleet#313 lands.
	Source string
}

// Inputs is everything Derive reads for one server.
type Inputs struct {
	// Name is the server's name: its Device name.
	Name string
	// Device is nil when no Device of that name exists.
	Device *inventory.Device
	// Capacities are the MachineCapacities that name the Device. Admission
	// allows one; more than one is a record problem.
	Capacities []metal.MachineCapacity
	// Custody is nil when the Device has no custody for its current
	// incarnation.
	Custody *ops.DeviceCustodySpec
	// UnusableCustody is custody that exists under the Device's name and that
	// Custody leaves out: it is being deleted, or is for another incarnation, or
	// the Device is gone. It proves nothing about the server's use. It still
	// says how the release that it names stands. Both are nil when there is none.
	UnusableCustody *ops.DeviceCustodySpec
	// Allocations are the MachineAllocations in the provider project. Derive
	// keeps those that name the server and are not Released.
	Allocations []metal.MachineAllocation
	// Gone are the projects that hold an allocation and are no customers any
	// more. It leaves out any project of which that is not known.
	Gone map[string]bool
	// Recoveries are the DeviceReleaseRecoveries that name the server.
	Recoveries []ops.DeviceReleaseRecovery
	// Replaceable names the allocations of the server whose pinned cleaning
	// policy has no method for a drive behind a RAID controller, and whose
	// recovery may use the policy the capacity names now
	// (custody.ReplacementPolicy). It leaves out any for which that is not known.
	Replaceable map[string]bool
	// Reservation is nil when the server is reserved for no one.
	Reservation *Reservation
	// Duplicate is true when another Device shares one of the Device's
	// identity aliases.
	Duplicate bool
	// BurnInImageDigest is the digest of the burn-in image the server's site
	// reports that it serves, or "".
	BurnInImageDigest string
	// DiscoveryMaxAge is how old discovery may be to count as current.
	DiscoveryMaxAge time.Duration
	Now             time.Time
}

// state is the UI's capacity state key (CapacityStateKey).
type state string

const (
	stateAvailable  state = "available"
	stateNoLocation state = "no-location"
	stateReserved   state = "reserved"
	stateAdopted    state = "adopted"
	stateInUse      state = "in-use"
	stateReleasing  state = "releasing"
	stateBusy       state = "busy"
	stateDisabled   state = "disabled"
	stateRetired    state = "retired"
	stateNotReady   state = "not-ready"
	stateUnhealthy  state = "unhealthy"
	stateUnknown    state = "unknown"
)

// finding is one reason, with the UI state it puts the server in.
type finding struct {
	state   state
	reason  string
	message string
	next    string
}

func (f finding) healthReason() ops.ServerHealthReason {
	return ops.ServerHealthReason{Reason: f.reason, Message: f.message}
}

// Prepared=False reasons (custody.ProjectCapacity).
var prepared = map[string]finding{
	"DeviceUnidentified":  {state: stateNotReady, message: "The server has no serial number or system UUID on record.", next: "Record its serial number and system UUID"},
	"DeviceReplaced":      {state: stateNotReady, message: "Its Device was replaced after the server was registered.", next: "Register the new Device"},
	"NotCommissioned":     {state: stateNotReady, message: "The server has not been qualified.", next: "Qualify the server"},
	"CommissioningFailed": {state: stateUnhealthy, message: "The last qualification failed.", next: "Check the qualification result, then qualify again"},
	"NoCurrentPlan":       {state: stateNotReady, message: "No approved qualification plan applies to the server.", next: "Approve a qualification plan for it"},
	"PlanAmbiguous":       {state: stateNotReady, message: "More than one qualification plan applies to the server.", next: "Leave one plan that applies"},
	"PlanChanged":         {state: stateNotReady, message: "Its qualification plan changed since it was last qualified.", next: "Qualify the server again"},
	// Adopted capacity runs a workload Fleet did not install; it stays out of
	// the pool, in no sale stage, until a commissioning passes after the adoption.
	"Adopted":               {state: stateAdopted, message: "Already in use; qualify it before it is sold.", next: "Qualify the server"},
	"AllocationsUnreadable": {state: stateUnknown, message: "Fleet cannot check whether the server was adopted, so it stays out of the pool."},
}

// Healthy=False reasons. NotPrepared repeats Prepared, which explains it.
var healthy = map[string]finding{
	"DiscoveryNotCurrent": {state: stateUnhealthy, message: "Fleet has no current hardware read from its management controller.", next: "Retry discovery"},
	"IdentityChanged":     {state: stateUnhealthy, message: "Its serial number, system UUID or management key no longer matches what qualification recorded.", next: "Check the hardware, then qualify again"},
}

// Available=False and Unknown reasons other than Held and NotHealthy.
var available = map[string]finding{
	"CustodyMissing":                 {state: stateNotReady, message: "Fleet holds no custody record for the server yet."},
	custody.ReasonExternalWorkload:   {state: stateAdopted, message: "It runs a workload Fleet did not install, so Fleet changes nothing on it.", next: "Record that the workload ended once the server has left it"},
	"WipeProofEnded":                 {state: stateNotReady, message: "One of its drives was in another customer's server after the last wipe, so the server may hold that customer's data.", next: "Wipe the server"},
	"StillAllocated":                 {state: stateNotReady, message: "An allocation that has not ended still names the server, so nobody else is given it.", next: "Check the allocation that names it"},
	"WipeRequired":                   {state: stateNotReady, message: "The server was allocated before, and no verified wipe shows it clean, so no customer can install on it.", next: "Wipe the server"},
	"AllocationDisabled":             {state: stateDisabled, message: "The server is not for sale.", next: "Put up for sale"},
	custody.ReasonNoReleaseWipe:      {state: stateNotReady, message: "Its site does not wipe released servers, so nobody is given it: its release could never free it.", next: "Turn on release wipes at its site"},
	"DeviceNotActive":                {state: stateRetired, message: "Its Device is being decommissioned or is retired."},
	"IdentityConflict":               {state: stateNotReady, message: "Another Device shares its serial number, system UUID or host reference.", next: "Resolve the duplicate Device"},
	"CleaningPolicyUnresolved":       {state: stateNotReady, message: "Its cleaning policy does not exist.", next: "Set a cleaning policy that exists"},
	"CleaningPolicyUnknown":          {state: stateUnknown, message: "Its cleaning policy could not be checked."},
	custody.ReasonReleaseWipeUnknown: {state: stateUnknown, message: "Its site could not be asked what it erases when a server is released."},
	custody.ReasonDrivesNotErasable:  {state: stateNotReady, message: "Its site wipes released servers but would refuse this one's drives, so nobody is given it", next: "Replace the drive, or let its site erase it"},
}

// What holds a server whose Available reason is Held.
var holders = map[ops.HolderType]finding{
	ops.HolderRelease: {state: stateReleasing, reason: "Releasing", message: "Being wiped after its Machine was released."},
	ops.HolderService: {state: stateBusy, reason: "InService", message: "Held for staff work."},
	ops.HolderRetired: {state: stateRetired, reason: "Retired", message: "The server is retired."},
	ops.HolderNone:    {state: stateBusy, reason: "OperationRunning", message: "An operation is running on it."},
}

const (
	reasonHolderEnded    = "HolderEnded"
	reasonNotACustomer   = "NotACustomer"
	reasonRecovering     = "Recovering"
	reasonRecoveryFailed = "RecoveryFailed"
)

// The next step for a server only a staff recovery frees, by what the
// release controller would refuse the recovery for. It refuses an
// allocation-only allocation, which no wipe cleans, and, for an allocation
// that is gone, a capacity whose cleaning policy it cannot pin. Whether such
// a capacity is bound allocation-only is the site's configuration, which the
// projector does not read.
const (
	recoverNext      = "Create a DeviceReleaseRecovery to wipe and release it"
	recoverMaybeNext = recoverNext + ", unless the server is bound allocation-only"
	unwipeableNext   = "Keep it out of use; no wipe cleans a server bound allocation-only"
	noPolicyNext     = "Set a cleaning policy that exists, then create a DeviceReleaseRecovery"
	// A drive behind a RAID controller that the allocation's policy has no
	// method for: a release wipes with that policy, and so does a recovery,
	// unless the capacity's policy differs only by covering such drives. Once
	// it does (Inputs.Replaceable), the step is recoverPolicyNext.
	moveDriveNext        = "Keep it out of use until the drive behind its RAID controller is in a bay that the host reaches directly"
	moveDriveRecoverNext = moveDriveNext + ", or its capacity names a cleaning policy that adds only a rule for that drive, then create a DeviceReleaseRecovery"
	// The projector does not read what the server's site erases, which can
	// still refuse a recovery that uses the capacity's policy.
	siteMayRefuse     = ", which Fleet refuses if the server's site cannot erase every drive"
	recoverPolicyNext = recoverNext + siteMayRefuse
)

// recoveryNext is the step to create a recovery of the server, from the
// allocation the recovery would name when it exists, or else the capacity.
func recoveryNext(allocation *metal.MachineAllocation, capacity *metal.MachineCapacity, in Inputs) string {
	switch {
	case allocation != nil && allocation.Spec.AllocationOnly && !allocation.Spec.Adopted():
		return unwipeableNext
	case allocation != nil && noErasePath(allocation, in.Device):
		if in.Replaceable[allocation.Name] {
			return recoverPolicyNext
		}
		return moveDriveRecoverNext
	case allocation != nil:
		return recoverNext
	case capacity == nil:
		return recoverMaybeNext
	case capacity.Spec.CleaningPolicyRef.Name == "":
		return noPolicyNext
	case capacity.Spec.Adoption != nil:
		// An adopted server is always wiped.
		return recoverNext
	}
	if available := condition(capacity, custody.ConditionAvailable); isStatus(available, metav1.ConditionFalse) && available.Reason == "CleaningPolicyUnresolved" {
		return noPolicyNext
	}
	return recoverMaybeNext
}

// noErasePath reports whether the allocation's cleaning policy has no method for
// a drive only because it is behind a RAID controller. A recovery is refused
// for that in any phase of an allocation of this incarnation of the Device,
// unless the capacity's policy may replace the allocation's, which
// Inputs.Replaceable says. It otherwise wipes with the capacity's.
func noErasePath(allocation *metal.MachineAllocation, device *inventory.Device) bool {
	if device == nil || allocation.Spec.DeviceRef.Name != device.Name || allocation.Labels[deviceUIDLabel] != string(device.UID) {
		return false
	}
	policy, storage := allocation.Spec.CleaningPolicy.Spec, cleaning.StorageOf(device)
	plan, err := cleaning.Plan(policy, allocation.Spec.Drives, storage, nil)
	return err == nil && cleaning.NoControllerMethod(policy, plan, storage) != nil
}

// Why a release cannot go on, from the allocation's Cleaning condition. The
// condition's own message follows.
var stops = map[string]finding{
	custody.ReasonWipeFailed:      {message: "every wipe failed", next: recoverNext},
	custody.ReasonWipeUnproven:    {message: "a wipe succeeded, but its evidence does not show every drive erased", next: recoverNext},
	custody.ReasonNoWipeMethod:    {message: "its site cannot boot the wipe", next: "Give the site network boot; the release then goes on"},
	custody.ReasonNoDriveToWipe:   {message: "there is no drive to wipe", next: "Check the server's drives and its cleaning policy"},
	custody.ReasonDriveMissing:    {message: "one of its drives is missing", next: "Put the drive back, then let discovery read the server"},
	custody.ReasonDriveUncovered:  {message: "its cleaning policy does not cover one of its drives", next: "Check the server's drives and its cleaning policy"},
	custody.ReasonCustodyLost:     {message: "Fleet lost its record of who holds the server", next: recoverNext},
	custody.ReasonDeviceRecreated: {message: "its Device was deleted and recorded again", next: "Keep it out of use; Fleet cannot finish the release yet"},
	custody.ReasonReleaseUnproven: {message: "an operation may have run on it, and Fleet cannot show that nothing did", next: unwipeableNext},
}

// stopOf is why the allocation's release cannot go on, if it says so, and
// whether it has stopped rather than waits for a drive. who is the Machine it
// was made for.
func stopOf(allocation *metal.MachineAllocation, who string, in Inputs) (f finding, stopped, ok bool) {
	cleaning := apiMeta.FindStatusCondition(allocation.Status.Conditions, custody.ConditionCleaning)
	if cleaning == nil || cleaning.Status != metav1.ConditionFalse {
		return finding{}, false, false
	}
	detail := strings.TrimSuffix(cleaning.Message, ".")
	if detail != "" {
		detail = " (" + detail + ")"
	}
	if (cleaning.Reason == custody.ReasonDriveMissing || cleaning.Reason == custody.ReasonDriveUncovered) && in.Now.Sub(cleaning.LastTransitionTime.Time) < custody.DefaultCleaningGrace {
		return finding{state: stateReleasing, reason: "WaitingForDrive", message: "Taking the server back from " + who + " waits up to " + ageWords(custody.DefaultCleaningGrace) + " for a drive that cannot be wiped now" + detail + "."}, false, true
	}
	f, known := withCode(stops, cleaning.Reason)
	if !known {
		f = finding{reason: orDefault(cleaning.Reason, "CleaningStopped"), message: "the server cannot be cleaned"}
	}
	switch {
	case f.next == recoverNext:
		f.next = recoveryNext(allocation, nil, in)
	case cleaning.Reason == custody.ReasonDriveUncovered && noErasePath(allocation, in.Device):
		f.next = moveDriveNext
	}
	f.state = stateReleasing
	f.message = "Taking the server back from " + who + " has stopped: " + f.message + detail + "."
	return f, true, true
}

// failedRecovery is the finding for a staff recovery that failed. what says what
// that means for the server.
func failedRecovery(recovery *ops.DeviceReleaseRecovery, what string) finding {
	why := strings.TrimSuffix(orDefault(recovery.Status.Message, recovery.Status.Reason), ".")
	return finding{state: stateReleasing, reason: reasonRecoveryFailed, message: what + recovery.Name + " failed: " + orDefault(why, "no reason given") + ".",
		next: "Read why recovery " + recovery.Name + " failed, then create a new one"}
}

// releaseCustody is the custody that says how a release stands, also when it
// proves nothing else, or nil when there is none.
func releaseCustody(in Inputs) *ops.DeviceCustodySpec {
	if in.Custody != nil {
		return in.Custody
	}
	return in.UnusableCustody
}

// afterOperation is the step to take once the operation that custody has admitted
// is over: custody gives the server to no recovery before that.
func afterOperation(next string, state *ops.DeviceCustodySpec) string {
	if next == "" || state == nil || state.ActiveOperation == nil {
		return next
	}
	return waitStep(state.ActiveOperation.Kind+" "+state.ActiveOperation.Name, finding{next: next})
}

// holdingRecovery is the staff recovery that custody says holds the server, nil
// when it is gone, and whether it blocks the release. One that failed or is gone
// blocks, as it holds the server for nobody (custody's recoveryLive). One that
// runs does not, and none blocks once the Cleaning gate is closed.
func holdingRecovery(in Inputs) (recovery *ops.DeviceReleaseRecovery, blocks bool) {
	state := releaseCustody(in)
	if state == nil || state.Holder.Recovery == nil {
		return nil, false
	}
	holder := state.Holder
	index := slices.IndexFunc(in.Recoveries, func(r ops.DeviceReleaseRecovery) bool { return r.Name == holder.Recovery.Name })
	open := slices.Contains(holder.OpenGates, ops.GateCleaning)
	if index < 0 {
		return nil, open
	}
	return &in.Recoveries[index], open && in.Recoveries[index].Status.Phase == ops.RecoveryFailed
}

// blockedByRecovery is why the recovery that holds the server blocks its
// release, if it does. what comes before the recovery's name, and allocation is
// the one the server is held for, nil when it no longer exists.
func blockedByRecovery(in Inputs, allocation *metal.MachineAllocation, what string) (finding, bool) {
	recovery, blocks := holdingRecovery(in)
	if !blocks {
		return finding{}, false
	}
	var capacity *metal.MachineCapacity
	if len(in.Capacities) == 1 {
		capacity = &in.Capacities[0]
	}
	state, latest, step := releaseCustody(in), latestRecovery(in), recoveryNext(allocation, capacity, in)
	// A new recovery is refused while the policy has no method for a drive, so
	// that step comes in place of the one to read why the last one failed.
	failedNext := func(f finding) finding {
		if step == moveDriveRecoverNext {
			f.next = step
		}
		f.next = afterOperation(f.next, state)
		return f
	}
	latestFailed := latest != nil && latest.Status.Phase == ops.RecoveryFailed
	if recovery != nil {
		// A later one that failed too did not take over, and says why.
		if latestFailed {
			recovery = latest
		}
		return failedNext(failedRecovery(recovery, what)), true
	}
	gone := what + state.Holder.Recovery.Name + " was deleted before the server was clean."
	if latestFailed {
		// Staff may have made it to take over, so its failure is what to read.
		return failedNext(failedRecovery(latest, gone+" The latest recovery ")), true
	}
	return finding{state: stateReleasing, reason: reasonRecoveryFailed, message: gone, next: afterOperation(step, state)}, true
}

// releaseStop is why the allocation's release cannot go on, as stopOf says it.
// Custody decides first, because the allocation can keep a stop that no longer
// holds: a recovery makes its own wipes and removes only some stops. While a
// recovery holds the server only its outcome counts. No stop counts once the
// server is clean, or once custody has returned it or is gone.
func releaseStop(allocation *metal.MachineAllocation, who string, in Inputs) (f finding, stopped, ok bool) {
	state := releaseCustody(in)
	if state == nil && allocation.Status.Phase == metal.AllocationReleasing {
		return finding{}, false, false
	}
	if state != nil {
		holder := state.Holder
		ours := holds(holder, allocation.Name)
		switch {
		case !ours && allocation.Status.Phase == metal.AllocationReleasing:
			return finding{}, false, false
		case ours && holder.Type == ops.HolderRelease && !slices.Contains(holder.OpenGates, ops.GateCleaning):
			return finding{}, false, false
		case ours && holder.Recovery != nil:
			f, blocked := blockedByRecovery(in, allocation, "Taking the server back from "+who+" has stopped: staff recovery ")
			return f, blocked, blocked
		}
	}
	return stopOf(allocation, who, in)
}

// releasingMessage says how far the release of the allocation is. It is wiping
// only while the Cleaning gate is open. Custody that is missing, that does not
// show the release yet, or that cannot be used while that gate is open says
// neither. Only a release that no reclaim or recovery
// made, for a project that is a customer, shows that the Machine was deleted.
func releasingMessage(allocation *metal.MachineAllocation, in Inputs) string {
	message := "Released by " + consumerWords(allocation.Spec.ConsumerRef)
	if state := releaseCustody(in); state != nil {
		switch {
		case !holds(state.Holder, allocation.Name) || state.Holder.Type == ops.HolderRelease && !slices.Contains(state.Holder.OpenGates, ops.GateCleaning):
			message += ", finishing the release"
		case state.Holder.Type == ops.HolderRelease && in.Custody != nil:
			message += ", wiping"
		}
	}
	conditions := allocation.Status.Conditions
	if apiMeta.FindStatusCondition(conditions, "Reclaimed") == nil && apiMeta.FindStatusCondition(conditions, "Recovered") == nil && !in.Gone[allocation.Spec.ConsumerRef.Name] {
		message += " after " + allocation.Spec.MachineRef.Name + " was deleted"
	}
	return message + "."
}

func holds(holder ops.Holder, allocation string) bool {
	if holder.AllocationRef == nil {
		return holder.Type == ops.HolderAllocation || holder.Type == ops.HolderRelease
	}
	return holder.AllocationRef.Name == allocation
}

// holderEnded reports a holder in custody whose allocation is over, which
// nothing releases: a claim that landed after the release ended, and whose undo
// did not happen. The second result is the allocation when it still exists.
func holderEnded(in Inputs) (finding, *metal.MachineAllocation, bool) {
	if in.Custody == nil || in.Custody.Holder.AllocationRef == nil {
		return finding{}, nil, false
	}
	name, how := in.Custody.Holder.AllocationRef.Name, "no longer exists"
	var ended *metal.MachineAllocation
	for index := range in.Allocations {
		if allocation := &in.Allocations[index]; allocation.Name == name {
			if allocation.Status.Phase != metal.AllocationReleased {
				return finding{}, allocation, false
			}
			how, ended = "is Released", allocation
		}
	}
	var capacity *metal.MachineCapacity
	if len(in.Capacities) == 1 {
		capacity = &in.Capacities[0]
	}
	f := finding{state: stateNotReady, reason: reasonHolderEnded, message: "Held for allocation " + name + ", which " + how + ", so no release will free the server.", next: afterOperation(recoveryNext(ended, capacity, in), in.Custody)}
	// A claim whose fence has not moved, with nothing running, shows that
	// nothing ran since the server was free: Fleet undoes it by itself.
	if holder := in.Custody.Holder; holder.Type == ops.HolderAllocation && holder.ClaimFence != nil && *holder.ClaimFence == in.Custody.Fence && in.Custody.ActiveOperation == nil {
		f.message = "Held for allocation " + name + ", which " + how + "; nothing ran on the server since, so Fleet gives it back by itself."
		f.next = ""
	}
	return f, nil, true
}

// recoveryRefused reports whether the release controller refuses a recovery for the
// allocation's stop. It does not while another recovery holds the server, which
// the new one then takes over from.
func recoveryRefused(allocation *metal.MachineAllocation, in Inputs) bool {
	state := releaseCustody(in)
	if state == nil || state.Holder.Type != ops.HolderRelease || state.Holder.Recovery != nil {
		return false
	}
	stop := apiMeta.FindStatusCondition(allocation.Status.Conditions, custody.ConditionCleaning)
	return isStatus(stop, metav1.ConditionFalse) && custody.RecoveryCannotResolve(stop.Reason)
}

// withoutCustomer adds that the project an allocation was made for is gone, or
// is no longer a customer: leaving the customer set releases nothing. A release
// that a Machine's deletion started needs that project to go on. A reclaim does
// not, so one that is under way or due is left out.
func withoutCustomer(v verdict, bound binding, capacity *metal.MachineCapacity, in Inputs) verdict {
	if bound.allocation == nil {
		return v
	}
	spec := bound.allocation.Spec
	if ref := spec.ConsumerRef; ref.APIGroup != ProjectGroup || ref.Kind != "Project" || !in.Gone[ref.Name] {
		return v
	}
	// A staff recovery releases it without the project.
	if apiMeta.FindStatusCondition(bound.allocation.Status.Conditions, "Recovered") != nil {
		return v
	}
	// A recovery of an allocation no wipe cleans is refused, and so is one of a
	// release that stopped for a cause it cannot resolve.
	recovery := recoveryNext(bound.allocation, capacity, in)
	recoverable := (recovery == recoverNext || recovery == recoverPolicyNext) && !recoveryRefused(bound.allocation, in)
	next, stopped := "Make the project a customer again", false
	if recoverable {
		next += ", or create a DeviceReleaseRecovery to wipe and release the server"
	}
	switch bound.phase {
	case metal.AllocationReleasing:
		if apiMeta.FindStatusCondition(bound.allocation.Status.Conditions, "Reclaimed") != nil {
			return v
		}
		stopped = true
	case metal.AllocationActive:
		if spec.ReservedOnly && capacity.Spec.ReclaimsOnReservationRelease() {
			if reserved := capacity.Spec.ReservedFor; reserved == nil || *reserved != spec.ConsumerRef {
				return v
			}
			next = "Make the project a customer again, or remove the reservation, which takes the server from its Machine for good"
			if recoverable {
				next = "Make the project a customer again, remove the reservation, which takes the server from its Machine for good, or create a DeviceReleaseRecovery"
			}
		}
	default:
		return v
	}
	if recoverable && recovery == recoverPolicyNext {
		next += siteMayRefuse
	}
	v.warning = true
	if stopped {
		// The release has stopped, so that comes before any other problem.
		machine := spec.MachineRef.Name + " in " + consumerWords(spec.ConsumerRef)
		f := finding{state: stateReleasing, reason: reasonNotACustomer, message: "Taking the server back from " + machine + " has stopped: its project is gone or is no longer a customer, so nothing releases the server.", next: afterOperation(next, releaseCustody(in))}
		switch v.findings[0].reason {
		case "Releasing":
			v.findings[0] = f
		case "WaitingForDrive":
			v.findings = slices.Insert(v.findings, 0, f)
		default:
			// Another stop leads, and its step comes first.
			v.findings = slices.Insert(v.findings, 1, f)
		}
		return v
	}
	v.findings[0].message += " Its project is gone or is no longer a customer."
	v.findings = append(v.findings, finding{state: v.findings[0].state, reason: reasonNotACustomer, message: "Its project is gone or is no longer a customer, so nothing releases the server.", next: next})
	return v
}

// KnownReasons lists the condition reasons Derive has wording for, so a
// test can prove each projector reason is covered.
func KnownReasons() map[string][]string {
	keys := func(m map[string]finding, extra ...string) []string {
		out := append([]string{}, extra...)
		for key := range m {
			out = append(out, key)
		}
		return out
	}
	return map[string][]string{
		custody.ConditionPrepared:  keys(prepared, "Commissioned"),
		custody.ConditionHealthy:   keys(healthy, "NotPrepared", "EvidenceCurrent"),
		custody.ConditionAvailable: keys(available, "NotHealthy", "Held", "Available"),
	}
}

func withCode(table map[string]finding, reason string) (finding, bool) {
	f, ok := table[reason]
	if ok {
		f.reason = reason
	}
	return f, ok
}

// discoveryCause ports discoveryCause (device-discovery.ts): the first
// failing discovery condition, else why the evidence is stale, else a check
// that has not caught up. Unlike the portal, it takes the identity match as
// current by inventory.ConditionCurrent, so it also accepts a match from
// before an address-only edit. The portal requires the Device's generation
// and catches up on discovery's pass for the edit's update event.
func discoveryCause(device *inventory.Device, in Inputs) finding {
	if f, ok := discoveryProblem(device, in); ok {
		return f
	}
	if f, ok := discoveryStale(device, in); ok {
		return f
	}
	return finding{state: stateUnhealthy, reason: "CheckPending", message: "The Device's hardware read is current, but Fleet's health check still reports it old."}
}

var discoveryOrder = []string{inventory.ConditionReachable, inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique}

func discoveryProblem(device *inventory.Device, in Inputs) (finding, bool) {
	for _, kind := range discoveryOrder {
		condition := apiMeta.FindStatusCondition(device.Status.Conditions, kind)
		if condition == nil || condition.Status != metav1.ConditionFalse {
			continue
		}
		if _, ok := bmcFault(in); ok && kind == inventory.ConditionDiscovered {
			// The read failed because of the fault, which withBMCFault adds.
			continue
		}
		f := finding{state: stateUnhealthy}
		switch kind {
		case inventory.ConditionReachable:
			f.reason, f.message, f.next = "BMCUnreachable", "Fleet cannot reach the server's management controller.", "Check the BMC address and its network"
		case inventory.ConditionAuthenticated:
			switch condition.Reason {
			case "PinNotApproved":
				f.reason, f.message, f.next = "BMCKeyNotApproved", "The management controller's TLS key has not been approved.", "Approve the BMC key"
			case "PinMismatch":
				f.reason, f.message, f.next = "BMCKeyChanged", "The management controller's TLS key no longer matches the approved key.", "Check the server, then approve its new key"
			default:
				f.reason, f.message, f.next = "BMCAuthFailed", "Fleet could not sign in to the management controller.", "Check the BMC credentials"
			}
		case inventory.ConditionDiscovered:
			f.reason, f.message, f.next = "BMCNotRead", "Fleet signed in but could not read the hardware inventory.", "Retry discovery"
		case inventory.ConditionIdentityMatched:
			f.reason, f.message, f.next = "IdentityMismatch", "The hardware reports a different serial, model or system UUID than its record.", "Correct the record or check the hardware"
		default:
			f.reason, f.message, f.next = "BMCKeyShared", "Another Device reports the same management controller key.", "Resolve the duplicate BMC key"
		}
		return f, true
	}
	return finding{}, false
}

// What discovery's latest read reports when it reached the BMC and the BMC
// itself is at fault. A network failure has other reasons. Fleet's own reset
// goes over Redfish unless its site allows IPMI, so a stuck Redfish service
// needs a reset from outside Fleet.
var bmcFaults = map[string]finding{
	"BMCSystemUnanswered": {state: stateUnhealthy, message: "The management controller answers, but not for the server itself.", next: "Reset the BMC"},
	"BMCRedfishStuck":     {state: stateUnhealthy, message: "The management controller's Redfish service refuses every request, which a wrong password does not explain.", next: "Reset the BMC out of band, for example with an IPMI cold reset"},
}

// bmcFault is the fault of the server's BMC. A server that is retired, or
// being retired, has none: nobody acts on it, and Fleet refuses to reset the
// BMC under a Retired holder.
func bmcFault(in Inputs) (finding, bool) {
	if in.Device == nil || inventory.LifecycleOf(in.Device) != inventory.DeviceActive || (in.Custody != nil && in.Custody.Holder.Type == ops.HolderRetired) {
		return finding{}, false
	}
	return withCode(bmcFaults, custody.BMCFault(in.Device))
}

func isBMCFault(f finding) bool {
	_, ok := bmcFaults[f.reason]
	return ok
}

// resetWorks reports whether staff can take the fault's step now. A stuck BMC
// is reset from outside Fleet. Fleet refuses to reset any other while it cannot
// tell which server the BMC manages, or while its key is shared, however old the
// last read is.
func resetWorks(f finding, in Inputs) bool {
	device := in.Device
	if f.reason == custody.ReasonBMCRedfishStuck {
		return true
	}
	return custody.DiscoveryCurrent(device, in.Now, math.MaxInt64) && device.Status.Discovery.Inventory.Endpoint == device.Spec.BMC.Endpoint && custody.DiscoveredSystem(device) != nil &&
		!isStatus(apiMeta.FindStatusCondition(device.Status.Conditions, inventory.ConditionPublicKeyUnique), metav1.ConditionFalse)
}

// activity is what Fleet does on a server now.
type activity int

const (
	idle activity = iota
	// working may run something on the server now, or admit it at any moment.
	working
	// queued has a wipe to run that custody admits only after a fresh read.
	queued
)

// workOn is what Fleet does on the server now, and its name while it works: an
// admitted operation, a recovery that has not ended, or a release that has not
// stopped, which may be between two wipes. Without custody nothing shows that
// the server is idle, so something may run.
func workOn(bound binding, in Inputs) (string, activity) {
	const work = "Fleet's work on the server"
	if in.Custody == nil {
		return work, working
	}
	// The rule and the age are those of admission, so nothing is admitted here
	// until discovery reads the server again.
	next := working
	if !custody.DiscoveryCurrent(in.Device, in.Now, in.DiscoveryMaxAge) {
		next = queued
	}
	if active := in.Custody.ActiveOperation; active != nil {
		return active.Kind + " " + active.Name, working
	}
	if slices.ContainsFunc(in.Recoveries, func(r ops.DeviceReleaseRecovery) bool { return !r.Status.Phase.Ended() }) {
		return work, next
	}
	holder, releasing := in.Custody.Holder, bound.allocation
	if holder.Type != ops.HolderRelease && bound.phase != metal.AllocationReleasing && bound.reclaim != "releasing" {
		return "", idle
	}
	if _, _, ended := holderEnded(in); ended {
		return "", idle
	}
	if _, blocks := holdingRecovery(in); blocks {
		return "", idle
	}
	if releasing == nil && holder.AllocationRef != nil {
		for index := range in.Allocations {
			if in.Allocations[index].Name == holder.AllocationRef.Name {
				releasing = &in.Allocations[index]
			}
		}
	}
	if releasing != nil {
		if _, stopped, _ := releaseStop(releasing, "", in); stopped {
			return "", idle
		}
	}
	return work, next
}

// waitStep is the fault's step while something runs on the server: a reset can
// cut off a wipe, or an erase the BMC runs itself. The portal matches its words
// (BMC_WAIT_STEP).
func waitStep(work string, f finding) string {
	return "Wait until " + work + " has ended, then " + lowerFirst(f.next)
}

// checkStep is the fault's step while a wipe is queued behind the fault. Nothing
// Fleet admitted runs, but an erase can go on in the BMC after its wipe ended.
func checkStep(f finding) string {
	return "Check that no wipe or erase still runs on the BMC, then " + lowerFirst(f.next)
}

// asksToQualify are the reasons whose step is to qualify the server or to give
// it a plan. Neither can be done while it is released.
var asksToQualify = map[string]bool{"NotCommissioned": true, "CommissioningFailed": true, "NoCurrentPlan": true, "PlanAmbiguous": true, "PlanChanged": true, custody.ReasonAdopted: true}

// withoutQualifying drops the steps of those reasons, also where a held
// server's state repeats one (withProblem). Any other step stays.
func withoutQualifying(findings []finding) {
	for _, problem := range slices.Clone(findings) {
		if !asksToQualify[problem.reason] {
			continue
		}
		for index := range findings {
			if findings[index].next == problem.next {
				findings[index].next = ""
			}
		}
	}
}

// withBMCFault adds the BMC's fault to a verdict as its last reason, so it
// never hides another problem or that problem's next step. When nothing else is
// wrong, the summary says it too, and its step replaces one that only moves the
// server forward. While Fleet works on the server its step is to wait, and when
// the reset would be refused it is what clears the refusal; neither replaces
// another step. A wipe queued until discovery reads the server again never ends
// by itself, so there the step is the reset, after a check, and it also replaces
// a step to qualify the server.
func withBMCFault(v verdict, bound binding, in Inputs) verdict {
	f, ok := bmcFault(in)
	if !ok {
		return v
	}
	work, doing := workOn(bound, in)
	works := doing != working && resetWorks(f, in)
	if doing == working {
		f.next = waitStep(work, f)
	} else if works && doing == queued {
		f.next = checkStep(f)
	} else if !works {
		blocker, found := discoveryProblem(in.Device, in)
		if !found {
			blocker, _ = discoveryStale(in.Device, in)
		}
		f.next = blocker.next
	}
	v.findings = slices.DeleteFunc(slices.Clone(v.findings), isBMCFault)
	if len(v.findings) > 0 && healthOf(v) == ops.HealthOK {
		v.findings[0].message = strings.TrimSuffix(v.findings[0].message, ".") + "; " + lowerFirst(f.message)
		for index := range v.findings {
			if works {
				v.findings[index].next = ""
			}
		}
	}
	if works && doing == queued {
		withoutQualifying(v.findings)
	}
	v.findings, v.warning = append(v.findings, f), true
	return v
}

func ageWords(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", max(1, int(d.Round(time.Minute)/time.Minute)))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d/time.Hour))
	}
	return fmt.Sprintf("%d d", int(d/(24*time.Hour)))
}

func discoveryStale(device *inventory.Device, in Inputs) (finding, bool) {
	stale := func(reason, message string) (finding, bool) {
		// The read failed because of the BMC's fault, and a retry meets it again.
		if f, ok := bmcFault(in); ok && !in.Duplicate && resetWorks(f, in) {
			return f, true
		}
		return finding{state: stateUnhealthy, reason: reason, message: message, next: "Retry discovery"}, true
	}
	if f, ok := bmcNotRecorded(device); ok {
		return f, true
	}
	matched := inventory.CurrentCondition(device, inventory.ConditionIdentityMatched)
	if matched == nil || matched.Status != metav1.ConditionTrue {
		return stale("IdentityNotChecked", "Discovery has not matched the hardware to this version of the record.")
	}
	discovery := device.Status.Discovery
	if discovery == nil || discovery.Inventory == nil || discovery.Inventory.ObservedAt.IsZero() {
		return stale("BMCNotRead", "Fleet has no hardware read from the management controller.")
	}
	if age := in.Now.Sub(discovery.Inventory.ObservedAt.Time); age > in.DiscoveryMaxAge {
		return stale("DiscoveryStale", fmt.Sprintf("The last hardware read was %s ago; Fleet needs one from the last %s.", ageWords(age), ageWords(in.DiscoveryMaxAge)))
	}
	if discovery.TLS == nil || discovery.TLS.PublicKeySHA256 == "" || discovery.TLS.Endpoint != device.Spec.BMC.Endpoint {
		return stale("BMCKeyNotRecorded", "Discovery has not recorded the BMC key at the current endpoint.")
	}
	return finding{}, false
}

func bmcNotRecorded(device *inventory.Device) (finding, bool) {
	if device.Spec.BMC == nil || strings.TrimSpace(device.Spec.BMC.Endpoint) == "" || device.Spec.Identity.SystemUUID == "" {
		return finding{state: stateUnhealthy, reason: "BMCNotRecorded", message: "The Device records no BMC endpoint or system UUID.", next: "Record its BMC endpoint and system UUID"}, true
	}
	return finding{}, false
}

// deviceProblem is what is wrong with a server whose qualification does not
// matter now: a duplicate record or a discovery problem. Discovery that has not
// run yet is none.
func deviceProblem(device *inventory.Device, in Inputs) (finding, bool) {
	if in.Duplicate {
		return withCode(available, "IdentityConflict")
	}
	if f, ok := discoveryProblem(device, in); ok || !discovered(device) {
		return f, ok
	}
	return discoveryStale(device, in)
}

// binding is the one live allocation that names the server.
type binding struct {
	allocation *metal.MachineAllocation
	// phase is Pending, Active or Releasing; empty when not reported.
	phase   string
	reclaim string // releasing, refused, or empty
	unknown bool   // more than one live allocation names the server
}

const deviceUIDLabel = "fleet.datumapis.com/device-uid"

// bindingOf ports withBinding (reservation.ts).
func bindingOf(capacity *metal.MachineCapacity, device *inventory.Device, allocations []metal.MachineAllocation) binding {
	var bound []*metal.MachineAllocation
	for index := range allocations {
		allocation := &allocations[index]
		if allocation.Status.Phase == metal.AllocationReleased {
			continue
		}
		if allocation.Spec.MachineCapacityRef.Name != capacity.Name || allocation.Spec.MachineCapacityRef.Namespace != capacity.Namespace || allocation.Spec.DeviceRef.Name != capacity.Spec.DeviceName() {
			continue
		}
		if device != nil && device.UID != "" && allocation.Labels[deviceUIDLabel] != string(device.UID) {
			continue
		}
		bound = append(bound, allocation)
	}
	if len(bound) > 1 {
		return binding{unknown: true}
	}
	if len(bound) == 0 {
		return binding{}
	}
	out := binding{allocation: bound[0]}
	switch phase := bound[0].Status.Phase; phase {
	case "", metal.AllocationPending:
		out.phase = metal.AllocationPending
	case metal.AllocationActive, metal.AllocationReleasing:
		out.phase = phase
	}
	if reclaimed := apiMeta.FindStatusCondition(bound[0].Status.Conditions, "Reclaimed"); reclaimed != nil {
		switch {
		case reclaimed.Status == metav1.ConditionTrue:
			out.reclaim = "releasing"
		case reclaimed.Status == metav1.ConditionFalse && reclaimed.Reason == "ReleaseUnproven":
			out.reclaim = "refused"
		}
	}
	// The release of a deleted Machine's allocation-only server was refused.
	if stopped := apiMeta.FindStatusCondition(bound[0].Status.Conditions, custody.ConditionCleaning); out.phase == metal.AllocationActive && stopped != nil && stopped.Status == metav1.ConditionFalse && stopped.Reason == custody.ReasonReleaseUnproven {
		out.reclaim = "refused"
	}
	return out
}

// consumerWords names an allocation's consumer: a Project by name, any other
// consumer by kind and name.
func consumerWords(ref api.TypedReference) string {
	if ref.APIGroup == ProjectGroup && ref.Kind == "Project" {
		return ref.Name
	}
	return ref.Kind + " " + ref.Name
}

var heldMessage = regexp.MustCompile(`^the holder is (\w+)$`)

// verdict is the ported capacityState: the server's UI state with its
// reasons, most important first. warning marks a held server whose evidence
// has a problem.
type verdict struct {
	findings []finding
	warning  bool
}

func (v verdict) primary() finding { return v.findings[0] }

func lowerFirst(text string) string {
	if len(text) > 1 && text[0] >= 'A' && text[0] <= 'Z' && text[1] >= 'a' && text[1] <= 'z' && !strings.HasPrefix(text, "Fleet") {
		return strings.ToLower(text[:1]) + text[1:]
	}
	return text
}

func condition(capacity *metal.MachineCapacity, kind string) *metav1.Condition {
	return apiMeta.FindStatusCondition(capacity.Status.Conditions, kind)
}

func isStatus(c *metav1.Condition, status metav1.ConditionStatus) bool {
	return c != nil && c.Status == status
}

// evidenceProblem ports evidenceProblem: a problem from Prepared, then
// Healthy, with stale discovery explained from the Device. allocated says that
// an allocation holds the server.
func evidenceProblem(capacity *metal.MachineCapacity, device *inventory.Device, allocated bool, in Inputs) (finding, bool) {
	p, h := condition(capacity, custody.ConditionPrepared), condition(capacity, custody.ConditionHealthy)
	if !isStatus(p, metav1.ConditionFalse) && isStatus(h, metav1.ConditionFalse) && h.Reason == "DiscoveryNotCurrent" && device != nil {
		return discoveryCause(device, in), true
	}
	if allocated && isStatus(p, metav1.ConditionFalse) && p.Reason == custody.ReasonAdopted {
		// Fleet refuses to qualify an adopted server until it is released, so
		// that is no problem yet. The conditions stop at Adopted, so any other
		// problem comes from the Device.
		if device == nil {
			return finding{}, false
		}
		f, ok := deviceProblem(device, in)
		if !ok && !discovered(device) {
			return bmcNotRecorded(device)
		}
		return f, ok
	}
	if isStatus(p, metav1.ConditionFalse) {
		if f, ok := withCode(prepared, p.Reason); ok {
			return f, true
		}
		return finding{state: stateNotReady, reason: orDefault(p.Reason, "NotPrepared"), message: "Fleet reports the server is not prepared."}, true
	}
	if isStatus(h, metav1.ConditionFalse) {
		if f, ok := withCode(healthy, h.Reason); ok {
			return f, true
		}
		return finding{state: stateUnhealthy, reason: orDefault(h.Reason, "NotHealthy"), message: "Fleet reports the server is unhealthy."}, true
	}
	return finding{}, false
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// capacityVerdict ports capacityState. A server an allocation names reads by
// the allocation's phase even when its evidence has gone stale; otherwise the
// conditions are read in the order Fleet derives them, so the first unmet one
// explains the state. Nothing unreported reads as available.
func capacityVerdict(capacity *metal.MachineCapacity, device *inventory.Device, bound binding, in Inputs) verdict {
	p, h, a := condition(capacity, custody.ConditionPrepared), condition(capacity, custody.ConditionHealthy), condition(capacity, custody.ConditionAvailable)
	// Available reads Held only once the server is healthy, which an adopted one
	// never is, so custody says whether an allocation holds it.
	allocated := bound.allocation != nil || (in.Custody != nil && in.Custody.Holder.Type == ops.HolderAllocation)
	problem, hasProblem := evidenceProblem(capacity, device, allocated, in)
	one := func(f finding) verdict { return verdict{findings: []finding{f}} }
	// A held server keeps its state; its evidence problem is a warning, the
	// second reason and the next step. withBMCFault adds a fault of its BMC.
	heldProblem := hasProblem && !isBMCFault(problem)
	withProblem := func(f finding) verdict {
		if !heldProblem {
			return one(f)
		}
		f.message = strings.TrimSuffix(f.message, ".") + "; " + lowerFirst(problem.message)
		f.next = problem.next
		return verdict{findings: []finding{f, problem}, warning: true}
	}
	refused := func(v verdict) verdict {
		if bound.reclaim != "refused" {
			return v
		}
		v.findings[0].message += " Taking it back was refused: Fleet cannot show that nothing ran on it."
		v.findings = append(v.findings, finding{state: v.findings[0].state, reason: "ReclaimRefused", message: "Taking the server back was refused: Fleet cannot show that nothing ran on it."})
		v.warning = true
		return v
	}
	if bound.allocation != nil {
		machine := bound.allocation.Spec.MachineRef.Name + " in " + consumerWords(bound.allocation.Spec.ConsumerRef)
		stuck := func(f finding) verdict {
			v := verdict{findings: []finding{f}, warning: true}
			if heldProblem {
				v.findings = append(v.findings, problem)
			}
			return refused(v)
		}
		stop, stopped, said := releaseStop(bound.allocation, machine, in)
		// A reclaim that has stopped or waits still says that it is one.
		reclaiming := func(v verdict) verdict {
			if bound.reclaim == "releasing" {
				v.findings = append(v.findings, finding{state: stateReleasing, reason: "Reclaiming", message: "The server is taken back because its reservation was removed."})
			}
			return v
		}
		lost := bound.phase == metal.AllocationActive && in.Custody != nil && !holds(in.Custody.Holder, bound.allocation.Name)
		switch {
		case stopped && (lost || bound.phase == metal.AllocationReleasing):
			return reclaiming(stuck(stop))
		case lost:
			return reclaiming(stuck(finding{state: stateInUse, reason: custody.ReasonCustodyLost, message: "Used by " + machine + ", but Fleet's custody record no longer says so.", next: "Leave it in use; Fleet normally takes the record back by itself"}))
		case said && bound.phase == metal.AllocationReleasing:
			return reclaiming(refused(withProblem(stop)))
		case bound.reclaim == "releasing":
			return withProblem(finding{state: stateReleasing, reason: "Reclaiming", message: "Being taken back from " + machine + " because its reservation was removed."})
		case bound.phase == metal.AllocationReleasing:
			return refused(withProblem(finding{state: stateReleasing, reason: "Releasing", message: releasingMessage(bound.allocation, in)}))
		case bound.phase == metal.AllocationPending:
			return withProblem(finding{state: stateBusy, reason: "Allocating", message: "Being allocated to " + machine + "."})
		case bound.phase == metal.AllocationActive:
			return refused(withProblem(finding{state: stateInUse, reason: "InUse", message: "Used by " + machine + "."}))
		}
		return withProblem(finding{state: stateUnknown, reason: "AllocationPhaseUnknown", message: "An allocation for " + machine + " names this server; its phase is not reported."})
	}
	holder := heldBy(a, in.Custody)
	if !bound.unknown {
		ended, allocation, ok := holderEnded(in)
		if ok {
			return verdict{findings: []finding{ended}, warning: true}
		}
		if allocation != nil && holder == ops.HolderRelease {
			if stop, stopped, ok := releaseStop(allocation, "its Machine", in); ok {
				return verdict{findings: []finding{stop}, warning: stopped}
			}
		}
	}
	if allocated || holder == ops.HolderAllocation {
		message := "Allocated to a Machine."
		if bound.unknown {
			message = "Allocated to a Machine; more than one allocation names it."
		}
		return withProblem(finding{state: stateInUse, reason: "InUse", message: message})
	}
	if bound.unknown {
		return one(finding{state: stateUnknown, reason: "AllocationsAmbiguous", message: "More than one allocation names this server."})
	}
	// Nobody holds it. Its evidence would suggest qualifying it, which Fleet
	// refuses while the workload runs. A server held for an operation says so.
	free := in.Custody == nil || (in.Custody.Holder.Type == ops.HolderNone && in.Custody.ActiveOperation == nil)
	if device != nil && inventory.LifecycleOf(device) == inventory.DeviceActive && inventory.RunsExternalWorkload(device) && holder == "" && free {
		return workloadVerdict(device, awaitsAdoption(capacity, device, in.Allocations), in)
	}

	reported := false
	for _, c := range []*metav1.Condition{p, h, a} {
		if c != nil && (c.Status != metav1.ConditionUnknown || c.Reason != "") {
			reported = true
		}
	}
	if !reported {
		return one(finding{state: stateUnknown, reason: "NotChecked", message: "Fleet has not checked this server yet."})
	}
	if hasProblem {
		return one(problem)
	}
	if !isStatus(p, metav1.ConditionTrue) || !isStatus(h, metav1.ConditionTrue) {
		return one(finding{state: stateUnknown, reason: "CheckIncomplete", message: "Fleet has not finished checking this server."})
	}
	if isStatus(a, metav1.ConditionTrue) {
		switch {
		case capacity.Spec.AllocationPolicy != "Enabled":
			f, _ := withCode(available, "AllocationDisabled")
			return one(f)
		case !capacity.DeletionTimestamp.IsZero():
			return one(finding{state: stateRetired, reason: "CapacityDeleting", message: "The server's sale record is being deleted."})
		case capacity.Spec.LocationRef == nil || capacity.Spec.LocationRef.Name == "":
			return one(finding{state: stateNoLocation, reason: "NoLocation", message: "It has no Location, so no Machine can be given it.", next: "Set its Location"})
		case in.Reservation != nil:
			return one(finding{state: stateReserved, reason: "Reserved", message: "Only " + consumerWords(in.Reservation.Consumer) + " can use this server."})
		}
		return one(finding{state: stateAvailable, reason: "Available", message: "Free for any project with an offering for its pool."})
	}
	reason := ""
	if a != nil {
		reason = a.Reason
	}
	switch reason {
	case "Held":
		if f, ok := holders[holder]; ok {
			return one(f)
		}
		return one(finding{state: stateBusy, reason: "Held", message: "Held by another operation."})
	case "NotHealthy":
		return one(finding{state: stateUnhealthy, reason: "NotHealthy", message: "Fleet reports the server is unhealthy."})
	}
	if f, ok := withCode(available, reason); ok {
		if reason == custody.ReasonDrivesNotErasable {
			// The condition names the drive and why the site would refuse it.
			if why := strings.TrimSuffix(strings.TrimPrefix(a.Message, custody.DrivesNotErasablePrefix), "."); why != "" {
				f.message += ": " + why
			}
			f.message += "."
		}
		return one(f)
	}
	if isStatus(a, metav1.ConditionFalse) {
		return one(finding{state: stateUnknown, reason: "NotAllocatable", message: fmt.Sprintf("Fleet reports the server cannot be allocated (%s).", orDefault(reason, "no reason given"))})
	}
	return one(finding{state: stateUnknown, reason: "AvailabilityUnknown", message: "Fleet has not reported whether the server can be allocated."})
}

// heldBy is the custody holder when Available is Held: from custody when it
// was read, else from the projector's "the holder is <type>" message.
func heldBy(a *metav1.Condition, state *ops.DeviceCustodySpec) ops.HolderType {
	if a == nil || a.Status != metav1.ConditionFalse || a.Reason != "Held" {
		return ""
	}
	if state != nil {
		return state.Holder.Type
	}
	if match := heldMessage.FindStringSubmatch(a.Message); match != nil {
		return ops.HolderType(match[1])
	}
	return ""
}

// awaitsAdoption reports whether the capacity adopts the server and no
// allocation has adopted this Device incarnation and released it since. Its
// workload stays on the server, for the Machine still to come.
func awaitsAdoption(capacity *metal.MachineCapacity, device *inventory.Device, allocations []metal.MachineAllocation) bool {
	return capacity.Spec.Adoption != nil && !slices.ContainsFunc(allocations, func(a metal.MachineAllocation) bool {
		return a.Spec.Adopted() && a.Spec.DeviceRef.Name == device.Name && a.Labels[metal.LabelDeviceUID] == string(device.UID) && a.Status.Phase == metal.AllocationReleased
	})
}

// workloadVerdict is the verdict for a free server that runs a workload Fleet
// did not install. One that waits for the Machine that adopts it is never told
// to record that the workload ended. A duplicate record or a discovery problem
// still needs staff, so it follows as the second reason and the next step.
func workloadVerdict(device *inventory.Device, adopting bool, in Inputs) verdict {
	f, _ := withCode(available, custody.ReasonExternalWorkload)
	if adopting {
		f.next = "Create the Machine that adopts the server"
	}
	problem, found := deviceProblem(device, in)
	if !found || isBMCFault(problem) {
		return verdict{findings: []finding{f}}
	}
	f.message = strings.TrimSuffix(f.message, ".") + "; " + lowerFirst(problem.message)
	f.next = problem.next
	return verdict{findings: []finding{f, problem}, warning: true}
}

// deviceVerdict is the verdict for a server with no sale record: what its
// Device's evidence shows, and the step toward sale.
func deviceVerdict(device *inventory.Device, in Inputs) verdict {
	one := func(f finding) verdict { return verdict{findings: []finding{f}} }
	if inventory.LifecycleOf(device) != inventory.DeviceActive {
		return one(finding{state: stateRetired, reason: "DeviceNotActive", message: "Its Device is being decommissioned or is retired."})
	}
	if inventory.RunsExternalWorkload(device) {
		return workloadVerdict(device, false, in)
	}
	if inventory.CapacityBackingError(device) != nil {
		f, _ := withCode(prepared, "DeviceUnidentified")
		return one(f)
	}
	if in.Duplicate {
		f, _ := withCode(available, "IdentityConflict")
		return one(f)
	}
	if f, ok := discoveryProblem(device, in); ok {
		return one(f)
	}
	if f, ok := discoveryStale(device, in); ok {
		if !discovered(device) {
			// Not read yet: nothing has failed, discovery has not run.
			return one(finding{state: stateBusy, reason: "DiscoveryPending", message: "BMC discovery has not read the server yet.", next: "Wait for discovery, or retry it"})
		}
		return one(f)
	}
	return one(finding{state: stateDisabled, reason: "NotRegistered", message: "The server is not registered for sale yet.", next: "Qualify the server"})
}

func discovered(device *inventory.Device) bool {
	return device.Status.Discovery != nil || len(device.Status.Conditions) > 0
}

// healthOf folds a UI state into the three health words. Problems the UI
// marks for attention or as a fault need action; Unknown stays Unknown.
func healthOf(v verdict) ops.ServerHealth {
	if v.warning {
		return ops.HealthNeedsAction
	}
	switch v.primary().state {
	case stateNotReady, stateUnhealthy, stateNoLocation:
		return ops.HealthNeedsAction
	case stateUnknown:
		return ops.HealthUnknown
	}
	return ops.HealthOK
}

// reachable reports whether BMC discovery matched the hardware, is current,
// and the BMC key is approved: the Reachable stage.
func reachable(device *inventory.Device, in Inputs) bool {
	return device != nil && custody.DiscoveryCurrent(device, in.Now, in.DiscoveryMaxAge) &&
		isStatus(apiMeta.FindStatusCondition(device.Status.Conditions, inventory.ConditionAuthenticated), metav1.ConditionTrue)
}

// evidenceStage is the furthest stage the physical evidence reaches before
// qualification.
func evidenceStage(device *inventory.Device, in Inputs) ops.ServerStage {
	switch {
	case device == nil || inventory.CapacityBackingError(device) != nil:
		return ops.StagePlanned
	case reachable(device, in):
		return ops.StageReachable
	case device.Spec.ReportedPlacement != nil && device.Spec.ReportedPlacement.RackRef != nil:
		return ops.StageRacked
	}
	return ops.StageReceived
}

// stageOf places the server in one of the nine stages. Retirement and
// customer use win over the sale ladder; the ladder is the furthest step
// the evidence proves. A sale record with no Device proves no hardware, so
// it stays Planned whatever its conditions say.
func stageOf(device *inventory.Device, capacity *metal.MachineCapacity, bound binding, v verdict, in Inputs) ops.ServerStage {
	if (device != nil && inventory.LifecycleOf(device) != inventory.DeviceActive) || (in.Custody != nil && in.Custody.Holder.Type == ops.HolderRetired) {
		return ops.StageRetired
	}
	if bound.allocation != nil {
		if bound.reclaim == "releasing" || bound.phase == metal.AllocationReleasing {
			return ops.StageReleasing
		}
		return ops.StageInUse
	}
	if in.Custody != nil {
		switch in.Custody.Holder.Type {
		case ops.HolderRelease:
			return ops.StageReleasing
		case ops.HolderAllocation:
			return ops.StageInUse
		}
	}
	if capacity != nil && device != nil {
		switch v.primary().state {
		case stateAvailable, stateReserved:
			return ops.StageOffered
		}
		if isStatus(condition(capacity, custody.ConditionPrepared), metav1.ConditionTrue) {
			return ops.StageQualified
		}
	}
	return evidenceStage(device, in)
}

// Derive computes the summary for one server. ComputedAt is in.Now;
// StageSince is left to the writer, which knows the previous stage.
func Derive(in Inputs) ops.ServerStatusStatus {
	if in.DiscoveryMaxAge <= 0 {
		in.DiscoveryMaxAge = custody.DefaultDiscoveryMaxAge
	}
	device := in.Device
	out := ops.ServerStatusStatus{DisplayName: in.Name, ComputedAt: metav1.NewTime(in.Now), HeldBy: ops.ServerHolder{Type: ops.HeldByNoOne, Summary: "No one"}, BurnInImageDigest: in.BurnInImageDigest}
	if device != nil {
		out.DeviceRef = &ops.ServerDeviceReference{Name: device.Name, UID: string(device.UID)}
		if device.Spec.DisplayName != "" {
			out.DisplayName = device.Spec.DisplayName
		}
		out.Model, out.Serial = device.Spec.Identity.Model, device.Spec.Identity.Serial
		if placement := device.Spec.ReportedPlacement; placement != nil {
			p := &ops.ServerPlacement{Position: placement.Position}
			if placement.FacilityRef != nil {
				p.Facility = placement.FacilityRef.Name
			}
			if placement.RackRef != nil {
				p.Rack = placement.RackRef.Name
			}
			out.Placement = p
		}
	}
	if in.Reservation != nil {
		consumer := in.Reservation.Consumer
		out.ReservedFor, out.ReservationSource = &consumer, in.Reservation.Source
	}
	if state := in.Custody; state != nil && state.ActiveOperation != nil {
		active := state.ActiveOperation
		out.Operation = &ops.ServerOperation{Kind: active.Kind, Name: active.Name, Phase: active.Phase, AdmittedAt: timeOrNil(active.AdmittedAt), Deadline: timeOrNil(active.Deadline)}
	}
	out.OperatingSystem = bootDisk(device, in.Custody)

	var capacity *metal.MachineCapacity
	var bound binding
	var v verdict
	switch {
	case len(in.Capacities) > 1:
		names := make([]string, 0, len(in.Capacities))
		for _, c := range in.Capacities {
			names = append(names, c.Name)
		}
		v = verdict{findings: []finding{{state: stateUnknown, reason: "CapacityAmbiguous", message: fmt.Sprintf("%d sale records name this Device: %s.", len(names), strings.Join(names, ", ")), next: "Delete all but one sale record"}}}
	case len(in.Capacities) == 1:
		capacity = &in.Capacities[0]
		bound = bindingOf(capacity, device, in.Allocations)
		v = withoutCustomer(capacityVerdict(capacity, device, bound, in), bound, capacity, in)
		out.MachineCapacityRef = &ops.LocalReference{Name: capacity.Name}
		out.ForSale = capacity.Spec.AllocationPolicy == "Enabled"
		if capacity.Spec.LocationRef != nil {
			out.Location = capacity.Spec.LocationRef.Name
		}
		out.Pool = capacity.Labels[PoolLabel]
		if device == nil {
			v.findings = append(v.findings, finding{state: stateNotReady, reason: "NoInventoryRecord", message: "No Device record exists for this server.", next: "Record the Device in inventory"})
			v.warning = true
		}
	case device != nil:
		v = deviceVerdict(device, in)
	default:
		v = verdict{findings: []finding{{state: stateUnknown, reason: "NoRecords", message: "No Device or sale record exists for this server."}}}
	}

	ended := v.primary().reason == reasonHolderEnded
	v = withRecovery(v, in)
	out.Stage = stageOf(device, capacity, bound, v, in)
	v = withBMCFault(v, bound, in)
	out.Health = healthOf(v)
	for _, f := range v.findings {
		out.Reasons = append(out.Reasons, f.healthReason())
	}
	out.Summary = v.primary().message
	for _, f := range v.findings {
		if f.next != "" {
			out.Next = f.next
			break
		}
	}
	out.HeldBy = holderOf(bound, in.Custody)
	if ended {
		// No customer uses the server, and it is not free either.
		out.Stage, out.HeldBy = ops.StageReleasing, ops.ServerHolder{Type: ops.HeldByRelease, Summary: "An ended allocation"}
	}
	return out
}

// latestRecovery is the server's newest recovery, or nil.
func latestRecovery(in Inputs) *ops.DeviceReleaseRecovery {
	var latest *ops.DeviceReleaseRecovery
	for index := range in.Recoveries {
		recovery := &in.Recoveries[index]
		if latest == nil || recovery.CreationTimestamp.After(latest.CreationTimestamp.Time) || (recovery.CreationTimestamp.Equal(&latest.CreationTimestamp) && recovery.Name > latest.Name) {
			latest = recovery
		}
	}
	return latest
}

// withRecovery says what the staff recovery of the server does: the one that
// holds the server while it runs, else the latest. One that has not ended comes
// first, and its own step replaces the step to create one. One that failed, or
// that is gone and still holds the server, is added while the server is still
// out of use, unless the release's own stop already says it.
func withRecovery(v verdict, in Inputs) verdict {
	latest := latestRecovery(in)
	if holding, _ := holdingRecovery(in); holding != nil && !holding.Status.Phase.Ended() {
		latest = holding
	}
	if latest != nil && !latest.Status.Phase.Ended() {
		status := latest.Status
		why := strings.TrimSuffix(orDefault(status.Message, status.Reason), ".")
		message := "Staff recovery " + latest.Name + " is wiping and releasing the server."
		if status.Phase == "" || status.Phase == ops.RecoveryPending {
			message = "Staff recovery " + latest.Name + " is deciding whether the server is stranded."
			if why != "" {
				message = "Staff recovery " + latest.Name + " waits: " + why + "."
			}
		}
		// Staff have acted: the server needs no other action while it runs.
		v.findings = append([]finding{{state: stateReleasing, reason: reasonRecovering, message: message, next: "Watch recovery " + latest.Name}}, v.findings...)
		v.warning = false
		return v
	}
	if slices.ContainsFunc(v.findings, func(f finding) bool { return f.reason == reasonRecoveryFailed }) {
		return v
	}
	// A recovery that blocks the release keeps the server out of use whatever
	// the release says. Custody of another incarnation says nothing of this one.
	var held *metal.MachineAllocation
	if in.Custody != nil && in.Custody.Holder.AllocationRef != nil {
		if index := slices.IndexFunc(in.Allocations, func(a metal.MachineAllocation) bool { return a.Name == in.Custody.Holder.AllocationRef.Name }); index >= 0 {
			held = &in.Allocations[index]
		}
	}
	f, failed := finding{}, false
	if in.Custody != nil {
		f, failed = blockedByRecovery(in, held, "Staff recovery ")
	}
	if !failed && latest != nil && latest.Status.Phase == ops.RecoveryFailed && slices.ContainsFunc(v.findings, func(f finding) bool { return strandedStates[f.reason] != "" }) {
		f, failed = failedRecovery(latest, "Staff recovery "), true
	}
	if !failed {
		return v
	}
	f.state = v.findings[0].state
	v.findings = append(v.findings, f)
	v.warning = true
	return v
}

func timeOrNil(t metav1.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// holderOf says who holds the server: the customer an allocation names,
// else custody's holder. While the allocation is released or taken back the
// release holds the server, and the customer it came from is still named.
func holderOf(bound binding, state *ops.DeviceCustodySpec) ops.ServerHolder {
	if allocation := bound.allocation; allocation != nil {
		consumer := allocation.Spec.ConsumerRef
		holder := ops.ServerHolder{Type: ops.HeldByCustomer, Summary: consumerWords(consumer), ConsumerRef: &consumer, Machine: &ops.NamespacedName{Namespace: allocation.Spec.MachineRef.Namespace, Name: allocation.Spec.MachineRef.Name}, AllocationPhase: bound.phase}
		if consumer.APIGroup == ProjectGroup && consumer.Kind == "Project" {
			holder.Project = consumer.Name
		}
		if bound.phase == metal.AllocationReleasing || bound.reclaim == "releasing" {
			holder.Type, holder.Summary = ops.HeldByRelease, "Release"
		}
		return holder
	}
	if state == nil {
		return ops.ServerHolder{Type: ops.HeldByNoOne, Summary: "No one"}
	}
	switch state.Holder.Type {
	case ops.HolderAllocation:
		return ops.ServerHolder{Type: ops.HeldByCustomer, Summary: "Customer"}
	case ops.HolderRelease:
		return ops.ServerHolder{Type: ops.HeldByRelease, Summary: "Release"}
	case ops.HolderService:
		return ops.ServerHolder{Type: ops.HeldByService, Summary: "Service"}
	case ops.HolderRetired:
		return ops.ServerHolder{Type: ops.HeldByRetired, Summary: "Retired"}
	}
	return ops.ServerHolder{Type: ops.HeldByNoOne, Summary: "No one"}
}

// bootDisk copies custody's boot disk record. A Device whose custody records
// nothing reads Unknown, and a summary with no Device has none.
func bootDisk(device *inventory.Device, state *ops.DeviceCustodySpec) *ops.DiskOperatingSystem {
	switch {
	case device == nil:
		return nil
	case state == nil || state.OperatingSystem == nil:
		return &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSNotRecorded}
	}
	record := *state.OperatingSystem
	return &record
}
