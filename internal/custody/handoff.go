package custody

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WipeProvesHandoff reports why a wipe does not show that a Device was
// cleaned for an allocation, or nil when it does. The wipe must be for this
// Device incarnation, admitted and Succeeded at the fence, unchanged since
// its admission, under the allocation's pinned policy, with the plan that
// policy and the allocation's drive manifest give for the drives discovery
// reports now, and its evidence must account for every planned drive.
//
// evidence is the wipe's result evidence: custody's last result while that
// is the wipe, or the copy in the wipe's status after it.
func WipeProvesHandoff(device *inventory.Device, policy ops.PinnedCleaningPolicy, manifest []ops.ManifestDrive, wipe *ops.DeviceWipe, fence int64, evidence *runtime.RawExtension) error {
	if device == nil || wipe == nil || device.UID == "" || fence < 1 {
		return errors.New("no wipe is named for this Device incarnation")
	}
	digest, err := SpecDigest(wipe.Spec)
	if err != nil {
		return err
	}
	status := wipe.Status
	switch {
	case wipe.Labels[ops.LabelDeviceUID] != string(device.UID), wipe.Spec.DeviceRef.Name != device.Name:
		return errors.New("the wipe is for another Device incarnation")
	case status.Phase != ops.PhaseSucceeded:
		return errors.New("the wipe did not succeed")
	case status.Admission == nil, status.Admission.Fence != fence, status.Fence != fence:
		return errors.New("the wipe was not admitted at the fence the allocation names")
	case status.InputDigest != digest:
		return errors.New("the wipe changed after it was admitted")
	case wipe.Spec.Policy != policy.CleaningPolicyReference, wipe.Spec.Assurance != policy.Spec.Assurance:
		return errors.New("the wipe ran under another cleaning policy")
	}
	plan, err := cleaning.Plan(policy.Spec, manifest, cleaning.StorageOf(device), nil)
	if err != nil || len(plan) == 0 || !equality.Semantic.DeepEqual(plan, wipe.Spec.Drives) {
		return errors.New("the wipe does not cover the current drives")
	}
	for _, drive := range plan {
		if drive.State == ops.DriveMissing || drive.State == ops.DriveUncovered {
			return errors.New("the wipe does not cover the current drives")
		}
	}
	var recorded ops.WipeEvidence
	if evidence == nil || json.Unmarshal(evidence.Raw, &recorded) != nil {
		return errors.New("the wipe's evidence is missing or for another policy")
	}
	return evidenceCoversPlan(plan, policy.Digest, recorded)
}

// evidenceCoversPlan reports why a wipe's evidence does not prove its plan,
// or nil when it does: the evidence names the policy digest and its steps,
// and its drive names are the plan's names, compared as sorted lists. A list
// of the right length is not enough: it must name each drive.
func evidenceCoversPlan(plan []ops.PlannedDrive, policyDigest string, evidence ops.WipeEvidence) error {
	if policyDigest == "" || evidence.PolicyDigest != policyDigest || len(evidence.Steps) == 0 {
		return errors.New("the wipe's evidence is missing or for another policy")
	}
	names := make([]string, 0, len(plan))
	for _, drive := range plan {
		names = append(names, drive.Name)
	}
	wiped := slices.Clone(evidence.WipedDisks)
	slices.Sort(names)
	slices.Sort(wiped)
	if len(names) == 0 || !slices.Equal(names, wiped) {
		return errors.New("the wipe's evidence does not account for every drive")
	}
	return nil
}

// checkCleanHandoff reads the wipe an allocation's clean handoff names and
// refuses unless that wipe proves the handoff. The allocation's proof is a
// claim, not evidence: the allocator checks it when it binds, and custody
// checks it again here from the wipe itself, so an installation is never
// admitted on a proof that names a wipe which is missing, failed, for
// another server or superseded by a later wipe of this one.
//
// An allocation with no proof is admitted only under UnverifiedHandoff. A
// proof that is recorded is always checked.
func checkCleanHandoff(ctx context.Context, admission *Admission, allocation *metal.MachineAllocation) *Refusal {
	proof := allocation.Spec.CleanHandoff
	if proof == nil && admission.UnverifiedHandoff {
		return nil
	}
	if proof == nil || proof.Wipe == "" || proof.Fence < 1 {
		return refuse(ReasonTargetDisks, "the allocation does not identify a clean handoff")
	}
	device := admission.Device
	// One list finds the named wipe and any later wipe of the same Device.
	// A list that fails decides nothing.
	var wipes ops.DeviceWipeList
	if err := admission.Reader.List(ctx, &wipes, client.InNamespace(device.Namespace)); err != nil {
		refusal := refuse(ReasonTargetDisks, "waiting: the Device's wipes could not be read: %v", err)
		refusal.Retry = true
		return refusal
	}
	var named *ops.DeviceWipe
	for index := range wipes.Items {
		wipe := &wipes.Items[index]
		if wipe.Name == proof.Wipe {
			named = wipe
			continue
		}
		if wipe.Spec.DeviceRef.Name != device.Name || wipe.Labels[ops.LabelDeviceUID] != string(device.UID) {
			continue
		}
		// A wipe admitted later belongs to a later release, so someone
		// held the server after the wipe the allocation names.
		if later := admittedFence(wipe.Status); later > proof.Fence {
			return refuse(ReasonTargetDisks, "the allocation's clean handoff names wipe %s, and wipe %s was admitted after it", proof.Wipe, wipe.Name)
		}
	}
	if named == nil {
		return refuse(ReasonTargetDisks, "the allocation's clean handoff names wipe %s, which does not exist", proof.Wipe)
	}
	if err := WipeProvesHandoff(device, allocation.Spec.CleaningPolicy, allocation.Spec.Drives, named, proof.Fence, named.Status.Evidence); err != nil {
		return refuse(ReasonTargetDisks, "the allocation's clean handoff is not proven by wipe %s: %v", proof.Wipe, err)
	}
	return nil
}

// admittedFence is the fence an operation was admitted at, or zero for one
// that never was.
func admittedFence(status ops.OperationStatus) int64 {
	fence := status.Fence
	if status.Admission != nil {
		fence = max(fence, status.Admission.Fence)
	}
	return fence
}
