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

// PowerName is the name of a provider restart: its allocation and the
// Machine generation whose restart request it carries out.
func PowerName(allocation string, machineGeneration int64) string {
	return allocation + "-power-" + strconv.FormatInt(machineGeneration, 10)
}

// PowerSettingName is the name of a provider operation that applies the
// Machine's powerState: its allocation, the Machine generation and the time
// of the reading that showed the difference, in Unix seconds. A retry or a
// second pass derives the same name from the same reading, so one reading
// never sends two commands.
func PowerSettingName(allocation string, machineGeneration int64, readingAt time.Time) string {
	return PowerName(allocation, machineGeneration) + "-" + strconv.FormatInt(readingAt.Unix(), 10)
}

// providerPowerName is the only name a provider power operation may have.
func providerPowerName(operation ops.Operation) string {
	spec := operation.(*ops.DevicePowerOperation).Spec
	if spec.ReadingAt != nil {
		return PowerSettingName(allocationName(operation), spec.MachineGeneration, spec.ReadingAt.Time)
	}
	return PowerName(allocationName(operation), spec.MachineGeneration)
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

// PowerReadingSource is where a power reading came from.
type PowerReadingSource string

const (
	// ReadingOperation is the final reading of custody's last operation.
	ReadingOperation PowerReadingSource = "Operation"
	// ReadingPowerRead is discovery's power-only read.
	ReadingPowerRead PowerReadingSource = "PowerRead"
	// ReadingInventory is discovery's full read.
	ReadingInventory PowerReadingSource = "Inventory"
)

// Reading is the Device's newest power reading that counts. A zero State
// means none counts.
type Reading struct {
	State  ops.ObservedPowerState
	At     metav1.Time
	Source PowerReadingSource
	// BootOverride is the boot override of the newest discovery read that
	// counts, whichever reading State came from. Nil when that read reported
	// none, or when an operation that may have changed it finished since.
	BootOverride *inventory.ObservedBootOverride
}

// ReadPower returns the newest of three readings: the final reading of
// custody's last operation, discovery's power-only read and discovery's full
// read. A reading counts only if it is On or Off and came from the Device's
// current BMC endpoint; a discovery reading must also name the recorded
// system. A tie goes to the operation, then to the power-only read: readings
// stamped in the same second cannot be ordered, and the operation's is the
// one Fleet acted on. When an operation that may change power finished at or
// after the newest discovery reading with no final reading, that reading is
// discarded and none counts, because the operation may have changed the
// power. A final reading older than the read does not prove the rest of its
// operation, so the same holds then. The caller decides whether the reading
// is current.
func ReadPower(device *inventory.Device, state *ops.DeviceCustody) Reading {
	read := discoveredPower(device)
	final := finalPower(state)
	if final != nil && (read.State == "" || !final.ObservedAt.Before(&read.At)) {
		out := Reading{State: final.State, At: final.ObservedAt, Source: ReadingOperation}
		if read.State != "" {
			out.BootOverride = read.BootOverride
		}
		return out
	}
	// An operation that finished at or after the read may have changed the
	// power since: its final reading, if any, is older than the read, so it
	// does not cover the rest of the operation. One that finished in the
	// same second cannot be ordered after the read, so it counts as later.
	if last := state.Spec.LastResult; last != nil && !last.FinishedAt.Before(&read.At) {
		return Reading{}
	}
	return read
}

// PowerReading is ReadPower's state and time.
func PowerReading(device *inventory.Device, state *ops.DeviceCustody) (ops.ObservedPowerState, metav1.Time) {
	reading := ReadPower(device, state)
	return reading.State, reading.At
}

// discoveredPower is the newer of discovery's two readings that count, a tie
// going to the power-only read.
func discoveredPower(device *inventory.Device) Reading {
	discovery := device.Status.Discovery
	if discovery == nil || device.Spec.Identity.SystemUUID == "" {
		return Reading{}
	}
	endpoint := ""
	if device.Spec.BMC != nil {
		endpoint = device.Spec.BMC.Endpoint
	}
	var out Reading
	if system := discoveredSystem(device); system != nil && discovery.Inventory.Endpoint == endpoint && ops.ObservedPowerState(system.PowerState).Settled() {
		out = Reading{State: ops.ObservedPowerState(system.PowerState), At: discovery.Inventory.ObservedAt, Source: ReadingInventory, BootOverride: system.BootOverride}
	}
	if power := discovery.Power; power != nil && power.Endpoint == endpoint && strings.EqualFold(power.SystemUUID, device.Spec.Identity.SystemUUID) &&
		ops.ObservedPowerState(power.State).Settled() && (out.State == "" || !power.ObservedAt.Before(&out.At)) {
		out = Reading{State: ops.ObservedPowerState(power.State), At: power.ObservedAt, Source: ReadingPowerRead, BootOverride: power.BootOverride}
	}
	return out
}

// finalPower is the final reading of custody's last operation, or nil.
//
// Until every operation result carries its own final reading, only a
// succeeded power operation has one: the state its evidence proved after
// the command. Every other result counts as an operation that ended with no
// final reading. When results carry one, this is the one place that reads
// it.
func finalPower(state *ops.DeviceCustody) *ops.PowerObservation {
	return provenPower(state)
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
