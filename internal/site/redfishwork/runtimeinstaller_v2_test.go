package redfishwork

import (
	"bytes"
	"encoding/json"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/diskpreparation"
	"go.datum.net/fleet/internal/runtimeinstallv2"
	"go.datum.net/fleet/internal/runtimeproofv2"
	"os"
	"strings"
	"testing"
)

func TestStaticV2DocumentAndV1Isolation(t *testing.T) {
	raw, err := os.ReadFile("../../runtimeproofv2/testdata/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var c runtimeproofv2.Config
	if err = json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	raw, err = c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	e := runtimeproofv2.Expected{OperationUID: "synthetic-operation", Fence: "7", InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: runtimeproofv2.Hash(raw), Disk: c.Disk, BootPermanentMAC: c.BootPermanentMAC, Firmware: c.Firmware}
	config, err := RuntimeInstallerConfigV2(e, c)
	if err != nil || !bytes.Equal(raw, config) {
		t.Fatalf("v2 config drift: %v", err)
	}
	raw, err = RuntimeInstallerDocumentBytesV2(e, c, "https://synthetic.invalid")
	if err != nil {
		t.Fatal(err)
	}
	var doc RuntimeInstallerDocumentV2
	if json.Unmarshal(raw, &doc) != nil || doc.Schema != "fleet-runtime-install/v3" || !strings.HasPrefix(doc.EnrollmentURL, "https://synthetic.invalid/runtime-enroll-v3/") {
		t.Fatal("wrong versioned document")
	}
	for _, origin := range []string{"http://synthetic.invalid", "https://user@synthetic.invalid", "https://synthetic.invalid/path", "https://synthetic.invalid?token=x", "https://synthetic.invalid?", "https://:443", "https://synthetic.invalid:0", "https://synthetic.invalid#fragment"} {
		if _, err := RuntimeInstallerDocumentBytesV2(e, c, origin); err == nil {
			t.Fatalf("unprotected origin accepted %s", origin)
		}
	}
	e.ConfigDigest = runtimeproofv2.Hash([]byte("old config\n"))
	if _, err := RuntimeInstallerConfigV2(e, c); err == nil {
		t.Fatal("old digest reinterpreted")
	}
}

func TestRetainedPreparationPlanMustExactlyMatchConfig(t *testing.T) {
	for _, mode := range []string{"valid", "missing retained", "different retained", "wrong logical", "two destinations", "empty"} {
		t.Run(mode, func(t *testing.T) {
			fixture := installerFixtureV2(t)
			var spec ops.DeviceInstallationSpec
			if err := json.Unmarshal(fixture.assignment.Inputs, &spec); err != nil {
				t.Fatal(err)
			}
			var config runtimeproofv2.Config
			if err := json.Unmarshal([]byte(spec.RuntimeV2.Config), &config); err != nil {
				t.Fatal(err)
			}
			config.DiskPreparation = &diskpreparation.Plan{Targets: []diskpreparation.Target{{LogicalTarget: spec.TargetDisks[0], Role: "Install", ByID: config.Disk, Serial: "a", Model: "Kingston", CapacityBytes: 4 << 30, Method: diskpreparation.Method}, {LogicalTarget: "unused", Role: "EraseOnly", ByID: "/dev/disk/by-id/kingston-b", Serial: "b", Model: "Kingston", CapacityBytes: 4 << 30, Method: diskpreparation.Method}}}
			b, err := config.Canonical()
			if err != nil {
				t.Fatal(err)
			}
			spec.RuntimeV2.Config = string(b)
			spec.RuntimeV2.ConfigDigest = runtimeproofv2.Hash(b)
			spec.RuntimeV2.DiskPreparation = &diskpreparation.Plan{Targets: append([]diskpreparation.Target(nil), config.DiskPreparation.Targets...)}
			switch mode {
			case "missing retained":
				spec.RuntimeV2.DiskPreparation = nil
			case "different retained":
				spec.RuntimeV2.DiskPreparation.Targets[1].Serial = "other"
			case "wrong logical":
				spec.TargetDisks = []string{"different"}
			case "two destinations":
				spec.TargetDisks = append(spec.TargetDisks, "unused")
			case "empty":
				spec.RuntimeV2.DiskPreparation.Targets = nil
			}
			_, _, _, err = runtimeinstallv2.Validate(spec, runtimeOperationUIDV2(fixture.assignment), fixture.assignment.Fence)
			if (err == nil) != (mode == "valid") {
				t.Fatalf("unexpected validation: %v", err)
			}
		})
	}
}
