package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/burnin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var labBurnIn = "sha256:" + strings.Repeat("d", 64)

func commissioningRunner(t *testing.T, l *lab) *site.Runner {
	r := runner(t, l)
	// The store's clock moves ahead while burn-in runs, so the journal shows
	// a burn-in as long as the plan's without the test waiting for it.
	store := site.NewStore(func() time.Time {
		l.mu.Lock()
		defer l.mu.Unlock()
		return time.Now().Add(l.skew)
	})
	r.Store, r.Results, l.store = store, site.NewResults(store), store
	config := r.Kinds["DeviceWipe"].(Wipe).Config
	r.Kinds["DeviceCommissioning"] = Commissioning{Config: config, BurnInDigest: labBurnIn}
	return r
}

func planSpec(t *testing.T, mutate func(*ops.CommissioningPlanContent)) ops.DeviceCommissioningSpec {
	t.Helper()
	content := ops.CommissioningPlanContent{
		Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 2}, Memory: ops.InspectionValue{Capacity: "2Gi"},
			Disks: ops.InspectionDisks{Count: 1, MinCapacity: "32Gi"}, Interfaces: ops.InspectionCount{Count: 1}},
		Firmware: []ops.FirmwareBaseline{{Component: "BMC", Version: "1.0.0"}},
		BurnIn:   ops.CommissioningBurnIn{Image: ops.ImageInput{Name: "burn-in", Digest: labBurnIn}, Duration: metav1.Duration{Duration: time.Minute}},
	}
	if mutate != nil {
		mutate(&content)
	}
	return ops.DeviceCommissioningSpec{Plan: ops.CommissioningPlanInput{ApprovedPlanReference: ops.ApprovedPlanReference{PlanReference: ops.PlanReference{Name: "plan-example", Generation: 1, Digest: "sha256:" + strings.Repeat("e", 64)}, Approval: "plan-example-0123456789abcdef"}, Content: content}}
}

func commission(t *testing.T, l *lab, r *site.Runner, uid string, spec ops.DeviceCommissioningSpec) (custody.SiteResult, ops.CommissioningEvidence) {
	t.Helper()
	return commissionWith(t, l, r, uid, spec, map[string]string{custody.SnapshotSerialNumber: "serial-001"})
}

// commissionWith runs a commissioning whose admission snapshot carries extra.
func commissionWith(t *testing.T, l *lab, r *site.Runner, uid string, spec ops.DeviceCommissioningSpec, extra map[string]string) (custody.SiteResult, ops.CommissioningEvidence) {
	t.Helper()
	work := assignment(l, "DeviceCommissioning", uid, 1, spec)
	work.Snapshot.Extra = extra
	result, err := r.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	var evidence ops.CommissioningEvidence
	if result.Phase == ops.PhaseSucceeded {
		if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
			t.Fatal(err)
		}
		// The evidence passes the kind's own validation.
		operation := &ops.DeviceCommissioning{Spec: spec, Status: ops.OperationStatus{Snapshot: &work.Snapshot}}
		if _, err := custody.DeviceCommissioningKind().Evidence(operation, result.Evidence); err != nil {
			t.Fatalf("the kind rejects the worker's evidence: %v", err)
		}
	}
	return result, evidence
}

func TestCommissioningPassesAServerThatMeetsThePlan(t *testing.T) {
	l := newLab(t)
	r := commissioningRunner(t, l)
	result, evidence := commission(t, l, r, "op-commission", planSpec(t, nil))
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || l.onCount() != 1 {
		t.Fatalf("result = %+v, evidence %+v, %d power-ons", result, evidence, l.onCount())
	}
	hardware := evidence.Hardware
	if hardware.BootMode != "BIOS" || hardware.CPU.Architecture != "amd64" || hardware.CPU.Cores != 2 || hardware.Memory != "2Gi" || len(hardware.Disks) != 1 || hardware.Disks[0].Capacity != "64Gi" || len(hardware.Interfaces) != 1 {
		t.Fatalf("hardware = %+v", hardware)
	}
	if evidence.SerialNumber != "SERIAL-001" || evidence.BurnIn.Result != ops.BurnInPassed || len(evidence.Firmware) != 1 || evidence.Firmware[0].Version != "1.0.0" {
		t.Fatalf("evidence = %+v", evidence)
	}
	if _, open, _ := OpenAdmission(r.Store, mac, time.Now()); open {
		t.Fatal("the burn-in admission stayed open")
	}
}

// A manager that takes the hardware types gets each drive's media and
// interface and each port's type, as the BMC reported them. One that
// predates them gets the evidence without them, which it would otherwise
// refuse.
func TestCommissioningRecordsHardwareTypesTheManagerTakes(t *testing.T) {
	for name, c := range map[string]struct {
		extra                 map[string]string
		media, iface, nicType string
	}{
		"accepted":      {extra: map[string]string{custody.SnapshotSerialNumber: "serial-001", custody.SnapshotHardwareTypes: custody.HardwareTypesAccepted}, media: "SSD", iface: "NVMe", nicType: "Ethernet"},
		"earlier build": {extra: map[string]string{custody.SnapshotSerialNumber: "serial-001"}},
	} {
		l := newLab(t)
		// The Storage drives carry MediaType and Protocol; SimpleStorage
		// devices carry neither.
		l.both = true
		r := commissioningRunner(t, l)
		result, evidence := commissionWith(t, l, r, "op-types-"+strings.ReplaceAll(name, " ", "-"), planSpec(t, nil), c.extra)
		if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed {
			t.Fatalf("%s: result = %+v, evidence %+v", name, result, evidence)
		}
		hw := evidence.Hardware
		if len(hw.Disks) != 1 || hw.Disks[0].Media != c.media || hw.Disks[0].Interface != c.iface || len(hw.Interfaces) != 1 || hw.Interfaces[0].Type != c.nicType {
			t.Fatalf("%s: hardware = %+v", name, hw)
		}
		if c.media == "" && (bytes.Contains(result.Evidence, []byte(`"media"`)) || bytes.Contains(result.Evidence, []byte(`"interface"`)) || bytes.Contains(result.Evidence, []byte(`"type":"Ethernet"`))) {
			t.Fatalf("%s: the evidence names a field an earlier manager refuses: %s", name, result.Evidence)
		}
	}
}

func TestInspectionMapsRedfishDriveTypes(t *testing.T) {
	hw := redfish.Hardware{Disks: []redfish.Disk{
		{Name: "a", CapacityBytes: 1 << 30, MediaType: "SSD", Protocol: "NVMe"},
		{Name: "b", CapacityBytes: 1 << 30, MediaType: "HDD", Protocol: "SAS"},
		{Name: "c", CapacityBytes: 1 << 30, MediaType: "SSD", Protocol: "SATA"},
		{Name: "d", CapacityBytes: 1 << 30, MediaType: "SMR", Protocol: "PCIe"},
		{Name: "e", CapacityBytes: 1 << 30},
	}, Interfaces: []redfish.NetworkInterface{{ID: "NIC0", MACAddress: mac}}}
	want := [][2]string{{"SSD", "NVMe"}, {"HDD", "SAS"}, {"SSD", "SATA"}, {"", ""}, {"", ""}}
	out := inspected(hw, true)
	for i, disk := range out.Disks {
		if [2]string{disk.Media, disk.Interface} != want[i] {
			t.Errorf("disk %s: media %q interface %q, want %q", disk.Name, disk.Media, disk.Interface, want[i])
		}
	}
	if out.Interfaces[0].Type != "Ethernet" {
		t.Errorf("interface type %q, want Ethernet", out.Interfaces[0].Type)
	}
	for _, disk := range inspected(hw, false).Disks {
		if disk.Media != "" || disk.Interface != "" {
			t.Errorf("disk %s without types: %+v", disk.Name, disk)
		}
	}
}

// A mismatch found by inspection or the firmware check is a proven verdict.
// It sends nothing to the server.
func TestCommissioningFailsAMismatchWithoutSendingAnything(t *testing.T) {
	for name, setup := range map[string]struct {
		lab    func(*lab)
		plan   func(*ops.CommissioningPlanContent)
		phase  ops.CommissioningPhase
		expect string
	}{
		"cores":     {plan: func(p *ops.CommissioningPlanContent) { p.Inspection.CPU.Cores = 4 }, phase: ops.PhaseInspect, expect: "2 cores, want 4"},
		"memory":    {plan: func(p *ops.CommissioningPlanContent) { p.Inspection.Memory.Capacity = "4Gi" }, phase: ops.PhaseInspect, expect: "MiB of memory"},
		"disks":     {plan: func(p *ops.CommissioningPlanContent) { p.Inspection.Disks.Count = 2 }, phase: ops.PhaseInspect, expect: "disks of at least"},
		"unhealthy": {lab: func(l *lab) { l.unhealthy = "DIMM0" }, phase: ops.PhaseInspect, expect: "Memory DIMM0"},
		"firmware":  {lab: func(l *lab) { l.bmcFW = "0.9.0" }, phase: ops.PhaseFirmware, expect: `BMC is "0.9.0"`},
		"missing": {plan: func(p *ops.CommissioningPlanContent) {
			p.Firmware = append(p.Firmware, ops.FirmwareBaseline{Component: "BIOS", Version: "1"})
		}, phase: ops.PhaseFirmware, expect: "BIOS is not reported"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t)
			if setup.lab != nil {
				setup.lab(l)
			}
			r := commissioningRunner(t, l)
			result, evidence := commission(t, l, r, "op-"+name, planSpec(t, setup.plan))
			if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != setup.phase || !strings.Contains(strings.Join(evidence.Mismatches, ";"), setup.expect) {
				t.Fatalf("result = %+v, evidence %+v", result, evidence)
			}
			if l.effectCount() != 0 {
				t.Fatalf("%d effectful requests reached the BMC", l.effectCount())
			}
		})
	}
}

func TestABurnInFailureIsAProvenVerdictAndLeavesTheServerOff(t *testing.T) {
	l := newLab(t)
	l.burnIn = "failed"
	r := commissioningRunner(t, l)
	result, evidence := commission(t, l, r, "op-burn-fail", planSpec(t, nil))
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseBurnIn || evidence.BurnIn.Result != ops.BurnInFailed {
		t.Fatalf("result = %+v, evidence %+v", result, evidence)
	}
	if l.power != "Off" || l.onCount() != 1 {
		t.Fatalf("power %s after %d power-ons", l.power, l.onCount())
	}
}

// The site serves one burn-in image. A plan that names another is refused
// before anything is sent.
func TestCommissioningRefusesABurnInImageTheSiteDoesNotServe(t *testing.T) {
	l := newLab(t)
	r := commissioningRunner(t, l)
	spec := planSpec(t, func(p *ops.CommissioningPlanContent) { p.BurnIn.Image.Digest = "sha256:" + strings.Repeat("f", 64) })
	result, _ := commission(t, l, r, "op-other-image", spec)
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || l.effectCount() != 0 {
		t.Fatalf("result = %+v, %d effects", result, l.effectCount())
	}
}

// A plan that names the removed RunningHostSSH method, or a method the
// worker does not know, is refused before anything is sent. Run refuses it
// too, so no such plan ever falls through to the network-boot burn-in.
func TestCommissioningRefusesAMethodItDoesNotRun(t *testing.T) {
	registry := custody.NewRegistry()
	if err := registry.Register(custody.DeviceCommissioningKind()); err != nil {
		t.Fatal(err)
	}
	for method, want := range map[string]struct{ reason, message string }{
		ops.RunningHostSSH: {custody.ReasonBurnInMethodRemoved, ops.RunningHostSSHRemoved},
		"NotAMethod":       {ReasonUnsupportedTarget, "this site runs no such burn-in method"},
	} {
		l := newLab(t)
		r := commissioningRunner(t, l)
		access := r.Access.(site.RedfishAccess)
		read := &readCredentials{Credentials: access.Credentials}
		access.Credentials = read
		r.Access = access
		spec := planSpec(t, func(p *ops.CommissioningPlanContent) { p.BurnIn.Method = method })
		result, _ := commission(t, l, r, "op-method", spec)
		if result.Phase != ops.PhaseFailed || result.Reason != want.reason || result.Message != want.message || l.effectCount() != 0 || read.count != 0 {
			t.Fatalf("%s: result = %+v, %d effects, %d credential reads", method, result, l.effectCount(), read.count)
		}
		if !registry.Declared("DeviceCommissioning", result.Reason, custody.RaisedByWorker) {
			t.Fatalf("%s: the kind does not declare the worker's reason %s", method, result.Reason)
		}
		work := &site.Work{Assignment: assignment(l, "DeviceCommissioning", "op-run", 2, spec)}
		connection, refused := r.Access.Prepare(context.Background(), work.Assignment)
		if refused != nil {
			t.Fatal(refused)
		}
		work.Connection = connection
		if checked := r.Kinds["DeviceCommissioning"].Check(context.Background(), work); checked == nil || checked.Reason != want.reason || checked.Message != want.message {
			t.Fatalf("%s: check = %+v", method, checked)
		}
		var refusal *custody.Refusal
		if _, err := r.Kinds["DeviceCommissioning"].Run(context.Background(), work); !errors.As(err, &refusal) || refusal.Reason != want.reason || l.effectCount() != 0 {
			t.Fatalf("%s: run = %v, %d effects", method, err, l.effectCount())
		}
	}
}

func TestTheBootServerPassesTheBurnInDuration(t *testing.T) {
	l := newLab(t)
	r := commissioningRunner(t, l)
	commission(t, l, r, "op-duration", planSpec(t, nil))
	var boot Boot
	if _, err := r.Store.GetRecord(device, "boot", l.operation, &boot); err != nil || boot.Mode != "burnin" || boot.DurationSeconds != 60 {
		t.Fatalf("boot = %+v, %v", boot, err)
	}
}

// A worker resumed after burn-in powered the server on reuses the stored
// inspection. A fault it reads afterwards fails burn-in, never inspection,
// and it powers on no second time.
func TestAResumedCommissioningKeepsItsInspection(t *testing.T) {
	l := newLab(t)
	r := commissioningRunner(t, l)
	work := assignment(l, "DeviceCommissioning", "op-resume", 1, planSpec(t, nil))
	work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: "serial-001"}
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	l.onHook = func() { once.Do(func() { l.setUnhealthy("DIMM0"); cancel() }) }
	if _, err := r.Run(ctx, work); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted: %v", err)
	}
	l.onHook = nil
	result, err := r.Run(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	var evidence ops.CommissioningEvidence
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
		t.Fatalf("result = %+v", result)
	}
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseBurnIn || l.onCount() != 1 {
		t.Fatalf("result = %+v, evidence %+v, %d power-ons", result, evidence, l.onCount())
	}
	if evidence.BurnIn.StartedAt.IsZero() || evidence.BurnIn.CompletedAt.Before(&evidence.BurnIn.StartedAt) {
		t.Fatalf("burn-in times = %+v", evidence.BurnIn)
	}
}

func TestTwoBurnInReceiptsProveNothing(t *testing.T) {
	l := newLab(t)
	l.receipts = 2
	r := commissioningRunner(t, l)
	result, _ := commission(t, l, r, "op-two-receipts", planSpec(t, nil))
	if result.Phase != ops.PhaseFailed {
		t.Fatalf("result = %+v", result)
	}
}

func TestBurnInReceiptNeedsAJournaledBoot(t *testing.T) {
	for _, verdict := range []ops.BurnInResult{ops.BurnInPassed, ops.BurnInFailed} {
		for _, prior := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/prior-boot=%t", verdict, prior), func(t *testing.T) {
				lab := newLab(t)
				runner := commissioningRunner(t, lab)
				spec := planSpec(t, nil)
				assignment := assignment(lab, "DeviceCommissioning", "op-receipt", 1, spec)
				assignment.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: "serial-001"}
				if prior {
					ctx, cancel := context.WithCancel(context.Background())
					lab.beforeReceipt = cancel
					if _, err := runner.Run(ctx, assignment); !errors.Is(err, context.Canceled) {
						t.Fatalf("interrupt after power-on: %v", err)
					}
				}
				worker := runner.Kinds["DeviceCommissioning"].(Commissioning)
				worker.BurnInReceipt = func(context.Context, *site.Work, Boot) (ops.BurnInResult, error) { return verdict, nil }
				runner.Kinds["DeviceCommissioning"] = worker
				before := lab.effectCount()
				result, err := runner.Run(context.Background(), assignment)
				if err != nil || lab.effectCount() != before {
					t.Fatalf("run: %v; effects before %d, after %d", err, before, lab.effectCount())
				}
				if !prior {
					var retained receiptObservation
					found, readErr := runner.Store.GetRecord(assignment.Device, records, assignment.Key(), &retained)
					if readErr != nil || !found || !retained.Conflict || retained.Verdict != verdict {
						t.Fatalf("unexpected verdict not atomically classified: %+v, %v", retained, readErr)
					}
					if result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 {
						t.Fatalf("unproven receipt: %+v", result)
					}
					return
				}
				var evidence ops.CommissioningEvidence
				if result.Phase != ops.PhaseSucceeded || json.Unmarshal(result.Evidence, &evidence) != nil || evidence.BurnIn == nil || evidence.BurnIn.Result != verdict {
					t.Fatalf("resumed verdict: %+v", result)
				}
			})
		}
	}
}

func TestContradictoryBurnInReceiptsFail(t *testing.T) {
	lab := newLab(t)
	runner := commissioningRunner(t, lab)
	request := assignment(lab, "DeviceCommissioning", "op-conflict", 1, planSpec(t, nil))
	request.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: "serial-001"}
	ctx, cancel := context.WithCancel(context.Background())
	lab.beforeReceipt = cancel
	if _, err := runner.Run(ctx, request); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	worker := runner.Kinds["DeviceCommissioning"].(Commissioning)
	reads := 0
	worker.BurnInReceipt = func(context.Context, *site.Work, Boot) (ops.BurnInResult, error) {
		reads++
		switch reads {
		case 1:
			return "", nil
		case 2:
			return ops.BurnInFailed, nil
		default:
			return ops.BurnInPassed, nil
		}
	}
	runner.Kinds["DeviceCommissioning"] = worker
	before := lab.effectCount()
	result, err := runner.Run(context.Background(), request)
	if err != nil || reads < 3 || result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 || before != lab.effectCount() {
		t.Fatalf("reads=%d phase=%v err=%v effects=%d", reads, result.Phase, err, lab.effectCount()-before)
	}
}

func TestDeadlineDuringFirstReceiptPoll(t *testing.T) {
	for _, lateAbsent := range []bool{false, true} {
		t.Run(fmt.Sprintf("late-absent=%t", lateAbsent), func(t *testing.T) { deadlineDuringFirstReceiptPoll(t, lateAbsent) })
	}
}

func deadlineDuringFirstReceiptPoll(t *testing.T, lateAbsent bool) {
	lab := newLab(t)
	runner := commissioningRunner(t, lab)
	request := assignment(lab, "DeviceCommissioning", "op-poll-deadline", 1, planSpec(t, nil))
	request.Deadline = time.Now().Add(2 * time.Second)
	request.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: "serial-001"}
	worker := runner.Kinds["DeviceCommissioning"].(Commissioning)
	polled := false
	worker.BurnInReceipt = func(ctx context.Context, _ *site.Work, _ Boot) (ops.BurnInResult, error) {
		polled = true
		<-ctx.Done()
		if lateAbsent {
			return "", nil
		}
		return "", ctx.Err()
	}
	runner.Kinds["DeviceCommissioning"] = worker
	result, err := runner.Run(context.Background(), request)
	if err != nil || !polled || result.Phase != ops.PhaseFailed || len(result.Evidence) != 0 || lab.effectCount() != 0 {
		t.Fatalf("poll=%t phase=%s err=%v effects=%d", polled, result.Phase, err, lab.effectCount())
	}
}

func TestAServerUnhealthyAfterBurnInFails(t *testing.T) {
	l := newLab(t)
	r := commissioningRunner(t, l)
	l.onHook = func() { l.setUnhealthy("CPU0") }
	result, evidence := commission(t, l, r, "op-after", planSpec(t, nil))
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseBurnIn || !strings.Contains(strings.Join(evidence.Mismatches, ";"), "Processor CPU0") {
		t.Fatalf("result = %+v, evidence %+v", result, evidence)
	}
}

// Redfish lets a component omit its health. That is not a fault.
func TestAnOmittedHealthIsNotAFault(t *testing.T) {
	l := newLab(t)
	l.noHealth = true
	r := commissioningRunner(t, l)
	if result, evidence := commission(t, l, r, "op-no-health", planSpec(t, nil)); evidence.Result != ops.CommissioningPassed {
		t.Fatalf("result = %+v, evidence %+v", result, evidence)
	}
}

// A drive listed under Storage and SimpleStorage, or linked twice, counts
// once, and a drive under a Chassis is read.
func TestADriveListedTwiceCountsOnce(t *testing.T) {
	l := newLab(t)
	l.both = true
	r := commissioningRunner(t, l)
	result, evidence := commission(t, l, r, "op-both", planSpec(t, func(p *ops.CommissioningPlanContent) { p.Inspection.Disks.Count = 2 }))
	if result.Phase != ops.PhaseSucceeded || evidence.FailedPhase != ops.PhaseInspect || len(evidence.Hardware.Disks) != 1 {
		t.Fatalf("result = %+v, evidence %+v", result, evidence)
	}
}

// A Storage collection that lists no drives does not hide the drive under
// SimpleStorage.
func TestAnEmptyStorageFallsBackToSimpleStorage(t *testing.T) {
	l := newLab(t)
	l.emptyStorage = true
	r := commissioningRunner(t, l)
	result, evidence := commission(t, l, r, "op-empty-storage", planSpec(t, nil))
	if evidence.Result != ops.CommissioningPassed || len(evidence.Hardware.Disks) != 1 {
		t.Fatalf("result = %+v, evidence %+v", result, evidence)
	}
}

// A Disabled memory module is not memory the server has.
func TestADisabledMemoryModuleDoesNotCount(t *testing.T) {
	l := newLab(t)
	l.disabledDIMM = true
	r := commissioningRunner(t, l)
	result, evidence := commission(t, l, r, "op-disabled-dimm", planSpec(t, nil))
	if evidence.Result != ops.CommissioningPassed || evidence.Hardware.Memory != "2Gi" {
		t.Fatalf("result = %+v, evidence %+v", result, evidence)
	}
}

func TestCommissioningRefusesUnusablePlanValues(t *testing.T) {
	for name, mutate := range map[string]func(*ops.CommissioningPlanContent){
		"short burn-in": func(p *ops.CommissioningPlanContent) { p.BurnIn.Duration.Duration = time.Second },
		"memory":        func(p *ops.CommissioningPlanContent) { p.Inspection.Memory.Capacity = "lots" },
		"disk minimum":  func(p *ops.CommissioningPlanContent) { p.Inspection.Disks.MinCapacity = "big" },
	} {
		l := newLab(t)
		r := commissioningRunner(t, l)
		result, _ := commission(t, l, r, "op-"+strings.ReplaceAll(name, " ", "-"), planSpec(t, mutate))
		if result.Phase != ops.PhaseFailed || result.Reason != ReasonInputs || l.effectCount() != 0 {
			t.Fatalf("%s: result = %+v", name, result)
		}
	}
}

func TestOversizedEvidenceKeepsTheVerdict(t *testing.T) {
	evidence := ops.CommissioningEvidence{Result: ops.CommissioningFailed, FailedPhase: ops.PhaseInspect, Hardware: &ops.InspectedHardware{}}
	for i := range 64 {
		evidence.Hardware.Disks = append(evidence.Hardware.Disks, ops.InspectedDisk{Name: strings.Repeat("d", 128) + fmt.Sprint(i), Capacity: "1Ti"})
		evidence.Hardware.Interfaces = append(evidence.Hardware.Interfaces, ops.InspectedInterface{Name: strings.Repeat("n", 128), MACAddress: mac})
	}
	for range 32 {
		evidence.Mismatches = append(evidence.Mismatches, strings.Repeat("m", 128))
	}
	fitted := fit(evidence)
	data, _ := json.Marshal(fitted)
	if len(data) > maxEvidence || fitted.Result != ops.CommissioningFailed || fitted.FailedPhase != ops.PhaseInspect {
		t.Fatalf("fitted evidence is %d bytes: %+v", len(data), fitted.Result)
	}
}

// burnInFailed checks a proven burn-in failure with the given mismatch.
func burnInFailed(t *testing.T, result custody.SiteResult, evidence ops.CommissioningEvidence, mismatch string) {
	t.Helper()
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseBurnIn ||
		len(evidence.Mismatches) != 1 || evidence.Mismatches[0] != mismatch {
		t.Fatalf("result = %+v, evidence %+v; want the burn-in to fail with %q", result, evidence, mismatch)
	}
}

// A worker that watched the receipt appear proves the burn-in too short.
func TestABurnInShorterThanThePlanFails(t *testing.T) {
	l := newLab(t)
	l.burnTime = 0
	r := commissioningRunner(t, l)
	result, evidence := commission(t, l, r, "op-short", planSpec(t, nil))
	burnInFailed(t, result, evidence, burnin.TooShort)
}

// A burn-in is timed from the image's delivery: a slow firmware start and
// network boot do not make an early-reporting image long enough.
func TestASlowBootDoesNotLengthenTheBurnIn(t *testing.T) {
	l := newLab(t)
	l.pxeTime, l.burnTime = 5*time.Minute, 30*time.Second
	r := commissioningRunner(t, l)
	result, evidence := commission(t, l, r, "op-slow-boot", planSpec(t, nil))
	burnInFailed(t, result, evidence, burnin.TooShort)
}

// A BMC that reports another serial number gets no verdict: a Failed one
// would be about another server. The operation is refused before anything
// is sent.
func TestCommissioningRefusesAnotherServer(t *testing.T) {
	l := newLab(t)
	l.serial = "OTHER"
	r := commissioningRunner(t, l)
	result, _ := commission(t, l, r, "op-other-serial", planSpec(t, nil))
	if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonDeviceIdentityMismatch || len(result.Evidence) != 0 || l.effectCount() != 0 {
		t.Fatalf("result = %+v, %d effects", result, l.effectCount())
	}
}

// A worker killed after the image reported early, before it journaled the
// burn-in done, is replaced ten minutes later. The replacement's journal
// time is long after the plan's duration, but burn-in ends at the last
// stored sighting without the receipt, so it still fails. A worker that
// watched the receipt appear proves the burn-in too short; when none did,
// the failure says a restart left the burn-in unproven.
func TestARestartAfterAnEarlyReceiptStillFails(t *testing.T) {
	for name, c := range map[string]struct {
		watched  bool
		mismatch string
	}{
		"receipt seen before the restart":    {watched: true, mismatch: burnin.TooShort},
		"receipt printed during the restart": {watched: false, mismatch: burnin.Restarted},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t)
			l.burnTime = 0
			r := commissioningRunner(t, l)
			spec := planSpec(t, nil)
			work := assignment(l, "DeviceCommissioning", "op-early-restart", 1, spec)
			work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: "serial-001"}
			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan struct{})
			restart := func() {
				cancel()
				<-stopped
				// The replacement starts well after the plan's duration.
				l.mu.Lock()
				l.skew += 10 * time.Minute
				l.mu.Unlock()
			}
			if c.watched {
				// Stop the worker once it has stored its sighting of the
				// receipt appearing.
				l.afterReceipt = func() {
					for {
						var record burnin.Record
						if _, err := l.store.GetRecord(device, burnin.Records, work.Key(), &record); err != nil || record.Exact {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
					restart()
				}
			} else {
				// Stop the worker before the receipt is printed.
				l.beforeReceipt = restart
			}
			_, err := r.Run(ctx, work)
			close(stopped)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted: %v", err)
			}
			// Let the server finish reporting and power off with no worker
			// watching.
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				l.mu.Lock()
				off := l.power == "Off"
				l.mu.Unlock()
				if off {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the server never powered off")
				}
			}
			journal, err := r.Store.Journal(device)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range journal {
				if entry.Operation == work.Key() && entry.Step == burnInPhase.name+"-verified" && entry.State == site.StepDone {
					t.Fatal("the first worker journaled the burn-in before it was stopped")
				}
			}
			l.beforeReceipt, l.afterReceipt = nil, nil
			result, err := r.Run(context.Background(), work)
			if err != nil {
				t.Fatal(err)
			}
			var evidence ops.CommissioningEvidence
			if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
				t.Fatalf("result = %+v", result)
			}
			burnInFailed(t, result, evidence, c.mismatch)
			if l.onCount() != 1 {
				t.Fatalf("%d power-ons", l.onCount())
			}
			if got := evidence.BurnIn.CompletedAt.Sub(evidence.BurnIn.StartedAt.Time); got >= time.Minute {
				t.Fatalf("burn-in recorded as %s", got)
			}
			operation := &ops.DeviceCommissioning{Spec: spec, Status: ops.OperationStatus{Snapshot: &work.Snapshot}}
			if _, err := custody.DeviceCommissioningKind().Evidence(operation, result.Evidence); err != nil {
				t.Fatalf("the kind rejects the worker's evidence: %v", err)
			}
		})
	}
}

// A baseline matches the entry whose Id it names before any entry by Name,
// and a Name two entries share matches neither: a previous version listed
// first must not stand in for the running one.
func TestFirmwareMatchesByIdAndRefusesAnAmbiguousName(t *testing.T) {
	for name, c := range map[string]struct {
		inventory []redfish.Firmware
		want      ops.FirmwareBaseline
		mismatch  string
	}{
		"id before name": {
			inventory: []redfish.Firmware{{ID: "Previous", Name: "BMC", Version: "1.0.0"}, {ID: "BMC", Name: "BMC firmware", Version: "2.0.0"}},
			want:      ops.FirmwareBaseline{Component: "BMC", Version: "1.0.0"}, mismatch: `BMC is "2.0.0"`,
		},
		"shared name": {
			inventory: []redfish.Firmware{{ID: "BIOS-previous", Name: "BIOS", Version: "1"}, {ID: "BIOS-current", Name: "BIOS", Version: "2"}},
			want:      ops.FirmwareBaseline{Component: "BIOS", Version: "1"}, mismatch: "BIOS matches 2 firmware inventory entries",
		},
		"unique name": {
			inventory: []redfish.Firmware{{ID: "0", Name: "BIOS", Version: "1"}},
			want:      ops.FirmwareBaseline{Component: "BIOS", Version: "1"},
		},
	} {
		_, mismatches := checkFirmware([]ops.FirmwareBaseline{c.want}, c.inventory)
		if got := strings.Join(mismatches, ";"); (c.mismatch == "") != (got == "") || !strings.Contains(got, c.mismatch) {
			t.Errorf("%s: mismatches %q, want %q", name, got, c.mismatch)
		}
	}
}

func TestInspectionTellsAnUnknownDiskCountFromZero(t *testing.T) {
	server := redfish.Hardware{Healthy: true, Processors: []redfish.Processor{{ID: "CPU0", Architecture: "amd64", Cores: 2}}, MemoryMiB: 2048,
		Interfaces: []redfish.NetworkInterface{{ID: "NIC0"}}}
	reported := server
	reported.DisksReported = true
	unread := server
	unread.DisksUnread = fmt.Errorf("member: %w", redfish.Status{Code: 404})
	transport := server
	transport.DisksUnread = errors.New("redfish: transport failure or unreadable response")
	unflagged := server
	unflagged.Disks = []redfish.Disk{{Name: "disk-0", CapacityBytes: 64 << 30}}
	for name, c := range map[string]struct {
		hw     redfish.Hardware
		count  int64
		expect string
	}{
		"unknown, disks wanted":  {hw: server, count: 1, expect: "the BMC reports no disk inventory, want 1 disks of at least 32Gi"},
		"unknown, none wanted":   {hw: server, count: 0},
		"reported zero, wanted":  {hw: reported, count: 1, expect: "0 disks of at least 32Gi, want 1"},
		"reported zero, no need": {hw: reported, count: 0},
		"unread chassis, wanted": {hw: unread, count: 1, expect: "the BMC's Chassis drives could not be read (HTTP 404), want 1 disks of at least 32Gi"},
		"unread chassis, none":   {hw: unread, count: 0},
		"unread transport":       {hw: transport, count: 1, expect: "the BMC's Chassis drives could not be read (no valid response), want 1 disks of at least 32Gi"},
		"disks read, unreported": {hw: unflagged, count: 1},
	} {
		plan := planSpec(t, func(p *ops.CommissioningPlanContent) { p.Inspection.Disks.Count = c.count }).Plan.Content.Inspection
		got := strings.Join(inspect(plan, c.hw), ";")
		if got != c.expect {
			t.Errorf("%s: mismatches %q, want %q", name, got, c.expect)
		}
	}
}
