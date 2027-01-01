package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	BMCResetDeadline    = 15 * time.Minute
	BMCResetAdmitWithin = 15 * time.Minute
)

const (
	ReasonBMCManagerUnproven = "BMCManagerUnproven"
	ReasonBMCBusy            = "BMCBusy"
	ReasonBMCResetUnproven   = "BMCResetUnproven"
	ReasonBMCAnswered        = "BMCAnswered"
	ReasonIPMINotAllowed     = "IPMINotAllowed"
	ReasonIPMIResetNotSent   = "IPMIResetNotSent"
	ReasonBMCNotHung         = "BMCNotHung"
)

const bmcResetEvidenceLimit = 1024

func DeviceBMCResetKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceBMCReset"),
		Outcome: OutcomeBMCReset,
		New:     func() ops.Operation { return &ops.DeviceBMCReset{} },
		NewList: func() client.ObjectList { return &ops.DeviceBMCResetList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceBMCResetList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceBMCReset).Spec)
		},
		Naming:      GeneratedName,
		Deadline:    BMCResetDeadline,
		BMCOnly:     true,
		AdmitWithin: BMCResetAdmitWithin,
		Check:       checkBMCReset,
		Reasons: []Reason{
			{Name: ReasonSystemUUIDNotRecorded, RaisedBy: RaisedByCoordinator},
			{Name: ReasonSystemUUIDMismatch, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDiscoveryNotCurrent, RaisedBy: RaisedByCoordinator},
			{Name: ReasonBMCNotHung, RaisedBy: RaisedByCoordinator},
			{Name: ReasonResetTypeNotOffered, RaisedBy: RaisedByWorker},
			{Name: ReasonBMCManagerUnproven, RaisedBy: RaisedByWorker},
			{Name: ReasonBMCBusy, RaisedBy: RaisedByBoth},
			{Name: ReasonBMCResetUnproven, RaisedBy: RaisedByWorker},
			{Name: ReasonBMCAnswered, RaisedBy: RaisedByWorker},
			{Name: ReasonIPMINotAllowed, RaisedBy: RaisedByWorker},
			{Name: ReasonIPMIResetNotSent, RaisedBy: RaisedByWorker},
		},
		SnapshotExtra: func(admission *Admission) map[string]string {
			if system := discoveredSystem(admission.Device); system != nil {
				return map[string]string{SnapshotSystemID: system.ID}
			}
			return nil
		},
		Evidence:         StrictEvidence(bmcResetEvidenceLimit, validateBMCResetEvidence),
		EvidenceRequired: true,
		ProvesSuccess:    TypedProof(proveBMCReset),
	}
}

func BMCResetRules() []Rule {
	holders := []ops.HolderType{ops.HolderNone, ops.HolderService, ops.HolderAllocation, ops.HolderRelease}
	return []Rule{
		{Kind: "DeviceBMCReset", Creator: CreatorStaff, Authority: AuthorityService, Holders: holders},
		{Kind: "DeviceBMCReset", Creator: CreatorReleaseController, Authority: AuthorityService, Holders: holders, Queue: true},
	}
}

func checkBMCReset(ctx context.Context, admission *Admission) *Refusal {
	recorded := admission.Device.Spec.Identity.SystemUUID
	if recorded == "" {
		return refuse(ReasonSystemUUIDNotRecorded, "the Device has no system UUID on record")
	}
	if expected := admission.Operation.(*ops.DeviceBMCReset).Spec.ExpectedSystemUUID; !strings.EqualFold(expected, recorded) {
		return refuse(ReasonSystemUUIDMismatch, "expectedSystemUUID %s is not the recorded system UUID", expected)
	}
	device := admission.Device
	discovery := device.Status.Discovery
	if discovery == nil || discovery.Inventory == nil || device.Spec.BMC == nil || discovery.Inventory.Endpoint != device.Spec.BMC.Endpoint || discoveredSystem(device) == nil {
		return refuse(ReasonDiscoveryNotCurrent, "discovery has never read the system with the recorded UUID at the current BMC endpoint, so nothing shows which server this BMC manages")
	}
	if admission.Row.Creator == CreatorReleaseController {
		return checkAutomaticBMCReset(ctx, admission)
	}
	return nil
}

func checkAutomaticBMCReset(ctx context.Context, admission *Admission) *Refusal {
	reset, device := admission.Operation.(*ops.DeviceBMCReset), admission.Device
	if !reset.Spec.OnlyIfHung {
		return refuse(ReasonCreatorNotPermitted, "the release controller may reset a BMC only with onlyIfHung")
	}
	switch fault := BMCFault(device); {
	case fault == ReasonBMCSystemUnanswered:
	case fault == ReasonBMCRedfishStuck && reset.Spec.Method == ops.BMCResetIPMI:
	default:
		return refuse(ReasonBMCNotHung, "discovery does not report that this BMC hangs, or that its Redfish service is stuck and the reset uses IPMI, and the release controller may reset no other BMC")
	}
	// The site sends a Redfish reset only once it read that nothing is in use,
	// and never sends IPMI in its place.
	if reset.Spec.Method == ops.BMCResetRedfish {
		return nil
	}
	switch wipe, err := BMCEraseMayRun(ctx, admission.Reader, device, admission.Custody, admission.Now); {
	case err != nil:
		return &Refusal{Reason: ReasonBMCBusy, Message: "whether the BMC may still run an erase that Fleet started could not be read", Retry: true, Cause: err}
	case wipe != "":
		return refuse(ReasonBMCBusy, "the BMC may still run an erase that wipe %s started, so Fleet does not reset it by itself", wipe)
	}
	return nil
}

// BMCEraseMayRun returns the name of a wipe that may have left an erase
// running on the server's BMC, or nothing when the records show none. The BMC
// goes on with an erase after its wipe ended without following it to its end.
//
// No record says when such an erase was sent, only that it was before the
// wipe ended. The site has the BMC erase one drive at a time, so the erase
// may run for as long after that as the policy allows the slowest drive that
// has no proof. A record that does not say how long gets the longest time a
// wipe may allow its drives.
//
// The site of a wipe whose custody was lost may send an erase after the wipe
// ended here, until the wipe's own deadline. So may the site of one that has not
// ended, which nothing may ever end once its Device is gone. The time then
// counts from that deadline, so it always passes.
func BMCEraseMayRun(ctx context.Context, reader client.Reader, device *inventory.Device, state *ops.DeviceCustody, now time.Time) (string, error) {
	wipe, _, err := BMCEraseMayRunUntil(ctx, reader, device, state, now)
	return wipe, err
}

// BMCEraseMayRunUntil is BMCEraseMayRun, and when that wipe's erase has ended
// at the latest. Of several such wipes it names the one with the latest time.
// The time is zero when no record bounds it.
func BMCEraseMayRunUntil(ctx context.Context, reader client.Reader, device *inventory.Device, state *ops.DeviceCustody, now time.Time) (string, time.Time, error) {
	var list ops.DeviceWipeList
	if err := reader.List(ctx, &list, client.InNamespace(state.Namespace)); err != nil {
		return "", time.Time{}, fmt.Errorf("list wipes: %w", err)
	}
	// The site sends an erase only while the BMC runs no task, so a wipe
	// whose own erases all ended shows that every earlier one had.
	var idle time.Time
	var unproven []*ops.DeviceWipe
	last := state.Spec.LastResult
	recorded := last == nil || last.Kind != "DeviceWipe"
	for index := range list.Items {
		wipe := &list.Items[index]
		status := &wipe.Status
		recorded = recorded || wipe.Name == last.Name && admittedAt(wipe, last.Fence)
		sameServer := status.Snapshot != nil && device.Spec.Identity.SystemUUID != "" && strings.EqualFold(status.Snapshot.SystemUUID, device.Spec.Identity.SystemUUID)
		if wipe.Labels[ops.LabelDeviceUID] != string(device.UID) && !sameServer {
			continue
		}
		drives, _ := BMCDrives(wipe.Spec.Drives)
		switch {
		case len(drives) == 0:
		case status.Phase == ops.PhaseSucceeded || status.Phase == ops.PhaseFailed && len(unerased(wipe)) == 0:
			if status.FinishedAt != nil && status.FinishedAt.After(idle) {
				idle = status.FinishedAt.Time
			}
		case status.Phase.Running() || mayHaveRun(*status):
			unproven = append(unproven, wipe)
		}
	}
	name, until := "", time.Time{}
	for _, wipe := range unproven {
		lastSent := wipe.Status.FinishedAt
		if deadline := wipe.Status.Deadline; lastSent == nil || CustodyWasLost(wipe.Status) && deadline != nil && deadline.After(lastSent.Time) {
			lastSent = deadline
		}
		if lastSent == nil {
			return wipe.Name, time.Time{}, nil
		}
		if end := lastSent.Add(slowest(unerased(wipe))); lastSent.After(idle) && now.Before(end) && end.After(until) {
			name, until = wipe.Name, end
		}
	}
	// A deleted wipe no longer says which drives it planned.
	if !recorded && mayHaveRun(ops.OperationStatus{Phase: last.Phase, Reason: last.Reason, Admission: &ops.OperationAdmission{Fence: last.Fence}}) {
		if end := last.FinishedAt.Add(slowest(nil)); now.Before(end) && end.After(until) {
			name, until = last.Name, end
		}
	}
	return name, until, nil
}

// mayHaveRun is Unproven, and also a wipe that a newer operation overtook.
// Every other failure is a refusal, made before the wipe sent anything or
// after its last BMC erase ended.
func mayHaveRun(status ops.OperationStatus) bool {
	return Unproven(status) || status.Phase == ops.PhaseFailed && status.Reason == ReasonSuperseded
}

// unerased returns the drives planned for a BMC erase whose erase the wipe's
// evidence does not show ended.
func unerased(wipe *ops.DeviceWipe) []ops.PlannedDrive {
	var evidence ops.WipeEvidence
	if raw := wipe.Status.Evidence; raw != nil && json.Unmarshal(raw.Raw, &evidence) != nil {
		evidence = ops.WipeEvidence{}
	}
	drives, _ := BMCDrives(wipe.Spec.Drives)
	return slices.DeleteFunc(drives, func(planned ops.PlannedDrive) bool {
		return slices.ContainsFunc(evidence.Drives, func(drive ops.DriveWipeEvidence) bool {
			return drive.Name == planned.Name && drive.SerialNumber == planned.SerialNumber && bmcErased(planned, drive) == nil
		})
	})
}

// slowest is the longest the cleaning policy allows one of the drives.
func slowest(drives []ops.PlannedDrive) time.Duration {
	const unknown = MaxWipeDeadline - WipeDeadline
	if len(drives) == 0 {
		return unknown
	}
	var longest time.Duration
	for _, drive := range drives {
		allowed, _ := WipeTime([]ops.PlannedDrive{drive})
		if allowed <= 0 {
			return unknown
		}
		longest = max(longest, allowed)
	}
	return longest
}

// BMCFault returns why discovery could not read the Device's BMC as the
// Device now stands, or nothing when it read the BMC or has not tried.
func BMCFault(device *inventory.Device) string {
	condition := inventory.CurrentCondition(device, inventory.ConditionDiscovered)
	if condition == nil || condition.Status == metav1.ConditionTrue {
		return ""
	}
	return condition.Reason
}

func validateBMCResetEvidence(_ ops.Operation, evidence *ops.BMCResetEvidence) error {
	switch evidence.SystemBefore {
	case ops.BMCSystemAnswered, ops.BMCSystemUnanswered:
	default:
		return errors.New("systemBefore is Answered or Unanswered")
	}
	switch {
	case (evidence.Method == "" || evidence.Method == ops.BMCResetRedfish) && (evidence.ResetType == ops.ManagerGracefulRestart || evidence.ResetType == ops.ManagerForceRestart):
	case evidence.Method == ops.BMCResetIPMI && evidence.ResetType == ops.ManagerColdReset:
	default:
		return errors.New("a Redfish reset is GracefulRestart or ForceRestart, and an IPMI reset is ColdReset")
	}
	if evidence.RequestSentAt.IsZero() {
		return errors.New("requestSentAt is required")
	}
	answered := evidence.SystemAnsweredAt
	if answered != nil && (answered.IsZero() || answered.Before(evidence.RequestSentAt)) {
		return errors.New("systemAnsweredAt is not after the reset was sent")
	}
	switch evidence.Proof {
	case "":
		return nil
	case ops.BMCResetObservedOutage:
	case ops.BMCResetSystemRecovered:
		if evidence.SystemBefore != ops.BMCSystemUnanswered {
			return errors.New("proof SystemRecovered needs a System that did not answer before the reset")
		}
	default:
		return errors.New("proof is ObservedOutage or SystemRecovered")
	}
	if answered == nil {
		return fmt.Errorf("proof %s needs systemAnsweredAt", evidence.Proof)
	}
	return nil
}

func proveBMCReset(_ ops.Operation, evidence *ops.BMCResetEvidence) error {
	if evidence.Proof == "" {
		return errors.New("a BMC reset success needs proof that the BMC restarted and its System answered again")
	}
	return nil
}
