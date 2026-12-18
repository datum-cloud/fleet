package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PowerDeadline bounds one power operation at the site: two minutes for
// delivery and the site's checks, four BMC requests of at most 30 seconds each,
// the three-minute observation of the outcome, and a minute of margin.
const PowerDeadline = 8 * time.Minute

// GracefulRestartDeadline bounds a graceful restart, whose outcome the site
// observes for ten minutes while the operating system shuts down: the same
// delivery, requests and margin as PowerDeadline around the longer window.
const GracefulRestartDeadline = 15 * time.Minute

// powerDeadline is the deadline of one power operation.
func powerDeadline(operation ops.Operation) time.Duration {
	if operation.(*ops.DevicePowerOperation).Spec.Action == ops.PowerGracefulRestart {
		return GracefulRestartDeadline
	}
	return PowerDeadline
}

// Power refusal reasons. SystemUUIDMismatch and ResetTypeNotOffered are
// raised by the coordinator and the site worker, NotPoweredOn by the worker
// only, and PowerStateNotSettled by the worker before a command and by the
// settle hook. Stale is the site framework's shared reason.
const (
	ReasonSystemUUIDNotRecorded = "SystemUUIDNotRecorded"
	ReasonSystemUUIDMismatch    = "SystemUUIDMismatch"
	ReasonDiscoveryNotCurrent   = "DiscoveryNotCurrent"
	ReasonResetTypeNotOffered   = "ResetTypeNotOffered"
	ReasonNotPoweredOn          = "NotPoweredOn"
	ReasonPowerStateNotSettled  = "PowerStateNotSettled"
)

// Snapshot fields power adds at admission.
const (
	SnapshotResetTypes           = "resetTypes"
	SnapshotSystemID             = "systemID"
	SnapshotResetTypesObservedAt = "resetTypesObservedAt"
)

const powerEvidenceLimit = 1024

// PowerName is the only name a provider power operation may have: its
// allocation and the Machine generation whose power intent it carries out.
func PowerName(allocation string, machineGeneration int64) string {
	return allocation + "-power-" + strconv.FormatInt(machineGeneration, 10)
}

func providerPowerName(operation ops.Operation) string {
	return PowerName(allocationName(operation), operation.(*ops.DevicePowerOperation).Spec.MachineGeneration)
}

// DevicePowerOperationKind is the registry entry for DevicePowerOperation.
func DevicePowerOperationKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DevicePowerOperation"),
		New:     func() ops.Operation { return &ops.DevicePowerOperation{} },
		NewList: func() client.ObjectList { return &ops.DevicePowerOperationList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DevicePowerOperationList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DevicePowerOperation).Spec)
		},
		// Staff operations have generated names. The provider row names its
		// operations from the Machine generation instead.
		Naming:      GeneratedName,
		Deadline:    PowerDeadline,
		DeadlineFor: powerDeadline,
		// A newer pending provider operation for the same allocation
		// replaces an older one, so only the latest power intent runs.
		Supersedes: true,
		Check:      checkPower,
		Reasons: []Reason{
			{Name: ReasonSystemUUIDNotRecorded, RaisedBy: RaisedByCoordinator},
			{Name: ReasonSystemUUIDMismatch, RaisedBy: RaisedByBoth},
			{Name: ReasonDiscoveryNotCurrent, RaisedBy: RaisedByCoordinator},
			{Name: ReasonResetTypeNotOffered, RaisedBy: RaisedByBoth},
			{Name: ReasonPowerStateNotSettled, RaisedBy: RaisedByBoth},
			{Name: ReasonNotPoweredOn, RaisedBy: RaisedByWorker},
		},
		SnapshotExtra:    powerSnapshot,
		Evidence:         StrictEvidence(powerEvidenceLimit, validatePowerEvidence),
		EvidenceRequired: true,
		ProvesSuccess:    TypedProof(provePowerSuccess),
	}
}

// PowerRules are the two power rows of the #174 operations table: the
// provider for an allocation it holds, and staff from holder None.
func PowerRules() []Rule {
	return []Rule{
		{Kind: "DevicePowerOperation", Creator: CreatorMetalProvider, Authority: AuthorityAllocation, Holders: []ops.HolderType{ops.HolderAllocation}, Queue: true,
			Naming: DeterministicName, Name: providerPowerName},
		{Kind: "DevicePowerOperation", Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderNone}},
	}
}

// DiscoveredSystem returns the system discovery read with the Device's
// recorded system UUID, or nil.
func DiscoveredSystem(device *inventory.Device) *inventory.ObservedSystem {
	return discoveredSystem(device)
}

// discoveredSystem returns the system discovery read with the Device's
// recorded system UUID, or nil.
func discoveredSystem(device *inventory.Device) *inventory.ObservedSystem {
	discovery := device.Status.Discovery
	uuid := device.Spec.Identity.SystemUUID
	if discovery == nil || discovery.Inventory == nil || uuid == "" {
		return nil
	}
	for index := range discovery.Inventory.Systems {
		if system := &discovery.Inventory.Systems[index]; strings.EqualFold(system.UUID, uuid) {
			return system
		}
	}
	return nil
}

// PowerReading returns the Device's last known power state and when it was
// read: the newer of what discovery read and what custody's last succeeded
// power operation proved. It returns no state when neither read one, or when
// an operation that proved none finished since, because that operation may
// have changed the power. The caller decides whether the reading is too old.
func PowerReading(device *inventory.Device, state *ops.DeviceCustody) (ops.ObservedPowerState, metav1.Time) {
	var read ops.ObservedPowerState
	var at metav1.Time
	if system := discoveredSystem(device); system != nil && ops.ObservedPowerState(system.PowerState).Settled() {
		read, at = ops.ObservedPowerState(system.PowerState), device.Status.Discovery.Inventory.ObservedAt
	}
	// A tie favors the operation's proven state: a discovery read stamped in
	// the same second cannot be shown to be later.
	if after := provenPower(state); after != nil && (read == "" || !after.ObservedAt.Before(&at)) {
		return after.State, after.ObservedAt
	}
	// A tie in the one-second timestamps cannot be ordered, so it counts as
	// an operation that finished after the read.
	if last := state.Spec.LastResult; last != nil && !last.FinishedAt.Before(&at) {
		return "", metav1.Time{}
	}
	return read, at
}

// provenPower returns the power state custody's last result proved, when
// that result is a succeeded power operation with a settled state.
func provenPower(state *ops.DeviceCustody) *ops.PowerObservation {
	last := state.Spec.LastResult
	if last == nil || last.Kind != "DevicePowerOperation" || last.Phase != ops.PhaseSucceeded || last.Evidence == nil {
		return nil
	}
	var evidence ops.PowerEvidence
	if json.Unmarshal(last.Evidence.Raw, &evidence) != nil || evidence.Power == nil || evidence.Power.After == nil || !evidence.Power.After.State.Settled() {
		return nil
	}
	return evidence.Power.After
}

// checkPower is power's rule 7: its own inputs, and the discovery facts
// they are checked against.
func checkPower(_ context.Context, admission *Admission) *Refusal {
	power := admission.Operation.(*ops.DevicePowerOperation)
	device := admission.Device
	recorded := device.Spec.Identity.SystemUUID
	if power.Spec.Authority.ServiceRequest != nil {
		if recorded == "" {
			return refuse(ReasonSystemUUIDNotRecorded, "the Device has no system UUID on record")
		}
		if !strings.EqualFold(power.Spec.ExpectedSystemUUID, recorded) {
			return refuse(ReasonSystemUUIDMismatch, "expectedSystemUUID %s is not the recorded system UUID", power.Spec.ExpectedSystemUUID)
		}
	}
	// The facts below must come from a read of the current BMC within twice
	// the discovery interval. Discovery that is not current can return, so
	// a provider operation waits for it for as long again; a staff one
	// fails at once.
	discovery := device.Status.Discovery
	maxAge := 2 * admission.DiscoveryInterval
	notCurrent := func(format string, args ...any) *Refusal {
		refusal := refuse(ReasonDiscoveryNotCurrent, format, args...)
		refusal.Wait = maxAge
		return refusal
	}
	if discovery == nil || discovery.Inventory == nil || device.Spec.BMC == nil || discovery.Inventory.Endpoint != device.Spec.BMC.Endpoint {
		return notCurrent("discovery has not read the inventory at the current BMC endpoint")
	}
	if age := admission.Now.Sub(discovery.Inventory.ObservedAt.Time); age > maxAge {
		return notCurrent("discovery last read the BMC %s ago; the limit is %s", age.Truncate(time.Second), maxAge)
	}
	system := discoveredSystem(device)
	if system == nil {
		return notCurrent("discovery has not read the system with the recorded UUID")
	}
	// Only reset actions discovery observed prove what the BMC offers.
	// Otherwise the coordinator admits and the worker's live check at the
	// BMC decides, with nothing sent if the action is not offered.
	if resetTypesObserved(system) && !slices.Contains(system.ResetTypes, string(power.Spec.Action)) {
		return refuse(ReasonResetTypeNotOffered, "the BMC does not offer %s for system %s", power.Spec.Action, system.ID)
	}
	return nil
}

// resetTypesObserved reports whether this discovery pass read the system's
// advertised reset actions, even an empty list. Without that read, an
// omitted list may mean the BMC offers none or that the ActionInfo read
// failed.
func resetTypesObserved(system *inventory.ObservedSystem) bool {
	return system.ResetTypesObserved
}

// powerSnapshot records what the reset-type check read: the power actions
// the system offered, the system, and when discovery read them. An empty
// resetTypes means discovery recorded none.
func powerSnapshot(admission *Admission) map[string]string {
	system := discoveredSystem(admission.Device)
	if system == nil {
		return nil
	}
	var offered []string
	for _, action := range ops.PowerActions {
		if slices.Contains(system.ResetTypes, string(action)) {
			offered = append(offered, string(action))
		}
	}
	return map[string]string{
		SnapshotResetTypes:           strings.Join(offered, ","),
		SnapshotSystemID:             system.ID,
		SnapshotResetTypesObservedAt: admission.Device.Status.Discovery.Inventory.ObservedAt.UTC().Format(time.RFC3339),
	}
}

// validatePowerEvidence bounds power result evidence and checks it against
// the operation's action. The hook does not see the result's phase, so it
// checks only what holds for a success and a refusal alike.
func validatePowerEvidence(operation ops.Operation, evidence *ops.PowerEvidence) error {
	observation := func(name string, value *ops.PowerObservation) error {
		if value == nil {
			return nil
		}
		switch value.State {
		case ops.PowerStateOn, ops.PowerStateOff, ops.PowerStatePoweringOn, ops.PowerStatePoweringOff, ops.PowerStatePaused:
		default:
			return errors.New("power." + name + ".state is not a Redfish power state")
		}
		if value.ObservedAt.IsZero() {
			return errors.New("power." + name + ".observedAt is required")
		}
		return nil
	}
	var before, after *ops.PowerObservation
	if evidence.Power != nil {
		before, after = evidence.Power.Before, evidence.Power.After
	}
	if err := observation("before", before); err != nil {
		return err
	}
	if err := observation("after", after); err != nil {
		return err
	}
	sent := evidence.RequestSentAt
	switch {
	case sent != nil && sent.IsZero():
		return errors.New("requestSentAt is set but empty")
	case before != nil && after != nil && after.ObservedAt.Before(&before.ObservedAt):
		return errors.New("power.after was observed before power.before")
	case sent != nil && before != nil && sent.Before(&before.ObservedAt):
		return errors.New("the command was sent before power.before was read")
	case sent != nil && after != nil && after.ObservedAt.Before(sent):
		return errors.New("power.after was read before the command was sent")
	}
	switch evidence.ResetEvidence {
	case "":
	case ops.ResetLastResetTime, ops.ResetObservedOff:
		if sent == nil {
			return errors.New("resetEvidence needs the command it proves")
		}
		if action := operation.(*ops.DevicePowerOperation).Spec.Action; !action.Resets() {
			return errors.New("resetEvidence proves a restart or power cycle, not " + string(action))
		}
	default:
		return errors.New("resetEvidence is LastResetTime or ObservedOff")
	}
	return nil
}

// provePowerSuccess accepts a Succeeded result only with evidence of the
// requested power state, read after the command, and for a restart or power
// cycle, proof of the reset. A server already in the requested state needs
// no command: both reads then show that state.
func provePowerSuccess(operation ops.Operation, evidence *ops.PowerEvidence) error {
	action := operation.(*ops.DevicePowerOperation).Spec.Action
	want := ops.PowerStateOn
	if action == ops.PowerForceOff {
		want = ops.PowerStateOff
	}
	if evidence.Power == nil || evidence.Power.Before == nil || evidence.Power.After == nil {
		return errors.New("a power success needs power.before and power.after")
	}
	before, after := evidence.Power.Before, evidence.Power.After
	if after.State != want {
		return fmt.Errorf("%s needs power.after %s, not %s", action, want, after.State)
	}
	switch {
	case action.Resets() && (evidence.RequestSentAt == nil || evidence.ResetEvidence == ""):
		return fmt.Errorf("%s needs the command and proof of the reset", action)
	case evidence.RequestSentAt == nil && before.State != want:
		return fmt.Errorf("the server was %s before, so %s needs the command", before.State, action)
	}
	return nil
}
