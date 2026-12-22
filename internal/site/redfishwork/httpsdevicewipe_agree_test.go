package redfishwork

import (
	"errors"
	"fmt"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// TestTheBindAndTheReleaseWipeAgreeOnEveryDriveSet decides each drive set
// twice, as the manager's bind does from what the site reports and as the
// site's HTTPS release wipe does at release, and requires the same answer
// and the same reason. The wipe's admission snapshot is the one this manager
// writes.
func TestTheBindAndTheReleaseWipeAgreeOnEveryDriveSet(t *testing.T) {
	r := newReleaseTest(t)
	drives := func(n int) []ops.PlannedDrive {
		out := make([]ops.PlannedDrive, n)
		for i := range out {
			out[i] = overwriteDrive(fmt.Sprintf("disk-%d", i))
			out[i].SerialNumber = fmt.Sprintf("EXAMPLE-NVME-%02d", i)
		}
		return out
	}
	for name, test := range map[string]struct {
		change func([]ops.PlannedDrive) []ops.PlannedDrive
		erases bool
	}{
		"four NVMe drives overwritten": {func(d []ops.PlannedDrive) []ops.PlannedDrive { return d }, true},
		"the most drives one erase takes": {func([]ops.PlannedDrive) []ops.PlannedDrive {
			return drives(r.worker.WipeCapability().MaxDrives)
		}, true},
		"a block erase preferred": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase, ops.MethodOverwrite}
			return d
		}, true},
		"a block erase alone": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase}
			return d
		}, true},
		"a SATA drive": {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].Protocol = ops.ProtocolSATA; return d }, false},
		"a SAS drive":  {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[2].Protocol = ops.ProtocolSAS; return d }, false},
		"a cryptographic erase alone": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods = []ops.CleaningMethod{ops.MethodCryptographicErase}
			return d
		}, false},
		"a canary check": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Verify = &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 8}
			return d
		}, false},
		"a missing drive":           {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].State = ops.DriveMissing; return d }, false},
		"an uncovered drive":        {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].State = ops.DriveUncovered; return d }, false},
		"two drives share a serial": {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].SerialNumber = d[0].SerialNumber; return d }, false},
		"a serial with a space":     {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].SerialNumber = "EXAMPLE NVME"; return d }, false},
		"a drive with no serial":    {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].SerialNumber = ""; return d }, false},
		"a drive with no size":      {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].CapacityBytes = 0; return d }, false},
		"no drive":                  {func([]ops.PlannedDrive) []ops.PlannedDrive { return nil }, false},
		"one drive more than one erase takes": {func([]ops.PlannedDrive) []ops.PlannedDrive {
			return drives(r.worker.WipeCapability().MaxDrives + 1)
		}, false},
	} {
		spec := releaseSpec()
		spec.Drives = test.change(spec.Drives)
		r.assign(spec)

		bind := custody.ErasableBy([]custody.WipeCapability{r.worker.WipeCapability()}, spec.Drives)
		_, refusal := r.worker.plan(r.work)
		var refused *custody.NotErasable
		switch {
		case (bind == nil) != test.erases:
			t.Errorf("%s: the bind decided %v, want erasable %v", name, bind, test.erases)
		case (refusal == nil) != test.erases:
			t.Errorf("%s: the release wipe decided %+v, want erasable %v", name, refusal, test.erases)
		case bind != nil && (!errors.As(bind, &refused) || refusal.Reason != custody.ReasonTargetDisks || refusal.Message != refused.Why):
			t.Errorf("%s: the bind refused %v, the release wipe %+v", name, bind, refusal)
		}
		// Every site worker refuses through the same check.
		if refusal := site.CheckErase(r.worker.WipeCapability(), spec.Drives, custody.ReasonTargetDisks); (refusal == nil) != test.erases {
			t.Errorf("%s: the shared check decided %+v", name, refusal)
		}
	}
}

// TestTheSiteReportsWhatItsReleaseWipeErasesOnlyWhileItIsOn reports the
// HTTPS release wipe's capability through the runner, and nothing once a
// site setting turns it off.
func TestTheSiteReportsWhatItsReleaseWipeErasesOnlyWhileItIsOn(t *testing.T) {
	r := newReleaseTest(t)
	runner := &site.Runner{Kinds: map[string]site.Kind{site.KindReleaseWipe: r.worker}}
	if got := runner.ReleaseWipe(); !got.Wipes() || len(got.Protocols) != 1 || got.Protocols[0] != ops.ProtocolNVMe {
		t.Fatalf("an HTTPS site erases %+v", got)
	}
	off := r.worker
	off.Off = true
	runner.Kinds[site.KindReleaseWipe] = off
	if got := runner.ReleaseWipe(); got.Wipes() {
		t.Fatalf("a site that turned release wipes off erases %+v", got)
	}
}
