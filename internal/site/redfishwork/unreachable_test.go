package redfishwork

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// unreachableRun is one kind's operation on a server found on, whose BMC
// stops answering for its System.
type unreachableRun struct {
	bmc      *installLab
	endpoint *fakeEndpoint
	store    func() *site.Store
	work     *site.Assignment
	window   string
	enroll   string
	family   custody.OutcomeFamily
	run      func() custody.SiteResult
}

func unreachableKinds() map[string]func(*testing.T) unreachableRun {
	return map[string]func(*testing.T) unreachableRun{
		"release wipe": func(t *testing.T) unreachableRun {
			r := newReleaseTest(t)
			r.worker.OffObserve = 20 * time.Millisecond
			return unreachableRun{r.bmc, r.endpoint, func() *site.Store { return r.runner.Store }, &r.work, releaseFlow.window, releaseFlow.enrollRecord, custody.OutcomeWipe, func() custody.SiteResult { return r.finish(t) }}
		},
		"disk wipe": func(t *testing.T) unreachableRun {
			r := newWipeTest(t)
			r.worker.OffObserve = 20 * time.Millisecond
			return unreachableRun{r.bmc, r.endpoint, func() *site.Store { return r.runner.Store }, &r.work, wipeFlow.window, wipeFlow.enrollRecord, custody.OutcomeWipe, func() custody.SiteResult { result, _ := r.run(t); return result }}
		},
		"burn-in": func(t *testing.T) unreachableRun {
			r := newBurnInTest(t)
			r.worker.OffObserve = 20 * time.Millisecond
			return unreachableRun{r.bmc, r.endpoint, func() *site.Store { return r.runner.Store }, &r.work, burnInFlow.window, burnInFlow.enrollRecord, custody.OutcomeBurnIn, func() custody.SiteResult { result, _ := r.run(t); return result }}
		},
		"install": func(t *testing.T) unreachableRun {
			r := newInstallRun(t)
			return unreachableRun{r.bmc, r.endpoint, func() *site.Store { return r.runner.Store }, &r.work, stepInstallWindow, installFlow.enrollRecord, custody.OutcomeInstall, func() custody.SiteResult { result, _ := r.run(t); return result }}
		},
	}
}

func (r unreachableRun) journaled(step string) bool {
	journal, _ := r.store().Journal(r.work.Device)
	return slices.ContainsFunc(journal, func(entry site.Entry) bool { return entry.Step == step && entry.State == site.StepDone })
}

// rootLooked reports that the run found the boot root enrolled, the last it
// does before it reads the power to turn the server off.
func rootLooked(store *site.Store, work site.Assignment, record string) bool {
	var outcome enrollOutcome
	found, err := store.GetRecord(work.Device, record, work.Key(), &outcome)
	return err == nil && found
}

// A run whose BMC stops answering for its System names that as the cause. An
// install or a wipe also carries the proof that no installer ran, but only
// while the endpoint shows that the configuration was never handed out.
func TestARunWhoseServerStopsAnsweringSaysSo(t *testing.T) {
	for kind, start := range unreachableKinds() {
		for name, tc := range map[string]struct {
			taken, older, enrolled bool
		}{
			"nothing booted":                 {},
			"at the power off":               {enrolled: true},
			"the configuration was taken":    {taken: true},
			"an endpoint that does not tell": {older: true},
		} {
			t.Run(kind+", "+name, func(t *testing.T) {
				r := start(t)
				r.bmc.lab.mu.Lock()
				r.bmc.lab.power = "On"
				r.bmc.lab.mu.Unlock()
				r.endpoint.olderStatus = tc.older
				failed := failSystemReads(r.bmc.lab, http.StatusServiceUnavailable, func() bool {
					if !r.journaled(r.window) || tc.enrolled && !rootLooked(r.store(), *r.work, r.enroll) {
						return false
					}
					if tc.taken {
						r.endpoint.change(httpsboot.WindowKey(r.work.Key()), func(s *httpsboot.WindowStatus) { s.Served.Config = true })
					}
					return true
				})
				result := r.run()
				cause := result.Cause
				if cause == "" {
					cause = custody.CauseForReason(r.family, result.Reason)
				}
				if tc.enrolled && !strings.Contains(result.Message, "the power state could not be read") {
					t.Fatalf("result %+v", result)
				}
				if failed() == 0 || result.Phase != ops.PhaseFailed || cause != ops.CauseServerUnreachable {
					t.Fatalf("%d reads failed, result %+v", failed(), result)
				}
				if patches, resets := labRequests(r.bmc); len(patches) != 0 || slices.Contains(resets, "On") {
					t.Fatalf("%d patches, resets %v", len(patches), resets)
				}
				var proofs struct {
					Window *ops.BootWindowEvidence `json:"window"`
				}
				if len(result.Evidence) != 0 && json.Unmarshal(result.Evidence, &proofs) != nil {
					t.Fatalf("evidence %s", result.Evidence)
				}
				proven := proofs.Window != nil && (!proofs.Window.Opened || proofs.Window.Closed && !proofs.Window.ConfigHandedOut)
				if want := kind != "burn-in" && !tc.taken && !tc.older; proven != want {
					t.Fatalf("evidence %s, want a proof: %v", result.Evidence, want)
				}
			})
		}
	}
}

// dropWrite has the BMC take the first write whose body holds what, give no
// reply to it, and then stop answering for its System.
func dropWrite(l *installLab, what string) (dropped *atomic.Bool) {
	dropped = &atomic.Bool{}
	next := l.lab.server.Config.Handler
	l.lab.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch || r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(what)) && !dropped.Load() {
				next.ServeHTTP(httptest.NewRecorder(), r)
				dropped.Store(true)
				panic(http.ErrAbortHandler)
			}
		}
		next.ServeHTTP(w, r)
	})
	failSystemReads(l.lab, http.StatusServiceUnavailable, dropped.Load)
	return dropped
}

// A boot override, a power on or a restart that gets no reply may have taken
// effect. The BMC that does not answer is still named, since that ended the
// run and staff act on it, and the message says that what was sent is not
// known to have worked. Nothing claims that it was not sent.
func TestAWriteWithoutAReplyIsNotClaimedEitherWay(t *testing.T) {
	kinds := unreachableKinds()
	kinds["install armed on"] = func(t *testing.T) unreachableRun {
		r := newArmOnInstall(t)
		return unreachableRun{r.bmc, r.endpoint, func() *site.Store { return r.runner.Store }, &r.work, stepInstallWindow, installFlow.enrollRecord, custody.OutcomeInstall, func() custody.SiteResult { result, _ := r.run(t); return result }}
	}
	for kind, start := range kinds {
		for name, tc := range map[string]struct{ what, says string }{
			"the boot override": {`"Once"`, "the HTTP boot arm was sent and its outcome is unknown"},
			"the power on":      {`"ResetType":"On"`, "the power on was sent and was not observed"},
			"the restart":       {`"ResetType":"ForceRestart"`, "into the armed HTTP boot was sent and was not shown taken"},
		} {
			if armedOn := kind == "install armed on"; armedOn && name == "the power on" || !armedOn && name == "the restart" {
				continue
			}
			t.Run(kind+", "+name, func(t *testing.T) {
				r := start(t)
				dropped := dropWrite(r.bmc, tc.what)
				result := r.run()
				if !dropped.Load() || result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonStepFailed || result.Cause != ops.CauseServerUnreachable || result.Unsent || !strings.Contains(result.Message, tc.says) {
					t.Fatalf("dropped %v, result %+v", dropped.Load(), result)
				}
			})
		}
	}
}

// A manager from before the field refuses evidence that carries it, so the
// site leaves a disk wipe's proof out.
func TestADiskWipeKeepsItsProofFromAnEarlierManager(t *testing.T) {
	r := newWipeTest(t)
	r.worker.OffObserve = 20 * time.Millisecond
	delete(r.work.Snapshot.Extra, custody.SnapshotWipeWindow)
	r.bmc.lab.power = "On"
	failSystemReads(r.bmc.lab, http.StatusServiceUnavailable, func() bool {
		return rootLooked(r.runner.Store, r.work, wipeFlow.enrollRecord)
	})
	if result, _ := r.run(t); result.Cause != ops.CauseServerUnreachable || strings.Contains(string(result.Evidence), "window") {
		t.Fatalf("result %+v, evidence %s", result, result.Evidence)
	}
}

// A failed release wipe claims that no installer ran only from its own
// window, shown closed with nothing taken from it, and never once this process
// began an erase through the BMC.
func TestAWipeClaimsNoChangeOnlyFromProof(t *testing.T) {
	taken, untaken := true, false
	for name, tc := range map[string]struct {
		change func(*httpsboot.WindowStatus)
		run    releaseRun
		// journal is a step the run began.
		journal string
		err     error
		away    bool
		want    bool
	}{
		"closed and untaken":          {want: true},
		"still open":                  {change: func(s *httpsboot.WindowStatus) { s.Closed = false }},
		"the configuration was taken": {change: func(s *httpsboot.WindowStatus) { s.ConfigTaken = &taken }},
		"the configuration was served": {change: func(s *httpsboot.WindowStatus) {
			s.Served.Config = true
		}},
		"the installer reported":         {change: func(s *httpsboot.WindowStatus) { s.Installer.State = "running" }},
		"an erase reported":              {change: func(s *httpsboot.WindowStatus) { s.Erase = &httpsboot.EraseStatus{State: "running"} }},
		"another fence's window":         {change: func(s *httpsboot.WindowStatus) { s.Fence++ }},
		"another window was there":       {run: releaseRun{foreign: true}},
		"no such window":                 {away: true},
		"this process began a BMC erase": {journal: stepBMCErasePrefix + "disk-0"},
		"the failure has evidence":       {err: &site.FailedWith{Err: errors.New("synthetic"), Evidence: ops.WipeEvidence{}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			key := httpsboot.WindowKey(r.work.Key())
			var got error
			r.runner.Kinds["DeviceWipe"] = workProbe{r.worker, func(ctx context.Context, work *site.Work) {
				plan, refusal := r.worker.plan(work.Assignment)
				if refusal != nil {
					t.Error(refusal)
					return
				}
				plan.bmc = []ops.PlannedDrive{{ManifestDrive: ops.ManifestDrive{Name: "disk-0"}}}
				for _, step := range []string{releaseFlow.window, tc.journal} {
					if step == "" {
						continue
					}
					if err := work.Step(ctx, site.Step{Name: step, Send: func(context.Context) error { return nil }}); err != nil {
						t.Error(err)
					}
				}
				if !tc.away {
					status := &httpsboot.WindowStatus{Operation: work.Key(), Fence: work.Fence, Closed: true, ConfigTaken: &untaken}
					if tc.change != nil {
						tc.change(status)
					}
					r.endpoint.mu.Lock()
					r.endpoint.windows[key] = status
					r.endpoint.mu.Unlock()
				}
				err := tc.err
				if err == nil {
					err = errors.New("synthetic")
				}
				got = r.worker.withProof(ctx, work, r.worker.core(), plan, tc.run, err)
			}}
			if _, err := r.runner.Run(t.Context(), r.work); err != nil {
				t.Fatal(err)
			}
			var failed *site.FailedWith
			evidence := ops.WipeEvidence{}
			if errors.As(got, &failed) {
				evidence, _ = failed.Evidence.(ops.WipeEvidence)
			}
			if proven := evidence.Window != nil; got == nil || proven != tc.want || proven && (!evidence.Window.Opened || !evidence.Window.Closed || evidence.Window.ConfigHandedOut) {
				t.Fatalf("error %v, evidence %+v, want a proof: %v", got, evidence, tc.want)
			}
		})
	}
}

// A process that took over an operation whose journal is lost cannot tell
// what ran, also when the BMC does not answer. It names that, and not the BMC.
func TestALostJournalIsNotBlamedOnTheServer(t *testing.T) {
	r := newReleaseTest(t)
	lost := false
	failSystemReads(r.bmc.lab, http.StatusServiceUnavailable, func() bool { return lost })
	var got error
	r.runner.Kinds["DeviceWipe"] = workProbe{r.worker, func(ctx context.Context, work *site.Work) {
		lost = true
		got = began(ctx, work, "wipe")
	}}
	if _, err := r.runner.Run(t.Context(), r.work); err != nil {
		t.Fatal(err)
	}
	var cause *site.Cause
	if !redfish.Unanswered(got) || !errors.As(got, &cause) || cause.Outcome != ops.CauseUnknown {
		t.Fatalf("error %v, want an unknown cause", got)
	}
}

// A wipe names a silent BMC as its cause before it sends a BMC erase and
// after each has ended. In between, the cause is unknown.
func TestAWipeNamesASilentBMCOnlyWithNoErasePending(t *testing.T) {
	// The BMC drops the connection and answers nothing.
	drop := func() { panic(http.ErrAbortHandler) }
	for name, tc := range map[string]struct {
		edit  func(*raidLab)
		posts int
		want  ops.CauseReason
	}{
		"the drives' list gets no reply": {func(l *raidLab) { l.lists = func() bool { drop(); return false } }, 0, ops.CauseServerUnreachable},
		"the first request gets no reply": {func(l *raidLab) {
			l.answer = func(int, string) (int, http.Header, string) { drop(); return 0, nil, "" }
		}, 1, ops.CauseUnknown},
		"the second request gets no reply": {func(l *raidLab) {
			answer := l.answer
			l.answer = func(n int, drive string) (int, http.Header, string) {
				if n == 1 {
					drop()
				}
				return answer(n, drive)
			}
		}, 2, ops.CauseUnknown},
		"the task gets no reply": {func(l *raidLab) {
			l.task = func(string, int) (int, string) { drop(); return 0, "" }
		}, 1, ops.CauseUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			r.worker.BMCEraseWait, r.worker.BMCListWait = time.Second, 50*time.Millisecond
			tc.edit(raid)
			result := r.finish(t)
			cause := result.Cause
			if cause == "" {
				cause = custody.CauseForReason(custody.OutcomeWipe, result.Reason)
			}
			if posts, _ := raid.sent(); result.Phase != ops.PhaseFailed || cause != tc.want || len(posts) != tc.posts {
				t.Fatalf("result %+v after %d posts, want cause %s after %d", result, len(posts), tc.want, tc.posts)
			}
		})
	}
}

// Whatever fails a wipe while one of its BMC erases is not shown ended, a BMC
// that does not answer is not named. A process that lost the journal cannot
// show them ended.
func TestNoSilentBMCIsNamedWhileAnEraseIsPending(t *testing.T) {
	silent := &site.Cause{Message: "synthetic", Err: redfish.ErrNoReply}
	for name, tc := range map[string]struct {
		steps   []string
		adopted bool
		err     error
		want    ops.CauseReason
	}{
		"nothing sent":         {nil, false, silent, ""},
		"one begun":            {[]string{stepBMCErasePrefix + "disk-0"}, false, silent, ops.CauseUnknown},
		"one begun and ended":  {[]string{stepBMCErasePrefix + "disk-0", stepBMCDonePrefix + "disk-0"}, false, silent, ""},
		"the journal was lost": {nil, true, silent, ops.CauseUnknown},
		"all ended":            {[]string{stepReleaseBMCErased}, true, silent, ""},
		"a named cause":        {nil, true, &site.Cause{Outcome: ops.CauseEraseFailed, Err: redfish.ErrNoReply}, ops.CauseEraseFailed},
		"another failure":      {nil, true, &site.Cause{Message: "synthetic"}, ""},
		"with evidence":        {nil, true, &site.FailedWith{Err: silent, Evidence: ops.WipeEvidence{PolicyDigest: "kept"}}, ops.CauseUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			var got error
			r.runner.Kinds["DeviceWipe"] = workProbe{r.worker, func(ctx context.Context, work *site.Work) {
				for _, step := range tc.steps {
					if err := work.Step(ctx, site.Step{Name: step, Send: func(context.Context) error { return nil }}); err != nil {
						t.Error(err)
					}
				}
				got = unknownErase(work, releasePlan{bmc: []ops.PlannedDrive{{ManifestDrive: ops.ManifestDrive{Name: "disk-0"}}}}, tc.adopted, tc.err)
			}}
			if _, err := r.runner.Run(t.Context(), r.work); err != nil {
				t.Fatal(err)
			}
			if got == nil || namedCause(got) != tc.want || got.Error() == "" {
				t.Fatalf("error %v names %q, want %q", got, namedCause(got), tc.want)
			}
			var before, after *site.FailedWith
			if errors.As(tc.err, &before) && (!errors.As(got, &after) || after.Evidence.(ops.WipeEvidence).PolicyDigest != "kept") {
				t.Fatal("the evidence was lost")
			}
		})
	}
}

// A manager from before the site sent a failed release wipe's window does not
// say that it reads one, and gets none.
func TestAReleaseWipeKeepsItsProofFromAnEarlierManager(t *testing.T) {
	r := newReleaseTest(t)
	r.worker.OffObserve = 20 * time.Millisecond
	delete(r.work.Snapshot.Extra, custody.SnapshotWipeWindow)
	r.bmc.lab.power = "On"
	failSystemReads(r.bmc.lab, http.StatusServiceUnavailable, func() bool { return rootLooked(r.runner.Store, r.work, releaseFlow.enrollRecord) })
	if result := r.finish(t); result.Cause != ops.CauseServerUnreachable || len(result.Evidence) != 0 && string(result.Evidence) != "null" {
		t.Fatalf("result %+v, evidence %s", result, result.Evidence)
	}
}
