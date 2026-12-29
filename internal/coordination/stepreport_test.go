package coordination

import (
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// TestTheHandoffNumbersStepReports checks the step report the cell writes:
// a changed report takes the number after the handoff's last, an unchanged
// one keeps its number, a write with no report keeps the last number, a new
// site process numbers after it, and a held result ends the reports.
func TestTheHandoffNumbersStepReports(t *testing.T) {
	store := site.NewStore(nil)
	results := site.NewResults(store)
	r := &SiteReconciler{Cell: "cell-example-a", Runner: &site.Runner{Store: store, Results: results}}
	assignment := site.Assignment{Device: "default/server-example-1", Operation: ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-example"}, Fence: 7}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handoff := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Name: AssignmentName(assignment), CreationTimestamp: metav1.NewTime(created)}}
	digest := "digest-example"
	// write is one status write: the observation the cell would publish,
	// stored on the handoff as the API server would.
	write := func() *Observation {
		observation := &Observation{Cell: r.Cell, AssignmentDigest: digest}
		r.stepReport(handoff, assignment, observation)
		handoff.Status.Observation = observation
		return observation
	}
	started := created.Add(time.Minute)
	if got := write(); got.StepReport != nil || got.StepSequence != 0 {
		t.Fatalf("with no report: %+v", got)
	}
	results.PutActivity(assignment.Device, assignment.Operation, assignment.Fence, site.Activity{Step: ops.StepPoweringOff, StepStartedAt: started, ReportedAt: started})
	first := write()
	if first.StepReport == nil || first.StepReport.Sequence != 1 || first.StepSequence != 1 || !first.StepReport.Series.Equal(created) || first.StepReport.Device != "server-example-1" {
		t.Fatalf("first = %+v", first.StepReport)
	}
	if again := write(); again.StepReport.Sequence != 1 || again.StepSequence != 1 {
		t.Fatalf("an unchanged report took number %d", again.StepReport.Sequence)
	}
	results.PutActivity(assignment.Device, assignment.Operation, assignment.Fence, site.Activity{Step: ops.StepErasing, StepStartedAt: started.Add(time.Hour), ReportedAt: started.Add(time.Hour)})
	if second := write(); second.StepReport.Sequence != 2 || second.StepReport.Step != ops.StepErasing {
		t.Fatalf("second = %+v", second.StepReport)
	}
	// A new site process holds no report: it keeps the last number, and
	// numbers its own after it.
	restarted := site.NewStore(nil)
	r.Runner = &site.Runner{Store: restarted, Results: site.NewResults(restarted)}
	if kept := write(); kept.StepReport != nil || kept.StepSequence != 2 {
		t.Fatalf("after a restart: %+v", kept)
	}
	r.Runner.Results.PutActivity(assignment.Device, assignment.Operation, assignment.Fence, site.Activity{Step: ops.StepResuming, StepStartedAt: started.Add(2 * time.Hour), ReportedAt: started.Add(2 * time.Hour)})
	if resumed := write(); resumed.StepReport.Sequence != 3 || resumed.StepReport.Step != ops.StepResuming {
		t.Fatalf("resumed = %+v", resumed.StepReport)
	}
	// A handoff for another assignment's digest, or another cell's, carries
	// no number forward.
	digest = "digest-other"
	if other := write(); other.StepReport.Sequence != 1 {
		t.Fatalf("another assignment's report = %+v", other.StepReport)
	}
	// Once the site holds a result, it writes no report and keeps the number.
	observation := &Observation{Cell: r.Cell, AssignmentDigest: digest, Result: &custody.SiteResult{Device: "server-example-1", Operation: assignment.Operation, Fence: 7, Phase: ops.PhaseSucceeded}}
	r.stepReport(handoff, assignment, observation)
	if observation.StepReport != nil || observation.StepSequence != 1 {
		t.Fatalf("with a result: %+v", observation)
	}
}

// TestTheHubReadsOnlyThisAssignmentsStepReport checks the step reports the
// coordinator reads from the hub: only for exactly the assignment the
// handoff carries, numbered, and only while the site holds no result.
func TestTheHubReadsOnlyThisAssignmentsStepReport(t *testing.T) {
	cases := map[string]func(*HubStatus){
		"another fence":    func(s *HubStatus) { s.Reflected[0].Observation.StepReport.Fence++ },
		"another op":       func(s *HubStatus) { s.Reflected[0].Observation.StepReport.Operation.Name = "other" },
		"another device":   func(s *HubStatus) { s.Reflected[0].Observation.StepReport.Device = "server-example-002" },
		"other inputs":     func(s *HubStatus) { s.Reflected[0].Observation.AssignmentDigest = keyDigest },
		"no number":        func(s *HubStatus) { s.Reflected[0].Observation.StepReport.Sequence = 0 },
		"past the last":    func(s *HubStatus) { s.Reflected[0].Observation.StepSequence = 0 },
		"no series":        func(s *HubStatus) { s.Reflected[0].Observation.StepReport.Series = time.Time{} },
		"another cell":     func(s *HubStatus) { s.Reflected[0].Observation.Cell = "cell-example-b" },
		"a result is held": func(s *HubStatus) { s.Reflected[0].Observation.Result = &custody.SiteResult{Phase: ops.PhaseSucceeded} },
		"no report":        func(s *HubStatus) { s.Reflected[0].Observation.StepReport = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			assignment := f.wipe(2, "00000000-0000-4000-8000-000000000202")
			data, _ := json.Marshal(assignment)
			spec := Spec{Cell: cellName, Device: device, AssignmentJSON: string(data)}
			now := time.Now().UTC().Truncate(time.Second)
			report := custody.SiteActivity{Device: "server-example-001", Operation: assignment.Operation, Fence: 2, Step: ops.StepErasing, StepStartedAt: now, ReportedAt: now, Series: now, Sequence: 4}
			status := HubStatus{Reflected: []Reflected{{ClusterName: cellName, Observation: Observation{Cell: cellName, AssignmentDigest: Digest(spec.AssignmentJSON), ObservedAt: now, StepReport: &report, StepSequence: 4}}}}
			read := func() []custody.SiteActivity {
				f.reflect(t, assignment, spec, status)
				_, reports, err := f.hub.Reports(f.ctx)
				if err != nil {
					t.Fatal(err)
				}
				return reports
			}
			if got := read(); len(got) != 1 || got[0].Sequence != 4 || got[0].Step != ops.StepErasing {
				t.Fatalf("a valid report was rejected: %+v", got)
			}
			copied := *status.Reflected[0].Observation.StepReport
			status.Reflected[0].Observation.StepReport = &copied
			mutate(&status)
			if got := read(); len(got) != 0 {
				t.Fatalf("accepted %+v", got)
			}
		})
	}
}

// TestTheResultCarriesTheFinalStepList checks the step list a held result
// carries: every step the site began, in the write that carries the result,
// kept by a site process that restarted since, and read by the coordinator
// beside the result and never inside it.
func TestTheResultCarriesTheFinalStepList(t *testing.T) {
	store := site.NewStore(nil)
	results := site.NewResults(store)
	r := &SiteReconciler{Cell: "cell-example-a", Runner: &site.Runner{Store: store, Results: results}}
	assignment := site.Assignment{Device: "default/server-example-1", Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: "install-example"}, Fence: 7}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handoff := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Name: AssignmentName(assignment), CreationTimestamp: metav1.NewTime(created)}}
	steps := []custody.SiteStep{{Step: ops.StepPoweringOff, StartedAt: created.Add(time.Minute)}, {Step: ops.StepUndoing, StartedAt: created.Add(2 * time.Minute)}}
	results.PutActivity(assignment.Device, assignment.Operation, assignment.Fence, site.Activity{Step: ops.StepUndoing, StepStartedAt: steps[1].StartedAt, ReportedAt: steps[1].StartedAt, Steps: steps})
	result := &custody.SiteResult{Device: "server-example-1", Operation: assignment.Operation, Fence: 7, Phase: ops.PhaseFailed}
	observation := &Observation{Cell: r.Cell, AssignmentDigest: "digest-example", Result: result}
	r.stepReport(handoff, assignment, observation)
	if observation.StepReport != nil || observation.FinalSteps == nil || !site.SameSteps(observation.FinalSteps.Steps, steps) || observation.FinalSteps.Device != "server-example-1" {
		t.Fatalf("with a result: report %+v, final %+v", observation.StepReport, observation.FinalSteps)
	}
	handoff.Status.Observation = observation
	// A restarted process holds no list and keeps the one the handoff has.
	restarted := site.NewStore(nil)
	r.Runner = &site.Runner{Store: restarted, Results: site.NewResults(restarted)}
	again := &Observation{Cell: r.Cell, AssignmentDigest: "digest-example", Result: result}
	r.stepReport(handoff, assignment, again)
	if again.FinalSteps == nil || !site.SameSteps(again.FinalSteps.Steps, steps) {
		t.Fatalf("after a restart: %+v", again.FinalSteps)
	}
	if copied := again.deepCopy(); &copied.FinalSteps.Steps[0] == &again.FinalSteps.Steps[0] {
		t.Fatal("a copy shares the final step list")
	}
}

// TestTheHubReadsTheFinalStepListBesideItsResult checks that the hub hands
// the coordinator a final list only with the result of exactly the
// assignment it is for.
func TestTheHubReadsTheFinalStepListBesideItsResult(t *testing.T) {
	for name, mutate := range map[string]func(*custody.SiteSteps){
		"the assignment's": func(*custody.SiteSteps) {},
		"another fence":    func(s *custody.SiteSteps) { s.Fence++ },
		"another device":   func(s *custody.SiteSteps) { s.Device = "server-example-002" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			assignment := f.wipe(2, "00000000-0000-4000-8000-000000000203")
			data, _ := json.Marshal(assignment)
			spec := Spec{Cell: cellName, Device: device, AssignmentJSON: string(data)}
			now := time.Now().UTC().Truncate(time.Second)
			final := custody.SiteSteps{Device: "server-example-001", Operation: assignment.Operation, Fence: 2, Steps: []custody.SiteStep{{Step: ops.StepErasing, StartedAt: now}}}
			mutate(&final)
			result := custody.SiteResult{Device: "server-example-001", Operation: assignment.Operation, Fence: 2, Phase: ops.PhaseFailed}
			status := HubStatus{Reflected: []Reflected{{ClusterName: cellName, Observation: Observation{Cell: cellName, AssignmentDigest: Digest(spec.AssignmentJSON), ObservedAt: now, Result: &result, FinalSteps: &final}}}}
			f.reflect(t, assignment, spec, status)
			held, _, err := f.hub.Reports(f.ctx)
			if err != nil || len(held) != 1 {
				t.Fatalf("results = %+v, %v", held, err)
			}
			if got, want := len(held[0].Steps), map[bool]int{true: 1, false: 0}[name == "the assignment's"]; got != want {
				t.Fatalf("steps = %+v, want %d", held[0].Steps, want)
			}
		})
	}
}
