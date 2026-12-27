package bmcdiscovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

func powerResult(phase ops.Phase, reason string, finished time.Time) *ops.OperationResult {
	return &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DevicePowerOperation", Name: "power-a"}, Phase: phase, Reason: reason, FinishedAt: metav1.NewTime(finished)}
}

func custodyOf(deviceUID types.UID, last, lastBMC *ops.OperationResult) *ops.DeviceCustody {
	return &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: requestedDevice, Namespace: deviceNS, Labels: map[string]string{ops.LabelDeviceUID: string(deviceUID)}},
		Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: requestedDevice}, LastResult: last, LastBMCResult: lastBMC}}
}

func (h *harness) custody(t *testing.T, state *ops.DeviceCustody, err error) {
	t.Helper()
	scheme, schemeErr := NewScheme()
	if schemeErr != nil {
		t.Fatal(schemeErr)
	}
	h.r.Custody = fake.NewClientBuilder().WithScheme(scheme).WithObjects(state).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			h.custodyGets++
			if err != nil {
				return err
			}
			return c.Get(ctx, key, o, opts...)
		}}).Build()
	h.watched(t, state)
}

func (h *harness) watched(t *testing.T, state *ops.DeviceCustody) {
	t.Helper()
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer queue.ShutDown()
	h.r.custodyEvents().Create(context.Background(), event.TypedCreateEvent[*ops.DeviceCustody]{Object: state}, queue)
	want := 0
	if unprovenPower(state) != nil {
		want = 1
	}
	if queue.Len() != want {
		t.Fatalf("the custody event queued %d reconciles, want %d", queue.Len(), want)
	}
}

func (h *harness) requireReads(t *testing.T, what string, want int) {
	t.Helper()
	if probes, _ := h.bmc.calls(); probes != want {
		t.Fatalf("%s: the BMC was contacted %d times, want %d", what, probes, want)
	}
}

func TestAnUnprovenPowerOperationGetsOneRead(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	finished := t0.Add(10 * time.Minute)
	state := custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished), nil)
	h.custody(t, state, nil)
	h.now = finished.Add(5 * time.Second)
	if res := h.reconcile(t, requestedDevice); res.RequeueAfter != time.Hour {
		t.Fatalf("requeue after the read = %v, want the interval", res.RequeueAfter)
	}
	h.requireReads(t, "after the operation ended", 2)
	if got := h.get(t, requestedDevice).Status.Discovery.Inventory.ObservedAt.Time; !got.After(finished) {
		t.Fatalf("the read is recorded at %v, not after the finish at %v", got, finished)
	}
	for range 5 {
		h.now = h.now.Add(10 * time.Minute)
		h.reconcile(t, requestedDevice)
	}
	h.requireReads(t, "later events", 2)

	for want := 3; want < 6; want++ {
		reader := h.r.Custody
		h.restart()
		h.r.Custody = reader
		h.watched(t, state)
		h.now = h.now.Add(2 * time.Minute)
		h.reconcile(t, requestedDevice)
		h.now = h.now.Add(2 * time.Minute)
		h.reconcile(t, requestedDevice)
		h.requireReads(t, "after a restart", want)
	}
}

func TestAnOperationThatEndedWhileDiscoveryWasDownGetsTheStartupReadOnly(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.restart()
	h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute)), nil), nil)
	for i := range 5 {
		h.now = t0.Add(10*time.Minute + time.Duration(i)*2*time.Minute)
		h.reconcile(t, requestedDevice)
	}
	h.requireReads(t, "after the restart", 2)
}

func TestWhichEndingsGetARead(t *testing.T) {
	finished := t0.Add(5 * time.Minute)
	ended := func(kind string, phase ops.Phase, at time.Time) *ops.DeviceCustody {
		result := powerResult(phase, "", at)
		result.Kind = kind
		return custodyOf("device-requested", result, nil)
	}
	reset := powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished)
	reset.Kind = "DeviceBMCReset"
	for name, c := range map[string]struct {
		state *ops.DeviceCustody
		off   bool
		reads int
	}{
		"an unproven result":                  {state: custodyOf("device-requested", powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished), nil), reads: 2},
		"a passed deadline":                   {state: custodyOf("device-requested", powerResult(ops.PhaseFailed, custody.ReasonDeadlineExceeded, finished), nil), reads: 2},
		"a site that never started it":        {state: custodyOf("device-requested", powerResult(ops.PhaseFailed, custody.ReasonStale, finished), nil), reads: 2},
		"a site refusal":                      {state: custodyOf("device-requested", powerResult(ops.PhaseFailed, custody.ReasonBMCUnavailable, finished), nil), reads: 2},
		"withdrawn after admission":           {state: custodyOf("device-requested", powerResult(ops.PhaseCancelled, custody.ReasonWithdrawn, finished), nil), reads: 2},
		"proven":                              {state: custodyOf("device-requested", powerResult(ops.PhaseSucceeded, "", finished), nil), reads: 1},
		"refused before admission, no result": {state: custodyOf("device-requested", nil, nil), reads: 1},
		"a BMC reset":                         {state: custodyOf("device-requested", nil, reset), reads: 1},
		"an installed server":                 {state: ended("DeviceInstallation", ops.PhaseSucceeded, finished), reads: 2},
		"a failed installation":               {state: ended("DeviceInstallation", ops.PhaseFailed, finished), reads: 2},
		"a wiped server":                      {state: ended("DeviceWipe", ops.PhaseSucceeded, finished), reads: 2},
		"an ended management session":         {state: ended("DeviceManagementSession", ops.PhaseSucceeded, finished), reads: 2},
		"installed before the last read":      {state: ended("DeviceInstallation", ops.PhaseSucceeded, t0.Add(-time.Minute)), reads: 1},
		"another Device incarnation":          {state: custodyOf("device-other", powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished), nil), reads: 1},
		"finished before the last read":       {state: custodyOf("device-requested", powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(-time.Minute)), nil), reads: 1},
		"the setting is off":                  {state: custodyOf("device-requested", powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished), nil), off: true, reads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := requestedHarness(t)
			h.reconcile(t, requestedDevice)
			if !c.off {
				h.custody(t, c.state, nil)
			}
			h.now = t0.Add(10 * time.Minute)
			h.reconcile(t, requestedDevice)
			h.now = t0.Add(12 * time.Minute)
			h.reconcile(t, requestedDevice)
			h.requireReads(t, name, c.reads)
		})
	}
}

func TestEachFinishedOperationGetsOneRead(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	for i, kind := range []string{"DeviceWipe", "DeviceInstallation", "DeviceManagementSession"} {
		finished := h.now.Add(time.Minute)
		result := powerResult(ops.PhaseSucceeded, "", finished)
		result.Kind, result.Name = kind, fmt.Sprintf("operation-%d", i)
		state := custodyOf(uid, result, nil)
		h.custody(t, state, nil)
		h.now = finished.Add(5 * time.Second)
		for range 5 {
			h.watched(t, state)
			h.reconcile(t, requestedDevice)
			h.now = h.now.Add(2 * time.Minute)
		}
		h.requireReads(t, "after "+kind, i+2)
	}
}

func TestAPowerRefreshKeepsTheContactLimit(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(10*time.Second)), nil), nil)
	h.now = t0.Add(20 * time.Second)
	if res := h.reconcile(t, requestedDevice); res.RequeueAfter != 40*time.Second {
		t.Fatalf("requeue = %v, want the rest of the contact limit", res.RequeueAfter)
	}
	h.requireReads(t, "inside the contact limit", 1)
	h.now = t0.Add(time.Minute)
	h.reconcile(t, requestedDevice)
	h.requireReads(t, "once the limit passed", 2)
}

func TestABrokenBMCGetsAtMostOneExtraRead(t *testing.T) {
	run := func(finished time.Duration, failedOperation bool) (attempts []time.Duration) {
		h, uid := requestedHarness(t)
		h.reconcile(t, requestedDevice)
		h.bmc.probeErr = redfish.ErrNoHandshake
		seen := 1
		for step := time.Duration(0); step < 24*time.Hour; step += 30 * time.Second {
			h.now = t0.Add(step)
			if failedOperation && step == finished+30*time.Second {
				h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonBMCUnavailable, t0.Add(finished)), nil), nil)
			}
			h.reconcile(t, requestedDevice)
			if probes, _ := h.bmc.calls(); probes != seen {
				attempts, seen = append(attempts, step), probes
			}
		}
		return attempts
	}
	brokeSince := 30 * time.Minute
	want := append([]time.Duration{brokeSince + 30*time.Second}, run(brokeSince, false)...)
	if got := run(brokeSince, true); !slices.Equal(got, want) {
		t.Errorf("a BMC that broke since its last read was contacted at %v, want one contact more than its backoff makes: %v", got, want)
	}
	failing := 10*time.Hour + 20*time.Minute
	if got, want := run(failing, true), run(failing, false); !slices.Equal(got, want) {
		t.Errorf("a BMC already failing was contacted at %v, want only what its backoff makes: %v", got, want)
	}
}

func TestAFailedStatusWriteDoesNotRepeatTheRefresh(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute)), nil), nil)
	h.statusErr = apierrors.NewInternalError(errors.New("synthetic"))
	for i := range 5 {
		h.now = t0.Add(10*time.Minute + time.Duration(i)*2*time.Minute)
		if _, err := h.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: deviceNS, Name: requestedDevice}}); err == nil {
			t.Fatal("a failed status write must return its error")
		}
	}
	h.requireReads(t, "while the status write fails", 2)
}

func TestAPowerRefreshWithClocksApart(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.now = t0.Add(10*time.Minute + 500*time.Millisecond)
	finished := t0.Add(15 * time.Minute)
	h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished), nil), nil)
	for h.now.Before(finished) {
		res := h.reconcile(t, requestedDevice)
		h.requireReads(t, "before discovery's clock passes the finish", 1)
		h.now = h.now.Add(res.RequeueAfter)
	}
	if want := finished.Add(time.Second); !h.now.Equal(want) {
		t.Fatalf("discovery looks again at %v, want %v", h.now, want)
	}
	for range 4 {
		h.reconcile(t, requestedDevice)
		h.requireReads(t, "once discovery's clock passed the finish", 2)
		h.now = h.now.Add(2 * time.Minute)
	}

	h, uid = requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(-5*time.Second)), nil), nil)
	h.now = t0.Add(2 * time.Minute)
	if res := h.reconcile(t, requestedDevice); res.RequeueAfter != 58*time.Minute {
		t.Fatalf("requeue = %v, want the rest of the interval", res.RequeueAfter)
	}
	h.requireReads(t, "discovery's clock ahead of the finish", 1)
}

func TestOnlyAnUnansweredFailureReadsCustodyLive(t *testing.T) {
	failed := powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute))
	for name, c := range map[string]struct {
		state      *ops.DeviceCustody
		gets, read int
	}{
		"no result":                  {custodyOf("device-requested", nil, nil), 0, 1},
		"a proven result":            {custodyOf("device-requested", powerResult(ops.PhaseSucceeded, "", t0.Add(5*time.Minute)), nil), 0, 1},
		"another Device incarnation": {custodyOf("device-other", failed, nil), 0, 1},
		"a failure":                  {custodyOf("device-requested", failed, nil), 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := requestedHarness(t)
			h.reconcile(t, requestedDevice)
			h.custody(t, c.state, nil)
			for i := range 5 {
				h.now = t0.Add(10*time.Minute + time.Duration(i)*2*time.Minute)
				h.reconcile(t, requestedDevice)
			}
			if h.custodyGets != c.gets {
				t.Errorf("%d live custody reads, want %d", h.custodyGets, c.gets)
			}
			h.requireReads(t, name, c.read)
		})
	}
}

func TestAFailureTheWatchNoLongerShowsIsNotReadLive(t *testing.T) {
	for name, gone := range map[string]func(*testing.T, *harness, types.UID){
		"a later success": func(t *testing.T, h *harness, uid types.UID) {
			h.watched(t, custodyOf(uid, powerResult(ops.PhaseSucceeded, "", t0.Add(8*time.Minute)), nil))
		},
		"a deleted custody": func(_ *testing.T, h *harness, uid types.UID) {
			h.r.custodyEvents().Delete(context.Background(), event.TypedDeleteEvent[*ops.DeviceCustody]{Object: custodyOf(uid, nil, nil)}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, uid := requestedHarness(t)
			h.reconcile(t, requestedDevice)
			h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute)), nil), nil)
			gone(t, h, uid)
			h.now = t0.Add(10 * time.Minute)
			h.reconcile(t, requestedDevice)
			if h.custodyGets != 0 {
				t.Fatalf("%d live custody reads, want none", h.custodyGets)
			}
			h.requireReads(t, name, 1)
		})
	}
}

func TestALateCustodyWatchNeverRepeatsARead(t *testing.T) {
	h, uid := requestedHarness(t)
	h.reconcile(t, requestedDevice)
	first := custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute)), nil)
	second := custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(8*time.Minute)), nil)
	h.custody(t, second, nil)
	h.watched(t, first)
	h.now = t0.Add(10 * time.Minute)
	h.reconcile(t, requestedDevice)
	h.requireReads(t, "the watch still shows the first failure", 2)
	for i, late := range []*ops.DeviceCustody{first, second, first, second} {
		h.watched(t, late)
		h.now = t0.Add(time.Duration(12+2*i) * time.Minute)
		h.reconcile(t, requestedDevice)
	}
	h.requireReads(t, "late events for answered failures", 2)

	h, uid = requestedHarness(t)
	h.reconcile(t, requestedDevice)
	h.custody(t, custodyOf(uid, powerResult(ops.PhaseSucceeded, "", t0.Add(8*time.Minute)), nil), nil)
	h.watched(t, first)
	h.now = t0.Add(10 * time.Minute)
	h.reconcile(t, requestedDevice)
	h.requireReads(t, "a later success the watch has not shown", 1)
}

func TestARefusedCustodyWatchIsReportedOnce(t *testing.T) {
	h, uid := requestedHarness(t)
	var reports []string
	ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) {
		if strings.Contains(args, "refreshAfterPowerOperations") {
			reports = append(reports, args)
		}
	}, funcr.Options{}))
	reflector := toolscache.NewReflector(&toolscache.ListWatch{}, &ops.DeviceCustody{}, toolscache.NewStore(toolscache.MetaNamespaceKeyFunc), 0)
	refused := fmt.Errorf("failed to list: %w", apierrors.NewForbidden(schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicecustodies"}, "", nil))
	h.r.custodyWatchFailed(ctx, reflector, io.EOF)
	if len(reports) != 0 {
		t.Fatalf("a closed watch was reported: %q", reports)
	}
	for range 3 {
		h.r.custodyWatchFailed(ctx, reflector, refused)
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "fleet.datumapis.com-discovery-power-refresh-reader") || !strings.Contains(reports[0], "is forbidden") {
		t.Fatalf("reports = %q, want one that names the role and the error", reports)
	}
	h.watched(t, custodyOf(uid, nil, nil))
	h.r.custodyWatchFailed(ctx, reflector, refused)
	if len(reports) != 2 {
		t.Fatalf("%d reports, want a second one after the watch had recovered", len(reports))
	}
}

func TestUnreadableCustodyNeverStopsScheduledReads(t *testing.T) {
	for name, c := range map[string]struct {
		err     error
		logged  string
		recheck []time.Duration
	}{
		"not permitted": {apierrors.NewForbidden(schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicecustodies"}, requestedDevice, nil), "is forbidden", []time.Duration{time.Hour, time.Hour, time.Hour}},
		"unavailable":   {apierrors.NewServiceUnavailable("synthetic"), "synthetic", []time.Duration{30 * time.Second, 30 * time.Second, time.Hour}},
	} {
		t.Run(name, func(t *testing.T) {
			h, uid := requestedHarness(t)
			h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute)), nil), c.err)
			var reports []string
			ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { reports = append(reports, args) }, funcr.Options{}))
			for i, recheck := range c.recheck {
				res, err := h.r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: deviceNS, Name: requestedDevice}})
				if err != nil || res.RequeueAfter != recheck {
					t.Fatalf("requeue = %v, %v; want %v", res.RequeueAfter, err, recheck)
				}
				h.requireReads(t, "a scheduled read", i+1)
				h.now = h.now.Add(time.Hour)
			}
			if len(reports) != 1 || !strings.Contains(reports[0], "fleet.datumapis.com-discovery-power-refresh-reader") || !strings.Contains(reports[0], c.logged) {
				t.Fatalf("reports = %q, want one that names the role and the error", reports)
			}
		})
	}
}

func TestAPowerRefreshReadsTheSystemOnce(t *testing.T) {
	bmc := &resetBMC{actions: infoReset, info: actionInfo(`["On","ForceOff"]`)}
	server := httptest.NewTLSServer(bmc)
	t.Cleanup(server.Close)
	d := device(requestedDevice, server.URL)
	d.UID = "device-requested"
	h := newHarness(t, d, secret(requestedDevice, redfish.PublicKeySHA256(server.Certificate())))
	h.r.BMC = RedfishBMC{Timeout: time.Second}
	requests := func() (systems, all int) {
		bmc.mu.Lock()
		defer bmc.mu.Unlock()
		for _, request := range bmc.requests {
			if request == "GET /redfish/v1/Systems/1" {
				systems++
			}
		}
		if slices.ContainsFunc(bmc.requests, func(request string) bool { return request[:4] != "GET " }) {
			t.Fatalf("discovery issued %v", bmc.requests)
		}
		return systems, len(bmc.requests)
	}
	h.reconcile(t, requestedDevice)
	scheduled, scheduledAll := requests()
	if scheduled != 1 {
		t.Fatalf("a scheduled read gets the System %d times", scheduled)
	}
	h.custody(t, custodyOf(d.UID, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute)), nil), nil)
	for i := range 5 {
		h.now = t0.Add(10*time.Minute + time.Duration(i)*2*time.Minute)
		h.reconcile(t, requestedDevice)
	}
	if systems, all := requests(); systems != scheduled+1 || all != 2*scheduledAll {
		t.Fatalf("System reads %d, requests %d after the refresh; want %d and %d", systems, all, scheduled+1, 2*scheduledAll)
	}
}
