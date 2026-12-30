package staging

import (
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// Every install cause has a customer rule and customer words, and none of
// the words names Fleet, a BMC or a controller.
func TestEveryInstallCauseHasCustomerWords(t *testing.T) {
	for _, cause := range custody.OutcomeInstall.Causes() {
		rule, ok := customerRules[cause]
		if !ok {
			t.Errorf("%s has no customer rule", cause)
			continue
		}
		words := custody.CustomerWords(cause)
		if found, _ := custody.CauseRuleFor(cause); found.CustomerWords != words || words == "" {
			t.Errorf("%s: words %q", cause, words)
		}
		for _, internal := range []string{"Fleet", "BMC", "controller", "custody", "fence"} {
			if strings.Contains(words, internal) || strings.Contains(rule.advice, internal) {
				t.Errorf("%s: %q names %s", cause, words, internal)
			}
		}
		if rule.safety != retrySafe && rule.safety != retryAfterFix && rule.safety != retryUnsafe {
			t.Errorf("%s: safety %q", cause, rule.safety)
		}
	}
	for cause := range customerRules {
		if found, ok := custody.CauseRuleFor(cause); !ok || found.CustomerWords == "" {
			t.Errorf("%s is not an install cause", cause)
		}
	}
}

// The six results map from the operation's, a stop the customer asked for
// reads Cancelled, and only Installed has no cause.
func TestTheInstallationResultFollowsTheOperation(t *testing.T) {
	for name, tt := range map[string]struct {
		outcome *ops.Outcome
		phase   ops.Phase
		want    string
	}{
		"succeeded":            {&ops.Outcome{Result: ops.ResultSucceeded, DiskEffect: ops.DiskWritten, DiskProof: ops.ProofInstallerWritten}, ops.PhaseSucceeded, fleetv1.InstallResultInstalled},
		"failed":               {&ops.Outcome{Result: ops.ResultFailed, Cause: &ops.OutcomeCause{Reason: ops.CauseInstallerNotStarted, Side: ops.SideServer}, DiskEffect: ops.DiskUnchanged}, ops.PhaseFailed, fleetv1.InstallResultFailed},
		"refused":              {&ops.Outcome{Result: ops.ResultRefused, Cause: &ops.OutcomeCause{Reason: ops.CauseServerBusy}, DiskEffect: ops.DiskNothingSent}, ops.PhaseFailed, fleetv1.InstallResultNotAccepted},
		"unknown":              {&ops.Outcome{Result: ops.ResultUnknown, Cause: &ops.OutcomeCause{Reason: ops.CauseTimedOut}, DiskEffect: ops.DiskMayHaveChanged}, ops.PhaseFailed, fleetv1.InstallResultNotConfirmed},
		"interrupted":          {&ops.Outcome{Result: ops.ResultInterrupted, Cause: &ops.OutcomeCause{Reason: ops.CauseInterrupted}, DiskEffect: ops.DiskMayHaveChanged}, ops.PhaseFailed, fleetv1.InstallResultInterrupted},
		"stopped by staff":     {&ops.Outcome{Result: ops.ResultStopped, Cause: &ops.OutcomeCause{Reason: ops.CauseStopped, Side: ops.SideDatum}, DiskEffect: ops.DiskMayHaveChanged}, ops.PhaseCancelled, fleetv1.InstallResultInterrupted},
		"stopped by customer":  {&ops.Outcome{Result: ops.ResultStopped, Cause: &ops.OutcomeCause{Reason: ops.CauseStopped, Side: ops.SideCustomer}, DiskEffect: ops.DiskUnchanged}, ops.PhaseCancelled, fleetv1.InstallResultCancelled},
		"cancelled":            {&ops.Outcome{Result: ops.ResultCancelled, Cause: &ops.OutcomeCause{Reason: ops.CauseStopped, Side: ops.SideDatum}, DiskEffect: ops.DiskNothingSent}, ops.PhaseCancelled, fleetv1.InstallResultCancelled},
		"a newer result":       {&ops.Outcome{Result: "Newer", Cause: &ops.OutcomeCause{Reason: "NewerCause"}, DiskEffect: ops.DiskMayHaveChanged}, ops.PhaseFailed, fleetv1.InstallResultNotConfirmed},
		"success on a failure": {&ops.Outcome{Result: ops.ResultSucceeded, DiskEffect: ops.DiskWritten}, ops.PhaseFailed, fleetv1.InstallResultNotConfirmed},
	} {
		operation := &ops.DeviceInstallation{Status: ops.OperationStatus{Phase: tt.phase, Outcome: tt.outcome}}
		got := operationOutcome(operation)
		if got.Result != tt.want || (got.Cause == nil) != (tt.want == fleetv1.InstallResultInstalled) {
			t.Errorf("%s: %+v", name, got)
		}
		if got.Cause != nil && (got.Cause.Message != custody.CustomerWords(ops.CauseReason(got.Cause.Reason)) || got.Cause.Side == string(ops.SideServer)) {
			t.Errorf("%s: cause %+v", name, got.Cause)
		}
		if (got.Result == fleetv1.InstallResultNotAccepted || got.Result == fleetv1.InstallResultCancelled) && got.StoppedAt != "" {
			t.Errorf("%s: stopped at %q", name, got.StoppedAt)
		}
	}
	// A refusal that does not say what it did to the disk sent nothing.
	if got := operationOutcome(&ops.DeviceInstallation{Status: ops.OperationStatus{Phase: ops.PhaseFailed, Outcome: &ops.Outcome{Result: ops.ResultRefused, Cause: &ops.OutcomeCause{Reason: ops.CauseServerBusy}}}}); got.DiskEffect != string(ops.DiskNothingSent) {
		t.Errorf("a refusal with no disk effect: %+v", got)
	}
	// An operation that ended before outcomes were recorded proves nothing.
	if got := operationOutcome(&ops.DeviceInstallation{Status: ops.OperationStatus{Phase: ops.PhaseFailed, Reason: custody.ReasonStepFailed, AdmittedAt: &metav1.Time{}}}); got.Result != fleetv1.InstallResultNotConfirmed ||
		got.DiskEffect != string(ops.DiskMayHaveChanged) || got.Retry.Safety != retryUnsafe || got.Next != fleetv1.InstallNextReinstall || got.StoppedAt != fleetv1.InstallStepWaitingForSite {
		t.Errorf("an operation with no outcome: %+v", got)
	}
}

// A cause marked Safe reads Unsafe with Reinstall once the disk may have been
// written; any other keeps its rule, with its reason in customer words.
func TestTheRetryAnswerFollowsTheDisk(t *testing.T) {
	for name, tt := range map[string]struct {
		cause  ops.CauseReason
		disk   ops.DiskEffect
		safety string
		next   string
		reason string
	}{
		"safe, unchanged":            {ops.CauseInstallerNotStarted, ops.DiskUnchanged, retrySafe, fleetv1.InstallNextTryAgain, ""},
		"safe, nothing sent":         {ops.CauseServerBusy, ops.DiskNothingSent, retrySafe, fleetv1.InstallNextTryAgain, ""},
		"safe, may have changed":     {ops.CauseInterrupted, ops.DiskMayHaveChanged, retryUnsafe, fleetv1.InstallNextReinstall, diskChangedAdvice},
		"safe, written":              {ops.CauseFirstBootNotConfirmed, ops.DiskWritten, retryUnsafe, fleetv1.InstallNextReinstall, diskChangedAdvice},
		"the write failed":           {ops.CauseDiskWriteFailed, ops.DiskMayHaveChanged, retryUnsafe, fleetv1.InstallNextReinstall, diskChangedAdvice},
		"a withdrawn image":          {ops.CauseImageUnavailable, ops.DiskNothingSent, retryAfterFix, fleetv1.InstallNextChooseImage, "This image isn't available any more. Choose another image."},
		"keys not carried":           {ops.CauseKeysNotSupported, ops.DiskNothingSent, retryAfterFix, fleetv1.InstallNextInstallWithoutKeys, "SSH keys can't be delivered to this server yet. Install without SSH keys."},
		"a server not set up":        {ops.CauseBMCNotTrusted, ops.DiskNothingSent, retryAfterFix, fleetv1.InstallNextContactSupport, "This server isn't set up for installs right now. Contact support."},
		"a Machine that is gone":     {ops.CauseMachineGone, ops.DiskMayHaveChanged, retryUnsafe, fleetv1.InstallNextNewMachine, "The machine this install was for no longer exists. Create a new machine to install."},
		"a workload not replaced":    {ops.CauseWorkloadNotAcknowledged, ops.DiskNothingSent, retryAfterFix, fleetv1.InstallNextReplaceWorkload, "This server runs a workload, and the request didn't say to replace it. Install again and say to replace the workload."},
		"a cause this manager lacks": {"CauseOfANewerCoordinator", ops.DiskUnchanged, retrySafe, fleetv1.InstallNextTryAgain, ""},
	} {
		got := endedOutcome(fleetv1.InstallResultFailed, "", tt.cause, "", tt.disk, ops.ProofNone)
		if got.Retry.Safety != tt.safety || got.Next != tt.next || got.Retry.Reason != tt.reason {
			t.Errorf("%s: retry %+v, next %s", name, got.Retry, got.Next)
		}
	}
}

// A refusal before any operation says nothing was sent. One of an
// Installation that had an operation, which is gone, cannot.
func TestARefusalSaysNothingWasSentOnlyWhenThatIsKnown(t *testing.T) {
	fresh, had := &fleetv1.Installation{}, &fleetv1.Installation{Status: fleetv1.InstallationStatus{ResolvedImage: &fleetv1.ResolvedImage{Name: imageName}}}
	for name, tt := range map[string]struct {
		installation *fleetv1.Installation
		reason       string
		result       string
		cause        ops.CauseReason
		disk         ops.DiskEffect
	}{
		"a withdrawn image":                  {fresh, "ImageWithdrawn", fleetv1.InstallResultNotAccepted, ops.CauseImageUnavailable, ops.DiskNothingSent},
		"a stale predecessor":                {fresh, custody.ReasonPredecessorMismatch, fleetv1.InstallResultNotAccepted, ops.CauseOvertakenByInstall, ops.DiskNothingSent},
		"a reason of a newer manager":        {fresh, "ReasonOfANewerManager", fleetv1.InstallResultNotAccepted, ops.CauseUnknown, ops.DiskNothingSent},
		"a name another operation took":      {fresh, reasonInstallationConflict, fleetv1.InstallResultNotConfirmed, ops.CauseNameTaken, ops.DiskMayHaveChanged},
		"a lost operation":                   {had, custody.ReasonPredecessorMismatch, fleetv1.InstallResultNotConfirmed, ops.CauseUnknown, ops.DiskMayHaveChanged},
		"a Machine gone after its operation": {had, reasonMachineNotFound, fleetv1.InstallResultNotConfirmed, ops.CauseMachineGone, ops.DiskMayHaveChanged},
		"a server taken back after it":       {had, reasonServerTakenBack, fleetv1.InstallResultNotConfirmed, ops.CauseServerTakenBack, ops.DiskMayHaveChanged},
	} {
		got := refusalOutcome(tt.installation, tt.reason)
		if got.Result != tt.result || got.Cause.Reason != string(tt.cause) || got.DiskEffect != string(tt.disk) || got.StoppedAt != "" {
			t.Errorf("%s: %+v %+v", name, got, got.Cause)
		}
	}
}

func steps(names ...string) []ops.OperationStep {
	start := time.Date(2026, 12, 24, 14, 24, 20, 0, time.UTC)
	out := make([]ops.OperationStep, 0, len(names))
	for index, name := range names {
		at := metav1.NewTime(start.Add(time.Duration(index) * time.Minute))
		out = append(out, ops.OperationStep{Step: name, StartedAt: at, State: ops.StepDone})
		if index > 0 {
			out[index-1].EndedAt = &at
		}
	}
	if len(out) > 0 {
		out[len(out)-1].State = ops.StepRunning
	}
	return out
}

func customerStates(progress *fleetv1.InstallationProgress) []string {
	if progress == nil {
		return nil
	}
	var states []string
	for index, step := range progress.Steps {
		if step.Name != fleetv1.InstallSteps[index] {
			states = append(states, "wrong name "+step.Name)
		}
		states = append(states, step.State)
	}
	return states
}

// The customer steps copy the operation's kept steps, by the one mapping
// between the two records.
func TestTheCustomerStepsFollowTheOperation(t *testing.T) {
	admitted := metav1.NewTime(time.Date(2026, 12, 24, 14, 24, 12, 0, time.UTC))
	deadline := metav1.NewTime(admitted.Add(30 * time.Minute))
	report := metav1.NewTime(admitted.Add(12*time.Minute + 500*time.Millisecond))
	const (
		P = fleetv1.InstallStepPending
		R = fleetv1.InstallStepRunning
		D = fleetv1.InstallStepDone
		S = fleetv1.InstallStepSkipped
		F = fleetv1.InstallStepFailed
		X = fleetv1.InstallStepStopping
		U = fleetv1.InstallStepUnknown
	)
	failed := steps(ops.StepPoweringOff, ops.StepArmingBoot, ops.StepPoweringOn, ops.StepAwaitingInstaller, ops.StepUndoing)
	failed[3].State, failed[4].State = ops.StepFailed, ops.StepFailed
	finished := metav1.NewTime(failed[4].StartedAt.Add(time.Minute))
	failed[4].EndedAt = &finished
	for name, tt := range map[string]struct {
		status    ops.OperationStatus
		want      []string
		stoppedAt string
	}{
		"never admitted":          {ops.OperationStatus{Phase: ops.PhasePending}, nil, ""},
		"admitted, no step":       {ops.OperationStatus{Phase: ops.PhaseAdmitted, AdmittedAt: &admitted}, []string{R, P, P, P, P}, ""},
		"preparing":               {ops.OperationStatus{Phase: ops.PhaseDispatched, AdmittedAt: &admitted, Steps: steps(ops.StepPoweringOff, ops.StepArmingBoot)}, []string{D, R, P, P, P}, ""},
		"writing":                 {ops.OperationStatus{Phase: ops.PhaseDispatched, AdmittedAt: &admitted, Steps: steps(ops.StepPoweringOff, ops.StepArmingBoot, ops.StepPoweringOn, ops.StepAwaitingInstaller, ops.StepInstallerRunning, ops.StepWritingImage)}, []string{D, D, D, R, P}, ""},
		"virtual media":           {ops.OperationStatus{Phase: ops.PhaseDispatched, AdmittedAt: &admitted, Steps: steps(ops.StepPoweringOff, ops.StepArmingBoot, ops.StepPoweringOn, ops.StepWritingImage)}, []string{D, D, S, R, P}, ""},
		"resumed first":           {ops.OperationStatus{Phase: ops.PhaseDispatched, AdmittedAt: &admitted, Steps: steps(ops.StepResuming)}, []string{D, R, P, P, P}, ""},
		"undoing":                 {ops.OperationStatus{Phase: ops.PhaseDispatched, AdmittedAt: &admitted, Steps: steps(ops.StepPoweringOff, ops.StepArmingBoot, ops.StepPoweringOn, ops.StepAwaitingInstaller, ops.StepUndoing)}, []string{D, D, X, P, P}, ""},
		"failed starting":         {ops.OperationStatus{Phase: ops.PhaseFailed, AdmittedAt: &admitted, FinishedAt: &finished, Steps: failed, Outcome: &ops.Outcome{Result: ops.ResultFailed, StoppedAt: ops.StepAwaitingInstaller}}, []string{D, D, F, P, P}, fleetv1.InstallStepStartingInstaller},
		"ended before any step":   {ops.OperationStatus{Phase: ops.PhaseFailed, AdmittedAt: &admitted, FinishedAt: &finished, Outcome: &ops.Outcome{Result: ops.ResultUnknown}}, []string{U, P, P, P, P}, fleetv1.InstallStepWaitingForSite},
		"succeeded, short record": {ops.OperationStatus{Phase: ops.PhaseSucceeded, AdmittedAt: &admitted, FinishedAt: &finished, Steps: steps(ops.StepPoweringOff, ops.StepArmingBoot, ops.StepPoweringOn, ops.StepWritingImage), Outcome: &ops.Outcome{Result: ops.ResultSucceeded}}, []string{D, D, S, D, D}, fleetv1.InstallStepFirstBoot},
		"succeeded, no records":   {ops.OperationStatus{Phase: ops.PhaseSucceeded, AdmittedAt: &admitted, FinishedAt: &finished, Outcome: &ops.Outcome{Result: ops.ResultSucceeded}}, []string{D, D, D, D, D}, fleetv1.InstallStepFirstBoot},
	} {
		operation := &ops.DeviceInstallation{Status: tt.status}
		operation.Status.Deadline = &deadline
		operation.Status.Progress = &ops.OperationProgress{LastReportAt: &report, ReportExpected: true}
		got := installProgress(operation)
		if states := customerStates(got); !reflect.DeepEqual(states, tt.want) {
			t.Errorf("%s: steps %v, want %v", name, states, tt.want)
		}
		if tt.status.Phase.Ended() {
			if at := operationOutcome(operation).StoppedAt; at != tt.stoppedAt {
				t.Errorf("%s: stopped at %q, want %q", name, at, tt.stoppedAt)
			}
			if got != nil && (got.Deadline != nil || got.LastReportAt != nil || got.ReportExpected) {
				t.Errorf("%s: an ended install keeps %+v", name, got)
			}
		} else if got != nil && (!got.Deadline.Equal(&deadline) || got.LastReportAt.Time != report.Truncate(time.Second) || !got.ReportExpected) {
			t.Errorf("%s: %+v", name, got)
		}
	}

	// The times: Waiting for the site runs from admission to the first step,
	// and each step ends where the next begins.
	operation := &ops.DeviceInstallation{Status: ops.OperationStatus{Phase: ops.PhaseFailed, AdmittedAt: &admitted, FinishedAt: &finished, Steps: failed, Outcome: &ops.Outcome{Result: ops.ResultFailed, StoppedAt: ops.StepAwaitingInstaller}}}
	got := installProgress(operation).Steps
	if !got[0].StartedAt.Equal(&admitted) || !got[0].EndedAt.Equal(&failed[0].StartedAt) || !got[1].StartedAt.Equal(&failed[0].StartedAt) ||
		!got[1].EndedAt.Equal(&failed[3].StartedAt) || !got[2].EndedAt.Equal(&finished) || got[3].StartedAt != nil {
		t.Errorf("times: %+v", got)
	}
}

// Before admission an install waits for a reason from the shared set, and
// after admission for the site until the first step.
func TestAnInstallWaitsForAReasonFromTheSharedSet(t *testing.T) {
	admitted := metav1.Now()
	for name, tt := range map[string]struct {
		status ops.OperationStatus
		want   ops.WaitingReason
	}{
		"the coordinator's reason": {ops.OperationStatus{Phase: ops.PhasePending, Waiting: &ops.OperationWaiting{Reason: ops.WaitingServerCheck}}, ops.WaitingServerCheck},
		"a reason of a newer one":  {ops.OperationStatus{Phase: ops.PhasePending, Waiting: &ops.OperationWaiting{Reason: "Newer"}}, ops.WaitingDelayed},
		"other work":               {ops.OperationStatus{Phase: ops.PhasePending, Reason: custody.ReasonOperationInProgress}, ops.WaitingServerBusy},
		"nothing said":             {ops.OperationStatus{Phase: ops.PhasePending}, ops.WaitingDelayed},
		"admitted":                 {ops.OperationStatus{Phase: ops.PhaseAdmitted, AdmittedAt: &admitted}, ops.WaitingForSite},
	} {
		if got := waitingReason(&ops.DeviceInstallation{Status: tt.status}); got != tt.want || ops.WaitingMessages[got] == "" {
			t.Errorf("%s: %s", name, got)
		}
	}
}
