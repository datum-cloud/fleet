package custody

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"

	"github.com/google/uuid"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const RunningHostApprovalUIDKey = "runningHostApprovalUID"
const RunningHostJournalUIDKey = "runningHostJournalUID"
const RunningHostJournalBindingKey = "runningHostJournalBinding"
const RunningHostCellKey = "runningHostCell"
const RunningHostBindingKey = "runningHostBinding"

func pinRunningHostApproval(ctx context.Context, provider client.Reader, device *inventory.Device, cells []string, input ops.CommissioningPlanInput) (map[string]string, error) {
	if len(cells) != 1 || cells[0] == "" || device.Spec.BMC == nil || device.Status.Discovery == nil || device.Status.Discovery.TLS == nil || input.Content.BurnIn.Method != ops.RunningHostSSH {
		return nil, errors.New("running host requires one confirmed cell and discovered BMC")
	}
	var approval ops.DeviceCommissioningPlanApproval
	if err := provider.Get(ctx, client.ObjectKey{Namespace: device.Namespace, Name: input.Approval}, &approval); err != nil {
		return nil, err
	}
	plan, _, err := CurrentPlan(ctx, provider, device)
	if err != nil || plan == nil {
		return nil, errors.New("running host has no current plan")
	}
	pinned, err := Pins(input.ApprovedPlanReference, plan)
	binding := approval.Spec.RunningHostSSH
	if err != nil || !pinned || !reflect.DeepEqual(input.Content, plan.Spec.Content) || approval.UID == "" || approval.DeletionTimestamp != nil || approval.Spec.PlanRef != input.PlanReference || approval.Spec.Creator.Username == "" || approval.Spec.Creator.Username == plan.Spec.Creator.Username || binding == nil || !validRunningHostBinding(*binding) || binding.DeviceName != device.Name || binding.DeviceUID != string(device.UID) || binding.Cell != cells[0] || binding.SystemUUID != device.Spec.Identity.SystemUUID || binding.BMCEndpoint != device.Spec.BMC.Endpoint || binding.BMCPin != device.Status.Discovery.TLS.PublicKeySHA256 {
		return nil, errors.New("owner approval does not bind this device, plan and cell")
	}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return nil, err
	}
	return map[string]string{RunningHostBindingKey: string(encoded), RunningHostApprovalUIDKey: string(approval.UID), RunningHostJournalUIDKey: binding.JournalUID, RunningHostJournalBindingKey: binding.JournalBindingID, RunningHostCellKey: binding.Cell}, nil
}

func validRunningHostBinding(binding ops.RunningHostBinding) bool {
	canonical, err := redfish.ParseEndpoint(binding.BMCEndpoint)
	if err != nil || canonical != binding.BMCEndpoint || !strings.HasPrefix(canonical, "https://") || redfish.ValidateTCPGateway(binding.Endpoint) != nil {
		return false
	}
	system, err := uuid.Parse(binding.SystemUUID)
	if err != nil || system == uuid.Nil || system.String() != binding.SystemUUID || len(validation.IsDNS1123Subdomain(strings.ToLower(binding.SystemID))) != 0 {
		return false
	}
	for _, pin := range []string{binding.BMCPin, binding.JournalBindingID} {
		if normalized, err := redfish.ParsePin(pin); err != nil || normalized != pin {
			return false
		}
	}
	for _, fingerprint := range []string{binding.HostFingerprint, binding.KeyFingerprint} {
		raw, ok := strings.CutPrefix(fingerprint, "SHA256:")
		digest, err := base64.RawStdEncoding.Strict().DecodeString(raw)
		if !ok || err != nil || len(digest) != 32 || base64.RawStdEncoding.EncodeToString(digest) != raw {
			return false
		}
	}
	for _, secret := range []ops.PinnedSecretReference{binding.BMCSecret, binding.SSHSecret} {
		if secret.UID == "" || len(validation.IsDNS1123Label(secret.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(secret.Name)) != 0 {
			return false
		}
	}
	return len(validation.IsDNS1123Label(binding.Cell)) == 0 && len(validation.IsDNS1123Subdomain(binding.DeviceName)) == 0 && binding.DeviceUID != "" && binding.JournalUID != "" && binding.SSHSecret.Namespace == "fleet-running-host-ssh" && binding.SSHSecret.Namespace != binding.BMCSecret.Namespace && binding.SSHSecret.UID != binding.BMCSecret.UID
}

func ReadRunningHostBinding(ctx context.Context, providers map[string]client.Reader, project string, deviceKey client.ObjectKey, deviceUID, cell, approvalUID string, input ops.CommissioningPlanInput) (ops.RunningHostBinding, error) {
	var empty ops.RunningHostBinding
	denied := errors.New("no current owner binding for this running host assignment")
	provider := providers[project]
	if project == "" || provider == nil || deviceKey.Namespace == "" || deviceKey.Name == "" || deviceUID == "" || approvalUID == "" || input.Content.BurnIn.Method != ops.RunningHostSSH {
		return empty, denied
	}
	var device inventory.Device
	if err := provider.Get(ctx, deviceKey, &device); err != nil {
		return empty, err
	}
	if device.DeletionTimestamp != nil || string(device.UID) != deviceUID || device.Spec.BMC == nil || inventory.LifecycleOf(&device) != inventory.DeviceActive {
		return empty, denied
	}
	plan, _, err := CurrentPlan(ctx, provider, &device)
	if err != nil || plan == nil {
		return empty, denied
	}
	pinned, err := Pins(input.ApprovedPlanReference, plan)
	if err != nil || !pinned || !reflect.DeepEqual(plan.Spec.Content, input.Content) {
		return empty, denied
	}
	var approval ops.DeviceCommissioningPlanApproval
	if err := provider.Get(ctx, client.ObjectKey{Namespace: deviceKey.Namespace, Name: input.Approval}, &approval); err != nil {
		return empty, err
	}
	binding := approval.Spec.RunningHostSSH
	if approval.DeletionTimestamp != nil || string(approval.UID) != approvalUID || approval.Spec.PlanRef != input.PlanReference || approval.Spec.Creator.Username == "" || approval.Spec.Creator.Username == plan.Spec.Creator.Username || binding == nil || !validRunningHostBinding(*binding) || binding.Cell != cell || binding.DeviceUID != deviceUID || binding.DeviceName != device.Name || binding.BMCEndpoint != device.Spec.BMC.Endpoint || binding.SystemUUID != device.Spec.Identity.SystemUUID {
		return empty, denied
	}
	for scope, reader := range providers {
		if scope == "" || reader == nil {
			return empty, denied
		}
		var approvals ops.DeviceCommissioningPlanApprovalList
		if err := reader.List(ctx, &approvals); err != nil {
			return empty, err
		}
		seen := false
		for _, other := range approvals.Items {
			if scope == project && other.Namespace == approval.Namespace && other.Name == approval.Name {
				if other.UID != approval.UID || other.DeletionTimestamp != nil || !reflect.DeepEqual(other.Spec, approval.Spec) {
					return empty, denied
				}
				seen = true
				continue
			}
			if existing := other.Spec.RunningHostSSH; existing != nil && conflictsWithHost(*existing, *binding) {
				return empty, denied
			}
		}
		if scope == project && !seen {
			return empty, denied
		}
	}
	var live ops.DeviceCommissioningPlanApproval
	if err := provider.Get(ctx, client.ObjectKeyFromObject(&approval), &live); err != nil {
		return empty, err
	}
	if live.UID != approval.UID || live.DeletionTimestamp != nil || !reflect.DeepEqual(live.Spec, approval.Spec) {
		return empty, denied
	}
	return *binding, nil
}

func conflictsWithHost(other, target ops.RunningHostBinding) bool {
	return (other.BMCSecret.Namespace == target.BMCSecret.Namespace && other.BMCSecret.Name == target.BMCSecret.Name) || other.DeviceUID == target.DeviceUID || other.JournalUID == target.JournalUID || other.SystemUUID == target.SystemUUID || (other.BMCEndpoint == target.BMCEndpoint && other.SystemID == target.SystemID) || other.Endpoint == target.Endpoint || other.HostFingerprint == target.HostFingerprint || other.KeyFingerprint == target.KeyFingerprint || other.SSHSecret.Name == target.SSHSecret.Name || other.SSHSecret.UID == target.SSHSecret.UID || other.BMCSecret.UID == target.BMCSecret.UID || other.BMCSecret.UID == target.SSHSecret.UID || other.SSHSecret.UID == target.BMCSecret.UID
}
