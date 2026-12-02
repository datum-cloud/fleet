package redfishwork

import (
	"bytes"
	"encoding/json"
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
