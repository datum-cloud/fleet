package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

func wipeAssignment(t *testing.T) site.Assignment {
	t.Helper()
	drive := ops.PlannedDrive{ManifestDrive: ops.ManifestDrive{Name: "disk-0", SerialNumber: "EXAMPLE-NVME-A", Protocol: ops.ProtocolNVMe, CapacityBytes: 1 << 40},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: &ops.VerifySpec{Mode: ops.VerifyFull}}
	spec := ops.DeviceWipeSpec{Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: "sha256:" + strings.Repeat("b", 64)}, Assurance: ops.AssuranceClear,
		Drives: []ops.PlannedDrive{drive}, BootInterface: "primary"}
	spec.Authority.AllocationRef = &ops.LocalReference{Name: "allocation-example"}
	inputs, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(inputs)
	return site.Assignment{Device: "default/server-example-001", Operation: ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-example"}, Fence: 1, AdmittedAt: time.Now(), Deadline: time.Now().Add(time.Hour),
		Snapshot: ops.DeviceSnapshot{BMCEndpoint: "https://192.0.2.10", SystemUUID: "00000000-0000-4000-8000-000000000001", BootMACAddress: "02:00:00:00:00:01", BMCPublicKeySHA256: strings.Repeat("a", 64),
			Extra: map[string]string{custody.SnapshotWipeDrives: custody.WipeDrivesAccepted}},
		InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs}
}

// TestAHardwareSiteErasesReleasedServersOnlyWhenItsSettingSaysSo runs a
// valid wipe at a site whose credential directory is empty. A site with the
// setting off refuses it as a kind it has no worker for. A site with the
// setting on gets as far as the credential no file holds.
func TestAHardwareSiteErasesReleasedServersOnlyWhenItsSettingSaysSo(t *testing.T) {
	t.Setenv("FLEET_SITE_PROVIDER", "hardware")
	withWindowClient(t)
	for key, value := range installEnv(t) {
		t.Setenv(key, value)
	}
	for name, c := range map[string]struct {
		value      string
		on, refuse bool
	}{
		"not set":          {},
		"off":              {value: "Disabled"},
		"on":               {value: "Enabled", on: true},
		"another spelling": {value: "enabled", refuse: true},
		"a boolean":        {value: "true", refuse: true},
		"a space":          {value: "Enabled ", refuse: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(deviceWipeEnv, c.value)
			runner, _, err := siteRunner(nil, siteOptions{cell: "cell-example", credentialDir: t.TempDir()}, site.NewStore(nil))
			if (err != nil) != c.refuse {
				t.Fatalf("start = %v", err)
			}
			if c.refuse {
				return
			}
			runner.Begun = &site.ProcessBeginnings{}
			result, err := runner.Run(t.Context(), wipeAssignment(t))
			if err != nil || result.Phase != ops.PhaseFailed || (result.Reason == site.ReasonUnsupportedKind) == c.on {
				t.Fatalf("a release wipe = %+v, %v", result, err)
			}
		})
	}
}
