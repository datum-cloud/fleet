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

const LegacyRunningHostApprovalUIDKey = "runningHostApprovalUID"
const RunningHostAuthorityUIDKey = "runningHostAuthorityUID"
const RunningHostJournalUIDKey = "runningHostJournalUID"
const RunningHostJournalBindingKey = "runningHostJournalBinding"
const RunningHostCellKey = "runningHostCell"
const RunningHostBindingKey = "runningHostBinding"

type RunningHostAuthority struct {
	Successor *CutoverSuccessor      `json:"successor,omitempty"`
	UID       string                 `json:"uid"`
	Binding   ops.RunningHostBinding `json:"binding"`
}

func pinRunningHost(ctx context.Context, provider client.Reader, device *inventory.Device, sites Sites, input ops.CommissioningPlanInput, state *ops.DeviceCustody, digest string) (map[string]string, int64, error) {
	cells := sites.Serving(device)
	if len(cells) != 1 || cells[0] == "" {
		return nil, 0, errors.New("one physical cell required")
	}
	report, ok, err := sites.Fence(ctx, cells[0], device)
	if err != nil {
		return nil, 0, err
	}
	if !ok || report.Stopped < 0 || report.Seen < report.Stopped || report.RunningHost == nil || report.RunningHost.UID == "" {
		return nil, 0, errors.New("cell did not attest running host authority")
	}
	binding := report.RunningHost.Binding
	if err := CheckRunningHostPlan(ctx, provider, device, cells[0], binding, input); err != nil {
		return nil, 0, err
	}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return nil, 0, err
	}
	if len(encoded) > 8192 {
		return nil, 0, errors.New("running host binding exceeds the retained snapshot limit")
	}
	pins := map[string]string{RunningHostAuthorityUIDKey: report.RunningHost.UID, RunningHostBindingKey: string(encoded), RunningHostJournalUIDKey: binding.JournalUID, RunningHostJournalBindingKey: binding.JournalBindingID, RunningHostCellKey: binding.Cell}
	if successor := report.RunningHost.Successor; successor != nil {
		if successor.SettledRevision != state.ResourceVersion {
			return nil, 0, errors.New("reviewed custody revision changed")
		}
		if !successor.Settled(state) || state.Spec.Fence != successor.Fence+1 || report.Seen != state.Spec.Fence || report.Stopped != report.Seen || report.RecoveryDigest != successor.RecoveryDigest || successor.InputDigest != digest || successor.AuthorityUID != report.RunningHost.UID || successor.JournalUID != binding.JournalUID {
			return nil, 0, errors.New("cutover successor does not match the settled recovery")
		}
		successor.WritePins(pins)
	}
	return pins, report.Seen, nil
}

func CheckRunningHostPlan(ctx context.Context, provider client.Reader, device *inventory.Device, cell string, binding ops.RunningHostBinding, input ops.CommissioningPlanInput) error {
	denied := errors.New("running host does not match current device and plan")
	if device.DeletionTimestamp != nil || inventory.LifecycleOf(device) != inventory.DeviceActive || device.Spec.BMC == nil || device.Status.Discovery == nil || device.Status.Discovery.TLS == nil || !ops.RunningHostBound(input.Content.BurnIn.Method) || !ValidRunningHostBinding(binding) || binding.Cell != cell || binding.DeviceUID != string(device.UID) || binding.DeviceName != device.Name || binding.SystemUUID != device.Spec.Identity.SystemUUID || binding.BMCEndpoint != device.Spec.BMC.Endpoint || binding.BMCEndpoint != device.Status.Discovery.TLS.Endpoint || binding.BMCPin != device.Status.Discovery.TLS.PublicKeySHA256 {
		return denied
	}
	plan, _, err := CurrentPlan(ctx, provider, device)
	if err != nil || plan == nil {
		return denied
	}
	pinned, err := Pins(input.ApprovedPlanReference, plan)
	if err != nil || !pinned || !reflect.DeepEqual(input.Content, plan.Spec.Content) {
		return denied
	}
	return nil
}

func ValidRunningHostBinding(binding ops.RunningHostBinding) bool {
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
