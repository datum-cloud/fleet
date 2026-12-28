package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

const hubNamespace = "fleet-coordination"

var runningWipe = ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-example"}

func hubAPI() dynamic.Interface {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		coordination.Resource: coordination.Kind + "List", coordination.PayloadResource: coordination.PayloadKind + "List",
	})
}

type move struct {
	t       *testing.T
	ctx     context.Context
	courier *Courier
	hubs    map[string]dynamic.Interface
}

// newMove is a wiping Device and two cells, where cell-b serves facility-b.
func newMove(t *testing.T, hubA, hubB dynamic.Interface, active *ops.ActiveOperation) *move {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	device := placedDevice("server-1", "slot-1")
	labels := map[string]string{ops.LabelDeviceUID: string(device.UID)}
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1", Labels: labels}, Spec: ops.DeviceCustodySpec{Fence: 3, ActiveOperation: active}}
	wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: runningWipe.Name, Labels: labels}, Status: ops.OperationStatus{Fence: 3, Phase: ops.PhaseAdmitted, Admission: &ops.OperationAdmission{Fence: 3}}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&ops.DeviceWipe{}, &ops.DeviceManagementSession{}).WithObjects(&device, state, wipe, facility("facility-a"), facility("facility-b")).Build()
	sites := NewSites()
	if err := sites.AttachDefault("cell-a", &coordination.Hub{API: hubA, Namespace: hubNamespace, Cell: "cell-a"}); err != nil {
		t.Fatal(err)
	}
	if err := sites.Attach("cell-b", &coordination.Hub{API: hubB, Namespace: hubNamespace, Cell: "cell-b"}); err != nil {
		t.Fatal(err)
	}
	if err := sites.ServeFacility("facility-b", "cell-b"); err != nil {
		t.Fatal(err)
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	return &move{t: t, ctx: context.Background(), hubs: map[string]dynamic.Interface{"cell-a": hubA, "cell-b": hubB},
		courier: &Courier{Client: api, Registry: registry, Sites: sites, Namespace: "default",
			Coordinator: &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: "default"}}}}
}

func activeWipe(cell string) *ops.ActiveOperation {
	now := time.Now()
	return &ops.ActiveOperation{OperationReference: runningWipe, Fence: 3, Phase: ops.PhaseAdmitted, Site: cell, AdmittedAt: metav1.NewTime(now), Deadline: metav1.NewTime(now.Add(time.Hour))}
}

func (m *move) to(name string) {
	m.t.Helper()
	reader := inventoryReader(m.t, facility(name), claimIn("slot-1", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: name}}))
	if err := m.courier.Sites.Locate(m.ctx, reader, []inventory.Device{placedDevice("server-1", "slot-1")}); err != nil {
		m.t.Fatal(err)
	}
}

func (m *move) assignments(cell string) map[string]bool {
	m.t.Helper()
	list, err := m.hubs[cell].Resource(coordination.Resource).Namespace(hubNamespace).List(m.ctx, metav1.ListOptions{LabelSelector: coordination.CellLabel + "=" + cell + "," + coordination.RoleLabel + "=" + coordination.RoleAssignment})
	if err != nil {
		m.t.Fatal(err)
	}
	answered := map[string]bool{}
	for _, object := range list.Items {
		answered[object.GetName()] = object.GetLabels()[coordination.AnsweredLabel] == "true"
	}
	return answered
}

func (m *move) finish(cell string) {
	m.t.Helper()
	handoffs := m.hubs[cell].Resource(coordination.Resource).Namespace(hubNamespace)
	names := slices.Collect(maps.Keys(m.assignments(cell)))
	if len(names) != 1 {
		m.t.Fatalf("%s holds %v, want one assignment", cell, names)
	}
	object, err := handoffs.Get(m.ctx, names[0], metav1.GetOptions{})
	if err != nil {
		m.t.Fatal(err)
	}
	exact := object.Object["spec"].(map[string]any)["assignmentJSON"].(string)
	data, err := json.Marshal(coordination.HubStatus{Reflected: []coordination.Reflected{{ClusterName: cell, Observation: coordination.Observation{
		Cell: cell, AssignmentDigest: coordination.Digest(exact), ObservedAt: time.Now(),
		Result: &custody.SiteResult{Device: "server-1", Operation: runningWipe, Fence: 3, Phase: ops.PhaseFailed, Reason: custody.ReasonDeadlineExceeded},
	}}}})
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

func (m *move) active() *ops.ActiveOperation {
	m.t.Helper()
	state := &ops.DeviceCustody{}
	if err := m.courier.Client.Get(m.ctx, client.ObjectKey{Namespace: "default", Name: "server-1"}, state); err != nil {
		m.t.Fatal(err)
	}
	return state.Spec.ActiveOperation
}

func eachHubLayout(t *testing.T, run func(t *testing.T, hubA, hubB dynamic.Interface)) {
	shared := hubAPI()
	for name, hubs := range map[string][2]dynamic.Interface{"one hub": {shared, shared}, "two hubs": {hubAPI(), hubAPI()}} {
		t.Run(name, func(t *testing.T) { run(t, hubs[0], hubs[1]) })
	}
}

func TestAnOperationStaysAtTheSiteThatAdmittedIt(t *testing.T) {
	for name, delivered := range map[string]bool{"delivered before the move": true, "not delivered before the move": false} {
		t.Run(name, func(t *testing.T) {
			eachHubLayout(t, func(t *testing.T, hubA, hubB dynamic.Interface) {
				m := newMove(t, hubA, hubB, activeWipe("cell-a"))
				if delivered {
					m.to("facility-a")
					if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
						t.Fatal(err)
					}
				}
				m.to("facility-b")
				if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
					t.Fatal(err)
				}
				if a, b := m.assignments("cell-a"), m.assignments("cell-b"); len(a) != 1 || len(b) != 0 {
					t.Fatalf("cell-a holds %v and cell-b %v, want the operation at cell-a only", a, b)
				}
				if err := m.courier.Retire(m.ctx); err != nil {
					t.Fatal(err)
				}
				for _, answered := range m.assignments("cell-a") {
					if answered {
						t.Fatal("a running operation was retired")
					}
				}
				m.finish("cell-a")
				if err := m.courier.Collect(m.ctx); err != nil {
					t.Fatal(err)
				}
				if active := m.active(); active != nil {
					t.Fatalf("the admitting site's result was not recorded: %+v", active)
				}
			})
		})
	}
}

func TestAnOperationWithNoRecordedSiteFailsClosed(t *testing.T) {
	eachHubLayout(t, func(t *testing.T, hubA, hubB dynamic.Interface) {
		m := newMove(t, hubA, hubB, activeWipe(""))
		m.to("facility-b")
		if err := m.courier.Deliver(m.ctx, "server-1"); !errors.Is(err, ErrSiteUnrecorded) {
			t.Fatalf("delivery = %v, want %v", err, ErrSiteUnrecorded)
		}
		if b := m.assignments("cell-b"); len(b) != 0 {
			t.Fatalf("cell-b holds %v", b)
		}
	})
}

func TestTheSiteThatRunsAnOperation(t *testing.T) {
	device := placedDevice("server-1", "slot-1")
	static := NewSites()
	if err := static.AttachDefault("cell-a", idleSite{}); err != nil {
		t.Fatal(err)
	}
	m := newMove(t, hubAPI(), hubAPI(), activeWipe(""))
	m.to("facility-b")
	stopping := activeWipe("")
	stopping.Stop = &ops.OperationStop{Fence: 4}
	if serving, err := static.runs(&device, activeWipe("")); err != nil || serving != "cell-a" {
		t.Fatalf("without facilities = %q, %v", serving, err)
	}
	if serving, err := m.courier.Sites.runs(&device, stopping); err != nil || serving != "cell-b" {
		t.Fatalf("a stop = %q, %v", serving, err)
	}
	if serving, err := m.courier.Sites.runs(&device, activeWipe("cell-removed")); err == nil || serving != "" || !strings.Contains(err.Error(), "cell-removed") {
		t.Fatalf("a removed site = %q, %v", serving, err)
	}
}

func TestAMovedDeviceLeavesNoAssignmentBehind(t *testing.T) {
	eachHubLayout(t, func(t *testing.T, hubA, hubB dynamic.Interface) {
		m := newMove(t, hubA, hubB, activeWipe("cell-a"))
		m.to("facility-a")
		if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
			t.Fatal(err)
		}
		state := &ops.DeviceCustody{}
		if err := m.courier.Client.Get(m.ctx, client.ObjectKey{Namespace: "default", Name: "server-1"}, state); err != nil {
			t.Fatal(err)
		}
		state.Spec.ActiveOperation = nil
		if err := m.courier.Coordinator.Client.Update(m.ctx, state); err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			facility string
			retired  bool
		}{{"facility-a", false}, {"facility-b", true}} {
			m.to(step.facility)
			if err := m.courier.Retire(m.ctx); err != nil {
				t.Fatal(err)
			}
			held := m.assignments("cell-a")
			if len(held) != 1 {
				t.Fatalf("cell-a holds %v", held)
			}
			for name, answered := range held {
				if answered != step.retired {
					t.Fatalf("in %s, %s answered = %v", step.facility, name, answered)
				}
			}
		}
	})
}

func TestAStopWithNoRecordedSiteReachesTheSiteThatHoldsTheOperation(t *testing.T) {
	eachHubLayout(t, func(t *testing.T, hubA, hubB dynamic.Interface) {
		m := newMove(t, hubA, hubB, activeWipe("cell-a"))
		m.to("facility-a")
		if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
			t.Fatal(err)
		}
		state := &ops.DeviceCustody{}
		if err := m.courier.Client.Get(m.ctx, client.ObjectKey{Namespace: "default", Name: "server-1"}, state); err != nil {
			t.Fatal(err)
		}
		state.Spec.Fence = 4
		state.Spec.ActiveOperation.Site = ""
		state.Spec.ActiveOperation.Stop = &ops.OperationStop{Fence: 4, Reason: ops.StopRequested}
		if err := m.courier.Coordinator.Client.Update(m.ctx, state); err != nil {
			t.Fatal(err)
		}
		m.to("facility-b")
		for range 2 {
			if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
				t.Fatal(err)
			}
			if a, b := m.assignments("cell-a"), m.assignments("cell-b"); len(a) != 2 || len(b) != 0 {
				t.Fatalf("cell-a holds %v and cell-b %v, want the run and its stop at cell-a", a, b)
			}
		}
	})
}

type unreadableHolder struct{ Site }

func (unreadableHolder) Unanswered(context.Context) ([]site.Stored, error) {
	return nil, errors.New("the hub is unavailable")
}

func TestAStopIsNotSentToTheServingSiteWhileAnotherCannotBeRead(t *testing.T) {
	active := activeWipe("")
	active.Stop = &ops.OperationStop{Fence: 4, Reason: ops.StopRequested}
	m := newMove(t, hubAPI(), hubAPI(), active)
	m.courier.Sites.Sites["cell-a"] = unreadableHolder{}
	m.to("facility-b")
	if err := m.courier.Deliver(m.ctx, "server-1"); err == nil || !strings.Contains(err.Error(), "cell-a") {
		t.Fatalf("delivery = %v, want an error naming cell-a", err)
	}
	if b := m.assignments("cell-b"); len(b) != 0 {
		t.Fatalf("cell-b holds %v", b)
	}
}

var stoppedSession = ops.OperationReference{Kind: "DeviceManagementSession", Name: "alloc-example-session-1"}

// claiming reports a result for the stop, which it was never sent.
type claiming struct{ *coordination.Hub }

func (c claiming) Reports(ctx context.Context) ([]site.Stored, []custody.SiteActivity, error) {
	results, err := c.Results(ctx)
	return results, nil, err
}

func (claiming) Results(context.Context) ([]site.Stored, error) {
	return []site.Stored{{Device: "default/server-1", Result: custody.SiteResult{Device: "server-1", Operation: stoppedSession, Fence: 4, Phase: ops.PhaseFailed, Reason: custody.ReasonDeadlineExceeded}}}, nil
}

// TestAStopWaitsForARemovedSite: a stop whose recorded site is not configured
// goes to no other site, and no other site's result ends the operation, which
// would free a server the recorded site may still work on.
func TestAStopWaitsForARemovedSite(t *testing.T) {
	active := activeWipe("cell-a")
	active.OperationReference = stoppedSession
	active.Stop = &ops.OperationStop{Fence: 4, Reason: ops.StopRequested}
	m := newMove(t, hubAPI(), hubAPI(), active)
	if err := m.courier.Coordinator.Client.Create(m.ctx, &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: stoppedSession.Name},
		Spec:   ops.DeviceManagementSessionSpec{Sequence: 1, Profile: ops.ProfilePower, TTL: metav1.Duration{Duration: time.Hour}, StopRequested: true},
		Status: ops.OperationStatus{Fence: 3, Phase: ops.PhaseAdmitted, Admission: &ops.OperationAdmission{Fence: 3}}}); err != nil {
		t.Fatal(err)
	}
	m.to("facility-b")
	message := func() string {
		t.Helper()
		if _, err := m.courier.Coordinator.Reconcile(m.ctx, "server-1"); err != nil {
			t.Fatal(err)
		}
		session := &ops.DeviceManagementSession{}
		if err := m.courier.Client.Get(m.ctx, client.ObjectKey{Namespace: "default", Name: stoppedSession.Name}, session); err != nil {
			t.Fatal(err)
		}
		if session.Status.Reason != custody.ReasonStopping {
			t.Fatalf("status = %+v, want %s", session.Status, custody.ReasonStopping)
		}
		return session.Status.Message
	}
	sites := m.courier.Sites.Sites
	removed, serving := sites["cell-a"], sites["cell-b"]
	delete(sites, "cell-a")
	sites["cell-b"] = claiming{serving.(*coordination.Hub)}

	// The wait fails the pass, so the last-pass metric goes stale and alerts.
	if err := m.courier.Deliver(m.ctx, "server-1"); err == nil || !strings.Contains(err.Error(), "cell-a, which is not configured") {
		t.Fatalf("delivery = %v, want an error naming cell-a", err)
	}
	if a, b := m.assignments("cell-a"), m.assignments("cell-b"); len(a) != 0 || len(b) != 0 {
		t.Fatalf("cell-a holds %v and cell-b %v, want no stop delivered", a, b)
	}
	if err := m.courier.Collect(m.ctx); err == nil || !strings.Contains(err.Error(), "cell-b") {
		t.Fatalf("collect = %v, want cell-b's result refused", err)
	}
	if m.active() == nil {
		t.Fatal("a site that does not run the operation ended it")
	}
	if got := message(); !strings.Contains(got, "site cell-a, where the operation was admitted, is not configured") || !strings.Contains(got, "deadline") {
		t.Fatalf("message = %q, want why the stop waits", got)
	}

	sites["cell-a"], sites["cell-b"] = removed, serving
	if err := m.courier.Deliver(m.ctx, "server-1"); err != nil {
		t.Fatal(err)
	}
	if a, b := m.assignments("cell-a"), m.assignments("cell-b"); len(a) != 1 || len(b) != 0 {
		t.Fatalf("cell-a holds %v and cell-b %v, want the stop at cell-a", a, b)
	}
	if got := message(); strings.Contains(got, "not configured") {
		t.Fatalf("message = %q after the site was configured again", got)
	}
}
