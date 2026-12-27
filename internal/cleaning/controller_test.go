package cleaning

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const bootModel = "EXAMPLE-BOOT-1920"

// controllerRule covers NVMe SSDs behind a RAID controller with the BMC's
// secure erase, checked by its task.
func controllerRule() ops.CleaningRule {
	return ops.CleaningRule{Name: "nvme-behind-raid", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD, Attachment: ops.AttachmentRAIDController},
		Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}, Verify: ops.VerifySpec{Mode: ops.VerifyBMCTask}, TimePerTiB: metav1.Duration{Duration: time.Hour}}
}

// raidPolicy is purgePolicy with a rule for drives behind a RAID controller,
// and the boot drive model qualified for the BMC's erase.
func raidPolicy() ops.CleaningPolicySpec {
	spec := purgePolicy()
	spec.Rules = append(spec.Rules, controllerRule())
	spec.Qualified = append(spec.Qualified, ops.QualifiedModel{Model: bootModel, Firmware: []string{"EX10"}, Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}})
	return spec
}

func hidden(serial string) inventory.ObservedDrive {
	return inventory.ObservedDrive{ID: "Chassis/HA-RAID.0.StorageEnclosure.0/Drives/" + serial, SerialNumber: serial, Model: bootModel, Firmware: "EX10",
		Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 1920383410176, BehindRAIDController: true}
}

// The AST2600 layout: two boot drives behind the HA-RAID controller with no
// volume, and eight backplane drives the host addresses.
func ast2600Storage() *inventory.ObservedStorage {
	drives := []inventory.ObservedDrive{hidden("EXAMPLE-RAID-0001"), hidden("EXAMPLE-RAID-0002")}
	for _, serial := range []string{"N1", "N2", "N3", "N4", "N5", "N6", "N7", "N8"} {
		drives = append(drives, nvme("EXAMPLE-NVME-"+serial, "EX1.3"))
	}
	return storage(drives...)
}

func TestValidatePolicyRulesForDrivesBehindARAIDController(t *testing.T) {
	if err := Validate(raidPolicy()); err != nil {
		t.Fatalf("a rule for drives behind a RAID controller is valid: %v", err)
	}
	cases := map[string]struct {
		edit func(*ops.CleaningPolicySpec)
		want string
	}{
		"a host method behind the controller": {func(s *ops.CleaningPolicySpec) {
			s.Rules[1].Methods = []ops.CleaningMethod{ops.MethodBlockErase}
			s.Rules[1].Verify = ops.VerifySpec{Mode: ops.VerifyFull}
		}, "does not erase a drive attached to the host only through a RAID controller"},
		"the BMC method for host drives": {func(s *ops.CleaningPolicySpec) {
			s.Rules[0].Methods = []ops.CleaningMethod{ops.MethodBMCSecureErase}
			s.Rules[0].Verify = ops.VerifySpec{Mode: ops.VerifyBMCTask}
		}, "does not erase a drive attached to the host directly"},
		"a read-back for the BMC method": {func(s *ops.CleaningPolicySpec) { s.Rules[1].Verify = ops.VerifySpec{Mode: ops.VerifyFull} }, "cannot use Full verification"},
		"samples for the BMC task":       {func(s *ops.CleaningPolicySpec) { s.Rules[1].Verify.Samples = 64 }, "samples apply only to Canary"},
		"an unknown attachment":          {func(s *ops.CleaningPolicySpec) { s.Rules[1].Match.Attachment = "Fabric" }, "is not Host or RAIDController"},
		"the BMC task for a host method": {func(s *ops.CleaningPolicySpec) {
			s.Rules[0].Verify = ops.VerifySpec{Mode: ops.VerifyBMCTask}
		}, "cannot use BMCTask verification"},
	}
	for name, tc := range cases {
		spec := raidPolicy()
		tc.edit(&spec)
		if err := Validate(spec); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, tc.want)
		}
	}
	// BMCSecureErase is Purge: it reaches a Clear policy too.
	clear := clearPolicy()
	clear.Rules = append(clear.Rules, controllerRule())
	if err := Validate(clear); err != nil {
		t.Fatalf("a Clear policy may list it: %v", err)
	}
}

// A drive behind a RAID controller is matched only by a rule for that
// attachment, and a host rule matches only host drives.
func TestMatchSeparatesAttachments(t *testing.T) {
	spec := raidPolicy()
	if rule := Match(spec, driveOf(hidden("EXAMPLE-RAID-0001"))); rule == nil || rule.Name != "nvme-behind-raid" {
		t.Fatalf("hidden drive matched %v", rule)
	}
	if rule := Match(spec, driveOf(nvme("SN-A", "EX1.3"))); rule == nil || rule.Name != "nvme-qualified" {
		t.Fatalf("host drive matched %v", rule)
	}
	if rule := Match(purgePolicy(), driveOf(hidden("EXAMPLE-RAID-0001"))); rule != nil {
		t.Fatalf("a host rule matched a hidden drive: %s", rule.Name)
	}
	// Purge needs qualification: an unqualified model gets no method.
	unqualified := hidden("EXAMPLE-RAID-0001")
	unqualified.Firmware = "EX09"
	if methods := Methods(spec, controllerRule(), driveOf(unqualified)); len(methods) != 0 {
		t.Fatalf("unqualified firmware planned %v", methods)
	}
}

// The planner plans the AST2600's boot drives for the BMC and its backplane
// drives for the host.
func TestPlanClassifiesHiddenVisibleAndVolumeDrives(t *testing.T) {
	plan, err := BindPlan(raidPolicy(), ast2600Storage())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 10 || !Cleanable(plan) {
		t.Fatalf("plan %+v", plan)
	}
	var bmc, host []string
	for _, drive := range plan {
		switch drive.Attachment {
		case ops.AttachmentRAIDController:
			if !slices.Equal(drive.Methods, []ops.CleaningMethod{ops.MethodBMCSecureErase}) || drive.Verify == nil || drive.Verify.Mode != ops.VerifyBMCTask || drive.Rule != "nvme-behind-raid" {
				t.Fatalf("hidden drive %+v", drive)
			}
			if _, ok := drive.BMCMethod(ops.MethodBMCSecureErase); !ok {
				t.Fatalf("hidden drive %s has no BMC method", drive.Name)
			}
			bmc = append(bmc, drive.SerialNumber)
		case "":
			if slices.Contains(drive.Methods, ops.MethodBMCSecureErase) || drive.Rule != "nvme-qualified" {
				t.Fatalf("host drive %+v", drive)
			}
			if _, ok := drive.BMCMethod(ops.MethodBMCSecureErase); ok {
				t.Fatalf("host drive %s has a BMC method", drive.Name)
			}
			host = append(host, drive.SerialNumber)
		default:
			t.Fatalf("drive %+v", drive)
		}
	}
	if !slices.Equal(bmc, []string{"EXAMPLE-RAID-0001", "EXAMPLE-RAID-0002"}) || len(host) != 8 {
		t.Fatalf("bmc %v host %v", bmc, host)
	}

	// A drive behind the controller that backs a volume is never planned.
	inVolume := ast2600Storage()
	inVolume.Drives[0].InVolume = true
	if _, err := Manifest(raidPolicy(), inVolume); !errors.Is(err, ErrUncovered) || !strings.Contains(err.Error(), "backs a RAID volume") {
		t.Fatalf("a drive in a volume: %v", err)
	}
	manifest, err := Manifest(raidPolicy(), ast2600Storage())
	if err != nil {
		t.Fatal(err)
	}
	replanned, err := Plan(raidPolicy(), manifest, inVolume, nil)
	if err != nil {
		t.Fatal(err)
	}
	if drive := bySerial(replanned, "EXAMPLE-RAID-0001"); drive.State != ops.DriveUncovered || drive.Attachment != "" || Cleanable(replanned) {
		t.Fatalf("a pinned drive now in a volume: %+v", drive)
	}

	// A pinned hidden drive discovery no longer reports is Missing.
	gone := ast2600Storage()
	gone.Drives = gone.Drives[1:]
	if replanned, err = Plan(raidPolicy(), manifest, gone, nil); err != nil || bySerial(replanned, "EXAMPLE-RAID-0001").State != ops.DriveMissing {
		t.Fatalf("a missing hidden drive: %+v %v", replanned, err)
	}

	// An absent drive is refused, as before.
	absent := ast2600Storage()
	absent.Drives[0].Absent = true
	if _, err := Manifest(raidPolicy(), absent); !errors.Is(err, ErrUncovered) {
		t.Fatalf("an absent hidden drive: %v", err)
	}
}

// A policy with no rule for drives behind a RAID controller does not cover
// the AST2600, and says why; before, the planner named those drives to the
// installer, which could not find them.
func TestManifestRefusesHiddenDrivesNoRuleCovers(t *testing.T) {
	_, err := Manifest(purgePolicy(), ast2600Storage())
	if !errors.Is(err, ErrUncovered) || !strings.Contains(err.Error(), "behind a RAID controller and hidden from the host") {
		t.Fatalf("err = %v", err)
	}
	plan, err := Plan(purgePolicy(), nil, ast2600Storage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	uncovered := 0
	for _, drive := range plan {
		if drive.State == ops.DriveUncovered {
			uncovered++
			if drive.Attachment != "" || len(drive.Methods) != 0 {
				t.Fatalf("an uncovered drive keeps a plan: %+v", drive)
			}
		}
	}
	if uncovered != 2 {
		t.Fatalf("plan %+v", plan)
	}
}

// A drive discovery begins to report behind a RAID controller after the
// bind is planned for the BMC from then on: the attachment, like firmware,
// is read from discovery now, not pinned.
func TestPlanReadsTheAttachmentFromDiscoveryNow(t *testing.T) {
	visible := storage(nvme("SN-A", "EX1.3"), nvme("SN-B", "EX1.3"))
	manifest, err := Manifest(raidPolicy(), visible)
	if err != nil {
		t.Fatal(err)
	}
	now := storage(nvme("SN-A", "EX1.3"), nvme("SN-B", "EX1.3"))
	now.Drives[1].BehindRAIDController = true
	plan, err := Plan(raidPolicy(), manifest, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	// EXAMPLE-NVME-3840 is not qualified for the BMC's erase, so the drive is
	// Uncovered rather than handed to an installer that cannot see it.
	if plan[1].State != ops.DriveUncovered {
		t.Fatalf("plan %+v", plan)
	}
}

func bySerial(plan []ops.PlannedDrive, serial string) ops.PlannedDrive {
	for _, drive := range plan {
		if drive.SerialNumber == serial {
			return drive
		}
	}
	return ops.PlannedDrive{}
}

// A server whose drives sit under a RAID-capable controller in passthrough
// reports them as drives the host addresses, since discovery marks only the
// HA-RAID layout hidden. A policy written before the attachment existed, with
// host rules only, plans such a server as it did before.
func TestHostOnlyPolicyStillPlansPassthroughDrives(t *testing.T) {
	passthrough := storage(nvme("SN-A", "EX1.3"), nvme("SN-B", "EX1.3"))
	for i := range passthrough.Drives {
		passthrough.Drives[i].ID = "Systems/1/Storage/RAID.Integrated/Drives/" + passthrough.Drives[i].SerialNumber
	}
	manifest, err := Manifest(purgePolicy(), passthrough)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BindPlan(purgePolicy(), passthrough)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest) != 2 || len(plan) != 2 || !Cleanable(plan) {
		t.Fatalf("manifest %+v plan %+v", manifest, plan)
	}
	for _, drive := range plan {
		if drive.State != "" || drive.Attachment != "" || drive.Rule != "nvme-qualified" || len(drive.Methods) == 0 {
			t.Fatalf("drive %+v", drive)
		}
	}
	replanned, err := Plan(purgePolicy(), manifest, passthrough, nil)
	if err != nil || !Cleanable(replanned) {
		t.Fatalf("replanned %+v %v", replanned, err)
	}
}

// NoControllerMethod names a drive only when the policy erases the same drive
// where the host reaches it, so moving the drive helps.
func TestNoControllerMethodNamesOnlyADriveAnotherBayMakesErasable(t *testing.T) {
	policy := ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}}}
	sas := hidden("EXAMPLE-SAS")
	sas.Protocol, sas.MediaType = "SAS", "HDD"
	volume := hidden("EXAMPLE-VOLUME")
	volume.InVolume = true
	for name, c := range map[string]struct {
		drives []inventory.ObservedDrive
		want   string
	}{
		"the policy erases it at the host":    {[]inventory.ObservedDrive{hidden("EXAMPLE-NVME")}, "EXAMPLE-NVME"},
		"the policy erases it nowhere":        {[]inventory.ObservedDrive{sas}, ""},
		"only one of two":                     {[]inventory.ObservedDrive{hidden("EXAMPLE-NVME"), sas}, "EXAMPLE-NVME"},
		"it backs a volume":                   {[]inventory.ObservedDrive{volume}, ""},
		"it shares its serial with another":   {[]inventory.ObservedDrive{hidden("EXAMPLE-TWIN"), hidden("EXAMPLE-TWIN")}, ""},
		"the host reaches it and it is wiped": {[]inventory.ObservedDrive{nvme("EXAMPLE-HOST", "EX1.3")}, ""},
	} {
		observed := storage(c.drives...)
		plan, err := Plan(policy, nil, observed, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if drive := NoControllerMethod(policy, plan, observed); drive != nil {
			got = drive.SerialNumber
		}
		if got != c.want {
			t.Errorf("%s: named %q, want %q", name, got, c.want)
		}
	}
}
