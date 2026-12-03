package custody

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

const CutoverJournalKey = "simulatorCutoverJournalUID"
const CutoverAuthorityKey = "simulatorCutoverAuthorityUID"
const CutoverTransferKey = "simulatorCutoverTransferSHA256"
const CutoverRevisionKey = "simulatorCutoverCustodyRevision"

const CutoverSuccessorKey = "cutoverSuccessor"

type CutoverSuccessor struct {
	SimulatorCutover
	SettledRevision string `json:"settledRevision"`
	ReceiptUID      string `json:"receiptUID"`
	GrantUID        string `json:"grantUID"`
	RecoveryDigest  string `json:"recoveryDigest"`
	InputDigest     string `json:"inputDigest"`
}

func (s CutoverSuccessor) Valid() bool {
	if s.SettledRevision == "" {
		return false
	}
	validDigest := func(value string) bool {
		decoded, err := hex.DecodeString(value)
		return err == nil && len(decoded) == 32 && strings.ToLower(value) == value
	}
	return s.SimulatorCutover.Valid() && s.Fence < math.MaxInt64-1 && s.ReceiptUID != "" && s.GrantUID != "" && validDigest(s.RecoveryDigest) && strings.HasPrefix(s.InputDigest, "sha256:") && validDigest(strings.TrimPrefix(s.InputDigest, "sha256:"))
}
func (s CutoverSuccessor) Pin() string {
	data, _ := json.Marshal(s)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
func (s CutoverSuccessor) WritePins(extra map[string]string) {
	extra[CutoverRevisionKey] = s.Revision
	extra["cutoverDigests"] = s.Transfer + ":" + s.RecoveryDigest
	extra[CutoverSuccessorKey] = s.Pin()
	extra["cutoverSettledRevision"] = s.SettledRevision
	extra["cutoverReceiptUID"] = s.ReceiptUID
	extra["cutoverGrantUID"] = s.GrantUID
}
func SuccessorFrom(extra map[string]string, fence int64, input string) (CutoverSuccessor, bool) {
	transfer, recovery, _ := strings.Cut(extra["cutoverDigests"], ":")
	line := CutoverSuccessor{SimulatorCutover: SimulatorCutover{JournalUID: extra[RunningHostJournalUIDKey], AuthorityUID: extra[RunningHostAuthorityUIDKey], CustodyUID: extra[PhysicalCustodyUIDKey], Revision: extra[CutoverRevisionKey], Fence: fence - 2, Transfer: transfer}, ReceiptUID: extra["cutoverReceiptUID"], GrantUID: extra["cutoverGrantUID"], RecoveryDigest: recovery, InputDigest: input}
	line.SettledRevision = extra["cutoverSettledRevision"]
	return line, line.Valid() && extra[CutoverSuccessorKey] == line.Pin()
}
func (s CutoverSuccessor) Settled(state *ops.DeviceCustody) bool {
	if !s.Valid() || state == nil || string(state.UID) != s.CustodyUID || state.Spec.State != ops.CustodyVerified || state.Spec.RecoveryHold != nil {
		return false
	}
	last := state.Spec.LastResult
	var evidence ops.RecoveryResultEvidence
	return last != nil && last.Kind == "DeviceRecovery" && last.Phase == ops.PhaseSucceeded && last.Fence == s.Fence+1 && last.Evidence != nil && json.Unmarshal(last.Evidence.Raw, &evidence) == nil && evidence.Decision == ops.DecisionResolve && evidence.ConfirmedFence == last.Fence && evidence.AssignmentDigest == s.RecoveryDigest && evidence.ReceiptUID == s.ReceiptUID
}

type SimulatorCutover struct {
	JournalUID   string `json:"journalUID"`
	AuthorityUID string `json:"authorityUID"`
	CustodyUID   string `json:"custodyUID"`
	Revision     string `json:"custodyResourceVersion"`
	Fence        int64  `json:"coordinatorFence"`
	Transfer     string `json:"transferSHA256"`
}

func (review SimulatorCutover) Valid() bool {
	digest, err := hex.DecodeString(review.Transfer)
	return err == nil && len(digest) == 32 && strings.ToLower(review.Transfer) == review.Transfer && review.Revision != "" && review.CustodyUID != "" && review.JournalUID != "" && review.AuthorityUID != "" && review.Fence > 0 && review.Fence < math.MaxInt64
}

func (review SimulatorCutover) admits(state *ops.DeviceCustody, operation ops.Operation) bool {
	request, ok := operation.(*ops.DeviceRecovery)
	return ok && request.Spec.ResolvesToNone() && review.Valid() && state != nil && state.DeletionTimestamp == nil && string(state.UID) == review.CustodyUID && state.ResourceVersion == review.Revision && state.Spec.Fence == review.Fence && state.Spec.State == ops.CustodyUnverified && state.Spec.ActiveOperation == nil && state.Spec.RecoveryHold == nil && state.Spec.Holder.Type == ops.HolderNone
}

func (review SimulatorCutover) pins() map[string]string {
	return map[string]string{CutoverJournalKey: review.JournalUID, CutoverAuthorityKey: review.AuthorityUID, CutoverTransferKey: review.Transfer, CutoverRevisionKey: review.Revision}
}
