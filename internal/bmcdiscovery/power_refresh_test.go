package bmcdiscovery

import (
	"context"
	"errors"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
			if err != nil {
				return err
			}
			return c.Get(ctx, key, o, opts...)
		}}).Build()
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
	h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished), nil), nil)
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
	other := powerResult(ops.PhaseFailed, custody.ReasonStepFailed, finished)
	other.Kind = "DeviceManagementSession"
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
		"another kind":                        {state: custodyOf("device-requested", other, nil), reads: 1},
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

func TestUnreadableCustodyNeverStopsScheduledReads(t *testing.T) {
	for name, c := range map[string]struct {
		err     error
		logged  string
		recheck time.Duration
	}{
		"not permitted": {apierrors.NewForbidden(schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicecustodies"}, requestedDevice, nil), "is forbidden", time.Hour},
		"unavailable":   {apierrors.NewServiceUnavailable("synthetic"), "synthetic", 30 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			h, uid := requestedHarness(t)
			h.custody(t, custodyOf(uid, powerResult(ops.PhaseFailed, custody.ReasonStepFailed, t0.Add(5*time.Minute)), nil), c.err)
			var reports []string
			ctx := log.IntoContext(context.Background(), funcr.New(func(_, args string) { reports = append(reports, args) }, funcr.Options{}))
			for want := 1; want < 4; want++ {
				res, err := h.r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: deviceNS, Name: requestedDevice}})
				if err != nil || res.RequeueAfter != c.recheck {
					t.Fatalf("requeue = %v, %v; want %v", res.RequeueAfter, err, c.recheck)
				}
				h.requireReads(t, "a scheduled read", want)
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
