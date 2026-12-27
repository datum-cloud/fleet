package bmcrecovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	DefaultAttempts = 2
	DefaultWindow   = 24 * time.Hour
	DefaultSpacing  = time.Hour
	DefaultInterval = time.Minute
	maxReadAge      = 2 * time.Hour
)

const (
	stateHealthy = "Healthy"
	stateHung    = "Hung"
	stateStuck   = "RedfishStuck"
	stateUnread  = "Unread"
	hungReason   = "Fleet found this BMC answering for its manager but not for its System"
	stuckReason  = "Fleet found this BMC's Redfish service refusing every request"
)

var (
	bmcs = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleet_device_bmcs",
		Help: "Devices by observed server model and BMC state, as of the last recovery pass.",
	}, []string{"model", "state"})
	exhausted = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_device_bmcs_recovery_exhausted",
		Help: "Devices whose BMC failed and has used every automatic reset the limit allows, so a person must reset it.",
	})
	heldBack = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_device_bmcs_reset_held",
		Help: "Devices whose BMC failed and whose automatic reset waits because the BMC may be in use: a wipe may have left an erase running on it, or its last reset ended BMCBusy.",
	})
	ordered = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fleet_device_bmc_resets_ordered_total",
		Help: "BMC resets Fleet ordered by itself, by observed server model.",
	}, []string{"model"})
)

func init() { metrics.Registry.MustRegister(bmcs, exhausted, heldBack, ordered) }

type Policy struct {
	Model    string   `json:"model"`
	Firmware []string `json:"firmware"`
	IPMI     bool     `json:"ipmi,omitempty"`
}

func Validate(policies []Policy) error {
	seen := map[string]bool{}
	for _, policy := range policies {
		if strings.TrimSpace(policy.Model) == "" || len(policy.Firmware) == 0 || slices.ContainsFunc(policy.Firmware, func(version string) bool { return strings.TrimSpace(version) == "" }) {
			return errors.New("a BMC recovery policy names a server model and at least one BMC firmware version")
		}
		if seen[policy.Model] {
			return fmt.Errorf("server model %q has two BMC recovery policies", policy.Model)
		}
		seen[policy.Model] = true
	}
	return nil
}

type Recovery struct {
	Reader    client.Reader
	Writer    client.Writer
	Creator   ops.Creator
	Namespace string
	Policies  []Policy
	Serves    func(*inventory.Device) bool
	Attempts  int
	Window    time.Duration
	Spacing   time.Duration
	Interval  time.Duration
	Now       func() time.Time

	last time.Time
	// holds is the wipe that holds each Device's reset back, by Device UID.
	holds map[types.UID]string
}

func positive(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func (r *Recovery) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Recovery) Recover(ctx context.Context, devices []inventory.Device) error {
	now := r.now()
	if !r.last.IsZero() && now.Sub(r.last) < positive(r.Interval, DefaultInterval) {
		return nil
	}
	r.last = now
	var list ops.DeviceBMCResetList
	if err := r.Reader.List(ctx, &list, client.InNamespace(r.Namespace)); meta.IsNoMatchError(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("list BMC resets: %w", err)
	}
	bmcs.Reset()
	spent, busy := 0, 0
	holds := map[types.UID]string{}
	var failed error
	for index := range devices {
		device := &devices[index]
		if inventory.LifecycleOf(device) == inventory.DeviceRetired || device.Spec.BMC == nil {
			continue
		}
		model, firmware := observed(device)
		state := State(device)
		bmcs.WithLabelValues(model, state).Inc()
		policy := r.policy(model, firmware)
		if policy == nil || state != stateHung && (state != stateStuck || !policy.IPMI) || r.Serves != nil && !r.Serves(device) {
			continue
		}
		resets := resetsOf(device, list.Items)
		order, gaveUp := r.due(device, resets, now)
		refused := !gaveUp && lastBusy(resets)
		if gaveUp {
			spent++
		}
		if !order {
			if refused {
				busy++
			}
			continue
		}
		created, wipe, err := r.order(ctx, device, state, method(policy, state, resets))
		if wipe != "" {
			holds[device.UID] = wipe
			if r.holds[device.UID] != wipe {
				log.FromContext(ctx).Info("no automatic BMC reset: the BMC may still run an erase that a wipe started", "device", device.Name, "wipe", wipe)
			}
		} else if refused {
			busy++
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: order a BMC reset: %w", device.Name, err))
		} else if created {
			ordered.WithLabelValues(model).Inc()
		}
	}
	r.holds = holds
	exhausted.Set(float64(spent))
	heldBack.Set(float64(len(holds) + busy))
	return failed
}

func State(device *inventory.Device) string {
	condition := meta.FindStatusCondition(device.Status.Conditions, inventory.ConditionDiscovered)
	switch {
	case condition == nil || condition.ObservedGeneration != device.Generation:
		return stateUnread
	case condition.Status == metav1.ConditionTrue:
		return stateHealthy
	}
	switch custody.BMCFault(device) {
	case custody.ReasonBMCSystemUnanswered:
		return stateHung
	case custody.ReasonBMCRedfishStuck:
		return stateStuck
	}
	return stateUnread
}

func observed(device *inventory.Device) (model, firmware string) {
	system := custody.DiscoveredSystem(device)
	if system == nil {
		return "", ""
	}
	if managers := device.Status.Discovery.Inventory.Managers; len(managers) == 1 {
		firmware = managers[0].FirmwareVersion
	}
	return system.Model, firmware
}

func (r *Recovery) policy(model, firmware string) *Policy {
	if model == "" || firmware == "" {
		return nil
	}
	for index := range r.Policies {
		if policy := &r.Policies[index]; policy.Model == model && slices.Contains(policy.Firmware, firmware) {
			return policy
		}
	}
	return nil
}

func method(policy *Policy, state string, resets []ops.DeviceBMCReset) ops.BMCResetMethod {
	switch {
	case !policy.IPMI:
		return ops.BMCResetRedfish
	case state == stateStuck:
		return ops.BMCResetIPMI
	}
	if last := latest(resets); last != nil && last.Status.Phase == ops.PhaseFailed && last.Status.Reason == custody.ReasonBMCSystemUnanswered {
		return ops.BMCResetIPMI
	}
	return ""
}

func latest(resets []ops.DeviceBMCReset) *ops.DeviceBMCReset {
	var last *ops.DeviceBMCReset
	for index := range resets {
		if reset := &resets[index]; last == nil || last.CreationTimestamp.Before(&reset.CreationTimestamp) {
			last = reset
		}
	}
	return last
}

func unsent(status ops.OperationStatus) bool {
	return status.Phase == ops.PhaseCancelled || status.Reason == custody.ReasonBMCAnswered || status.Reason == custody.ReasonBMCNotHung || status.Reason == custody.ReasonBMCBusy
}

// lastBusy reports whether the last reset that ended was refused because the
// BMC was in use. Such refusals never use up the limit, so nothing else shows
// a BMC that stays in use.
func lastBusy(resets []ops.DeviceBMCReset) bool {
	last := latest(slices.DeleteFunc(slices.Clone(resets), func(reset ops.DeviceBMCReset) bool { return !reset.Status.Phase.Ended() }))
	return last != nil && last.Status.Reason == custody.ReasonBMCBusy
}

func ipmiFailed(device *inventory.Device, reset *ops.DeviceBMCReset) bool {
	if reset == nil || reset.Status.Phase != ops.PhaseFailed {
		return false
	}
	if read := device.Status.Discovery.Inventory; read != nil && reset.Status.FinishedAt != nil && read.ObservedAt.After(reset.Status.FinishedAt.Time) {
		return false
	}
	switch reset.Status.Reason {
	case custody.ReasonIPMIResetNotSent, custody.ReasonIPMINotAllowed:
		return true
	case custody.ReasonBMCSystemUnanswered:
		var evidence ops.BMCResetEvidence
		return reset.Status.Evidence != nil && json.Unmarshal(reset.Status.Evidence.Raw, &evidence) == nil && evidence.Method == ops.BMCResetIPMI
	}
	return false
}

func resetsOf(device *inventory.Device, all []ops.DeviceBMCReset) []ops.DeviceBMCReset {
	var out []ops.DeviceBMCReset
	for _, reset := range all {
		if reset.Spec.DeviceRef.Name == device.Name && reset.Labels[ops.LabelDeviceUID] == string(device.UID) {
			out = append(out, reset)
		}
	}
	return out
}

func (r *Recovery) due(device *inventory.Device, resets []ops.DeviceBMCReset, now time.Time) (order, gaveUp bool) {
	discovery := device.Status.Discovery
	if discovery == nil || discovery.LastAttemptAt == nil || discovery.LastAttemptEndpoint != device.Spec.BMC.Endpoint || now.Sub(discovery.LastAttemptAt.Time) > maxReadAge {
		return false, false
	}
	counted := 0
	var ended time.Time
	for _, reset := range resets {
		if !reset.Status.Phase.Ended() {
			return false, false
		}
		at := reset.CreationTimestamp.Time
		if finished := reset.Status.FinishedAt; finished != nil && finished.After(at) {
			at = finished.Time
		}
		if at.After(ended) {
			ended = at
		}
		if now.Sub(at) < positive(r.Window, DefaultWindow) && !unsent(reset.Status) {
			counted++
		}
	}
	attempts := r.Attempts
	if attempts <= 0 {
		attempts = DefaultAttempts
	}
	switch {
	case !ended.IsZero() && !discovery.LastAttemptAt.After(ended):
		return false, false
	case ipmiFailed(device, latest(resets)):
		return false, true
	case counted >= attempts:
		return false, true
	case !ended.IsZero() && now.Sub(ended) < positive(r.Spacing, DefaultSpacing):
		return false, false
	}
	return true, false
}

// order creates a reset, or returns the wipe that holds it back.
func (r *Recovery) order(ctx context.Context, device *inventory.Device, state string, method ops.BMCResetMethod) (created bool, wipe string, err error) {
	reason := hungReason
	if state == stateStuck {
		reason = stuckReason
	}
	holding := &ops.DeviceCustody{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: device.Name}, holding); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "", nil
		}
		return false, r.holds[device.UID], err
	}
	if holding.Spec.ActiveOperation != nil || holding.Spec.Holder.Type == ops.HolderRetired || holding.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return false, "", nil
	}
	// Discovery saw the BMC fail, so the site may not be able to read whether
	// it still runs an erase. The records say whether Fleet started one. The
	// site sends a Redfish reset only once it read that nothing is in use.
	if method != ops.BMCResetRedfish {
		if wipe, err := custody.BMCEraseMayRun(ctx, r.Reader, device, holding, r.now()); err != nil {
			return false, r.holds[device.UID], err
		} else if wipe != "" {
			return false, wipe, nil
		}
	}
	reset := &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-bmcreset-", Namespace: r.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceBMCResetSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: r.Creator, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: reason}}},
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID,
			OnlyIfHung:         true,
			Method:             method,
		}}
	if err := r.Writer.Create(ctx, reset); err != nil {
		return false, "", err
	}
	return true, "", nil
}
