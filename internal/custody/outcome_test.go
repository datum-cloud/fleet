package custody

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/osinstall"
)

// unplacedReasons are the reasons that read Unknown by design: an unplaced
// StepFailed from an older site, and the coordinator's own Unknown reasons.
var unplacedReasons = []string{ReasonStepFailed, ReasonUndeclared, ReasonInvalidEvidence}

func TestEveryReasonAndCodeMapsToOneCause(t *testing.T) {
	registry, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range registry.Kinds() {
		if kind.Outcome == "" {
			continue
		}
		for _, reason := range registry.Reasons(kind.GVK.Kind) {
			cause := CauseForReason(kind.Outcome, reason)
			if cause == ops.CauseUnknown && !slices.Contains(unplacedReasons, reason) {
				t.Errorf("%s: reason %s maps to no cause; add it to the cause tables", kind.GVK.Kind, reason)
			}
			if !slices.Contains(kind.Outcome.Causes(), cause) {
				t.Errorf("%s: reason %s maps to %s, which the %s family does not declare", kind.GVK.Kind, reason, cause, kind.Outcome)
			}
		}
	}
	for _, code := range osinstall.Codes() {
		install, wipe := CauseForCode(OutcomeInstall, code), CauseForCode(OutcomeWipe, code)
		if code == osinstall.CodeInternal {
			if install != ops.CauseUnknown || wipe != ops.CauseUnknown {
				t.Errorf("installer code internal maps to %s and %s; it must read Unknown", install, wipe)
			}
			continue
		}
		if install == ops.CauseUnknown && wipe == ops.CauseUnknown {
			t.Errorf("installer code %s maps to no cause; add it to the install or wipe code table", code)
		}
	}
	if CauseForCode(OutcomeInstall, "not-a-code") != ops.CauseUnknown {
		t.Error("an unknown installer code must read Unknown")
	}
}

func TestEveryCauseHasRulesAndSafeCustomerWords(t *testing.T) {
	for _, family := range []OutcomeFamily{OutcomeInstall, OutcomeWipe, OutcomeBurnIn, OutcomeBMCReset} {
		for _, cause := range family.Causes() {
			rule, ok := CauseRuleFor(cause)
			if !ok {
				t.Fatalf("cause %s has no rule", cause)
			}
			if rule.StaffWords == "" || rule.Retry == "" || rule.Next == "" {
				t.Errorf("cause %s lacks staff words, a retry rule or a next request", cause)
			}
			if rule.Retry != ops.RetrySafe && rule.RetryReason == "" {
				t.Errorf("cause %s is %s without a reason", cause, rule.Retry)
			}
			if family == OutcomeInstall && rule.CustomerWords == "" {
				t.Errorf("install cause %s has no customer words", cause)
			}
			// Customer words name no particular site, server, BMC or
			// controller, and no software detail: no number, identifier,
			// fence, digest or version.
			lower := strings.ToLower(rule.CustomerWords)
			for _, word := range []string{"fence", "digest", "version", "controller", "restart", "serial"} {
				if strings.Contains(lower, word) {
					t.Errorf("cause %s names %q in its customer words %q", cause, word, rule.CustomerWords)
				}
			}
			if strings.ContainsAny(rule.CustomerWords, "0123456789_/:") {
				t.Errorf("cause %s has an identifier in its customer words %q", cause, rule.CustomerWords)
			}
		}
	}
}

func evidence(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestOutcomeRules(t *testing.T) {
	installer := func(state, code string) *ops.InstallerStatusEvidence {
		return &ops.InstallerStatusEvidence{State: state, Code: code}
	}
	proofs := func(installer *ops.InstallerStatusEvidence, window *ops.BootWindowEvidence) []byte {
		return evidence(t, ops.InstallationEvidence{Installer: installer, Window: window})
	}
	install := func(end outcomeEnd) outcomeEnd {
		end.family, end.admitted, end.networkBoot = OutcomeInstall, true, true
		return end
	}
	failed := func(reason string, cause ops.CauseReason, data []byte) outcomeEnd {
		return install(outcomeEnd{phase: ops.PhaseFailed, reason: reason, site: &SiteResult{Phase: ops.PhaseFailed, Reason: reason, Cause: cause}, evidence: data})
	}
	type want struct {
		result ops.OutcomeResult
		cause  ops.CauseReason
		side   ops.CauseSide
		effect ops.DiskEffect
		proof  ops.DiskProof
		safety ops.RetrySafety
		next   ops.NextRequest
	}
	cases := []struct {
		name string
		end  outcomeEnd
		want want
	}{
		{"success", install(outcomeEnd{phase: ops.PhaseSucceeded, site: &SiteResult{Phase: ops.PhaseSucceeded}}),
			want{result: ops.ResultSucceeded, effect: ops.DiskWritten, proof: ops.ProofInstallerWritten, next: ops.NextNone}},
		{"refused at admission", outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: ReasonSharedPublicKey},
			want{ops.ResultRefused, ops.CauseBMCNotTrusted, ops.SideDatum, ops.DiskNothingSent, ops.ProofNotAdmitted, ops.RetryAfterFix, ops.NextFixServer}},
		{"not admitted in time", outcomeEnd{family: OutcomeInstall, phase: ops.PhaseCancelled, reason: ReasonExpired},
			want{ops.ResultRefused, ops.CauseNotStartedInTime, ops.SideDatum, ops.DiskNothingSent, ops.ProofNotAdmitted, ops.RetrySafe, ops.NextRetry}},
		{"customer cancels a waiting install", outcomeEnd{family: OutcomeInstall, phase: ops.PhaseCancelled, reason: ReasonStopped, customer: true},
			want{ops.ResultCancelled, ops.CauseStopped, "", ops.DiskNothingSent, ops.ProofNotAdmitted, ops.RetrySafe, ops.NextRetry}},
		{"replaced before admission", outcomeEnd{family: OutcomeInstall, phase: ops.PhaseCancelled, reason: ReasonSuperseded},
			want{ops.ResultCancelled, ops.CauseStopped, ops.SideDatum, ops.DiskNothingSent, ops.ProofNotAdmitted, ops.RetrySafe, ops.NextRetry}},
		{"withdrawn before delivery", install(outcomeEnd{phase: ops.PhaseCancelled, reason: ReasonWithdrawn}),
			want{ops.ResultCancelled, ops.CauseStopped, ops.SideDatum, ops.DiskNothingSent, ops.ProofNotDelivered, ops.RetrySafe, ops.NextRetry}},
		{"deadline with no result", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonDeadlineExceeded}),
			want{ops.ResultUnknown, ops.CauseTimedOut, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"invalid evidence", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonInvalidEvidence, site: &SiteResult{Phase: ops.PhaseSucceeded, Cause: ops.CauseDownloadFailed}}),
			want{ops.ResultUnknown, ops.CauseFirstBootNotConfirmed, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"stale", failed(ReasonStale, "", nil),
			want{ops.ResultInterrupted, ops.CauseInterrupted, ops.SideSite, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"stale is never unchanged", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonStale, site: &SiteResult{Unsent: true}}),
			want{ops.ResultInterrupted, ops.CauseInterrupted, ops.SideSite, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"proof 1: nothing sent", install(outcomeEnd{phase: ops.PhaseFailed, reason: "BootNetworkRequired", site: &SiteResult{Unsent: true}}),
			want{ops.ResultFailed, ops.CauseBootNetworkNotReady, ops.SideSite, ops.DiskUnchanged, ops.ProofBootWindowNeverOpened, ops.RetryAfterFix, ops.NextFixServer}},
		{"proof 1: window never opened", failed(ReasonStepFailed, ops.CauseServerUnreachable, proofs(nil, &ops.BootWindowEvidence{})),
			want{ops.ResultFailed, ops.CauseServerUnreachable, ops.SideServer, ops.DiskUnchanged, ops.ProofBootWindowNeverOpened, ops.RetrySafe, ops.NextResetBMC}},
		{"unsent against an opened window is no proof", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonStepFailed, evidence: proofs(nil, &ops.BootWindowEvidence{Opened: true, Closed: true, ConfigHandedOut: true}),
			site: &SiteResult{Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Unsent: true}}),
			want{ops.ResultUnknown, ops.CauseUnknown, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"a window that does not say it opened may have", failed(ReasonStepFailed, ops.CauseServerUnreachable, []byte(`{"window":{}}`)),
			want{ops.ResultFailed, ops.CauseServerUnreachable, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"refused evidence on a failure keeps the site's cause and proves nothing", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonInvalidEvidence, evidence: proofs(nil, &ops.BootWindowEvidence{}),
			site: &SiteResult{Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Cause: ops.CauseServerUnreachable, Unsent: true}}),
			want{ops.ResultUnknown, ops.CauseServerUnreachable, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"refused evidence on a failure with no cause is unknown", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonInvalidEvidence, site: &SiteResult{Phase: ops.PhaseFailed, Reason: ReasonStepFailed}}),
			want{ops.ResultUnknown, ops.CauseUnknown, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"proof 2: firmware booted its own disk", failed(ReasonStepFailed, ops.CauseInstallerNotStarted, proofs(installer("", ""), &ops.BootWindowEvidence{Opened: true, Closed: true})),
			want{ops.ResultFailed, ops.CauseInstallerNotStarted, ops.SideServer, ops.DiskUnchanged, ops.ProofInstallerConfigNeverTaken, ops.RetrySafe, ops.NextRetry}},
		{"proof 2 needs a readable window", failed(ReasonStepFailed, ops.CauseInstallerNotStarted, proofs(nil, nil)),
			want{ops.ResultFailed, ops.CauseInstallerNotStarted, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"config handed out is no proof", failed(ReasonStepFailed, ops.CauseInstallerNotStarted, proofs(nil, &ops.BootWindowEvidence{Opened: true, Closed: true, ConfigHandedOut: true})),
			want{ops.ResultFailed, ops.CauseInstallerNotStarted, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"proof 3: installer before the write", failed(ReasonStepFailed, "", proofs(installer("failed", osinstall.CodeImageTooLarge), &ops.BootWindowEvidence{Opened: true})),
			want{ops.ResultFailed, ops.CauseImageTooLarge, ops.SideCustomer, ops.DiskUnchanged, ops.ProofInstallerBeforeWrite, ops.RetryAfterFix, ops.NextChooseImage}},
		{"an after-write code", failed(ReasonStepFailed, "", proofs(installer("failed", osinstall.CodeWrite), &ops.BootWindowEvidence{Opened: true})),
			want{ops.ResultFailed, ops.CauseDiskWriteFailed, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"an unknown code", failed(ReasonStepFailed, "", proofs(installer("failed", "from-a-newer-installer"), &ops.BootWindowEvidence{Opened: true})),
			want{ops.ResultUnknown, ops.CauseUnknown, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"installer code internal", failed(ReasonStepFailed, "", proofs(installer("failed", osinstall.CodeInternal), nil)),
			want{ops.ResultUnknown, ops.CauseUnknown, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"written, also when unknown", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonDeadlineExceeded, site: &SiteResult{Reason: ReasonDeadlineExceeded},
			evidence: proofs(installer("written", ""), &ops.BootWindowEvidence{Opened: true})}),
			want{ops.ResultUnknown, ops.CauseTimedOut, ops.SideDatum, ops.DiskWritten, ops.ProofInstallerWritten, ops.RetryUnsafe, ops.NextReinstall}},
		{"virtual media after the mount", outcomeEnd{family: OutcomeInstall, admitted: true, phase: ops.PhaseFailed, reason: ReasonStepFailed,
			site: &SiteResult{Cause: ops.CauseInstallerNotStarted}, evidence: proofs(installer("", ""), &ops.BootWindowEvidence{Opened: true, Closed: true})},
			want{ops.ResultFailed, ops.CauseInstallerNotStarted, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"virtual media before the mount", outcomeEnd{family: OutcomeInstall, admitted: true, phase: ops.PhaseFailed, reason: ReasonStepFailed,
			site: &SiteResult{Cause: ops.CauseServerUnreachable}, evidence: proofs(nil, &ops.BootWindowEvidence{})},
			want{ops.ResultFailed, ops.CauseServerUnreachable, ops.SideServer, ops.DiskUnchanged, ops.ProofBootWindowNeverOpened, ops.RetrySafe, ops.NextResetBMC}},
		{"a new site process proves the window", failed(ReasonStepFailed, ops.CauseInterrupted, proofs(nil, &ops.BootWindowEvidence{Opened: true, Closed: true})),
			want{ops.ResultInterrupted, ops.CauseInterrupted, ops.SideSite, ops.DiskUnchanged, ops.ProofInstallerConfigNeverTaken, ops.RetrySafe, ops.NextRetry}},
		{"a new site process cannot read the window", failed(ReasonStepFailed, ops.CauseInterrupted, nil),
			want{ops.ResultInterrupted, ops.CauseInterrupted, ops.SideSite, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"older site: no cause and no window", failed(ReasonStepFailed, "", nil),
			want{ops.ResultUnknown, ops.CauseUnknown, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"an undeclared cause", failed(ReasonStepFailed, ops.CauseHardwareFailedTest, nil),
			want{ops.ResultUnknown, ops.CauseUnknown, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"busy at admission", outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: ReasonOperationInProgress},
			want{ops.ResultRefused, ops.CauseServerBusy, ops.SideDatum, ops.DiskNothingSent, ops.ProofNotAdmitted, ops.RetrySafe, ops.NextRetry}},
		{"busy at the site", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonWorkerRunning, site: &SiteResult{Reason: ReasonWorkerRunning, Unsent: true}}),
			want{ops.ResultFailed, ops.CauseServerBusy, ops.SideSite, ops.DiskUnchanged, ops.ProofBootWindowNeverOpened, ops.RetrySafe, ops.NextRetry}},
		{"customer stop after delivery", install(outcomeEnd{phase: ops.PhaseSucceeded, reason: ReasonStopped, site: &SiteResult{}, customer: true,
			stop: &ops.OperationStop{Reason: ops.StopRequested}}),
			want{ops.ResultStopped, ops.CauseStopped, ops.SideCustomer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"holder-changed stop from the customer's release", install(outcomeEnd{phase: ops.PhaseFailed, reason: ReasonStepFailed, site: &SiteResult{}, customer: true,
			stop: &ops.OperationStop{Reason: ops.StopHolderChanged}, evidence: proofs(nil, &ops.BootWindowEvidence{})}),
			want{ops.ResultStopped, ops.CauseStopped, ops.SideCustomer, ops.DiskUnchanged, ops.ProofBootWindowNeverOpened, ops.RetrySafe, ops.NextRetry}},
		{"staff stop", install(outcomeEnd{phase: ops.PhaseSucceeded, reason: ReasonStopped, site: &SiteResult{}, staffRequest: true,
			stop: &ops.OperationStop{Reason: ops.StopRequested}}),
			want{ops.ResultStopped, ops.CauseStopped, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"custody lost after admission", outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: ReasonHolderMismatch, admitted: true, lost: true},
			want{ops.ResultInterrupted, ops.CauseInterrupted, ops.SideSite, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetryUnsafe, ops.NextReinstall}},
		{"wipe success", outcomeEnd{family: OutcomeWipe, admitted: true, phase: ops.PhaseSucceeded, site: &SiteResult{}},
			want{result: ops.ResultSucceeded, effect: ops.DiskWritten, proof: ops.ProofErased, next: ops.NextNone}},
		{"wipe before erase", outcomeEnd{family: OutcomeWipe, admitted: true, networkBoot: true, phase: ops.PhaseFailed, reason: ReasonStepFailed, site: &SiteResult{},
			evidence: evidence(t, ops.WipeEvidence{Installer: installer("failed", osinstall.CodeWipeDiskAbsent), Window: &ops.BootWindowEvidence{Opened: true}})},
			want{ops.ResultFailed, ops.CauseDriveNotErasable, ops.SideServer, ops.DiskUnchanged, ops.ProofInstallerBeforeWrite, ops.RetryAfterFix, ops.NextFixServer}},
		{"wipe of a server that stopped answering, nothing booted", outcomeEnd{family: OutcomeWipe, admitted: true, networkBoot: true, phase: ops.PhaseFailed, reason: ReasonStepFailed,
			site: &SiteResult{Cause: ops.CauseServerUnreachable}, evidence: evidence(t, ops.DiskWipeEvidence{Window: &ops.BootWindowEvidence{Opened: true, Closed: true}})},
			want{ops.ResultFailed, ops.CauseServerUnreachable, ops.SideServer, ops.DiskUnchanged, ops.ProofInstallerConfigNeverTaken, ops.RetrySafe, ops.NextResetBMC}},
		{"wipe of a server that stopped answering, no proof", outcomeEnd{family: OutcomeWipe, admitted: true, networkBoot: true, phase: ops.PhaseFailed, reason: ReasonStepFailed,
			site: &SiteResult{Cause: ops.CauseServerUnreachable}},
			want{ops.ResultFailed, ops.CauseServerUnreachable, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetrySafe, ops.NextResetBMC}},
		{"wipe after erase", outcomeEnd{family: OutcomeWipe, admitted: true, networkBoot: true, phase: ops.PhaseFailed, reason: ReasonStepFailed, site: &SiteResult{},
			evidence: evidence(t, ops.WipeEvidence{Installer: installer("failed", osinstall.CodeEraseFailed), Window: &ops.BootWindowEvidence{Opened: true}})},
			want{ops.ResultFailed, ops.CauseEraseFailed, ops.SideServer, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetrySafe, ops.NextWipe}},
		{"wipe evidence not proven", outcomeEnd{family: OutcomeWipe, admitted: true, phase: ops.PhaseFailed, reason: ReasonInvalidEvidence, site: &SiteResult{Phase: ops.PhaseSucceeded}},
			want{ops.ResultUnknown, ops.CauseEraseNotProven, ops.SideDatum, ops.DiskMayHaveChanged, ops.ProofNone, ops.RetrySafe, ops.NextWipe}},
		{"burn-in failed verdict", outcomeEnd{family: OutcomeBurnIn, admitted: true, phase: ops.PhaseSucceeded, site: &SiteResult{},
			evidence: evidence(t, ops.CommissioningEvidence{Result: ops.CommissioningFailed})},
			want{result: ops.ResultFailed, cause: ops.CauseHardwareFailedTest, side: ops.SideServer, safety: ops.RetryAfterFix, next: ops.NextFixServer}},
		{"burn-in passed", outcomeEnd{family: OutcomeBurnIn, admitted: true, phase: ops.PhaseSucceeded, site: &SiteResult{},
			evidence: evidence(t, ops.CommissioningEvidence{Result: ops.CommissioningPassed})},
			want{result: ops.ResultSucceeded, next: ops.NextNone}},
		{"BMC reset not needed", outcomeEnd{family: OutcomeBMCReset, admitted: true, phase: ops.PhaseFailed, reason: "BMCAnswered", site: &SiteResult{}},
			want{result: ops.ResultFailed, cause: ops.CauseResetNotNeeded, side: ops.SideServer, safety: ops.RetryAfterFix, next: ops.NextNone}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			outcome, _ := decideOutcome(test.end)
			got := want{result: outcome.Result, effect: outcome.DiskEffect, proof: outcome.DiskProof, next: outcome.Next}
			if outcome.Cause != nil {
				got.cause, got.side = outcome.Cause.Reason, outcome.Cause.Side
			}
			if outcome.Retry != nil {
				got.safety = outcome.Retry.Safety
			}
			if got != test.want {
				t.Fatalf("outcome = %+v, want %+v", got, test.want)
			}
			switch {
			case outcome.Result == ops.ResultSucceeded && (outcome.Cause != nil || outcome.Retry != nil || outcome.NextMessage != ""):
				t.Fatalf("a success carries a cause, retry or next message: %+v", outcome)
			case outcome.Result != ops.ResultSucceeded && (outcome.Cause.Message == "" || outcome.NextMessage == ""):
				t.Fatalf("a failure lacks its staff words or next message: %+v", outcome)
			case outcome.Retry != nil && outcome.Retry.Safety != ops.RetrySafe && outcome.Retry.Reason == "":
				t.Fatalf("retry %s carries no reason", outcome.Retry.Safety)
			}
		})
	}
}

func TestOutcomeNotes(t *testing.T) {
	_, notes := decideOutcome(outcomeEnd{family: OutcomeInstall, admitted: true, networkBoot: true, phase: ops.PhaseFailed, reason: ReasonStepFailed,
		site: &SiteResult{Cause: "SomethingNew"}})
	if len(notes) != 1 || notes[0].what != "cause" {
		t.Fatalf("an undeclared cause gives one note, got %+v", notes)
	}
	_, notes = decideOutcome(outcomeEnd{family: OutcomeInstall, admitted: true, networkBoot: true, phase: ops.PhaseFailed, reason: ReasonStepFailed,
		site: &SiteResult{Cause: ops.CauseInstallerNotStarted}})
	if len(notes) != 1 || notes[0].what != "disk effect" {
		t.Fatalf("a cause claiming no write without its proof gives one note, got %+v", notes)
	}
}

func TestNextMessages(t *testing.T) {
	cases := []struct {
		end  outcomeEnd
		want string
	}{
		{outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: ReasonSharedPublicKey}, "Approve the BMC key"},
		{outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: "BootAddressClaimMismatch"}, "Free a boot address in the site's boot pool"},
		{outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: ReasonDeviceIdentityMismatch}, "Check the server's record and cabling"},
		{outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: "ImageIncompatible"}, "Customer chooses another image"},
		{outcomeEnd{family: OutcomeInstall, phase: ops.PhaseFailed, reason: "BootstrapInvalid"}, "Customer fixes the SSH keys"},
		{outcomeEnd{family: OutcomeInstall, admitted: true, phase: ops.PhaseFailed, reason: ReasonDeadlineExceeded, customer: true}, "Customer reinstalls, or the release wipes the server"},
		{outcomeEnd{family: OutcomeWipe, admitted: true, phase: ops.PhaseFailed, reason: ReasonDeadlineExceeded}, "Wipe the server"},
		{outcomeEnd{family: OutcomeWipe, admitted: true, phase: ops.PhaseFailed, reason: "BMCUnavailable", site: &SiteResult{Unsent: true}}, "Reset the BMC"},
	}
	for _, test := range cases {
		outcome, _ := decideOutcome(test.end)
		if outcome.NextMessage != test.want {
			t.Errorf("%s: next message %q, want %q", test.end.reason, outcome.NextMessage, test.want)
		}
	}
}

// TestALostOperationSaysToWait gives the next step of an operation refused after
// its custody was lost: to wait until its deadline, and then the next words, if
// there are any. The cause is never given as a step.
func TestALostOperationSaysToWait(t *testing.T) {
	now := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)
	deadline := metav1.NewTime(now.Add(2 * time.Hour))
	status := ops.OperationStatus{Phase: ops.PhaseAdmitted, AdmittedAt: &metav1.Time{Time: now}, Deadline: &deadline}
	const wait = "Wait until 2000-01-02T02:00:00Z"
	for _, c := range []struct {
		family    OutcomeFamily
		operation ops.Operation
		want      string
	}{
		{OutcomeBMCReset, &ops.DeviceBMCReset{Status: status}, wait},
		{OutcomeBurnIn, &ops.DeviceCommissioning{Status: status}, wait},
		{OutcomeWipe, &ops.DeviceWipe{Status: status}, wait + ", then wipe the server"},
	} {
		t.Run(string(c.family), func(t *testing.T) {
			outcome := lostOutcome(&Kind{Outcome: c.family}, c.operation, ops.PhaseFailed, ReasonDeviceIdentityMismatch, now)
			if outcome.NextMessage != c.want || outcome.Retry.Safety == ops.RetrySafe {
				t.Errorf("next = %q with retry %+v, want %q and no safe retry", outcome.NextMessage, outcome.Retry, c.want)
			}
		})
	}
}

func TestAFinalPowerTheSchemaRefusesIsDropped(t *testing.T) {
	at := metav1.NewTime(time.Unix(1700000000, 0))
	for name, power := range map[string]*ops.PowerObservation{
		"no state":     {ObservedAt: at},
		"a long state": {State: ops.ObservedPowerState(strings.Repeat("O", 33)), ObservedAt: at},
		"no time":      {State: ops.PowerStateOn},
	} {
		if got := (&SiteResult{FinalPower: power}).finalPower(); got != nil {
			t.Errorf("%s: kept %+v", name, got)
		}
	}
	if got := (&SiteResult{FinalPower: &ops.PowerObservation{State: ops.PowerStateOff, ObservedAt: at}}).finalPower(); got == nil || got.State != ops.PowerStateOff {
		t.Fatalf("a valid reading = %+v", got)
	}
	if (*SiteResult)(nil).finalPower() != nil {
		t.Fatal("no report kept a reading")
	}
}

// TestAnEndedStatusWithAnOutcomeIsFinal: a later custody result never
// rewrites it, even with the same phase and another reason.
func TestAnEndedStatusWithAnOutcomeIsFinal(t *testing.T) {
	ended := &ops.OperationStatus{Phase: ops.PhaseFailed, Outcome: &ops.Outcome{Result: ops.ResultInterrupted}}
	if !finalStatus(ended, ops.PhaseFailed) || !finalStatus(&ops.OperationStatus{Phase: ops.PhaseFailed}, ops.PhaseSucceeded) {
		t.Fatal("an ended status was rewritable")
	}
	if finalStatus(&ops.OperationStatus{Phase: ops.PhaseFailed}, ops.PhaseFailed) || finalStatus(&ops.OperationStatus{Phase: ops.PhaseAdmitted}, ops.PhaseFailed) {
		t.Fatal("a status the result completes was final")
	}
}

// A failed wipe's evidence with only its boot window is taken, so the outcome
// can say the disks are unchanged.
func TestAFailedDiskWipesWindowIsEvidence(t *testing.T) {
	wipe := &ops.DeviceDiskWipe{}
	wipe.Spec.Creator = ops.Creator{Username: "alice@example.com"}
	raw := evidence(t, ops.DiskWipeEvidence{Requester: wipe.Spec.Creator, Window: &ops.BootWindowEvidence{Opened: true, Closed: true}})
	if _, err := DeviceDiskWipeKind().Evidence(wipe, raw); err != nil {
		t.Fatal(err)
	}
}
