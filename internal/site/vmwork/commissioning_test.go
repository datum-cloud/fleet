package vmwork

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/burnin"
	"go.datum.net/fleet/internal/site/fixture"
)

// localHardware is what the site enrolls for the local guest.
var localHardware = &ops.InspectedHardware{CPU: ops.InspectedCPU{Architecture: "amd64", Cores: 2}, Memory: "2Gi",
	Disks: []ops.InspectedDisk{{Name: "disk-0", Capacity: "2Gi"}}, Interfaces: []ops.InspectedInterface{{Name: "primary", MACAddress: "02:00:00:00:00:01"}}}

// clock is the site's clock, shared by the store and the boot server. Only
// a test moves it.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// commissioningRig is a network-booting rig on a clock only the test moves.
// Its burn-in guest takes boot, on the site's clock, before the boot server
// delivers the image, then runs for burn before it reports.
func commissioningRig(t *testing.T, boot, burn time.Duration) *rig {
	r := newRig(t)
	// A whole second, so the boot log's whole seconds are exact.
	c := &clock{now: time.Now().UTC().Truncate(time.Second)}
	store, err := site.OpenStore(filepath.Join(filepath.Dir(r.config.Disks), "store"), c.read)
	if err != nil {
		t.Fatal(err)
	}
	r.store, r.runner.Store, r.runner.Results = store, store, site.NewResults(store)
	r.clock = c
	r.config.PXE, r.config.Now, r.config.Poll = true, c.read, time.Millisecond
	access := r.runner.Access.(fixture.Access)
	target := access.Enrollment[device]
	target.Hardware = localHardware
	access.Enrollment[device] = target
	r.runner.Kinds["DeviceCommissioning"] = Commissioning{r.config}
	r.vm.burnIn = r.burnInGuest(boot, burn)
	r.vm.admission = func() (Boot, bool) {
		records, err := store.Records(bootRecords)
		if err != nil {
			t.Error(err)
		}
		for _, record := range records {
			var boot Boot
			if json.Unmarshal(record.Data, &boot) == nil && boot.Open && !boot.Closed {
				return boot, true
			}
		}
		return Boot{}, false
	}
	return r
}

// burnInGuest is a burn-in guest the worker watches throughout: on the
// first list the boot server delivers the image after boot, on the second
// burn has passed, and on the third the guest reports and stops.
func (r *rig) burnInGuest(boot, burn time.Duration) func(int) (bool, bool) {
	return func(lists int) (bool, bool) {
		switch lists {
		case 1:
			r.clock.advance(boot)
			r.deliver(r.clock.read())
		case 2:
			r.clock.advance(burn)
		default:
			return true, true
		}
		return false, false
	}
}

// deliver writes the boot server's delivery log for every operation the
// site has a boot admission for, at the given time.
func (r *rig) deliver(at time.Time) {
	r.t.Helper()
	records, err := r.store.Records(bootRecords)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, record := range records {
		dir := filepath.Join(r.config.BootRoot, record.Name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			r.t.Fatal(err)
		}
		stamp := at.UTC().Format(time.RFC3339)
		log := stamp + " admitted boot.ipxe bytes=1\n"
		for _, name := range []string{"boot.ipxe", "kernel", "installer.gz"} {
			log += stamp + " write-complete " + name + " bytes=1\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "boot-delivery.log"), []byte(log), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
}

func commissioningSpec(mutate func(*ops.CommissioningPlanContent)) ops.DeviceCommissioningSpec {
	name, digest, _ := strings.Cut(image, "@")
	content := ops.CommissioningPlanContent{
		Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 2}, Memory: ops.InspectionValue{Capacity: "2Gi"},
			Disks: ops.InspectionDisks{Count: 1, MinCapacity: "1Gi"}, Interfaces: ops.InspectionCount{Count: 1}},
		BurnIn: ops.CommissioningBurnIn{Image: ops.ImageInput{Name: name, Digest: digest}, Duration: metav1.Duration{Duration: time.Minute}},
	}
	if mutate != nil {
		mutate(&content)
	}
	envelope := envelope()
	envelope.Authority = ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "intake"}}
	return ops.DeviceCommissioningSpec{OperationEnvelope: envelope, Plan: ops.CommissioningPlanInput{
		ApprovedPlanReference: ops.ApprovedPlanReference{PlanReference: ops.PlanReference{Name: "local-plan", Generation: 1, Digest: "sha256:" + key}, Approval: "local-plan-approval"},
		Content:               content}}
}

func (r *rig) commission(uid string, spec ops.DeviceCommissioningSpec) (custody.SiteResult, ops.CommissioningEvidence) {
	r.t.Helper()
	work := r.assignment("DeviceCommissioning", uid, 2, spec)
	work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: "serial-001"}
	result, err := r.runner.Run(context.Background(), work)
	if err != nil {
		r.t.Fatal(err)
	}
	var evidence ops.CommissioningEvidence
	if result.Phase == ops.PhaseSucceeded {
		if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
			r.t.Fatal(err)
		}
		// The evidence passes the kind's own validation.
		operation := &ops.DeviceCommissioning{Spec: spec, Status: ops.OperationStatus{Snapshot: &work.Snapshot}}
		if _, err := custody.DeviceCommissioningKind().Evidence(operation, result.Evidence); err != nil {
			r.t.Fatalf("the kind rejects the worker's evidence: %v", err)
		}
	}
	return result, evidence
}

// TestCommissioningBurnsInOnceAndLeavesNoDisk inspects the enrolled guest,
// boots the site image once in burn-in mode, and passes on its receipt.
func TestCommissioningBurnsInOnceAndLeavesNoDisk(t *testing.T) {
	r := commissioningRig(t, time.Minute, 2*time.Minute)
	result, evidence := r.commission("00000000-0000-4000-8000-000000000301", commissioningSpec(nil))
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || evidence.BurnIn == nil || evidence.BurnIn.Result != ops.BurnInPassed {
		t.Fatalf("result = %+v, evidence %+v", result, evidence)
	}
	if r.vm.creates != 1 {
		t.Fatalf("boots = %d, want one burn-in boot", r.vm.creates)
	}
	xml, err := os.ReadFile(filepath.Join(r.config.directory(device, r.assignment("DeviceCommissioning", "00000000-0000-4000-8000-000000000301", 2, nil).Key()), burnInStage+".xml"))
	if err != nil || !strings.Contains(string(xml), "<boot dev='network'/>") {
		t.Fatalf("the burn-in does not boot from the network: %v", err)
	}
	var boot Boot
	if found, err := r.store.GetRecord(device, bootRecords, Key(r.assignment("DeviceCommissioning", "00000000-0000-4000-8000-000000000301", 2, nil).Key()), &boot); err != nil || !found ||
		boot.Mode != burnInStage || boot.DurationSeconds != 60 || boot.Open || !boot.Closed {
		t.Fatalf("the burn-in admission = %+v, %v, %v", boot, found, err)
	}
	if disks, _ := filepath.Glob(filepath.Join(r.config.Disks, "*", "*", "disk.raw")); len(disks) != 0 {
		t.Fatalf("the commissioning left disks %v", disks)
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

// TestABurnInFailureOrAShortBurnInFails records a failed burn-in, and one
// that reported before the plan's duration, as proven failures.
func TestABurnInFailureOrAShortBurnInFails(t *testing.T) {
	failing := commissioningRig(t, 0, 2*time.Minute)
	failing.vm.burnInFails = true
	if result, evidence := failing.commission("00000000-0000-4000-8000-000000000302", commissioningSpec(nil)); result.Phase != ops.PhaseSucceeded ||
		evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseBurnIn || evidence.BurnIn.Result != ops.BurnInFailed {
		t.Fatalf("a failed burn-in = %+v, %+v", result, evidence)
	}
	short := commissioningRig(t, 0, 30*time.Second)
	result, evidence := short.commission("00000000-0000-4000-8000-000000000303", commissioningSpec(nil))
	burnInFailed(t, result, evidence, burnin.TooShort)
}

// TestASlowBootDoesNotLengthenTheBurnIn times the burn-in from the boot
// server's delivery: five minutes of firmware and network boot do not make
// an image that ran thirty seconds long enough.
func TestASlowBootDoesNotLengthenTheBurnIn(t *testing.T) {
	r := commissioningRig(t, 5*time.Minute, 30*time.Second)
	result, evidence := r.commission("00000000-0000-4000-8000-000000000306", commissioningSpec(nil))
	burnInFailed(t, result, evidence, burnin.TooShort)
	if got := evidence.BurnIn.CompletedAt.Sub(evidence.BurnIn.StartedAt.Time); got >= time.Minute {
		t.Fatalf("burn-in recorded as %s", got)
	}
}

// TestBurnInStartsTheSecondAfterTheLastDelivery: the boot log records whole
// seconds, so a burn-in that ran exactly the plan's minute from the logged
// second may have run a little less, and fails.
func TestBurnInStartsTheSecondAfterTheLastDelivery(t *testing.T) {
	r := commissioningRig(t, 0, time.Minute)
	result, evidence := r.commission("00000000-0000-4000-8000-000000000307", commissioningSpec(nil))
	burnInFailed(t, result, evidence, burnin.TooShort)
	if got := evidence.BurnIn.CompletedAt.Sub(evidence.BurnIn.StartedAt.Time); got != 59*time.Second {
		t.Fatalf("burn-in recorded as %s, want 59s", got)
	}
}

// TestARestartAfterAnEarlyReceiptStillFails stops the worker after the
// image reported early and resumes it ten minutes later. The journal would
// show a burn-in far longer than the plan's, but burn-in ends at the last
// sighting without the receipt, so it still fails. A worker that watched the
// receipt appear proves the burn-in too short; one that did not can only
// say a restart left it unproven.
func TestARestartAfterAnEarlyReceiptStillFails(t *testing.T) {
	for name, c := range map[string]struct {
		watched  bool
		mismatch string
	}{
		"receipt seen before the restart":    {watched: true, mismatch: burnin.TooShort},
		"receipt printed during the restart": {watched: false, mismatch: burnin.Restarted},
	} {
		t.Run(name, func(t *testing.T) {
			r := commissioningRig(t, 0, 0)
			uid := "00000000-0000-4000-8000-000000000308"
			spec := commissioningSpec(nil)
			work := r.assignment("DeviceCommissioning", uid, 2, spec)
			work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: "serial-001"}
			ctx, cancel := context.WithCancel(context.Background())
			guest := r.burnInGuest(0, 10*time.Second)
			r.vm.burnIn = func(lists int) (bool, bool) {
				if lists < 3 {
					return guest(lists)
				}
				// The worker stops while the guest still runs, after it
				// read the receipt or before the guest printed it.
				cancel()
				return c.watched, false
			}
			if _, err := r.runner.Run(ctx, work); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted: %v", err)
			}
			if r.journaled(work, burnInStage+"-verified") {
				t.Fatal("the first worker journaled the burn-in before it was stopped")
			}
			r.vm.finish()
			r.clock.advance(10 * time.Minute)
			result, evidence := r.commission(uid, spec)
			burnInFailed(t, result, evidence, c.mismatch)
			if got := evidence.BurnIn.CompletedAt.Sub(evidence.BurnIn.StartedAt.Time); got >= time.Minute {
				t.Fatalf("burn-in recorded as %s", got)
			}
			if r.vm.creates != 1 {
				t.Fatalf("boots = %d, want one", r.vm.creates)
			}
		})
	}
}

// TestNoSightingIsAZeroLengthBurnIn: a guest that reported before any
// worker read its console leaves no sighting, so nothing shows the burn-in
// ran, and it fails as a restart left it unproven.
func TestNoSightingIsAZeroLengthBurnIn(t *testing.T) {
	r := commissioningRig(t, 0, 0)
	r.vm.burnIn = func(int) (bool, bool) {
		r.deliver(r.clock.read())
		r.clock.advance(10 * time.Minute)
		return true, true
	}
	result, evidence := r.commission("00000000-0000-4000-8000-000000000309", commissioningSpec(nil))
	burnInFailed(t, result, evidence, burnin.Restarted)
	if !evidence.BurnIn.CompletedAt.Equal(&evidence.BurnIn.StartedAt) {
		t.Fatalf("burn-in recorded as %+v, want zero length", evidence.BurnIn)
	}
}

// TestCommissioningChecksBeforeAnyBoot fails a guest that does not meet the
// plan, and refuses a burn-in image the site does not serve, or a site that
// cannot time a burn-in from a network boot, without booting.
func TestCommissioningChecksBeforeAnyBoot(t *testing.T) {
	r := commissioningRig(t, 0, 2*time.Minute)
	result, evidence := r.commission("00000000-0000-4000-8000-000000000304", commissioningSpec(func(c *ops.CommissioningPlanContent) { c.Inspection.CPU.Cores = 4 }))
	if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.FailedPhase != ops.PhaseInspect || r.vm.creates != 0 {
		t.Fatalf("a mismatched guest = %+v, %+v, boots %d", result, evidence, r.vm.creates)
	}
	refused, _ := r.commission("00000000-0000-4000-8000-000000000305", commissioningSpec(func(c *ops.CommissioningPlanContent) {
		c.BurnIn.Image.Digest = "sha256:" + strings.Repeat("c", 64)
	}))
	if refused.Phase != ops.PhaseFailed || refused.Reason != custody.ReasonTargetUnsupported || r.vm.creates != 0 {
		t.Fatalf("another burn-in image = %+v, boots %d", refused, r.vm.creates)
	}
	direct := r.config
	direct.PXE = false
	r.runner.Kinds["DeviceCommissioning"] = Commissioning{direct}
	refused, _ = r.commission("00000000-0000-4000-8000-000000000310", commissioningSpec(nil))
	if refused.Phase != ops.PhaseFailed || refused.Reason != custody.ReasonTargetUnsupported || r.vm.creates != 0 {
		t.Fatalf("a direct kernel boot = %+v, boots %d", refused, r.vm.creates)
	}
}

// journaled reports whether a step of the operation is journaled done.
func (r *rig) journaled(work site.Assignment, step string) bool {
	r.t.Helper()
	journal, err := r.store.Journal(device)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, entry := range journal {
		if entry.Operation == work.Key() && entry.Step == step && entry.State == site.StepDone {
			return true
		}
	}
	return false
}
