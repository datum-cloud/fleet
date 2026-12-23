package redfishwork

import (
	"context"
	"errors"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestAVirtualMediaWipeRefusesTheDrivesTheBindWould runs each drive set as
// the virtual media wipe does and decides it as the manager's bind does from
// what the site reports, and requires the same answer and the same reason. A
// refused wipe powers nothing on. The installer's serial number rule is not
// this wipe's.
func TestAVirtualMediaWipeRefusesTheDrivesTheBindWould(t *testing.T) {
	one := func(change func(*ops.PlannedDrive)) []ops.PlannedDrive {
		drive := overwriteDrive("disk-0")
		change(&drive)
		return []ops.PlannedDrive{drive}
	}
	serial := func(serial string) []ops.PlannedDrive {
		return one(func(d *ops.PlannedDrive) { d.SerialNumber = serial })
	}
	for name, test := range map[string]struct {
		drives []ops.PlannedDrive
		erases bool
	}{
		"an overwritten drive":                    {one(func(*ops.PlannedDrive) {}), true},
		"a SATA drive":                            {one(func(d *ops.PlannedDrive) { d.Protocol = ops.ProtocolSATA }), true},
		"a serial with a space":                   {serial("S 123"), true},
		"a serial with a trailing space":          {serial("WD-1234 "), true},
		"a serial of 61 characters":               {serial(strings.Repeat("S", 61)), true},
		"a serial with a slash":                   {serial("a/b"), true},
		"a serial that begins with an underscore": {serial("_x"), true},
		"an uncovered drive":                      {one(func(d *ops.PlannedDrive) { d.State = ops.DriveUncovered }), false},
		"a missing drive":                         {one(func(d *ops.PlannedDrive) { d.State = ops.DriveMissing }), false},
		"no overwrite":                            {one(func(d *ops.PlannedDrive) { d.Methods = []ops.CleaningMethod{ops.MethodBlockErase} }), false},
		"a canary check":                          {one(func(d *ops.PlannedDrive) { d.Verify = &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 8} }), false},
		"no serial":                               {serial(""), false},
		"no size":                                 {one(func(d *ops.PlannedDrive) { d.CapacityBytes = 0 }), false},
		"two drives share a serial":               {[]ops.PlannedDrive{overwriteDrive("disk-0"), overwriteDrive("disk-1")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t)
			spec := ops.DeviceWipeSpec{Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: "sha256:" + strings.Repeat("b", 64)}, BootInterface: "primary", Assurance: ops.AssuranceClear, Drives: test.drives}
			result, err := runner(t, l).Run(context.Background(), assignment(l, "DeviceWipe", "op-wipe-check", 1, spec))
			if err != nil {
				t.Fatal(err)
			}
			bind := custody.ErasableBy([]custody.WipeCapability{Wipe{}.WipeCapability()}, test.drives)
			var refused *custody.NotErasable
			switch {
			case test.erases && (result.Phase != ops.PhaseSucceeded || bind != nil):
				t.Fatalf("the wipe = %+v and the bind refused %v, want both to erase", result, bind)
			case !test.erases && (!errors.As(bind, &refused) || result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || result.Message != refused.Why || l.onCount() != 0):
				t.Fatalf("the wipe = %+v with %d power-ons, the bind %v", result, l.onCount(), bind)
			}
		})
	}
}
