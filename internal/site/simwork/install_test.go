package simwork

import (
	"context"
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

func installAssignment(uid string, authority ops.Authority) site.Assignment {
	inputs, _ := json.Marshal(ops.DeviceInstallationSpec{OperationEnvelope: ops.OperationEnvelope{Authority: authority},
		Image: ops.ImageInput{Name: "debian-12", Digest: "sha256:" + key}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}})
	sum := sha256.Sum256(inputs)
	return site.Assignment{Device: device, Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-" + uid}, Fence: 1,
		AdmittedAt: time.Now(), Deadline: time.Now().Add(time.Minute), InputDigest: "sha256:" + hex.EncodeToString(sum[:]), Inputs: inputs,
		Snapshot: ops.DeviceSnapshot{BMCEndpoint: endpoint, SystemUUID: uuid, BMCPublicKeySHA256: key}}
}

// TestAStaffInstallationIsRefusedBeforeAnyWrite refuses a staff
// installation: only a hardware site's HTTPS install proves one. A provider
// installation still runs.
func TestAStaffInstallationIsRefusedBeforeAnyWrite(t *testing.T) {
	runner := powerRunner(t)
	runner.Kinds["DeviceInstallation"] = Installation{}
	staff, err := runner.Run(context.Background(), installAssignment("staff", ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "install"}}))
	if err != nil || staff.Phase != ops.PhaseFailed || staff.Reason != custody.ReasonTargetUnsupported || !strings.Contains(staff.Message, "staff installation") {
		t.Fatalf("staff = %+v, %v", staff, err)
	}
	if journal, _ := runner.Store.Journal(device); len(journal) != 0 {
		t.Fatalf("a refused staff installation journaled %v", journal)
	}
	provider, err := runner.Run(context.Background(), installAssignment("provider", ops.Authority{AllocationRef: &ops.LocalReference{Name: "alloc-example"}}))
	if err != nil || provider.Phase != ops.PhaseSucceeded {
		t.Fatalf("provider = %+v, %v", provider, err)
	}
}
