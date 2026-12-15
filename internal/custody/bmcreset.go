package custody

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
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
)

const bmcResetEvidenceLimit = 1024

func DeviceBMCResetKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceBMCReset"),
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
			{Name: ReasonResetTypeNotOffered, RaisedBy: RaisedByWorker},
			{Name: ReasonBMCManagerUnproven, RaisedBy: RaisedByWorker},
			{Name: ReasonBMCBusy, RaisedBy: RaisedByWorker},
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

func checkBMCReset(_ context.Context, admission *Admission) *Refusal {
	if admission.Row.Creator == CreatorReleaseController && !admission.Operation.(*ops.DeviceBMCReset).Spec.OnlyIfHung {
		return refuse(ReasonCreatorNotPermitted, "the release controller may reset a BMC only with onlyIfHung")
	}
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
	return nil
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
