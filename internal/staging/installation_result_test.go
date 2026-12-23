package staging

import (
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/osinstall"
)

const rawFailure = `allocation-of-another-customer: Get "https://192.0.2.77:8443": connection refused`

// ended is an installation a site ran, so it may have changed the server.
func ended(reason, message string) ops.OperationStatus {
	admitted := metav1.NewTime(time.Now())
	return ops.OperationStatus{Phase: ops.PhaseFailed, Reason: reason, Message: message, AdmittedAt: &admitted}
}

// Every reason an installation may carry has a sentence for the customer, and
// no sentence is for a reason that no installation carries.
func TestEveryInstallationReasonHasACustomerSentence(t *testing.T) {
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	reasons := registry.Reasons("DeviceInstallation")
	for _, reason := range reasons {
		_, known := failures[reason]
		if _, whole := complete[reason]; known == whole {
			t.Errorf("%s: in failures = %t, in complete = %t, want exactly one", reason, known, whole)
		}
		ran := failureMessage(ended(reason, rawFailure))
		if strings.Contains(ran, "another-customer") || strings.Contains(ran, "192.0.2") || strings.Contains(ran, reason) {
			t.Errorf("%s: the customer reads %q", reason, ran)
		}
		if !strings.Contains(ran, "reate a new Installation") {
			t.Errorf("%s: %q does not say what to do", reason, ran)
		}
	}
	for reason := range failures {
		if !slices.Contains(reasons, reason) {
			t.Errorf("no installation carries %s", reason)
		}
	}
	for reason := range complete {
		if !slices.Contains(reasons, reason) || registry.Declared("DeviceInstallation", reason, custody.RaisedByWorker) {
			t.Errorf("%s says that the installation did not run, so only the coordinator may raise it", reason)
		}
	}
}

// Only what proves the disks unchanged says so.
func TestAFailedInstallationSaysWhatIsKnownOfTheDisks(t *testing.T) {
	for reason := range failures {
		proven := reason == custody.ReasonWithdrawn
		if got := diskAfter(ended(reason, rawFailure)); (got == fleetv1.DiskUnchanged) != proven {
			t.Errorf("%s after admission: disk = %s", reason, got)
		}
		if got := failureMessage(ended(reason, rawFailure)); strings.Contains(got, nothingRan) != proven || strings.Contains(got, mayHaveErased) == proven || strings.Contains(got, notWritten) {
			t.Errorf("%s after admission: %q", reason, got)
		}
		// Either field shows that custody admitted it.
		admission := ops.OperationStatus{Phase: ops.PhaseFailed, Reason: reason, Message: rawFailure, Admission: &ops.OperationAdmission{}}
		if got := failureMessage(admission); got != failureMessage(ended(reason, rawFailure)) {
			t.Errorf("%s with only its admission recorded: %q", reason, got)
		}
		refused := ops.OperationStatus{Phase: ops.PhaseFailed, Reason: reason, Message: rawFailure}
		if got := failureMessage(refused); strings.Contains(got, nothingRan) == (reason == custody.ReasonStale) || strings.Contains(got, mayHaveErased) != (reason == custody.ReasonStale) {
			t.Errorf("%s before admission: %q", reason, got)
		}
	}
	for code := range installerFailures {
		if osinstall.MayHaveWritten(code) {
			t.Errorf("the installer may have written the disk when it fails with %s, or has no such code", code)
		}
	}
}

// What an installer reports about the customer's own image is kept. A code or
// reason from an older or newer site than this manager gets a general
// sentence, and none of its text.
func TestAFailedInstallationNamesTheFaultOfTheImage(t *testing.T) {
	const general = "Fleet could not finish the installation. " + mayHaveErased + " " + tryAgain
	installer := custody.InstallerFailedPrefix
	for name, test := range map[string]struct{ reason, message, want string }{
		"a checksum mismatch":          {custody.ReasonStepFailed, installer + "image-digest-mismatch", "The downloaded image did not match its checksum. " + notWritten + " " + chooseImage},
		"with what the worker did":     {custody.ReasonStepFailed, installer + "image-layout; the worker " + rawFailure, "The image does not have a disk layout Fleet can install. " + notWritten + " " + chooseImage},
		"a fault of the server":        {custody.ReasonStepFailed, installer + osinstall.CodeDiskAbsent, "Fleet could not finish the installation. " + notWritten + " " + tryAgain},
		"no code":                      {custody.ReasonStepFailed, installer, general},
		"a failed write":               {custody.ReasonStepFailed, installer + osinstall.CodeWrite, general},
		"a code of a newer site":       {custody.ReasonStepFailed, installer + "image-new-fault", general},
		"a code in other words":        {custody.ReasonStepFailed, "image-digest-mismatch: " + rawFailure, general},
		"a code under another reason":  {custody.ReasonDeadlineExceeded, installer + "image-digest-mismatch", failures[custody.ReasonDeadlineExceeded].cause + " " + mayHaveErased + " " + tryAgain},
		"a reason of a newer manager":  {"NewReason", rawFailure, failedUnknown.cause + " " + mayHaveErased + " " + tryAgain},
		"no reason":                    {"", rawFailure, failedUnknown.cause + " " + mayHaveErased + " " + tryAgain},
		"an unclean server":            {custody.ReasonTargetDisks, custody.UncleanServer, uncleanServers[custody.UncleanServer].cause + " " + mayHaveErased + " " + askProvider},
		"an unclean server, and a raw": {custody.ReasonTargetDisks, custody.UncleanServer + ": " + rawFailure, failures[custody.ReasonTargetDisks].cause + " " + mayHaveErased + " " + askProvider},
	} {
		if got := failureMessage(ended(test.reason, test.message)); got != test.want {
			t.Errorf("%s: %q, want %q", name, got, test.want)
		}
	}
}

// The disk field and the sentence never disagree, for every reason and for
// each way an installation can end.
func TestTheDiskFieldSaysWhatTheSentenceSays(t *testing.T) {
	says := map[string]string{nothingRan: fleetv1.DiskUnchanged, notWritten: fleetv1.DiskUnchanged, mayHaveErased: fleetv1.DiskMayHaveChanged}
	var ends []ops.OperationStatus
	for reason := range failures {
		ends = append(ends, ended(reason, rawFailure), ops.OperationStatus{Phase: ops.PhaseFailed, Reason: reason})
	}
	for _, code := range []string{"image-digest-mismatch", osinstall.CodeWrite, "image-new-fault"} {
		ends = append(ends, ended(custody.ReasonStepFailed, custody.InstallerFailedPrefix+code))
	}
	for _, status := range ends {
		message, disk := failureMessage(status), diskAfter(status)
		for sentence, want := range says {
			if strings.Contains(message, sentence) && disk != want {
				t.Errorf("%s: %q beside disk %s", status.Reason, message, disk)
			}
		}
	}
	for reason := range complete {
		if disk := diskAfter(ops.OperationStatus{Phase: ops.PhaseFailed, Reason: reason}); disk != fleetv1.DiskUnchanged {
			t.Errorf("%s did not run, and disk = %s", reason, disk)
		}
	}
}

// A refusal before any operation changed nothing. One of an Installation that
// had an operation, which is gone, does not claim that.
func TestARefusalAfterALostOperationDoesNotSayTheDiskIsUnchanged(t *testing.T) {
	fresh, had := &fleetv1.Installation{}, &fleetv1.Installation{Status: fleetv1.InstallationStatus{ResolvedImage: &fleetv1.ResolvedImage{Name: imageName}}}
	if message, disk := diskAfterRefusal(fresh, "PredecessorMismatch", "it did not run"); message != "it did not run" || disk != fleetv1.DiskUnchanged {
		t.Errorf("a new one: %q, %s", message, disk)
	}
	if message, disk := diskAfterRefusal(had, "PredecessorMismatch", "it did not run"); message != recordLost || disk != fleetv1.DiskMayHaveChanged {
		t.Errorf("one that had an operation: %q, %s", message, disk)
	}
	if message, disk := diskAfterRefusal(had, reasonMachineReplaced, "replaced"); message != "replaced" || disk != fleetv1.DiskMayHaveChanged {
		t.Errorf("one whose Machine was replaced: %q, %s", message, disk)
	}
	if message, disk := diskAfterRefusal(had, reasonServerTakenBack, takenBackLostMessage); message != takenBackLostMessage || disk != fleetv1.DiskMayHaveChanged {
		t.Errorf("one whose server was taken back: %q, %s", message, disk)
	}
	if _, disk := diskAfterRefusal(fresh, reasonInstallationConflict, "conflict"); disk != fleetv1.DiskMayHaveChanged {
		t.Errorf("a conflict: %s", disk)
	}
}
