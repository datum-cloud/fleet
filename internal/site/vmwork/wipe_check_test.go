package vmwork

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
)

func checkedDrive(name string) ops.PlannedDrive {
	return ops.PlannedDrive{ManifestDrive: ops.ManifestDrive{Name: name, SerialNumber: "EXAMPLE-SN-0001", Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD, CapacityBytes: 2 << 30},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: &ops.VerifySpec{Mode: ops.VerifyFull}}
}

// TestAWipeRefusesTheDrivesTheBindWould checks each drive set as the local
// VM's wipe does and as the manager's bind does from what the local VM site
// reports, and requires the same answer and the same reason. The installer's
// serial number rule is not the local VM's.
func TestAWipeRefusesTheDrivesTheBindWould(t *testing.T) {
	one := func(change func(*ops.PlannedDrive)) []ops.PlannedDrive {
		drive := checkedDrive("disk-0")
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
		"two drives share a serial":               {[]ops.PlannedDrive{checkedDrive("disk-0"), checkedDrive("disk-1")}, false},
	} {
		inputs, _ := json.Marshal(ops.DeviceWipeSpec{Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: "sha256:" + key}, BootInterface: "primary", Assurance: ops.AssuranceClear, Drives: test.drives})
		work := &site.Work{Assignment: site.Assignment{Device: device, Inputs: inputs}, Connection: &fixture.Connection{Device: device, Target: fixture.Target{Disks: []string{"disk-0"}}}}
		refusal := Wipe{}.Check(context.Background(), work)
		bind := custody.ErasableBy([]custody.WipeCapability{Wipe{}.WipeCapability()}, test.drives)
		var refused *custody.NotErasable
		switch {
		case (refusal == nil) != test.erases || (bind == nil) != test.erases:
			t.Errorf("%s: the wipe refused %+v and the bind %v, want erasable %v", name, refusal, bind, test.erases)
		case !test.erases && (!errors.As(bind, &refused) || refusal.Reason != custody.ReasonTargetUnsupported || refusal.Message != refused.Why):
			t.Errorf("%s: the wipe refused %+v, the bind %v", name, refusal, bind)
		}
	}
}
