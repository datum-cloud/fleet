package custody

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/httpsboot"
)

// testWipe is a site that overwrites any drive.
var testWipe = WipeCapability{
	Protocols: []ops.DriveProtocol{ops.ProtocolNVMe, ops.ProtocolSATA, ops.ProtocolSAS},
	Methods:   []ops.CleaningMethod{ops.MethodOverwrite},
	MaxDrives: 16,
}

// nvmeWipe is what an HTTPS site erases.
var nvmeWipe = WipeCapability{
	Protocols: []ops.DriveProtocol{ops.ProtocolNVMe},
	Methods:   []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase},
	MaxDrives: httpsboot.MaxEraseDisks,
	Installer: true,
}

func plannedDrive(name, serial string, protocol ops.DriveProtocol, methods ...ops.CleaningMethod) ops.PlannedDrive {
	return ops.PlannedDrive{
		ManifestDrive: ops.ManifestDrive{Name: name, SerialNumber: serial, Protocol: protocol, MediaType: ops.MediaSSD, CapacityBytes: 1 << 30},
		Methods:       methods,
		Verify:        &ops.VerifySpec{Mode: ops.VerifyFull},
	}
}

// TestPlanEraseRefusesEachDriveASiteCannotErase names the drive and why for
// every refusal, and plans the first method a drive's plan allows that the
// site runs.
func TestPlanEraseRefusesEachDriveASiteCannotErase(t *testing.T) {
	nvme := plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodOverwrite)
	canary := plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodOverwrite)
	canary.Verify = &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 8}
	missing := plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodOverwrite)
	missing.State = ops.DriveMissing
	empty := plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodOverwrite)
	empty.CapacityBytes = 0
	many := make([]ops.PlannedDrive, httpsboot.MaxEraseDisks+1)
	for i := range many {
		many[i] = plannedDrive("disk-"+string(rune('a'+i)), "SN-"+string(rune('a'+i)), ops.ProtocolNVMe, ops.MethodOverwrite)
	}
	crypto := nvmeWipe.Clone()
	crypto.Methods = []ops.CleaningMethod{ops.MethodCryptographicErase}
	for name, test := range map[string]struct {
		capability WipeCapability
		drives     []ops.PlannedDrive
		want       string
	}{
		"a site that erases nothing":         {WipeCapability{}, []ops.PlannedDrive{nvme}, "the site erases no drives"},
		"a site with no protocol":            {WipeCapability{Methods: nvmeWipe.Methods, MaxDrives: 16}, []ops.PlannedDrive{nvme}, "the site erases no drives"},
		"a site with no method":              {WipeCapability{Protocols: nvmeWipe.Protocols, MaxDrives: 16}, []ops.PlannedDrive{nvme}, "the site erases no drives"},
		"a site that takes no drive":         {WipeCapability{Protocols: nvmeWipe.Protocols, Methods: nvmeWipe.Methods}, []ops.PlannedDrive{nvme}, "the site erases no drives"},
		"no drive":                           {nvmeWipe, nil, "the plan holds no drive to erase"},
		"more drives than one wipe takes":    {nvmeWipe, many, "the plan holds 17 drives, and the site erases at most 16 in one wipe"},
		"a SATA drive":                       {nvmeWipe, []ops.PlannedDrive{nvme, plannedDrive("disk-1", "SN-1", ops.ProtocolSATA, ops.MethodOverwrite)}, "drive disk-1 (serial SN-1) is SATA, and the site erases only NVMe drives"},
		"a drive of no protocol":             {nvmeWipe, []ops.PlannedDrive{plannedDrive("disk-0", "SN-0", "", ops.MethodOverwrite)}, "drive disk-0 (serial SN-0) is of no known protocol"},
		"no method the site runs":            {nvmeWipe, []ops.PlannedDrive{plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodCryptographicErase)}, "drive disk-0 (serial SN-0) has no method in its cleaning plan that the site runs with a full read-back (Overwrite or BlockErase)"},
		"a canary check":                     {nvmeWipe, []ops.PlannedDrive{canary}, "drive disk-0 (serial SN-0) has no method"},
		"a missing drive":                    {nvmeWipe, []ops.PlannedDrive{missing}, "drive disk-0 (serial SN-0) has no method"},
		"two drives share a serial":          {nvmeWipe, []ops.PlannedDrive{nvme, plannedDrive("disk-1", "SN-0", ops.ProtocolNVMe, ops.MethodOverwrite)}, "drive disk-1 (serial SN-0) shares its serial number with drive disk-0"},
		"a serial the installer cannot name": {nvmeWipe, []ops.PlannedDrive{plannedDrive("disk-0", "SN 0", ops.ProtocolNVMe, ops.MethodOverwrite)}, "drive disk-0 (serial SN 0): an erased disk serial is not"},
		"a drive with no size":               {nvmeWipe, []ops.PlannedDrive{empty}, "drive disk-0 (serial SN-0) has no size"},
		"a drive with no serial":             {nvmeWipe, []ops.PlannedDrive{plannedDrive("disk-0", "", ops.ProtocolNVMe, ops.MethodOverwrite)}, "drive disk-0 has no serial number"},
		"an overwrite with no size":          {testWipe, []ops.PlannedDrive{empty}, "drive disk-0 (serial SN-0) has no size"},
		"an overwrite with no serial":        {testWipe, []ops.PlannedDrive{plannedDrive("disk-0", "", ops.ProtocolSATA, ops.MethodOverwrite)}, "drive disk-0 has no serial number"},
		"two overwrites share a serial":      {testWipe, []ops.PlannedDrive{plannedDrive("disk-0", "S 1", ops.ProtocolSATA, ops.MethodOverwrite), plannedDrive("disk-1", "S 1", ops.ProtocolSAS, ops.MethodOverwrite)}, "drive disk-1 (serial S 1) shares its serial number with drive disk-0"},
		"a method the installer cannot run":  {crypto, []ops.PlannedDrive{plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodCryptographicErase)}, "drive disk-0 (serial SN-0) would be erased by CryptographicErase, which the site's installer does not run"},
	} {
		disks, err := PlanErase(test.capability, test.drives)
		if err == nil || !strings.HasPrefix(err.Error(), test.want) || disks != nil {
			t.Errorf("%s: %v, %v; want %q", name, disks, err, test.want)
		}
	}

	blockFirst := plannedDrive("disk-1", "SN-1", ops.ProtocolNVMe, ops.MethodCryptographicErase, ops.MethodBlockErase, ops.MethodOverwrite)
	disks, err := PlanErase(nvmeWipe, []ops.PlannedDrive{nvme, blockFirst})
	if err != nil {
		t.Fatalf("plan = %v", err)
	}
	want := []httpsboot.EraseDisk{{Serial: "SN-0", SizeBytes: 1 << 30, Method: httpsboot.EraseOverwrite}, {Serial: "SN-1", SizeBytes: 1 << 30, Method: httpsboot.EraseBlockErase}}
	if len(disks) != len(want) || disks[0] != want[0] || disks[1] != want[1] {
		t.Fatalf("disks = %+v, want %+v", disks, want)
	}
	// Without block erase, the same drive is overwritten.
	if disks, err := PlanErase(nvmeWipe.Accepting(ops.MethodOverwrite), []ops.PlannedDrive{blockFirst}); err != nil || disks[0].Method != httpsboot.EraseOverwrite {
		t.Fatalf("plan without block erase = %+v, %v", disks, err)
	}
}

// canaryWipe is what an HTTPS site that runs Canary checks erases.
var canaryWipe = WipeCapability{
	Protocols:     nvmeWipe.Protocols,
	Methods:       nvmeWipe.Methods,
	CanaryMethods: []ops.CleaningMethod{ops.MethodBlockErase},
	MaxDrives:     httpsboot.MaxEraseDisks,
	Installer:     true,
}

func canaryDrive(name, serial string, samples int32, methods ...ops.CleaningMethod) ops.PlannedDrive {
	drive := plannedDrive(name, serial, ops.ProtocolNVMe, methods...)
	drive.Verify = &ops.VerifySpec{Mode: ops.VerifyCanary, Samples: samples}
	return drive
}

// TestPlanEraseNamesEachDrivesCheck plans a Canary check for a drive whose
// plan names one, at a site that runs it, beside a full read-back for a drive
// whose plan names that, and refuses a Canary plan every other way.
func TestPlanEraseNamesEachDrivesCheck(t *testing.T) {
	full := plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodBlockErase, ops.MethodOverwrite)
	canary := canaryDrive("disk-1", "SN-1", 64, ops.MethodCryptographicErase, ops.MethodBlockErase)
	disks, err := PlanErase(canaryWipe, []ops.PlannedDrive{full, canary})
	if err != nil {
		t.Fatalf("plan = %v", err)
	}
	want := []httpsboot.EraseDisk{{Serial: "SN-0", SizeBytes: 1 << 30, Method: httpsboot.EraseBlockErase},
		{Serial: "SN-1", SizeBytes: 1 << 30, Method: httpsboot.EraseBlockErase, Verify: httpsboot.EraseVerifyCanary, Samples: 64}}
	if len(disks) != 2 || disks[0] != want[0] || disks[1] != want[1] {
		t.Fatalf("disks = %+v, want %+v", disks, want)
	}

	overwriteCanary := canaryWipe.Clone()
	overwriteCanary.CanaryMethods = []ops.CleaningMethod{ops.MethodSanitizeOverwrite}
	small := canaryDrive("disk-1", "SN-1", 64, ops.MethodBlockErase)
	small.CapacityBytes = 63 << 20
	for name, test := range map[string]struct {
		capability WipeCapability
		drive      ops.PlannedDrive
		want       string
	}{
		"a site that runs no Canary check": {nvmeWipe, canary, "drive disk-1 (serial SN-1) has no method in its cleaning plan that the site runs with a Canary check ()"},
		"a site that does not block erase": {canaryWipe.Accepting(ops.MethodOverwrite), canary, "drive disk-1 (serial SN-1) has no method in its cleaning plan that the site runs with a Canary check"},
		"a Canary check of another method": {overwriteCanary, canaryDrive("disk-1", "SN-1", 64, ops.MethodSanitizeOverwrite), "drive disk-1 (serial SN-1) would be checked by Canary verification after SanitizeOverwrite"},
		"too few samples":                  {canaryWipe, canaryDrive("disk-1", "SN-1", 8, ops.MethodBlockErase), "drive disk-1 (serial SN-1) plans 8 Canary samples"},
		"too many samples":                 {canaryWipe, canaryDrive("disk-1", "SN-1", 2048, ops.MethodBlockErase), "drive disk-1 (serial SN-1) plans 2048 Canary samples"},
		"a drive too small to sample":      {canaryWipe, small, "drive disk-1 (serial SN-1) holds fewer than 64 ranges"},
		"a Canary site's full methods":     {canaryWipe.AcceptingCanary(), canary, "drive disk-1 (serial SN-1) has no method in its cleaning plan that the site runs with a Canary check"},
	} {
		disks, err := PlanErase(test.capability, []ops.PlannedDrive{full, test.drive})
		if err == nil || !strings.HasPrefix(err.Error(), test.want) || disks != nil {
			t.Errorf("%s: %v, %v; want %q", name, disks, err, test.want)
		}
	}
}

// TestABindRefusesACanaryPlanAtASiteThatReportsNoCanaryCheck stands in for a
// site from before Canary checks: it reports only full read-backs, so a
// drive planned for a Canary check is not erasable there, and the bind
// refuses it with DrivesNotErasable rather than send it a plan it would run
// another way.
func TestABindRefusesACanaryPlanAtASiteThatReportsNoCanaryCheck(t *testing.T) {
	drives := []ops.PlannedDrive{canaryDrive("disk-0", "SN-0", 64, ops.MethodBlockErase)}
	var refused *NotErasable
	if err := ErasableBy([]WipeCapability{nvmeWipe}, drives); !errors.As(err, &refused) || !errors.Is(err, ErrDrivesNotErasable) || !strings.Contains(refused.Why, "runs with a Canary check") {
		t.Fatalf("erasable at a site with full read-backs only = %v", err)
	}
	if err := ErasableBy([]WipeCapability{canaryWipe, nvmeWipe}, drives); !errors.Is(err, ErrDrivesNotErasable) {
		t.Fatalf("erasable at one of two sites = %v", err)
	}
	if err := ErasableBy([]WipeCapability{canaryWipe}, drives); err != nil {
		t.Fatalf("erasable at a site that runs Canary checks = %v", err)
	}
	// A site that says it runs a Canary check of a method this manager takes
	// no Canary evidence for does not make the drive erasable.
	overwrite := canaryWipe.Clone()
	overwrite.CanaryMethods = []ops.CleaningMethod{ops.MethodOverwrite}
	if err := ErasableBy([]WipeCapability{overwrite}, []ops.PlannedDrive{canaryDrive("disk-0", "SN-0", 64, ops.MethodOverwrite)}); !errors.Is(err, ErrDrivesNotErasable) {
		t.Fatalf("erasable by a Canary overwrite = %v", err)
	}
	// The capability a site reports carries its Canary methods, and an
	// older site's report, without them, decodes to none.
	if got := canaryWipe.Clone(); len(got.CanaryMethods) != 1 || !got.Wipes() {
		t.Fatalf("clone = %+v", got)
	}
	var old WipeCapability
	if err := json.Unmarshal([]byte(`{"protocols":["NVMe"],"methods":["Overwrite","BlockErase"],"maxDrives":16,"installer":true}`), &old); err != nil || len(old.CanaryMethods) != 0 {
		t.Fatalf("an older report = %+v, %v", old, err)
	}
	if err := ErasableBy([]WipeCapability{old}, drives); !errors.Is(err, ErrDrivesNotErasable) {
		t.Fatalf("erasable at an older site = %v", err)
	}
}

// TestOnlyTheInstallerLimitsASerialNumber erases a drive by any non-empty
// serial number at a site that does not hand its drives to the installer,
// and refuses the same serials at one that does.
func TestOnlyTheInstallerLimitsASerialNumber(t *testing.T) {
	for _, serial := range []string{"S 123", "WD-1234 ", strings.Repeat("S", 61), "a/b", "_x"} {
		drives := []ops.PlannedDrive{plannedDrive("disk-0", serial, ops.ProtocolNVMe, ops.MethodOverwrite)}
		if disks, err := PlanErase(testWipe, drives); err != nil || len(disks) != 1 || disks[0].Serial != serial {
			t.Errorf("an overwrite of serial %q = %+v, %v", serial, disks, err)
		}
		if _, err := PlanErase(nvmeWipe, drives); err == nil || !strings.Contains(err.Error(), "an erased disk serial is not") {
			t.Errorf("the installer erases serial %q: %v", serial, err)
		}
	}
	// The flag is part of what a site reports, so a copy keeps it.
	if !nvmeWipe.Clone().Installer || !nvmeWipe.Accepting(ops.MethodOverwrite).Installer {
		t.Fatal("a copy of an installer capability does not hand drives to the installer")
	}
}

// TestErasableByCountsOnlyTheMethodsTheManagerProves refuses a drive whose
// only method the site runs is one whose evidence the manager does not take.
func TestErasableByCountsOnlyTheMethodsTheManagerProves(t *testing.T) {
	crypto := WipeCapability{Protocols: nvmeWipe.Protocols, Methods: []ops.CleaningMethod{ops.MethodCryptographicErase, ops.MethodOverwrite}, MaxDrives: 16}
	drives := []ops.PlannedDrive{plannedDrive("disk-0", "SN-0", ops.ProtocolNVMe, ops.MethodCryptographicErase)}
	var refused *NotErasable
	if err := ErasableBy([]WipeCapability{crypto}, drives); !errors.As(err, &refused) || !errors.Is(err, ErrDrivesNotErasable) || !strings.Contains(refused.Why, "drive disk-0 (serial SN-0) has no method in its cleaning plan that the site runs with a full read-back (Overwrite)") {
		t.Fatalf("erasable = %v", err)
	}
	// Every site must erase them.
	sata := []ops.PlannedDrive{plannedDrive("disk-0", "SN-0", ops.ProtocolSATA, ops.MethodOverwrite)}
	if err := ErasableBy([]WipeCapability{testWipe, nvmeWipe}, sata); !errors.Is(err, ErrDrivesNotErasable) {
		t.Fatalf("erasable at one of two sites = %v", err)
	}
	if err := ErasableBy([]WipeCapability{testWipe}, sata); err != nil {
		t.Fatalf("erasable = %v", err)
	}
	if err := ErasableBy(nil, sata); err != nil {
		t.Fatalf("no site decides nothing: %v", err)
	}
}

// wipingSites serves one Device from the sites it names, each reporting
// what its release wipe erases.
type wipingSites struct {
	twoSites
	erases  map[string]WipeCapability
	serving []string
	err     error
}

func (w wipingSites) Serving(*inventory.Device) []string { return w.serving }
func (w wipingSites) ReleaseWipe(_ context.Context, site string, _ *inventory.Device) (WipeCapability, error) {
	return w.erases[site], w.err
}

// TestReleaseWipeCapabilitiesFailClosed: a site that does not say, a site
// that erases nothing, or a Device no site serves, has no release wipe.
func TestReleaseWipeCapabilitiesFailClosed(t *testing.T) {
	device := &inventory.Device{}
	both := []string{"site-a", "site-b"}
	for name, test := range map[string]struct {
		sites Sites
		want  int
		err   error
		fails bool
	}{
		"every serving site wipes":      {wipingSites{erases: map[string]WipeCapability{"site-a": testWipe, "site-b": nvmeWipe}, serving: both}, 2, nil, false},
		"one serving site does not say": {wipingSites{erases: map[string]WipeCapability{"site-a": testWipe}, serving: both}, 0, ErrNoReleaseWipe, true},
		"a site erases nothing":         {wipingSites{erases: map[string]WipeCapability{"site-a": {Protocols: testWipe.Protocols}}, serving: both[:1]}, 0, ErrNoReleaseWipe, true},
		"no site serves the Device":     {wipingSites{erases: map[string]WipeCapability{"site-a": testWipe}}, 0, ErrNoReleaseWipe, true},
		"a site cannot be read":         {wipingSites{erases: map[string]WipeCapability{"site-a": testWipe}, serving: both[:1], err: errors.New("unreachable")}, 0, nil, true},
		"no sites":                      {nil, 0, nil, false},
	} {
		capabilities, err := ReleaseWipeCapabilities(context.Background(), test.sites, device)
		if len(capabilities) != test.want || (err != nil) != test.fails || (test.err != nil && !errors.Is(err, test.err)) || (test.err == nil && errors.Is(err, ErrNoReleaseWipe)) {
			t.Errorf("%s: %v, %v", name, capabilities, err)
		}
	}
}

// TestTheInstallerTakesEverySampleCountAPolicyAllows keeps the installer's
// Canary bounds those of a CleaningPolicy, so no valid policy plans a check
// the installer would refuse, and none the installer would run is refused.
func TestTheInstallerTakesEverySampleCountAPolicyAllows(t *testing.T) {
	if httpsboot.MinCanarySamples != cleaning.MinSamples || httpsboot.MaxCanarySamples != cleaning.MaxSamples {
		t.Fatalf("the installer takes %d to %d samples, a policy %d to %d", httpsboot.MinCanarySamples, httpsboot.MaxCanarySamples, cleaning.MinSamples, cleaning.MaxSamples)
	}
}
