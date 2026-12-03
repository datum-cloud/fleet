package coordination

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const CutoverReceiptName = "fleet-simulator-cutover-receipt"
const CutoverGrantName = "fleet-simulator-cutover-execution"

func (cell *Cell) cutoverObservation(ctx context.Context, pins FencePins, owner map[string]string) (*Observation, error) {
	sum := Digest(pins.UID)
	name := "device-" + sum[:32] + "." + sum[32:]
	journal, err := cell.API.Resource(site.JournalResource).Namespace(cell.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	uid, _, _ := unstructured.NestedString(journal.Object, "spec", "deviceUID")
	reserved, _, _ := unstructured.NestedMap(journal.Object, "spec", "simulatorCutover")
	review := custody.SimulatorCutover{JournalUID: pins.JournalUID, AuthorityUID: pins.AuthorityUID}
	review.CustodyUID, _ = reserved["custodyUID"].(string)
	review.Revision, _ = reserved["custodyResourceVersion"].(string)
	review.Transfer, _ = reserved["transferSHA256"].(string)
	review.Fence, _ = reserved["coordinatorFence"].(int64)
	if !review.Valid() || uid != pins.UID || string(journal.GetUID()) != pins.JournalUID || journal.GetDeletionTimestamp() != nil || owner["cutoverTransferSHA256"] != review.Transfer || owner["cutoverDecision"] != "simulator-only-exclusive-and-drained-v1" {
		return nil, ErrNotDelivered
	}
	for _, key := range []string{"simulatorOnlyEvidence", "terminalPhysicalEffectsEvidence", "exclusiveExecutionEvidence"} {
		if strings.TrimSpace(owner[key]) == "" {
			return nil, ErrNotDelivered
		}
	}
	observation := &Observation{Cell: cell.Name, ProviderProject: pins.Project, DeviceUID: pins.UID, ObservedAt: cell.now(), Cutover: &review, Fence: FenceReport{Seen: review.Fence}}
	receipt, err := cell.API.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(cell.Namespace).Get(ctx, CutoverReceiptName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if journal.Object["status"] != nil {
			return nil, ErrNotDelivered
		}
		return observation, nil
	}
	if err != nil {
		return nil, err
	}
	immutable, _, _ := unstructured.NestedBool(receipt.Object, "immutable")
	data, _, err := unstructured.NestedStringMap(receipt.Object, "data")
	digest, parseErr := hex.DecodeString(data["assignmentDigest"])
	if err != nil || parseErr != nil || len(digest) != 32 || data["assignmentDigest"] != strings.ToLower(data["assignmentDigest"]) || !immutable || receipt.GetUID() == "" || receipt.GetDeletionTimestamp() != nil || len(receipt.GetOwnerReferences()) != 0 || data["decision"] != "confirm-resolve-to-none-v1" || data["authorityUID"] != pins.AuthorityUID || data["journalUID"] != pins.JournalUID || data["transferSHA256"] != review.Transfer || data["custodyUID"] != review.CustodyUID || data["fence"] != strconv.FormatInt(review.Fence+1, 10) || strings.TrimSpace(data["confirmationEvidence"]) == "" {
		return nil, ErrNotDelivered
	}
	observation.Fence = FenceReport{Seen: review.Fence + 1, Stopped: review.Fence + 1, RecoveryDigest: data["assignmentDigest"]}
	observation.Fence.ReceiptUID = string(receipt.GetUID())
	grant, err := cell.API.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(cell.Namespace).Get(ctx, CutoverGrantName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && journal.Object["status"] == nil {
		return observation, nil
	}
	if err != nil {
		return nil, err
	}
	grantData, _, err := unstructured.NestedStringMap(grant.Object, "data")
	fixed, _, _ := unstructured.NestedBool(grant.Object, "immutable")
	expires, parseErr := time.Parse(time.RFC3339, grantData["expiresAt"])
	successor := custody.CutoverSuccessor{SimulatorCutover: review, ReceiptUID: string(receipt.GetUID()), GrantUID: string(grant.GetUID()), RecoveryDigest: data["assignmentDigest"], InputDigest: grantData["inputDigest"]}
	successor.SettledRevision = grantData["settledRevision"]
	if grant.GetCreationTimestamp().Time.IsZero() || expires.After(grant.GetCreationTimestamp().Time.Add(time.Hour)) {
		return nil, ErrNotDelivered
	}
	if err != nil || !fixed || parseErr != nil || !cell.now().Before(expires) || grant.GetDeletionTimestamp() != nil || len(grant.GetOwnerReferences()) != 0 || !successor.Valid() || grantData["decision"] != "run-next-commissioning-v1" || grantData["receiptUID"] != successor.ReceiptUID || grantData["recoveryDigest"] != successor.RecoveryDigest || grantData["authorityUID"] != pins.AuthorityUID || grantData["journalUID"] != pins.JournalUID || grantData["fence"] != strconv.FormatInt(review.Fence+2, 10) {
		return nil, ErrNotDelivered
	}
	var binding ops.RunningHostBinding
	if json.Unmarshal([]byte(owner["binding"]), &binding) != nil || !custody.ValidRunningHostBinding(binding) {
		return nil, ErrNotDelivered
	}
	if journal.Object["status"] != nil {
		lineage, _, _ := unstructured.NestedString(journal.Object, "status", "cutoverLineage")
		if lineage != successor.Pin() {
			return nil, ErrNotDelivered
		}
		fence, err := site.ReadPinnedFence(ctx, cell.API.Resource(site.JournalResource).Namespace(cell.Namespace), pins.MemberBinding, pins.JournalUID)
		if err != nil {
			return nil, err
		}
		observation.Fence = FenceReport{Seen: fence.Seen, Stopped: fence.Stopped, RecoveryDigest: fence.RecoveryDigest}
	}
	observation.RunningHost = &custody.RunningHostAuthority{UID: pins.AuthorityUID, Binding: binding, Successor: &successor}
	return observation, nil
}
