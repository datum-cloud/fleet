package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// observe writes what the cell reports for its one assignment.
func (m *move) observe(cell string, observation coordination.Observation) {
	m.t.Helper()
	handoffs := m.hubs[cell].Resource(coordination.Resource).Namespace(hubNamespace)
	for name := range m.assignments(cell) {
		object, err := handoffs.Get(m.ctx, name, metav1.GetOptions{})
		if err != nil {
			m.t.Fatal(err)
		}
		observation.Cell, observation.ObservedAt = cell, time.Now()
		observation.AssignmentDigest = coordination.Digest(object.Object["spec"].(map[string]any)["assignmentJSON"].(string))
		data, err := json.Marshal(coordination.HubStatus{Reflected: []coordination.Reflected{{ClusterName: cell, Observation: observation}}})
		if err != nil {
			m.t.Fatal(err)
		}
		var status map[string]any
		if err := json.Unmarshal(data, &status); err != nil {
			m.t.Fatal(err)
		}
		object.Object["status"] = status
		if _, err := handoffs.UpdateStatus(m.ctx, object, metav1.UpdateOptions{}); err != nil {
			m.t.Fatal(err)
		}
	}
}

func (m *move) step() *ops.OperationProgress {
	m.t.Helper()
	wipe := &ops.DeviceWipe{}
	if err := m.courier.Client.Get(m.ctx, client.ObjectKey{Namespace: "default", Name: runningWipe.Name}, wipe); err != nil {
		m.t.Fatal(err)
	}
	return wipe.Status.Progress
}

func wipeStep() custody.SiteActivity {
	at := time.Now().UTC().Truncate(time.Second)
	return custody.SiteActivity{Device: "server-1", Operation: runningWipe, Fence: 3, Step: ops.WipeStepErasing, StepStartedAt: at, ReportedAt: at, Series: at, Sequence: 1}
}

// TestAPassListsEachSitesHandoffsOnce collects a result and a step report from
// one handoff, and counts the lists each site's hub answers.
func TestAPassListsEachSitesHandoffsOnce(t *testing.T) {
	hubs := map[string]dynamic.Interface{"cell-a": hubAPI(), "cell-b": hubAPI()}
	m := newMove(t, hubs["cell-a"], hubs["cell-b"], activeWipe("cell-a"))
	m.to("facility-a")
	if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
		t.Fatal(err)
	}
	step := wipeStep()
	m.observe("cell-a", coordination.Observation{StepReport: &step, StepSequence: step.Sequence,
		Progress: &custody.SiteResult{Device: "server-1", Operation: runningWipe, Fence: 3, Phase: ops.PhaseDispatched}})
	lists := map[string]int{}
	var refused error
	for name, hub := range hubs {
		hub.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
			lists[name]++
			return refused != nil, nil, refused
		})
	}
	once := func() {
		t.Helper()
		if lists["cell-a"] != 1 || lists["cell-b"] != 1 {
			t.Fatalf("lists = %v, want one for each site", lists)
		}
		clear(lists)
	}

	// A list that fails loses both reads, and the pass says so.
	refused = errors.New("the hub refused the list")
	if err := m.courier.Collect(m.ctx); !errors.Is(err, refused) {
		t.Fatalf("Collect = %v, want the failed list", err)
	}
	once()
	if phase, progress := m.active().Phase, m.step(); phase != ops.PhaseAdmitted || progress != nil {
		t.Fatalf("after a failed list: phase %s and step %+v, want neither changed", phase, progress)
	}

	refused = nil
	if err := m.courier.Collect(m.ctx); err != nil {
		t.Fatal(err)
	}
	once()
	if phase := m.active().Phase; phase != ops.PhaseDispatched {
		t.Fatalf("phase = %s, want the reported Dispatched", phase)
	}
	if progress := m.step(); progress == nil || progress.Step != ops.WipeStepErasing {
		t.Fatalf("progress = %+v, want the reported step", progress)
	}
}

// finishingSite reports a result and a step of one operation in one read.
type finishingSite struct {
	holdingSite
	steps []custody.SiteActivity
}

func (s finishingSite) Reports(context.Context) ([]site.Stored, []custody.SiteActivity, error) {
	return s.held, s.steps, nil
}

// TestResultsAreReportedBeforeSteps: the step of an operation that a result of
// the same read ended is dropped.
func TestResultsAreReportedBeforeSteps(t *testing.T) {
	m := newMove(t, hubAPI(), hubAPI(), activeWipe("cell-a"))
	var forgot []site.Stored
	m.courier.Sites.Sites["cell-a"] = finishingSite{steps: []custody.SiteActivity{wipeStep()}, holdingSite: holdingSite{forgot: &forgot, held: []site.Stored{{Device: "default/server-1",
		Result: custody.SiteResult{Device: "server-1", Operation: runningWipe, Fence: 3, Phase: ops.PhaseFailed, Reason: custody.ReasonDeadlineExceeded}}}}}
	if err := m.courier.Collect(m.ctx); err != nil {
		t.Fatal(err)
	}
	if active, progress := m.active(), m.step(); active != nil || progress != nil || len(forgot) != 1 {
		t.Fatalf("active %+v, step %+v, forgot %v; want the result alone recorded", active, progress, forgot)
	}
}
