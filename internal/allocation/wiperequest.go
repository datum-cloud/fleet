package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
)

// Reasons a wipe request ends or waits for. Shared reasons, such as
// CreatorNotPermitted, DeviceIdentityMismatch, OperationInProgress,
// AdoptedDevice, ExternalWorkload and Expired, keep their custody names, and
// the recovery's SystemUUIDMismatch, NothingCanWipe, NoCleaningPolicy and
// Undecided are reused.
const (
	// WipeRequestNotFree: the server is held, or an allocation that has not
	// ended still names it.
	WipeRequestNotFree = "NotFree"
	// WipeRequestDeviceNotActive: the Device is not Active, or is being
	// deleted.
	WipeRequestDeviceNotActive = "DeviceNotActive"
	// WipeRequestWiped: the request's last wipe proved the server clean.
	WipeRequestWiped = "Wiped"
	// WipeRequestAlreadyWiped: custody's current result already proves the
	// server clean, so a wipe would only risk that proof.
	WipeRequestAlreadyWiped = "AlreadyWiped"
	// WipeRequestBootAddressClaims: the manager gives out boot addresses
	// from claims, which only a release's wipes make.
	WipeRequestBootAddressClaims = "BootAddressClaims"
	// WipeRequestServerChanged: an operation ran on the server since the
	// request looked, or its capacity's cleaning inputs or drives changed.
	WipeRequestServerChanged = "ServerChanged"
	// WipeRequestNameTaken: a wipe the request would make exists and is not
	// the request's own.
	WipeRequestNameTaken = "NameTaken"
	// WipeRequestNameTooLong: the request's name leaves no room for its
	// wipes' names.
	WipeRequestNameTooLong = "NameTooLong"
	// WipeRequestInProgress: another wipe request of the server has not
	// ended.
	WipeRequestInProgress = "WipeRequestInProgress"
)

// WipeRequestResult is what one pass over a wipe request did.
type WipeRequestResult struct {
	// Done means nothing is left for the request: it ended.
	Done bool
	// RequeueAfter is when a decision that waits falls due.
	RequeueAfter time.Duration
}

// WipeFreeServer advances one DeviceWipeRequest by one step. The release
// controller is the only writer of a request's status. It decides only from
// live reads and records its acceptance before any effect. It never changes
// custody: the coordinator admits each of the request's wipes from holder
// None only, and holds the server for the run.
func (a *Allocator) WipeFreeServer(ctx context.Context, key client.ObjectKey) (WipeRequestResult, error) {
	request := &ops.DeviceWipeRequest{}
	if err := a.Releaser.Get(ctx, key, request); apierrors.IsNotFound(err) {
		return WipeRequestResult{Done: true}, nil
	} else if err != nil {
		return WipeRequestResult{}, err
	}
	switch request.Status.Phase {
	case "", ops.WipeRequestPending:
		return a.acceptWipeRequest(ctx, request)
	case ops.WipeRequestWiping:
		return WipeRequestResult{}, a.wipeForRequest(ctx, request)
	}
	return WipeRequestResult{Done: true}, nil
}

// acceptWipeRequest decides a Pending request. A request not accepted within
// the coordinator's staff expiry is Cancelled; a read that cannot decide keeps
// it Pending until then.
func (a *Allocator) acceptWipeRequest(ctx context.Context, request *ops.DeviceWipeRequest) (WipeRequestResult, error) {
	now, expiry := a.now(), a.Custody.StaffExpiry()
	if deadline := request.CreationTimestamp.Add(expiry); !now.Before(deadline) {
		message := "a wipe request must be accepted within " + expiry.String()
		if status := request.Status; status.Phase == ops.WipeRequestPending && status.Reason != "" {
			message += "; it was still pending with " + status.Reason + ": " + status.Message
		}
		return WipeRequestResult{}, a.concludeWipeRequest(ctx, request, ops.WipeRequestCancelled, custody.ReasonExpired, message)
	}
	decision := a.decideWipeRequest(ctx, request)
	switch {
	case decision.wait:
		if err := a.pendWipeRequest(ctx, request, decision.reason, decision.message); err != nil {
			return WipeRequestResult{}, err
		}
		retry := decision.retry
		if retry <= 0 {
			retry = recoveryRetry
		}
		return WipeRequestResult{RequeueAfter: min(retry, request.CreationTimestamp.Add(expiry).Sub(now)+time.Second)}, nil
	case decision.acceptance == nil:
		return WipeRequestResult{}, a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, decision.reason, decision.message)
	}
	request.Status.Acceptance = decision.acceptance
	request.Status.Phase, request.Status.Reason = ops.WipeRequestWiping, ""
	request.Status.Message = custody.BoundMessage(fmt.Sprintf("Accepted at fence %d; the server is wiped under cleaning policy %s.", decision.acceptance.Fence, decision.acceptance.Pin.CleaningPolicy.Name))
	return WipeRequestResult{}, a.Releaser.Status().Update(ctx, request)
}

type wipeRequestDecision struct {
	acceptance *ops.WipeRequestAcceptance
	wait       bool
	retry      time.Duration
	reason     string
	message    string
}

func refuseWipeRequest(reason, format string, args ...any) wipeRequestDecision {
	return wipeRequestDecision{reason: reason, message: fmt.Sprintf(format, args...)}
}

func waitWipeRequest(format string, args ...any) wipeRequestDecision {
	return wipeRequestDecision{wait: true, reason: RecoveryUndecided, message: fmt.Sprintf(format, args...)}
}

// decideWipeRequest checks a Pending request against live reads of the
// Device, its custody, the allocations that name it and its capacity. It
// accepts only a free server: custody with no holder and no operation, no
// allocation that has not ended, an Active Device that no recorded external
// workload or adoption protects,
// and a capacity that names a cleaning policy and a boot interface.
func (a *Allocator) decideWipeRequest(ctx context.Context, request *ops.DeviceWipeRequest) wipeRequestDecision {
	spec := request.Spec
	if class := a.Custody.Config.Principals.Classify(spec.Creator); class != custody.CreatorStaff {
		return refuseWipeRequest(custody.ReasonCreatorNotPermitted, "only staff ask for a free server's wipe; the creator is the %s", class)
	}
	if spec.Authority.ServiceRequest == nil || strings.TrimSpace(spec.Authority.ServiceRequest.Reason) == "" || spec.Authority.AllocationRef != nil {
		return refuseWipeRequest(RecoveryAuthorityInvalid, "a wipe request is a service request with a reason, and names no allocation")
	}
	if name := custody.WipeName(request.Name, ops.MaxRequestWipes); len(name) > validation.DNS1123SubdomainMaxLength {
		return refuseWipeRequest(WipeRequestNameTooLong, "the request's name is too long for its wipes' names, such as %s; use a shorter name", name)
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return refuseWipeRequest(custody.ReasonDeviceIdentityMismatch, "Device %s does not exist", spec.DeviceRef.Name)
	} else if err != nil {
		return waitWipeRequest("the Device could not be read: %v", err)
	}
	if request.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return refuseWipeRequest(custody.ReasonDeviceIdentityMismatch, "the %s label does not match the Device", ops.LabelDeviceUID)
	}
	if recorded := device.Spec.Identity.SystemUUID; recorded == "" || !strings.EqualFold(recorded, spec.ExpectedSystemUUID) {
		return refuseWipeRequest(RecoverySystemUUIDMismatch, "expectedSystemUUID %s is not the Device's recorded system UUID", spec.ExpectedSystemUUID)
	}
	if state := custody.NotActive(device); state != "" {
		return refuseWipeRequest(WipeRequestDeviceNotActive, "the Device is %s, not Active", state)
	}
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: device.Name}, state); apierrors.IsNotFound(err) {
		return refuseWipeRequest(WipeRequestNotFree, "the Device has no custody")
	} else if err != nil {
		return waitWipeRequest("custody could not be read: %v", err)
	}
	if state.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return refuseWipeRequest(custody.ReasonDeviceIdentityMismatch, "custody is for an earlier incarnation of the Device")
	}
	if custody.Ending(state) {
		return refuseWipeRequest(WipeRequestNotFree, "custody is being deleted")
	}
	if holder := state.Spec.Holder; holder.Type != ops.HolderNone {
		return refuseWipeRequest(WipeRequestNotFree, "the holder is %s; only a free server is wiped this way", holder.Type)
	}
	if active := state.Spec.ActiveOperation; active != nil {
		return refuseWipeRequest(custody.ReasonOperationInProgress, "%s %s is running on the Device", active.Kind, active.Name)
	}
	if occupant, err := custody.Occupant(ctx, a.Provider, device); err != nil {
		return waitWipeRequest("the allocations that name the Device could not be read: %v", err)
	} else if occupant != "" {
		return refuseWipeRequest(WipeRequestNotFree, "allocation %s still names the server", occupant)
	}
	if record, err := custody.ExternalWorkload(ctx, a.Provider, device); err != nil {
		return waitWipeRequest("the Devices that may record a running workload could not be read: %v", err)
	} else if record != "" {
		return refuseWipeRequest(custody.ReasonExternalWorkload, "%s", custody.ExternalWorkloadMessage(record))
	}
	if protects, err := custody.AdoptionProtects(ctx, a.Provider, device); err != nil {
		return waitWipeRequest("%v", err)
	} else if protects {
		return refuseWipeRequest(custody.ReasonAdoptedDevice, "the Device's capacity adopts a server that may run a workload; clear the adoption on the capacity first")
	}
	if record, err := custody.InUseElsewhere(ctx, a.Provider, device); err != nil {
		return waitWipeRequest("whether a customer uses the server could not be read: %v", err)
	} else if record != "" {
		return refuseWipeRequest(WipeRequestNotFree, "%s shows the server may be in a customer's use", record)
	}
	if last := custody.CurrentResult(&state.Spec); last != nil && custody.CurrentProof(&state.Spec, last.Name, last.Fence) == nil {
		return refuseWipeRequest(WipeRequestAlreadyWiped, "wipe %s already proves the server clean", last.Name)
	}
	if a.BootAddresses != nil {
		return refuseWipeRequest(WipeRequestBootAddressClaims, "this manager gives out boot addresses from claims, which only a release's wipes make")
	}
	var requests ops.DeviceWipeRequestList
	if err := a.Releaser.List(ctx, &requests, client.InNamespace(a.Namespace)); err != nil {
		return waitWipeRequest("the other wipe requests could not be read: %v", err)
	}
	for index := range requests.Items {
		other := &requests.Items[index]
		if other.Name != request.Name && other.Spec.DeviceRef.Name == device.Name && other.Labels[ops.LabelDeviceUID] == string(device.UID) && other.Status.Acceptance != nil && !other.Status.Phase.Ended() {
			return refuseWipeRequest(WipeRequestInProgress, "wipe request %s of the server has not ended", other.Name)
		}
	}
	if taken, err := a.requestWipeNameTaken(ctx, request); err != nil {
		return waitWipeRequest("the wipes the request would make could not be read: %v", err)
	} else if taken != "" {
		return refuseWipeRequest(WipeRequestNameTaken, "wipe %s exists and is not this request's; create the request under another name", taken)
	}
	if count, err := a.capacitiesOf(ctx, device); err != nil {
		return waitWipeRequest("the server's capacity could not be read: %v", err)
	} else if count > 1 {
		return refuseWipeRequest(RecoveryNoCleaningPolicy, "%d capacities name the Device, so its cleaning policy is not known", count)
	}
	pin, err := a.capacityPin(ctx, device)
	switch {
	case errors.Is(err, errNoPin):
		return refuseWipeRequest(RecoveryNoCleaningPolicy, "%v", err)
	case errors.Is(err, ErrAllocationOnly):
		return refuseWipeRequest(RecoveryNothingCanWipe, "the server is bound allocation-only: no wipe can clean it")
	case err != nil:
		return waitWipeRequest("the server's capacity could not be read: %v", err)
	case pin.BootInterface == "":
		return refuseWipeRequest(RecoveryNothingCanWipe, "no boot interface is pinned for the server, so no wipe can boot it")
	}
	switch err := a.pinErasable(ctx, device, pin); {
	case errors.Is(err, ErrNoReleaseWipe):
		return refuseWipeRequest(custody.ReasonNoReleaseWipe, "%v", err)
	case errors.Is(err, ErrDrivesNotErasable):
		return refuseWipeRequest(custody.ReasonDrivesNotErasable, "%v", err)
	case err != nil:
		return waitWipeRequest("whether the site erases the server's drives could not be read: %v", err)
	}
	digest, err := custody.SpecDigest(spec)
	if err != nil {
		return waitWipeRequest("the request's spec could not be digested: %v", err)
	}
	return wipeRequestDecision{acceptance: &ops.WipeRequestAcceptance{At: metav1.NewTime(a.now()), InputDigest: digest, Fence: state.Spec.Fence, Pin: pin}}
}

// pendWipeRequest records why a request waits, when that changed.
func (a *Allocator) pendWipeRequest(ctx context.Context, request *ops.DeviceWipeRequest, reason, message string) error {
	message = custody.BoundMessage(message)
	status := &request.Status
	if status.Phase == ops.WipeRequestPending && status.Reason == reason && status.Message == message {
		return nil
	}
	status.Phase, status.Reason, status.Message = ops.WipeRequestPending, reason, message
	return a.Releaser.Status().Update(ctx, request)
}

// concludeWipeRequest ends a request with a phase and a reason.
func (a *Allocator) concludeWipeRequest(ctx context.Context, request *ops.DeviceWipeRequest, phase ops.WipeRequestPhase, reason, message string) error {
	finished := metav1.NewTime(a.now())
	status := &request.Status
	status.Phase, status.Reason, status.Message, status.FinishedAt = phase, reason, custody.BoundMessage(message), &finished
	return a.Releaser.Status().Update(ctx, request)
}

// wipeForRequest makes the request's wipes, each recorded before it is
// created, and follows the last. A wipe the coordinator refused before
// admission sent nothing: one refused for its plan, which discovery can change
// between the request and the coordinator, gets the next step, and any other
// ends the request with its reason. A wipe that was admitted and failed, or
// whose success custody does not show as the server's current proof, gets the
// next step, up to MaxRequestWipes, unless its site runs no such wipe. A wipe
// that custody shows as the current proof ends the request Succeeded: that is
// what frees the server. What shows the proof may be unreadable for the staff
// expiry after the wipe ended, and then the request ends too.
func (a *Allocator) wipeForRequest(ctx context.Context, request *ops.DeviceWipeRequest) error {
	wipes := request.Status.Wipes
	if len(wipes) == 0 {
		return a.startRequestWipe(ctx, request, 1)
	}
	current := wipes[len(wipes)-1]
	wipe := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: current.Name}, wipe); apierrors.IsNotFound(err) {
		// The record was written and the create was lost.
		return a.createRequestWipe(ctx, request, current)
	} else if err != nil {
		return err
	}
	if !ownWipe(request, wipe) {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, WipeRequestNameTaken, fmt.Sprintf("wipe %s exists and is not this request's", wipe.Name))
	}
	if !wipe.Status.Phase.Ended() {
		// A wipe refused here ends, which wakes the request again.
		return a.Custody.RefuseLostWipe(ctx, wipe.Name)
	}
	reason := wipe.Status.Reason
	admitted := wipe.Status.Admission != nil || wipe.Status.AdmittedAt != nil
	if wipe.Status.Phase == ops.PhaseSucceeded {
		gap, err := a.requestProven(ctx, request, wipe)
		if err != nil {
			// The request has no expiry of its own once it is accepted, and
			// one that never ends blocks every later one.
			if finished := wipe.Status.FinishedAt; finished != nil && a.now().Before(finished.Add(a.Custody.StaffExpiry())) {
				return err
			}
			gap = &unproven{message: fmt.Sprintf("what shows the server clean could not be read within %s: %v", a.Custody.StaffExpiry(), err), final: true}
		}
		if gap == nil {
			if err := a.recordRequestWipeEnd(ctx, request, wipe.Status.Phase, reason); err != nil {
				return err
			}
			return a.concludeWipeRequest(ctx, request, ops.WipeRequestSucceeded, WipeRequestWiped, fmt.Sprintf("Wipe %s proved the server clean.", wipe.Name))
		}
		reason = custody.ReasonWipeUnproven
		if gap.final {
			// Another wipe would end the same way.
			if err := a.recordRequestWipeEnd(ctx, request, wipe.Status.Phase, reason); err != nil {
				return err
			}
			return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, reason, fmt.Sprintf("wipe %s succeeded and does not free the server: %s", wipe.Name, gap.message))
		}
	}
	if err := a.recordRequestWipeEnd(ctx, request, wipe.Status.Phase, reason); err != nil {
		return err
	}
	switch {
	case !admitted && reason != custody.ReasonPlanMismatch:
		// Nothing was sent: the server stays as it was.
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, orDefault(reason, string(wipe.Status.Phase)),
			fmt.Sprintf("wipe %s was refused before it was admitted: %s", wipe.Name, wipe.Status.Message))
	case custody.CustodyWasLost(wipe.Status):
		// The site may still run it, so no other wipe follows.
		until := "its deadline"
		if deadline := wipe.Status.Deadline; deadline != nil {
			until = deadline.UTC().Format(time.RFC3339)
		}
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, orDefault(reason, string(wipe.Status.Phase)),
			fmt.Sprintf("Fleet lost its custody record of wipe %s after it was admitted, so nothing shows whether the disks were erased. The site may still be working on the server until %s: wait for that before you use the server or wipe it again.", wipe.Name, until))
	case reason == custody.ReasonUnsupportedKind && (wipe.Status.Evidence == nil || len(wipe.Status.Evidence.Raw) == 0):
		// The site runs no worker that takes this wipe, and sent nothing.
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonUnsupportedKind,
			fmt.Sprintf("the site refused wipe %s before it sent anything: %s", wipe.Name, wipe.Status.Message))
	case reason == custody.ReasonTargetUnsupported && !workerRan(wipe.Status.Evidence):
		// Another wipe would be refused too: a site from before a request's
		// wipes refuses each, because none names an allocation.
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, reason,
			fmt.Sprintf("the site does not support wipe %s: %s", wipe.Name, wipe.Status.Message))
	case len(request.Status.Wipes) >= ops.MaxRequestWipes:
		final := custody.ReasonWipeFailed
		if reason == custody.ReasonWipeUnproven {
			final = custody.ReasonWipeUnproven
		}
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, final, fmt.Sprintf("wipe %s, the last of %d, ended %s: %s", wipe.Name, len(request.Status.Wipes), orDefault(reason, string(wipe.Status.Phase)), wipe.Status.Message))
	}
	return a.startRequestWipe(ctx, request, current.Step+1)
}

// workerRan reports whether a failed wipe's evidence shows more than that no
// installer ran. Evidence of another form counts as if it did.
func workerRan(raw *runtime.RawExtension) bool {
	if raw == nil || len(raw.Raw) == 0 {
		return false
	}
	var evidence ops.WipeEvidence
	if json.Unmarshal(raw.Raw, &evidence) != nil || evidence.Window == nil {
		return true
	}
	evidence.PolicyDigest, evidence.Window = "", nil
	return !equality.Semantic.DeepEqual(evidence, ops.WipeEvidence{})
}

// ownWipe reports whether the wipe is the request's own: it names the
// request, and carries this request's UID.
func ownWipe(request *ops.DeviceWipeRequest, wipe *ops.DeviceWipe) bool {
	return wipe.Spec.WipeRequest != nil && wipe.Spec.WipeRequest.Name == request.Name && wipe.Labels[ops.LabelWipeRequestUID] == string(request.UID)
}

// requestWipeNameTaken returns the name of a wipe the request would make that
// exists and is not the request's own, or "".
func (a *Allocator) requestWipeNameTaken(ctx context.Context, request *ops.DeviceWipeRequest) (string, error) {
	for step := int32(1); step <= ops.MaxRequestWipes; step++ {
		wipe := &ops.DeviceWipe{}
		name := custody.WipeName(request.Name, step)
		if err := a.Releaser.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: name}, wipe); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return "", err
		}
		if !ownWipe(request, wipe) {
			return name, nil
		}
	}
	return "", nil
}

// capacitiesOf counts the capacities that name the Device.
func (a *Allocator) capacitiesOf(ctx context.Context, device *inventory.Device) (int, error) {
	var capacities fleetv1.MachineCapacityList
	if err := a.Provider.List(ctx, &capacities, client.InNamespace(a.Namespace)); err != nil {
		return 0, err
	}
	count := 0
	for index := range capacities.Items {
		if spec := capacities.Items[index].Spec; spec.HasDevice() && spec.DeviceName() == device.Name {
			count++
		}
	}
	return count, nil
}

// unproven is why a wipe that succeeded does not free the server. final
// means another wipe would end the same way: its evidence does not prove the
// drives, or the capacity no longer matches what it proved.
type unproven struct {
	message string
	final   bool
}

// requestProven reports whether the wipe frees the server. It does when its
// evidence names each drive by serial, custody shows it as the server's
// current proof, which is what the capacity reads, and, where the manager
// serves physical customers, it proves every planned drive and proves the
// handoff the allocator checks against the capacity as it reads now. An error
// means that a record could not be read, which decides nothing.
func (a *Allocator) requestProven(ctx context.Context, request *ops.DeviceWipeRequest, wipe *ops.DeviceWipe) (*unproven, error) {
	var evidence ops.WipeEvidence
	if raw := wipe.Status.Evidence; raw == nil || json.Unmarshal(raw.Raw, &evidence) != nil || !slices.ContainsFunc(evidence.Drives, func(drive ops.DriveWipeEvidence) bool { return drive.SerialNumber != "" }) {
		return &unproven{message: "its evidence names no drive by serial number", final: true}, nil
	}
	pin := request.Status.Acceptance.Pin
	if pin.Physical {
		if err := custody.PhysicalWipeProven(wipe, wipe.Status.Evidence); err != nil {
			return &unproven{message: err.Error(), final: true}, nil
		}
	}
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: request.Spec.DeviceRef.Name}, state); apierrors.IsNotFound(err) {
		return &unproven{message: "the Device has no custody", final: true}, nil
	} else if err != nil {
		return nil, err
	}
	fence := wipe.Status.Fence
	if wipe.Status.Admission != nil {
		fence = wipe.Status.Admission.Fence
	}
	if err := custody.CurrentProof(&state.Spec, wipe.Name, fence); err != nil {
		return &unproven{message: err.Error()}, nil
	}
	if !pin.Physical {
		return nil, nil
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: request.Spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return &unproven{message: "the Device was deleted", final: true}, nil
	} else if err != nil {
		return nil, err
	}
	current, err := a.capacityPin(ctx, device)
	if err != nil && !errors.Is(err, errNoPin) && !errors.Is(err, ErrAllocationOnly) {
		return nil, err
	} else if err != nil {
		return &unproven{message: fmt.Sprintf("the server's capacity cannot be read as the allocator reads it: %v", err), final: true}, nil
	}
	if err := custody.WipeProvesHandoff(device, current.CleaningPolicy, current.Drives, wipe, fence, wipe.Status.Evidence); err != nil {
		return &unproven{message: fmt.Sprintf("the allocator would not take the wipe as the server's proof: %v", err), final: true}, nil
	}
	return nil, nil
}

// recordRequestWipeEnd records how the request's last wipe ended.
func (a *Allocator) recordRequestWipeEnd(ctx context.Context, request *ops.DeviceWipeRequest, phase ops.Phase, reason string) error {
	last := &request.Status.Wipes[len(request.Status.Wipes)-1]
	if last.Phase == phase && last.Reason == reason {
		return nil
	}
	last.Phase, last.Reason = phase, reason
	return a.Releaser.Status().Update(ctx, request)
}

// startRequestWipe makes the request's wipe of the step. It first checks,
// from live reads, that nothing but the request's own earlier wipes ran on
// the server since the acceptance, and that the capacity still gives the
// cleaning policy, drives and boot interface the request accepted. Then it
// records the wipe with custody's fence, which the coordinator admits it at,
// and creates it.
func (a *Allocator) startRequestWipe(ctx context.Context, request *ops.DeviceWipeRequest, step int32) error {
	accepted := request.Status.Acceptance
	if accepted == nil {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonWipeRequestMismatch, "the request records no acceptance")
	}
	if len(request.Status.Wipes) >= ops.MaxRequestWipes {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonWipeFailed, "the request made its last wipe")
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: request.Spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonDeviceIdentityMismatch, "the Device was deleted")
	} else if err != nil {
		return err
	}
	if string(device.UID) != request.Labels[ops.LabelDeviceUID] {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonDeviceIdentityMismatch, "the Device was deleted and recorded again")
	}
	if !device.DeletionTimestamp.IsZero() {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonDeviceIdentityMismatch, "the Device is being deleted")
	}
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: device.Name}, state); apierrors.IsNotFound(err) {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, WipeRequestNotFree, "the Device has no custody")
	} else if err != nil {
		return err
	}
	if active := state.Spec.ActiveOperation; active != nil && len(request.Status.Wipes) != 0 && active.Kind == "DeviceWipe" && active.Name == request.Status.Wipes[len(request.Status.Wipes)-1].Name {
		// Custody still names the request's own last wipe. It wakes the
		// request when it ends the wipe.
		return nil
	}
	if changed := custody.RanSince(request, request.Status.Wipes, &state.Spec); changed != "" {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, WipeRequestServerChanged, changed)
	}
	if a.BootAddresses != nil {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, WipeRequestBootAddressClaims, "this manager gives out boot addresses from claims, which only a release's wipes make")
	}
	if count, err := a.capacitiesOf(ctx, device); err != nil {
		return err
	} else if count != 1 {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, WipeRequestServerChanged, fmt.Sprintf("%d capacities name the Device now, so its cleaning policy is not known", count))
	}
	pin := accepted.Pin
	if now, err := a.capacityPin(ctx, device); err != nil && !errors.Is(err, errNoPin) && !errors.Is(err, ErrAllocationOnly) {
		return err
	} else if err != nil || now.CleaningPolicy.CleaningPolicyReference != pin.CleaningPolicy.CleaningPolicyReference || now.BootInterface != pin.BootInterface || !equality.Semantic.DeepEqual(now.Drives, pin.Drives) {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, WipeRequestServerChanged,
			"the server's capacity no longer gives the cleaning policy, drives and boot interface the request accepted, so its wipe would not free the server; create a new request")
	}
	plan, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(device), nil)
	if err != nil {
		return fmt.Errorf("plan the request's wipe: %w", err)
	}
	if len(plan) == 0 {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonNoDriveToWipe, "the plan for the server covers no drive, so a wipe would prove nothing")
	}
	if blocked := blockedReason(plan, cleaning.StorageOf(device), pin.CleaningPolicy); blocked != nil {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, blocked.Reason, blocked.Message)
	}
	if err := a.networkBootOffered(ctx, device); errors.Is(err, ErrNoWipeMethod) {
		return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonNoWipeMethod, "the site offers no network boot, the only method a wipe uses")
	} else if err != nil {
		return err
	}
	reference := ops.RequestWipe{Name: custody.WipeName(request.Name, step), Step: step, Fence: state.Spec.Fence}
	request.Status.Wipes = append(request.Status.Wipes, reference)
	if err := a.Releaser.Status().Update(ctx, request); err != nil {
		return err
	}
	return a.createRequestWipe(ctx, request, reference)
}

// concludeLostDevice ends a request whose Device is gone, being deleted or
// recorded again and whose recorded wipe does not exist. While custody still runs that wipe,
// its object was deleted and the site may be erasing drives, so the request
// waits for custody to end it.
func (a *Allocator) concludeLostDevice(ctx context.Context, request *ops.DeviceWipeRequest, reference ops.RequestWipe) error {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: request.Spec.DeviceRef.Name}, state); client.IgnoreNotFound(err) != nil {
		return err
	}
	if active := state.Spec.ActiveOperation; active != nil && active.Kind == "DeviceWipe" && active.Name == reference.Name {
		return nil
	}
	return a.concludeWipeRequest(ctx, request, ops.WipeRequestFailed, custody.ReasonDeviceIdentityMismatch, fmt.Sprintf("wipe %s does not exist, and the Device was deleted or recorded again", reference.Name))
}

// createRequestWipe creates the recorded wipe, or accepts the one a lost
// answer left, when it is the request's own and keeps the plan it was made
// with. A Device that is gone, being deleted or recorded again has no server to
// wipe, so the request ends.
func (a *Allocator) createRequestWipe(ctx context.Context, request *ops.DeviceWipeRequest, reference ops.RequestWipe) error {
	accepted := request.Status.Acceptance
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: request.Spec.DeviceRef.Name}, device); client.IgnoreNotFound(err) != nil {
		return err
	} else if err != nil || !device.DeletionTimestamp.IsZero() || string(device.UID) != request.Labels[ops.LabelDeviceUID] {
		return a.concludeLostDevice(ctx, request, reference)
	}
	pin := accepted.Pin
	plan, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(device), nil)
	if err != nil {
		return fmt.Errorf("plan the request's wipe: %w", err)
	}
	wipe := &ops.DeviceWipe{
		ObjectMeta: metav1.ObjectMeta{Name: reference.Name, Namespace: a.Namespace,
			Labels: map[string]string{ops.LabelDeviceUID: request.Labels[ops.LabelDeviceUID], ops.LabelWipeRequestUID: string(request.UID)}},
		Spec: ops.DeviceWipeSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: a.ReleaseCreator, DeviceRef: ops.DeviceReference{Name: request.Spec.DeviceRef.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: request.Spec.Authority.ServiceRequest.Reason}}},
			Step:          reference.Step,
			Policy:        pin.CleaningPolicy.CleaningPolicyReference,
			Assurance:     pin.CleaningPolicy.Spec.Assurance,
			Drives:        plan,
			BootInterface: pin.BootInterface,
			WipeRequest:   &ops.LocalReference{Name: request.Name},
		},
	}
	// A wipe whose create answer was lost keeps the plan it was made with.
	existing := &ops.DeviceWipe{}
	if err := a.Releaser.Get(ctx, client.ObjectKeyFromObject(wipe), existing); err == nil {
		wipe.Spec.Drives = existing.Spec.Drives
		return matchExisting(wipe, existing)
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	return a.createOnce(ctx, a.Releaser, wipe, &ops.DeviceWipe{})
}
