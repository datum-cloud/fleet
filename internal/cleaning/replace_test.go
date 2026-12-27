package cleaning

import (
	"errors"
	"slices"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestAPolicyReplacesThePinOnlyForDrivesThePinHasNoControllerRuleFor changes
// one thing at a time in the pinned policy, the current one or the drives.
func TestAPolicyReplacesThePinOnlyForDrivesThePinHasNoControllerRuleFor(t *testing.T) {
	type inputs struct {
		pinned, current ops.CleaningPolicySpec
		drives          []inventory.ObservedDrive
		gone            []string
	}
	// sas is a second kind of drive behind the controller, with its rule.
	sas := hidden("EXAMPLE-RAID-SAS")
	sas.Protocol = "SAS"
	sasRule := controllerRule()
	sasRule.Name, sasRule.Match.Protocol = "sas-behind-raid", ops.ProtocolSAS
	for name, test := range map[string]struct {
		change func(*inputs)
		want   bool
	}{
		"the pin has no rule for the drives": {func(*inputs) {}, true},
		"only the rule's name and time differ": {func(in *inputs) {
			in.current.Rules[0].Name, in.current.Rules[0].TimePerTiB.Duration = "renamed", 2*in.current.Rules[0].TimePerTiB.Duration
		}, true},
		"a mixed pin, with a rule for one of two kinds": {func(in *inputs) {
			in.pinned, in.drives = raidPolicy(), append(in.drives, sas)
			in.current.Rules = append(in.current.Rules, sasRule)
		}, true},
		"a mixed pin, whose covered kind the policy drops": {func(in *inputs) {
			in.pinned, in.drives = raidPolicy(), append(in.drives, sas)
			in.current.Rules[1] = sasRule
		}, false},
		"a mixed pin, whose rule has no qualified method": {func(in *inputs) {
			in.pinned.Rules = append(in.pinned.Rules, controllerRule())
		}, false},
		"the pin covers every drive":             {func(in *inputs) { in.pinned = raidPolicy() }, false},
		"no drive is behind the RAID":            {func(in *inputs) { in.drives = in.drives[2:] }, false},
		"the policy has no rule either":          {func(in *inputs) { in.current = purgePolicy() }, false},
		"a host drive's methods differ":          {func(in *inputs) { in.pinned.Rules[0].Methods = in.pinned.Rules[0].Methods[:1] }, false},
		"a host drive's methods reorder":         {func(in *inputs) { slices.Reverse(in.current.Rules[0].Methods) }, false},
		"a host drive's check differs":           {func(in *inputs) { in.current.Rules[0].Verify = ops.VerifySpec{Mode: ops.VerifyFull} }, false},
		"a host drive's samples differ":          {func(in *inputs) { in.current.Rules[0].Verify.Samples /= 2 }, false},
		"the pin has no method for a host drive": {func(in *inputs) { in.pinned.Qualified = nil }, false},
		"the pin has no rule for a host drive": {func(in *inputs) {
			host := sas
			host.BehindRAIDController = false
			in.drives = append(in.drives, host)
			rule := in.current.Rules[0]
			rule.Name, rule.Match.Protocol = "sas", ops.ProtocolSAS
			in.current.Rules = append(in.current.Rules, rule)
			in.current.Qualified = append(in.current.Qualified, ops.QualifiedModel{Model: bootModel, Firmware: []string{"EX10"}, Methods: []ops.CleaningMethod{ops.MethodBlockErase}})
		}, false},
		"a drive is missing": {func(in *inputs) { in.gone = []string{"EXAMPLE-NVME-N1"} }, false},
		"the policy claims less": {func(in *inputs) {
			in.current.Assurance = ops.AssuranceClear
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			in := inputs{pinned: purgePolicy(), current: raidPolicy(), drives: ast2600Storage().Drives}
			test.change(&in)
			// The server was sold while the host reached every drive.
			var manifest []ops.ManifestDrive
			for _, d := range in.drives {
				manifest = append(manifest, ops.ManifestDrive{Name: "pinned-" + d.SerialNumber, SerialNumber: d.SerialNumber, Model: d.Model, Firmware: d.Firmware,
					Protocol: ops.DriveProtocol(d.Protocol), MediaType: ops.MediaType(d.MediaType), CapacityBytes: d.CapacityBytes})
			}
			in.drives = slices.DeleteFunc(in.drives, func(d inventory.ObservedDrive) bool { return slices.Contains(in.gone, d.SerialNumber) })
			err := Replaceable(in.pinned, in.current, manifest, storage(in.drives...))
			if (err == nil) != test.want || (err != nil && !errors.Is(err, ErrNotReplaceable)) {
				t.Fatalf("replaceable = %v, want allowed %v", err, test.want)
			}
		})
	}
	// Unknown drives decide nothing.
	if err := Replaceable(purgePolicy(), raidPolicy(), nil, nil); err == nil || errors.Is(err, ErrNotReplaceable) {
		t.Fatalf("unknown drives: %v, want an error that is not a refusal", err)
	}
}
