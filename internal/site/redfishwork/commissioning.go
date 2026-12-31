package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/burnin"
	"k8s.io/apimachinery/pkg/api/resource"
)

var burnInPhase = phase{"burnin", "Pxe", "FLEET-BURNIN:", "burnin"}

// Commissioning is the DeviceCommissioning worker. It inspects the server and
// checks its firmware with GETs only, then runs the plan's burn-in image
// with one network boot. A proven verdict, pass or fail, is a success; the
// evidence carries the result.
type Commissioning struct {
	Config
	// HTTPSBoot is the site's HTTPS boot endpoint, for the
	// HTTPSBootDiagnostic method.
	HTTPSBoot *HTTPSBoot
	// BurnInDigest is the digest of the boot image the site serves. A plan
	// whose burn-in image has another digest is refused before anything is
	// sent.
	BurnInDigest string
}

var _ site.Kind = Commissioning{}

func (k Commissioning) Check(_ context.Context, work *site.Work) *custody.Refusal {
	if conn(work) == nil {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "this site does not reach the server over Redfish"}
	}
	if refusal := k.CheckInputs(work.Assignment); refusal != nil {
		return refusal
	}
	spec, _ := commissioningSpec(work)
	content := spec.Plan.Content
	if d := content.BurnIn.Duration.Duration; d < time.Minute || d > 24*time.Hour {
		return &custody.Refusal{Reason: ReasonInputs, Message: "the burn-in duration is outside 1 minute to 24 hours"}
	}
	if _, ok := mib(content.Inspection.Memory.Capacity); !ok {
		return &custody.Refusal{Reason: ReasonInputs, Message: "the plan's memory capacity does not parse"}
	}
	if _, ok := mib(content.Inspection.Disks.MinCapacity); !ok {
		return &custody.Refusal{Reason: ReasonInputs, Message: "the plan's minimum disk capacity does not parse"}
	}
	if content.BurnIn.Method == ops.HTTPSBootDiagnostic {
		return k.checkHTTPSBoot(work)
	}
	if k.BurnInDigest == "" || spec.Plan.Content.BurnIn.Image.Digest != k.BurnInDigest {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the site does not serve the plan's burn-in image"}
	}
	if conn(work).Target.Console == "" && k.BurnInReceipt == nil {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the site's enrollment names no console for receipts"}
	}
	if !contains(conn(work).System.BootTargets, "Pxe") || !conn(work).System.OffersOnce() {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the system does not offer a one-time network boot"}
	}
	if k.BurnInReceipt != nil && !conn(work).System.ExplicitPXEOnce() {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "pinned System did not explicitly advertise Pxe and Once"}
	}
	for _, need := range []string{"On", "ForceOff"} {
		if !contains(conn(work).System.ResetTypes, need) {
			return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the system does not offer reset " + need}
		}
	}
	return nil
}

var _ site.InputChecker = Commissioning{}

// CheckInputs refuses a plan this site cannot run from the admitted inputs
// alone: a burn-in method the worker does not run, or an HTTPS boot
// diagnostic the site does not serve for the Device.
func (k Commissioning) CheckInputs(assignment site.Assignment) *custody.Refusal {
	var spec ops.DeviceCommissioningSpec
	if err := json.Unmarshal(assignment.Inputs, &spec); err != nil {
		return &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceCommissioning spec"}
	}
	content := spec.Plan.Content
	if refusal := unsupportedMethod(content.BurnIn.Method); refusal != nil {
		return refusal
	}
	if content.BurnIn.Method == ops.HTTPSBootDiagnostic {
		return k.httpsBootServed(assignment, content)
	}
	return nil
}

// unsupportedMethod refuses a burn-in method the worker does not run, before
// anything is sent. A method the worker gains is added here and dispatched
// in Check and Run.
func unsupportedMethod(method string) *custody.Refusal {
	switch method {
	case "", ops.HTTPSBootDiagnostic:
		return nil
	case ops.RunningHostSSH:
		return &custody.Refusal{Reason: custody.ReasonBurnInMethodRemoved, Message: ops.RunningHostSSHRemoved}
	}
	return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "this site runs no such burn-in method"}
}

func commissioningSpec(work *site.Work) (ops.DeviceCommissioningSpec, error) {
	var spec ops.DeviceCommissioningSpec
	err := json.Unmarshal(work.Inputs, &spec)
	return spec, err
}

func (k Commissioning) Run(ctx context.Context, work *site.Work) (any, error) {
	spec, err := commissioningSpec(work)
	if err != nil {
		return nil, &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceCommissioning spec"}
	}
	plan := spec.Plan.Content
	if refusal := unsupportedMethod(plan.BurnIn.Method); refusal != nil {
		return nil, refusal
	}
	if plan.BurnIn.Method == ops.HTTPSBootDiagnostic {
		return k.runHTTPSBoot(ctx, work, spec)
	}
	fail := func(evidence ops.CommissioningEvidence, phase ops.CommissioningPhase, mismatches []string) (any, error) {
		evidence.Result, evidence.FailedPhase = ops.CommissioningFailed, phase
		evidence.Mismatches = bound(mismatches)
		return fit(evidence), nil
	}

	// Inspection and the firmware check run once, before any effect, and
	// their passing evidence is stored before the first burn-in step. A
	// resumed worker reuses it instead of reading the server again, so
	// nothing it reads after an effect can become an inspection verdict.
	var record preflight
	found, err := work.Store().GetRecord(work.Device, preflightRecords, work.Key(), &record)
	if err != nil {
		return nil, err
	}
	if !found {
		if work.Journaled(burnInPhase.name + "-power-off") {
			return nil, errors.New("burn-in began without a stored inspection")
		}
		evidence, phase, mismatches, err := k.preflight(ctx, work, spec)
		if err != nil {
			return nil, err
		}
		if len(mismatches) > 0 {
			return fail(evidence, phase, mismatches)
		}
		record = preflight{Evidence: evidence}
		if err := work.Store().PutRecord(work.Device, work.Fence, preflightRecords, work.Key(), record); err != nil {
			return nil, err
		}
	}
	evidence := record.Evidence

	// Burn in: one network boot of the plan's image.
	steps, result, err := k.burnIn(ctx, work, plan.BurnIn.Duration.Duration)
	if err != nil {
		return nil, err
	}
	evidence.Steps = steps
	// Burn-in is timed from the boot server's delivery of the image to the
	// last time a worker saw no receipt; see package burnin.
	measured, err := burnin.Measure(work, filepath.Join(BootDirectory(k.BootRoot, work.Key()), "boot-delivery.log"), plan.BurnIn.Duration.Duration)
	if err != nil {
		return nil, err
	}
	evidence.BurnIn = &ops.BurnInEvidence{Result: result, StartedAt: metaNow(measured.StartedAt), CompletedAt: metaNow(measured.CompletedAt)}
	if result != ops.BurnInPassed {
		return fail(evidence, ops.PhaseBurnIn, []string{"the burn-in image reported a failure"})
	}
	if measured.Short != "" {
		return fail(evidence, ops.PhaseBurnIn, []string{measured.Short})
	}
	after, err := conn(work).BMC.Hardware(ctx, conn(work).System)
	if err != nil {
		return nil, fmt.Errorf("the server could not be read after burn-in: %w", err)
	}
	if !after.Healthy {
		return fail(evidence, ops.PhaseBurnIn, append([]string{"unhealthy after burn-in"}, after.Unhealthy...))
	}
	evidence.Result = ops.CommissioningPassed
	return fit(evidence), nil
}

// preflightRecords holds each operation's passing inspection and firmware
// evidence, stored before burn-in sends anything.
const preflightRecords = "commissioning"

type preflight struct {
	Evidence ops.CommissioningEvidence `json:"evidence"`
}

// preflight inspects the server and checks its firmware with GETs only. It
// returns the failing phase and what failed, if anything did.
func (k Commissioning) preflight(ctx context.Context, work *site.Work, spec ops.DeviceCommissioningSpec) (ops.CommissioningEvidence, ops.CommissioningPhase, []string, error) {
	evidence := ops.CommissioningEvidence{Plan: spec.Plan.ApprovedPlanReference, BMCPublicKeySHA256: work.Snapshot.BMCPublicKeySHA256}
	hw, err := conn(work).BMC.Hardware(ctx, conn(work).System)
	if err != nil {
		return evidence, "", nil, fmt.Errorf("inspection could not read the server: %w", err)
	}
	// A verdict is about the admitted server only. A BMC that reports
	// another identity gets none: the operation is refused before anything
	// is sent.
	if serial := work.Snapshot.Extra[custody.SnapshotSerialNumber]; serial == "" || !strings.EqualFold(strings.TrimSpace(serial), hw.SerialNumber) || !strings.EqualFold(hw.UUID, work.Snapshot.SystemUUID) {
		return evidence, "", nil, &custody.Refusal{Reason: custody.ReasonDeviceIdentityMismatch, Message: "the BMC reports another serial number or system UUID than the Device records"}
	}
	evidence.SerialNumber, evidence.SystemUUID = clip(hw.SerialNumber), hw.UUID
	evidence.Hardware = inspected(hw, work.Snapshot.Extra[custody.SnapshotHardwareTypes] == custody.HardwareTypesAccepted)
	evidence.Hardware.BootMode = conn(work).System.BootMode
	if mismatches := inspect(spec.Plan.Content.Inspection, hw); len(mismatches) > 0 {
		return evidence, ops.PhaseInspect, mismatches, nil
	}
	firmware, err := conn(work).BMC.Firmware(ctx)
	if err != nil {
		return evidence, "", nil, fmt.Errorf("the firmware inventory could not be read: %w", err)
	}
	reported, mismatches := checkFirmware(spec.Plan.Content.Firmware, firmware)
	evidence.Firmware = reported
	if len(mismatches) > 0 {
		return evidence, ops.PhaseFirmware, mismatches, nil
	}
	return evidence, "", nil, nil
}

// burnIn boots the burn-in image once and reads its one result receipt.
func (k Commissioning) burnIn(ctx context.Context, work *site.Work, duration time.Duration) ([]ops.StepEvidence, ops.BurnInResult, error) {
	boot, err := k.boot(ctx, work, burnInPhase.mode)
	if err != nil {
		return nil, "", err
	}
	if boot.DurationSeconds == 0 {
		boot.DurationSeconds = int64(duration / time.Second)
		if err := k.saveBoot(work, boot); err != nil {
			return nil, "", err
		}
	}
	if err := k.checkBurnInReceipt(ctx, work, boot); err != nil {
		return nil, "", err
	}
	steps, err := k.run(ctx, work, []phase{burnInPhase})
	if err != nil {
		return nil, "", err
	}
	result, err := k.burnInResult(ctx, work, boot)
	if err != nil {
		return nil, "", err
	}
	return steps, result, nil
}

const conflict = "burnin-receipt-unknown"

func journaledBurnIn(work *site.Work) (bool, error) {
	journal, err := work.Store().Journal(work.Device)
	if err != nil {
		return false, err
	}
	var off, armed, requested bool
	for _, entry := range journal {
		if entry.Operation != work.Key() || entry.Fence != work.Fence {
			continue
		}
		switch entry.Step {
		case conflict:
			return false, errors.New("burn-in receipt preflight was inconclusive")
		case "burnin-power-off":
			off = entry.State == site.StepDone
		case "burnin-arm":
			armed = entry.State == site.StepDone
		case "burnin-power-on":
			requested = entry.State == site.StepIntended || entry.State == site.StepDone
		}
	}
	return off && armed && requested, nil
}

func (k Commissioning) checkBurnInReceipt(ctx context.Context, work *site.Work, boot Boot) error {
	journaled, err := journaledBurnIn(work)
	if err != nil {
		return err
	}
	seen, err := k.receipts(ctx, work, boot, burnInPhase)
	if err == nil && (seen == 0 || journaled) {
		return nil
	}
	if markErr := work.Step(ctx, site.Step{Name: conflict, Send: func(context.Context) error { return nil }}); markErr != nil {
		return markErr
	}
	if err != nil {
		return err
	}
	return errors.New("burn-in receipt exists without a matching journaled boot")
}

// burnInResult reads the result of the operation's one burn-in receipt.
// More than one receipt, of either result, proves nothing.
func (c Config) burnInResult(ctx context.Context, work *site.Work, boot Boot) (ops.BurnInResult, error) {
	if c.BurnInReceipt != nil {
		result, err := c.retainedReceipt(ctx, work, boot)
		if err == nil && result == "" {
			err = errors.New("missing final burn-in receipt")
		}
		return result, err
	}
	if n, err := c.receipts(ctx, work, boot, burnInPhase); err != nil {
		return "", err
	} else if n != 1 {
		return "", fmt.Errorf("found %d burn-in receipts for this operation, want one", n)
	}
	data, err := os.ReadFile(filepath.Join(c.ConsoleRoot, filepath.Base(conn(work).Target.Console)))
	if err != nil {
		return "", err
	}
	prefix := burnInPhase.marker + boot.Receipt + ":"
	for _, line := range strings.Split(string(data), "\n") {
		switch strings.TrimSpace(line) {
		case prefix + "passed":
			return ops.BurnInPassed, nil
		case prefix + "failed":
			return ops.BurnInFailed, nil
		}
	}
	return "", errors.New("no burn-in result for this operation")
}

// maxEvidence is the kind's evidence limit, less room for the envelope.
const maxEvidence = 15 << 10

// clip bounds a string the BMC supplied.
func clip(value string) string {
	if len(value) > 128 {
		return value[:128]
	}
	return value
}

// fit keeps the evidence within the kind's limit. It drops the inspected
// component lists before it would drop the verdict.
func fit(evidence ops.CommissioningEvidence) ops.CommissioningEvidence {
	if data, err := json.Marshal(evidence); err == nil && len(data) <= maxEvidence {
		return evidence
	}
	if evidence.Hardware != nil {
		hw := *evidence.Hardware
		hw.Disks, hw.Interfaces = nil, nil
		evidence.Hardware = &hw
	}
	if data, err := json.Marshal(evidence); err == nil && len(data) <= maxEvidence {
		return evidence
	}
	evidence.Mismatches = evidence.Mismatches[:min(len(evidence.Mismatches), 4)]
	evidence.Firmware = nil
	return evidence
}

func bound(list []string) []string {
	if len(list) > 32 {
		list = list[:32]
	}
	for i, value := range list {
		list[i] = clip(value)
	}
	return list
}

func mib(capacity string) (int64, bool) {
	q, err := resource.ParseQuantity(capacity)
	if err != nil {
		return 0, false
	}
	return q.Value() / (1 << 20), true
}

func quantity(bytes int64) string {
	return resource.NewQuantity(bytes, resource.BinarySI).String()
}

// inspect compares what the BMC reported with the plan. CPU and memory must
// match exactly; disks and interfaces are minimums.
func inspect(plan ops.CommissioningInspection, hw redfish.Hardware) []string {
	var out []string
	if !hw.Healthy {
		out = append(out, "unhealthy: "+strings.Join(hw.Unhealthy, ", "))
	}
	var cores int64
	for _, cpu := range hw.Processors {
		cores += cpu.Cores
		if cpu.Architecture != plan.CPU.Architecture {
			out = append(out, fmt.Sprintf("processor %s is %q, want %s", cpu.ID, cpu.Architecture, plan.CPU.Architecture))
		}
	}
	if cores != plan.CPU.Cores {
		out = append(out, fmt.Sprintf("%d cores, want %d", cores, plan.CPU.Cores))
	}
	if want, ok := mib(plan.Memory.Capacity); !ok || hw.MemoryMiB != want {
		out = append(out, fmt.Sprintf("%d MiB of memory, want %s", hw.MemoryMiB, plan.Memory.Capacity))
	}
	minimum, ok := mib(plan.Disks.MinCapacity)
	if !ok {
		out = append(out, "the plan's minimum disk capacity does not parse")
	}
	var disks int64
	for _, disk := range hw.Disks {
		if disk.CapacityBytes/(1<<20) >= minimum {
			disks++
		}
	}
	switch {
	case hw.DisksUnread != nil && len(hw.Disks) == 0 && plan.Disks.Count > 0:
		out = append(out, fmt.Sprintf("the BMC's Chassis drives could not be read (%s), want %d disks of at least %s", unreadReason(hw.DisksUnread), plan.Disks.Count, plan.Disks.MinCapacity))
	case !hw.DisksReported && len(hw.Disks) == 0 && plan.Disks.Count > 0:
		out = append(out, fmt.Sprintf("the BMC reports no disk inventory, want %d disks of at least %s", plan.Disks.Count, plan.Disks.MinCapacity))
	case disks < plan.Disks.Count:
		out = append(out, fmt.Sprintf("%d disks of at least %s, want %d", disks, plan.Disks.MinCapacity, plan.Disks.Count))
	}
	if int64(len(hw.Interfaces)) < plan.Interfaces.Count {
		out = append(out, fmt.Sprintf("%d network interfaces, want %d", len(hw.Interfaces), plan.Interfaces.Count))
	}
	return out
}

func unreadReason(err error) string {
	if status := (redfish.Status{}); errors.As(err, &status) {
		return "HTTP " + strconv.Itoa(status.Code)
	}
	return "no valid response"
}

// inspected is the hardware evidence. With types, it records each drive's
// media and interface and each port's type, which an earlier manager would
// refuse as unknown fields.
func inspected(hw redfish.Hardware, types bool) *ops.InspectedHardware {
	out := &ops.InspectedHardware{Memory: quantity(hw.MemoryMiB << 20)}
	for _, cpu := range hw.Processors {
		out.CPU.Sockets++
		out.CPU.Cores += cpu.Cores
		if out.CPU.Architecture == "" {
			out.CPU.Architecture, out.CPU.Model = clip(cpu.Architecture), clip(cpu.Model)
		}
	}
	for _, disk := range hw.Disks {
		if len(out.Disks) < 64 {
			entry := ops.InspectedDisk{Name: clip(disk.Name), Capacity: quantity(disk.CapacityBytes)}
			if types {
				entry.Media, entry.Interface = diskMedia(disk.MediaType), diskInterface(disk.Protocol)
			}
			out.Disks = append(out.Disks, entry)
		}
	}
	for _, nic := range hw.Interfaces {
		if len(out.Interfaces) < 64 {
			iface := ops.InspectedInterface{Name: clip(nic.ID), MACAddress: nic.MACAddress}
			if types {
				// Every member of a System's EthernetInterfaces is an
				// Ethernet port; Redfish records no other type there.
				iface.Type = interfaceEthernet
			}
			if nic.SpeedMbps > 0 {
				iface.Speed = strconv.FormatInt(nic.SpeedMbps, 10) + "Mbps"
			}
			out.Interfaces = append(out.Interfaces, iface)
		}
	}
	return out
}

const interfaceEthernet = "Ethernet"

// diskMedia maps a Redfish Drive MediaType to the media a MachineProfile
// names. Any other value, such as SMR, is unknown and recorded empty, which
// a profile that names a media does not match.
func diskMedia(mediaType string) string {
	switch mediaType {
	case "SSD", "HDD":
		return mediaType
	}
	return ""
}

// diskInterface maps a Redfish Drive Protocol to the interface a
// MachineProfile names. Any other value is unknown and recorded empty.
func diskInterface(protocol string) string {
	switch protocol {
	case "NVMe", "SATA", "SAS":
		return protocol
	}
	return ""
}

// checkFirmware returns every baseline component as the BMC reported it, and
// what does not match. A component matches the inventory entry whose Id it
// names. Only when no entry has that Id does it match by Name, and then only
// a Name that one entry has: a BMC may list a previous version beside the
// running one under the same Name, and either could be the one running.
func checkFirmware(baseline []ops.FirmwareBaseline, inventory []redfish.Firmware) ([]ops.FirmwareBaseline, []string) {
	var reported []ops.FirmwareBaseline
	var mismatches []string
	for _, want := range baseline {
		var byID, byName []redfish.Firmware
		for _, item := range inventory {
			if item.ID == want.Component {
				byID = append(byID, item)
			}
			if item.Name == want.Component {
				byName = append(byName, item)
			}
		}
		matches := byID
		if len(matches) == 0 {
			matches = byName
		}
		switch len(matches) {
		case 0:
			mismatches = append(mismatches, want.Component+" is not reported")
		case 1:
			item := matches[0]
			reported = append(reported, ops.FirmwareBaseline{Component: want.Component, Version: clip(item.Version)})
			if item.Version != want.Version {
				mismatches = append(mismatches, fmt.Sprintf("%s is %q, want %q", want.Component, clip(item.Version), want.Version))
			}
		default:
			mismatches = append(mismatches, fmt.Sprintf("%s matches %d firmware inventory entries", want.Component, len(matches)))
		}
	}
	return reported, mismatches
}
