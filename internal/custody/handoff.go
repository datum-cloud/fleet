package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	if uncleanableDrive(wipe) != nil {
		return errors.New("the wipe does not cover the current drives")
	}
	var recorded ops.WipeEvidence
	if evidence == nil || json.Unmarshal(evidence.Raw, &recorded) != nil {
		return errors.New("the wipe's evidence is missing or unreadable")
	}
	return proveWipe(wipe, &recorded)
}

// PhysicalWipeProven reports why a succeeded wipe does not show each drive of
// a physical server erased, or nil when it does. Each planned drive must be
// proven by its serial number: a list of drive names only repeats the plan.
func PhysicalWipeProven(wipe *ops.DeviceWipe, evidence *runtime.RawExtension) error {
	var recorded ops.WipeEvidence
	if evidence == nil || json.Unmarshal(evidence.Raw, &recorded) != nil {
		return errors.New("the wipe's evidence is missing or unreadable")
	}
	if err := proveWipe(wipe, &recorded); err != nil {
		return err
	}
	return WipeProvesDrives(wipe, &recorded)
}

// What an installation's status says of a clean handoff that does not hold.
// The customer reads the same of it, so it names nothing outside its own server.
const (
	UncleanServer   = "no wipe shows that this server is clean of earlier data, so it must be wiped before anything is installed"
	UncleanDrive    = "a drive of this server was used elsewhere after its wipe, so the server must be wiped again before anything is installed"
	uncheckedServer = "waiting: whether this server is clean of earlier data could not be checked"
)

// CustomerWaits reports whether a waiting installation's message is one of the
// fixed sentences written for the customer. Any other message is for staff and
// can quote a failed read.
func CustomerWaits(message string) bool {
	return message == uncheckedServer || message == uncheckedPredecessor
}

func unclean(message, format string, args ...any) *Refusal {
	return &Refusal{Reason: ReasonTargetDisks, Message: message, Detail: fmt.Sprintf(format, args...)}
}

func unchecked(format string, args ...any) *Refusal {
	refusal := unclean(uncheckedServer, format, args...)
	refusal.Retry = true
	return refusal
}

// checkCleanHandoff reads the wipe an allocation's clean handoff names and
// refuses unless that wipe proves the handoff. The allocation's proof is a
// claim, not evidence: the allocator checks it when it binds, and custody
// checks it again here from the wipe itself, so an installation is never
// admitted on a proof that names a wipe which is missing, failed, for
// another server or superseded by a later wipe of this one.
//
// An allocation with no proof is admitted when it adopted its server: a clean
// handoff proves the last tenant's data is gone, and an adopted server's
// disks hold its own consumer's workload. Under UnverifiedHandoff it is also
// admitted on a server nobody held before it, which has no last tenant. The
// setting never admits a server that EarlierHolder finds a record for.
// The adoption is the allocation's immutable spec, which only the allocator
// writes, from a marker only staff set. A proof that is recorded is always
// checked.
func checkCleanHandoff(ctx context.Context, admission *Admission, allocation *metal.MachineAllocation) *Refusal {
	proof := allocation.Spec.CleanHandoff
	if proof == nil && allocation.Spec.Adopted() {
		return nil
	}
	if proof == nil && admission.UnverifiedHandoff {
		earlier, err := EarlierHolder(ctx, admission.Reader, admission.Device, allocation.Name)
		if errors.Is(err, ErrServerUnknown) {
			return unchecked("whether the server had an earlier holder is not known: %v", err)
		}
		if err != nil {
			return unchecked("the records of the Device's earlier holders could not be read: %v", err)
		}
		if earlier != "" {
			return unclean(UncleanServer, "%s shows the server had an earlier holder, and the allocation names no verified wipe since", earlier)
		}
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
		return unchecked("the Device's wipes could not be read: %v", err)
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
			return unclean(UncleanServer, "the allocation's clean handoff names wipe %s, and wipe %s was admitted after it", proof.Wipe, wipe.Name)
		}
	}
	if named == nil {
		return unclean(UncleanServer, "the allocation's clean handoff names wipe %s, which does not exist", proof.Wipe)
	}
	err := WipeProvesHandoff(device, allocation.Spec.CleaningPolicy, allocation.Spec.Drives, named, proof.Fence, named.Status.Evidence)
	if err == nil {
		err = PhysicalWipeProven(named, named.Status.Evidence)
	}
	if err != nil {
		return unclean(UncleanServer, "the allocation's clean handoff is not proven by wipe %s: %v", proof.Wipe, err)
	}
	finished := metav1.Time{}
	if named.Status.FinishedAt != nil {
		finished = *named.Status.FinishedAt
	}
	moved, err := movedSince(ctx, admission.Reader, device, wipeProof(proof.Wipe, proof.Fence, named.Status.Evidence, finished), true)
	if err != nil {
		return unchecked("the servers that customers hold could not be read: %v", err)
	}
	if moved != "" {
		message := UncleanDrive
		if moved == unrecordedClaim {
			message = UncleanServer
		}
		return unclean(message, "the allocation's clean handoff names wipe %s: %s", proof.Wipe, moved)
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
