package custody

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

func TestTheWidestInstallationEvidenceFitsItsLimit(t *testing.T) {
	field := strings.Repeat("f", maxFirstBootField)
	evidence := ops.InstallationEvidence{
		InstallerVerifiedBootstrap: "sha256:" + strings.Repeat("0", 64),
		FirstBoot: &ops.FirstBootEvidence{SystemUUID: field, RootDiskSerial: field, ImageDigest: field, BootMode: field,
			ReportedAt: metav1.NewTime(time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)), From: "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff"},
	}
	for range 10 {
		evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: strings.Repeat("s", 63), CompletedAt: metav1.NewTime(time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC))})
	}
	for i := range httpsboot.MaxOverwrittenMembers {
		evidence.OverwrittenMembers = append(evidence.OverwrittenMembers, ops.OverwrittenMemberEvidence{Device: strings.Repeat(string(rune('a'+i)), 63), Type: strings.Repeat("T", 32), UUID: strings.Repeat("u", 64), Volume: strings.Repeat("v", 128)})
	}
	if err := validateOverwrittenMembers(evidence.OverwrittenMembers); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > installationEvidenceLimit {
		t.Fatalf("the widest evidence is %d bytes, over %d", len(data), installationEvidenceLimit)
	}
	if len(data) <= evidenceLimit {
		t.Fatalf("the widest evidence is %d bytes; the old limit already held it", len(data))
	}
}
