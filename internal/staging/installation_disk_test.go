package staging

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/osinstall"
)

// TestDoubtAlwaysSaysTheDiskMayHaveChanged crosses every reason, known or
// not, with every record of how far the operation got and what the installer
// said, and allows Unchanged only where something proves it.
func TestDoubtAlwaysSaysTheDiskMayHaveChanged(t *testing.T) {
	reasons := []string{"", "ReasonOfANewerSite", custody.ReasonStale, custody.ReasonWithdrawn}
	for reason := range failures {
		reasons = append(reasons, reason)
	}
	for reason := range complete {
		reasons = append(reasons, reason)
	}
	codes := []string{"", "code-of-a-newer-installer", osinstall.CodeWrite, osinstall.CodeDiskAbsent}
	for code := range installerFailures {
		codes = append(codes, code)
	}
	messages := []string{"", rawFailure, "image-digest-mismatch", "said: " + custody.InstallerFailedPrefix + "image-digest-mismatch"}
	for _, code := range codes {
		messages = append(messages, custody.InstallerFailedPrefix+code, custody.InstallerFailedPrefix+code+"; the worker stopped")
	}
	now := metav1.Now()
	records := map[string]ops.OperationStatus{
		"never admitted": {},
		"admitted":       {AdmittedAt: &now},
		"admission only": {Admission: &ops.OperationAdmission{}},
	}
	for _, phase := range []ops.Phase{ops.PhaseFailed, ops.PhaseCancelled} {
		if !phase.Ended() {
			t.Fatalf("%s is not an ended phase", phase)
		}
		for record, status := range records {
			for _, reason := range reasons {
				for _, message := range messages {
					status.Phase, status.Reason, status.Message = phase, reason, message
					rest, installer := strings.CutPrefix(message, custody.InstallerFailedPrefix)
					code, _, _ := strings.Cut(rest, ";")
					_, didNotRun := complete[reason]
					proven := didNotRun || reason == custody.ReasonWithdrawn ||
						record == "never admitted" && reason != custody.ReasonStale ||
						reason == custody.ReasonStepFailed && installer && !osinstall.MayHaveWritten(code)
					want := fleetv1.DiskMayHaveChanged
					if proven {
						want = fleetv1.DiskUnchanged
					}
					disk, said := diskAfter(status), failureMessage(status)
					if disk != want {
						t.Errorf("%s, %s, %q, %q: disk = %q, want %q", phase, record, reason, message, disk, want)
					}
					if !didNotRun && strings.Contains(said, mayHaveErased) != (disk == fleetv1.DiskMayHaveChanged) {
						t.Errorf("%s, %s, %q, %q: disk %q beside %q", phase, record, reason, message, disk, said)
					}
					if strings.Contains(said, "spec.bootstrapConfigRef") {
						t.Errorf("%q tells the customer to fix a field Fleet does not take: %q", reason, said)
					}
				}
			}
		}
	}
}

// Every refusal the handler makes says Unchanged for an Installation that
// never had an operation, and MayHaveChanged for one that did.
func TestARefusalNeverClaimsMoreThanIsKnownOfTheDisk(t *testing.T) {
	for _, reason := range []string{"", "ReasonOfANewerManager", "PredecessorMismatch", "UnsupportedInstallation", "SSHKeyInvalid", "SSHLoginUnavailable", reasonMachineConflict, reasonMachineReplaced} {
		had := &fleetv1.Installation{Status: fleetv1.InstallationStatus{ResolvedImage: &fleetv1.ResolvedImage{Name: imageName}}}
		message, disk := diskAfterRefusal(had, reason, "It is refused. "+nothingRan)
		if disk != fleetv1.DiskMayHaveChanged || strings.Contains(message, nothingRan) && reason != reasonMachineConflict && reason != reasonMachineReplaced {
			t.Errorf("%q, after an operation: %q, %s", reason, message, disk)
		}
		if _, disk := diskAfterRefusal(&fleetv1.Installation{}, reason, "It is refused."); disk != fleetv1.DiskUnchanged {
			t.Errorf("%q, before any operation: %s", reason, disk)
		}
	}
}
