package redfishwork

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// TestTheBindAndTheReleaseWipeAgreeOnEveryDriveSet decides each drive set
// twice, as the manager's bind does from what the site reports and as the
// site's HTTPS release wipe does at release, and requires the same answer
// and the same reason. The wipe's admission snapshot is the one this manager
// writes. It decides each set again for a site that overwrites every drive
// and hands none to the installer, as the simulator, local VM and virtual
// media sites do.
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
	serial := func(serial string) func([]ops.PlannedDrive) []ops.PlannedDrive {
		return func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].SerialNumber = serial; return d }
	}
	for name, test := range map[string]struct {
		change func([]ops.PlannedDrive) []ops.PlannedDrive
		// erases is the HTTPS release wipe's answer, overwrites the
		// answer of a site that overwrites every drive.
		erases, overwrites bool
	}{
		"four NVMe drives overwritten": {func(d []ops.PlannedDrive) []ops.PlannedDrive { return d }, true, true},
		"the most drives one erase takes": {func([]ops.PlannedDrive) []ops.PlannedDrive {
			return drives(r.worker.WipeCapability().MaxDrives)
		}, true, true},
		"a block erase preferred": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase, ops.MethodOverwrite}
			return d
		}, true, true},
		"a block erase alone": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase}
			return d
		}, true, false},
		"a SATA drive": {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].Protocol = ops.ProtocolSATA; return d }, false, true},
		"a SAS drive":  {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[2].Protocol = ops.ProtocolSAS; return d }, false, true},
		"a cryptographic erase alone": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods = []ops.CleaningMethod{ops.MethodCryptographicErase}
			return d
		}, false, false},
		"a canary check of too few samples": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods, d[1].Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 8}
			return d
		}, false, false},
		"a canary check of a block erase": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Methods, d[1].Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64}
			return d
		}, true, false},
		"a canary check of an overwrite": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			d[1].Verify = &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64}
			return d
		}, false, false},
		"every drive block erased and checked by canaries": {func(d []ops.PlannedDrive) []ops.PlannedDrive {
			for i := range d {
				d[i].Methods, d[i].Verify = []ops.CleaningMethod{ops.MethodBlockErase}, &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 1024}
			}
			return d
		}, true, false},
		"a missing drive":                         {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].State = ops.DriveMissing; return d }, false, false},
		"an uncovered drive":                      {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].State = ops.DriveUncovered; return d }, false, false},
		"two drives share a serial":               {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].SerialNumber = d[0].SerialNumber; return d }, false, false},
		"a serial with a space":                   {serial("S 123"), false, true},
		"a serial with a trailing space":          {serial("WD-1234 "), false, true},
		"a serial of 61 characters":               {serial(strings.Repeat("S", 61)), false, true},
		"a serial with a slash":                   {serial("a/b"), false, true},
		"a serial that begins with an underscore": {serial("_x"), false, true},
		"a drive with no serial":                  {serial(""), false, false},
		"a drive with no size":                    {func(d []ops.PlannedDrive) []ops.PlannedDrive { d[1].CapacityBytes = 0; return d }, false, false},
		"no drive":                                {func([]ops.PlannedDrive) []ops.PlannedDrive { return nil }, false, false},
		"one drive more than one erase takes": {func([]ops.PlannedDrive) []ops.PlannedDrive {
			return drives(r.worker.WipeCapability().MaxDrives + 1)
		}, false, false},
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

		overwrite := Wipe{}.WipeCapability()
		bind = custody.ErasableBy([]custody.WipeCapability{overwrite}, spec.Drives)
		refusal = site.CheckErase(overwrite, spec.Drives, ReasonUnsupportedTarget)
		switch {
		case (bind == nil) != test.overwrites:
			t.Errorf("%s: the bind for an overwriting site decided %v, want erasable %v", name, bind, test.overwrites)
		case (refusal == nil) != test.overwrites:
			t.Errorf("%s: an overwriting site decided %+v, want erasable %v", name, refusal, test.overwrites)
		case bind != nil && (!errors.As(bind, &refused) || refusal.Message != refused.Why):
			t.Errorf("%s: the bind for an overwriting site refused %v, the site %+v", name, bind, refusal)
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
