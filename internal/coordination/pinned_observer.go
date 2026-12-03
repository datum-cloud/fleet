package coordination

import (
	"context"
	"errors"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	strictjson "sigs.k8s.io/json"
)

type FencePins struct {
	site.MemberBinding
	AuthorityUID, JournalUID string
}

func (c *Cell) PublishPinnedFence(ctx context.Context, pins FencePins) error {
	name := ReportName(pins.Device)
	report, err := c.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	spec, err := decode(report, nil)
	if err != nil || report.GetName() != name || report.GetNamespace() != c.Namespace || report.GetDeletionTimestamp() != nil || report.GetLabels()[RoleLabel] != RoleReport || report.GetLabels()[CellLabel] != c.Name || spec != (Spec{Cell: c.Name, Device: pins.Device}) {
		return ErrNotDelivered
	}
	observation, err := c.pinnedObservation(ctx, pins)
	return errors.Join(err, c.writeObservation(ctx, report, observation))
}

func (c *Cell) pinnedObservation(ctx context.Context, pins FencePins) (*Observation, error) {
	namespace, device, ok := strings.Cut(pins.Device, "/")
	if !ok || namespace == "" || device == "" || pins.Cell != c.Name || pins.AuthorityUID == "" {
		return nil, ErrNotDelivered
	}
	data, err := c.credentialAuthority(ctx, "single-host-v1")
	if err != nil {
		return nil, err
	}
	var binding ops.RunningHostBinding
	violations, err := strictjson.UnmarshalStrict([]byte(data["binding"]), &binding)
	if err != nil || len(violations) != 0 || data["authorityUID"] != pins.AuthorityUID || data["project"] != pins.Project || data["device"] != pins.Device || binding.Cell != c.Name || binding.DeviceName != device || binding.DeviceUID != pins.UID || binding.JournalBindingID != pins.EnrollmentID || binding.JournalUID != pins.JournalUID {
		return nil, ErrNotDelivered
	}
	at := c.now()
	if _, cutover := data["cutoverDecision"]; cutover {
		if !custody.ValidRunningHostBinding(binding) {
			return nil, ErrNotDelivered
		}
		return c.cutoverObservation(ctx, pins, data)
	}
	fence, err := site.ReadPinnedFence(ctx, c.API.Resource(site.JournalResource).Namespace(c.Namespace), pins.MemberBinding, pins.JournalUID)
	if err != nil {
		return nil, err
	}
	return &Observation{Cell: c.Name, ProviderProject: pins.Project, DeviceUID: pins.UID, ObservedAt: at, Fence: FenceReport{Seen: fence.Seen, Stopped: fence.Stopped, RecoveryDigest: fence.RecoveryDigest}, RunningHost: &custody.RunningHostAuthority{UID: pins.AuthorityUID, Binding: binding}}, nil
}
