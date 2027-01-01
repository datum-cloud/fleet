package custody

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
)

// ReasonWipeRequestMismatch means a free server's wipe is not one its
// DeviceWipeRequest accepted: the request is missing, changed, ended, for
// another Device, or does not list the wipe.
const ReasonWipeRequestMismatch = "WipeRequestMismatch"

// checkRequestWipe admits a free server's wipe only for the DeviceWipeRequest
// it names, while that request is accepted, unchanged, not ended and lists
// the wipe, for the same Device incarnation, and only if its plan is exactly
// what the shared planner makes from the request's pin and the drives
// discovery reports now, and only at the custody fence the request made it
// at. The row admits it from holder None only; it is also refused for a
// Device that left Active or is being deleted since the request was accepted,
// and while any record shows the server in a customer's use, which custody with no holder
// does not rule out.
func checkRequestWipe(ctx context.Context, admission *Admission) *Refusal {
	wipe := admission.Operation.(*ops.DeviceWipe)
	reference := wipe.Spec.WipeRequest
	switch {
	case reference == nil || wipe.Spec.Authority.ServiceRequest == nil:
		return refuse(ReasonWipeRequestMismatch, "a wipe with a service request is a free server's wipe, and names its DeviceWipeRequest")
	case wipe.Spec.Authority.AllocationRef != nil || wipe.Spec.Recovery != nil:
		return refuse(ReasonWipeRequestMismatch, "a free server's wipe names no allocation and no recovery")
	}
	name := reference.Name
	request := &ops.DeviceWipeRequest{}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: wipe.Namespace, Name: name}, request); apierrors.IsNotFound(err) {
		return refuse(ReasonWipeRequestMismatch, "wipe request %s does not exist", quoteBounded(name))
	} else if err != nil {
		return undecided(ReasonWipeRequestMismatch, "waiting: wipe request %s could not be read: %v", quoteBounded(name), err)
	}
	accepted := request.Status.Acceptance
	switch {
	case accepted == nil:
		return refuse(ReasonWipeRequestMismatch, "wipe request %s recorded no acceptance", quoteBounded(name))
	case request.Status.Phase != ops.WipeRequestWiping:
		return refuse(ReasonWipeRequestMismatch, "wipe request %s is %s, not Wiping", quoteBounded(name), request.Status.Phase)
	}
	index := slices.IndexFunc(request.Status.Wipes, func(recorded ops.RequestWipe) bool {
		return recorded.Name == wipe.Name && recorded.Step == wipe.Spec.Step
	})
	if index < 0 {
		return refuse(ReasonWipeRequestMismatch, "wipe request %s does not list this wipe", quoteBounded(name))
	}
	if wipe.Labels[ops.LabelWipeRequestUID] != string(request.UID) {
		return refuse(ReasonWipeRequestMismatch, "the wipe was made for an earlier wipe request named %s", quoteBounded(name))
	}
	// Nothing was admitted since the request made the wipe, so the wipe
	// never runs over an operation that ran after the request looked.
	if expected := request.Status.Wipes[index].Fence; admission.Custody.Spec.Fence != expected {
		return refuse(ReasonWipeRequestMismatch, "custody's fence is %d, and wipe request %s made the wipe at fence %d: an operation ran since", admission.Custody.Spec.Fence, quoteBounded(name), expected)
	}
	// The fence alone does not show an operation that already had the fence
	// when the request recorded the wipe.
	resets, err := BMCResets(ctx, admission.Reader, admission.Device)
	if err != nil {
		return undecided(ReasonWipeRequestMismatch, "waiting: the server's BMC resets could not be read: %v", err)
	}
	if ran := RanSince(request, request.Status.Wipes[:index], resets, &admission.Custody.Spec); ran != "" {
		return refuse(ReasonWipeRequestMismatch, "%s", ran)
	}
	if digest, err := SpecDigest(request.Spec); err != nil || digest != accepted.InputDigest {
		return refuse(ReasonWipeRequestMismatch, "wipe request %s changed since it was accepted", quoteBounded(name))
	}
	if request.Spec.DeviceRef != wipe.Spec.DeviceRef || request.Labels[ops.LabelDeviceUID] != wipe.Labels[ops.LabelDeviceUID] || wipe.Labels[ops.LabelDeviceUID] != string(admission.Device.UID) {
		return refuse(ReasonWipeRequestMismatch, "the wipe is for another Device than wipe request %s", quoteBounded(name))
	}
	if state := NotActive(admission.Device); state != "" {
		return refuse(ReasonDeviceNotActive, "the Device is %s", state)
	}
	if refusal := checkNoOccupant(ctx, admission); refusal != nil {
		return refusal
	}
	if record, err := InUseElsewhere(ctx, admission.Reader, admission.Device); err != nil {
		return undecided(ReasonHolderMismatch, "waiting: whether a customer uses the server could not be read: %v", err)
	} else if record != "" {
		return refuse(ReasonHolderMismatch, "%s shows the server may be in a customer's use", record)
	}
	if refusal := storageUnread(admission.Device, ReasonPlanMismatch); refusal != nil {
		return refusal
	}
	pin := accepted.Pin
	plan, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(admission.Device), nil)
	if err != nil {
		return refuse(ReasonPlanMismatch, "the wipe cannot be planned: %v", err)
	}
	if wipe.Spec.Policy != pin.CleaningPolicy.CleaningPolicyReference || wipe.Spec.Assurance != pin.CleaningPolicy.Spec.Assurance || wipe.Spec.BootInterface != pin.BootInterface || !equality.Semantic.DeepEqual(wipe.Spec.Drives, plan) {
		return refuse(ReasonPlanMismatch, "the wipe's plan differs from the plan its request and current discovery give")
	}
	return nil
}

// RanSince returns what ran on the server since the request was accepted, or
// "". wipes are the request's wipes made so far, and resets the Device's BMC
// resets. Custody runs nothing, and its last result is the last of those
// wipes that was admitted, or one from before the acceptance. Every rise of
// the fence since then is a BMC reset's, which touches no drive.
//
// A rise that no reset accounts for is another operation's, also when its
// record is gone.
func RanSince(request *ops.DeviceWipeRequest, wipes []ops.RequestWipe, resets []ops.DeviceBMCReset, spec *ops.DeviceCustodySpec) string {
	if active := spec.ActiveOperation; active != nil {
		return fmt.Sprintf("%s %s is running on the server", active.Kind, active.Name)
	}
	// Every operation but a BMC one replaces the last result when it ends.
	since, made, last := request.Status.Acceptance.Fence, "the request was accepted", spec.LastResult
	if own := OwnResult(wipes, spec); own != nil {
		since, made = own.Fence, "wipe "+own.Name
	} else if last != nil && last.Fence > since {
		return fmt.Sprintf("%s %s ran on the server since the request was accepted", last.Kind, last.Name)
	}
	rises := map[int64]bool{}
	account := func(result *ops.OperationResult) {
		rises[result.Fence] = true
		if endRaisedFence(result) {
			rises[result.Fence+1] = true
		}
	}
	if last != nil && last.Fence == since && endRaisedFence(last) {
		rises[since+1] = true
	}
	if bmc := spec.LastBMCResult; bmc != nil && bmc.Kind == "DeviceBMCReset" {
		account(bmc)
	}
	for index := range resets {
		if status := &resets[index].Status; status.Admission != nil && status.Phase.Ended() {
			account(&ops.OperationResult{Fence: status.Admission.Fence, Phase: status.Phase, Reason: status.Reason})
		}
	}
	for fence := since + 1; fence <= spec.Fence; fence++ {
		if !rises[fence] {
			return fmt.Sprintf("custody's fence rose to %d after %s, and no BMC reset accounts for it: another operation ran on the server since", fence, made)
		}
	}
	if spec.Fence < since {
		return fmt.Sprintf("custody's fence is %d, below the %d at which %s", spec.Fence, since, made)
	}
	return ""
}

// OwnResult returns custody's last result when it is one of the wipes, at a
// fence above the one that wipe was made at, or nil.
func OwnResult(wipes []ops.RequestWipe, spec *ops.DeviceCustodySpec) *ops.OperationResult {
	last := spec.LastResult
	if last == nil || last.Kind != "DeviceWipe" || !slices.ContainsFunc(wipes, func(made ops.RequestWipe) bool { return made.Name == last.Name && last.Fence > made.Fence }) {
		return nil
	}
	return last
}

// BMCResets returns the Device incarnation's BMC resets.
func BMCResets(ctx context.Context, reader client.Reader, device *inventory.Device) ([]ops.DeviceBMCReset, error) {
	var list ops.DeviceBMCResetList
	if err := reader.List(ctx, &list, client.InNamespace(device.Namespace)); meta.IsNoMatchError(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(reset ops.DeviceBMCReset) bool {
		return reset.Spec.DeviceRef.Name != device.Name || reset.Labels[ops.LabelDeviceUID] != string(device.UID)
	}), nil
}

// endRaisedFence reports whether the result is one failActive records, which
// raises the fence. A site can report these reasons too, without a rise.
func endRaisedFence(result *ops.OperationResult) bool {
	return result.Phase == ops.PhaseFailed && (result.Reason == ReasonDeadlineExceeded || result.Reason == ReasonInvalidEvidence)
}

// NotActive says why the Device's server is not in service, or "". A Device
// that is being deleted leaves service whatever its lifecycle reads: a
// finalizer can hold it for any time.
func NotActive(device *inventory.Device) string {
	if !device.DeletionTimestamp.IsZero() {
		return "being deleted"
	}
	if lifecycle := inventory.LifecycleOf(device); lifecycle != inventory.DeviceActive {
		return string(lifecycle)
	}
	return ""
}

const lostRunningWipe = "Fleet lost its custody record of the wipe and the Device was deleted while the wipe may have run, so nothing shows whether the disks were erased; the site may still be working on the server until the wipe's deadline, so wait for that before using the server again"

// RefuseLostWipe ends a free server's wipe that nothing else can end, with
// DeviceIdentityMismatch: one that was not admitted and whose Device is gone,
// being deleted or recorded again, and one that may be running and whose
// custody and Device are both gone. The coordinator decides no operation of a
// Device that is gone.
//
// Once the refusal of a wipe that was not admitted is written, the wipe never
// runs, also when an admission is
// in flight. An admission records itself in the wipe's status before custody
// names the wipe, and both writes to the status carry its resourceVersion, so
// one of them loses. An admission that loses admits nothing. A refusal that
// loses returns the conflict, and the caller tries again: the next call
// refuses the wipe, unless custody names it by then. An admission recorded
// before the refusal's read may still make custody name the ended wipe: the
// courier delivers no ended operation, and custody ends it at its deadline.
// admitOne reads the Device again before custody names the wipe, so an
// admission recorded for a Device that is already lost goes no further.
//
// A wipe that custody names is left to end by its result or its deadline. One
// that was admitted, and whose custody and Device are both gone, has neither.
// It ends Failed and keeps what its admission recorded, because it may have run
// and its site may still be working until that deadline.
func (c *Coordinator) RefuseLostWipe(ctx context.Context, name string) error {
	wipe := &ops.DeviceWipe{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: name}, wipe); err != nil {
		return client.IgnoreNotFound(err)
	}
	running := wipe.Status.Phase.Running()
	if phase := wipe.Status.Phase; phase != "" && phase != ops.PhasePending && !running {
		return nil
	}
	device, err := c.device(ctx, wipe.Spec.DeviceRef.Name)
	// While a Device has the name, the coordinator decides a running wipe
	// whose custody was lost.
	if err != nil || (running && device != nil) || (device != nil && device.DeletionTimestamp.IsZero() && string(device.UID) == wipe.Labels[ops.LabelDeviceUID]) {
		return err
	}
	// Custody may name the wipe before the wipe's status says so.
	custody := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: wipe.Namespace, Name: wipe.Spec.DeviceRef.Name}, custody); client.IgnoreNotFound(err) != nil {
		return err
	}
	if active := custody.Spec.ActiveOperation; active != nil && active.Kind == "DeviceWipe" && active.Name == wipe.Name {
		return nil
	}
	// Custody may also have recorded the wipe's end, which the coordinator
	// still copies to the wipe.
	if last := custody.Spec.LastResult; running && last != nil && last.Kind == "DeviceWipe" && last.Name == wipe.Name && admittedAt(wipe, last.Fence) {
		return nil
	}
	// Not writeStatus: it reports a conflict as done, and nothing else would
	// refuse the wipe then.
	finished := metav1.NewTime(c.now())
	if running {
		// The rest of the status may be the only record left of the run.
		status := &wipe.Status
		status.Phase, status.Reason, status.Message, status.FinishedAt = ops.PhaseFailed, ReasonDeviceIdentityMismatch, lostRunningWipe, &finished
		status.Steps = CloseSteps(status.Steps, ops.StepUnknown, finished)
		status.Progress, status.Waiting, status.Conditions = nil, nil, custodyLost(wipe, ReasonDeviceIdentityMismatch, finished)
		status.Outcome = lostOutcome(c.Registry.Kind("DeviceWipe"), wipe, ops.PhaseFailed, ReasonDeviceIdentityMismatch, c.now())
		return client.IgnoreNotFound(c.Client.Status().Update(ctx, wipe))
	}
	wipe.Status = ops.OperationStatus{Phase: ops.PhaseFailed, Reason: ReasonDeviceIdentityMismatch, Message: "the Device was deleted before the wipe was admitted", FinishedAt: &finished,
		Outcome: unadmittedOutcome(c.Registry.Kind("DeviceWipe"), wipe, ops.PhaseFailed, ReasonDeviceIdentityMismatch, false)}
	return client.IgnoreNotFound(c.Client.Status().Update(ctx, wipe))
}

// CurrentProof reports why custody does not show the named wipe as the
// server's current proof, or nil when it does: custody's current result is
// that wipe, Succeeded, at its fence, with evidence that names each drive by
// serial number, and no later record ended its proof. This is what the
// capacity's Available condition reads, so a wipe that passes it frees the
// server as a release's wipe does.
func CurrentProof(spec *ops.DeviceCustodySpec, wipe string, fence int64) error {
	last := CurrentResult(spec)
	switch {
	case last == nil || last.Kind != "DeviceWipe" || last.Name != wipe || last.Fence != fence:
		return fmt.Errorf("custody's current result is not wipe %s", wipe)
	case last.Phase != ops.PhaseSucceeded:
		return fmt.Errorf("custody records wipe %s as %s: %s", wipe, last.Phase, last.Message)
	case !wiped(spec):
		return fmt.Errorf("wipe %s's evidence does not name each drive by serial number", wipe)
	}
	if ended := unproven(spec); ended != "" {
		return fmt.Errorf("wipe %s no longer proves the server clean: %s", wipe, ended)
	}
	return nil
}

// InUseElsewhere returns a record that shows the Device's server may be in a
// customer's use, whatever this Device's custody says, or "": an allocation
// that is not Released and names the Device, under any incarnation, or pins
// one of its drives; or the custody of another Device that shares this
// server's system UUID, serial number or a drive and is held or runs an
// operation. A Device recorded again, under its name or another, is so never
// taken for a free server while the server it was serves a customer.
func InUseElsewhere(ctx context.Context, reader client.Reader, device *inventory.Device) (string, error) {
	server := serverOf(device)
	var allocations metal.MachineAllocationList
	if err := reader.List(ctx, &allocations, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	for index := range allocations.Items {
		allocation := &allocations.Items[index]
		if allocation.Status.Phase == metal.AllocationReleased {
			continue
		}
		var pinned ops.HeldServer
		for _, drive := range allocation.Spec.Drives {
			pinned.DriveSerials = addIdentity(pinned.DriveSerials, drive.SerialNumber)
		}
		if allocation.Spec.DeviceRef.Name == device.Name || sameServer(pinned, server) {
			return "allocation " + allocation.Name, nil
		}
	}
	var devices inventory.DeviceList
	if err := reader.List(ctx, &devices, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	byName := make(map[string]*inventory.Device, len(devices.Items))
	for index := range devices.Items {
		byName[devices.Items[index].Name] = &devices.Items[index]
	}
	var custodies ops.DeviceCustodyList
	if err := reader.List(ctx, &custodies, client.InNamespace(device.Namespace)); err != nil {
		return "", err
	}
	for index := range custodies.Items {
		other := &custodies.Items[index]
		if other.Name == device.Name || (other.Spec.Holder.Type == ops.HolderNone && other.Spec.ActiveOperation == nil) {
			continue
		}
		identities := serverOf(byName[other.Name])
		if held := other.Spec.Held; held != nil {
			identities = ops.HeldServer{SystemUUIDs: addIdentity(slices.Clone(identities.SystemUUIDs), held.SystemUUIDs...),
				SerialNumbers: addIdentity(slices.Clone(identities.SerialNumbers), held.SerialNumbers...), DriveSerials: addIdentity(slices.Clone(identities.DriveSerials), held.DriveSerials...)}
		}
		if sameServer(identities, server) {
			return "custody " + other.Name, nil
		}
	}
	return "", nil
}
