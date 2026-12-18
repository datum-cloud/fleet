package delivery

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

func requireWaiting(t *testing.T, count int, oldest time.Time) {
	t.Helper()
	var since float64
	if count > 0 {
		since = float64(oldest.Unix())
	}
	if got := testutil.ToFloat64(waitingForSite); got != float64(count) {
		t.Errorf("%v operations wait for a site, want %d", got, count)
	}
	if got := testutil.ToFloat64(oldestWaitingForSite); got != since {
		t.Errorf("the oldest waits since %v, want %v", got, since)
	}
}

func TestOperationsWaitingForASiteAreCounted(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second))
	for name, test := range map[string]struct {
		then  func(t *testing.T, w *waitingReset)
		count int
		since time.Time
	}{
		"still waiting": {then: func(*testing.T, *waitingReset) {}, count: 1, since: created.Time},
		"placed":        {then: func(_ *testing.T, w *waitingReset) { w.unreadable = false }},
		"expired": {then: func(_ *testing.T, w *waitingReset) {
			w.loop.Coordinator.Now = func() time.Time { return created.Add(custody.DefaultStaffExpiry) }
		}},
		"deleted": {then: func(t *testing.T, w *waitingReset) {
			if err := w.api.Delete(w.ctx, w.reset); err != nil {
				t.Fatal(err)
			}
		}},
		"its Device and custody are gone": {then: func(t *testing.T, w *waitingReset) {
			state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: w.device.Name}}
			if err := w.api.Get(w.ctx, client.ObjectKeyFromObject(state), state); err != nil {
				t.Fatal(err)
			}
			state.Finalizers = nil
			if err := w.api.Update(w.ctx, state); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(w.api.Delete(w.ctx, state), w.api.Delete(w.ctx, &w.device)); err != nil {
				t.Fatal(err)
			}
		}},
		"the manager restarted": {count: 1, since: created.Time, then: func(t *testing.T, w *waitingReset) {
			waitingForSite.Set(0)
			oldestWaitingForSite.Set(0)
			before := w.loop.Coordinator
			w.loop = &Loop{Client: w.api, Courier: w.courier, Namespace: "default",
				Coordinator: &custody.Coordinator{Client: w.api, Registry: before.Registry, Sites: before.Sites, Config: before.Config}}
			w.courier.Coordinator = w.loop.Coordinator
		}},
		"a newer operation waits too": {count: 2, since: created.Time, then: func(t *testing.T, w *waitingReset) {
			newer := w.reset.DeepCopyObject().(*ops.DeviceBMCReset)
			newer.ResourceVersion, newer.Name, newer.UID = "", "server-1-bmcreset-2", types.UID("uid-reset-2")
			newer.CreationTimestamp = metav1.NewTime(created.Add(time.Minute))
			newer.Status = ops.OperationStatus{}
			if err := w.api.Create(w.ctx, newer); err != nil {
				t.Fatal(err)
			}
		}},
		"its operations cannot be read": {count: 1, since: created.Time, then: func(_ *testing.T, w *waitingReset) { w.unlisted = true }},
		"another operation ended since": {count: 1, since: created.Add(time.Minute), then: func(t *testing.T, w *waitingReset) {
			state := &ops.DeviceCustody{}
			if err := w.api.Get(w.ctx, client.ObjectKeyFromObject(&w.device), state); err != nil {
				t.Fatal(err)
			}
			state.Spec.LastBMCResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceBMCReset", Name: "server-1-bmcreset-0"}, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(created.Add(time.Minute))}
			if err := w.api.Update(w.ctx, state); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaitingReset(t, created)
			_ = w.loop.Pass(w.ctx)
			requireWaiting(t, 1, created.Time)
			test.then(t, w)
			_ = w.loop.Pass(w.ctx)
			requireWaiting(t, test.count, test.since)
		})
	}
}

func TestNoOperationWaitsWithoutFacilitySites(t *testing.T) {
	w := newWaitingReset(t, metav1.Now())
	w.courier.Sites.Facilities = nil
	if err := w.loop.Pass(w.ctx); err != nil {
		t.Fatal(err)
	}
	requireWaiting(t, 0, time.Time{})
	if active := w.active(); active == nil || active.Site != "cell-a" {
		t.Fatalf("active = %+v, want the reset at cell-a", active)
	}
}

func TestAFormerLeaderReportsNothingWaiting(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	w := newWaitingReset(t, created)
	ctx, cancel := context.WithCancel(w.ctx)
	passes := 0
	w.loop.Interval = time.Millisecond
	w.loop.OnError = func(error) {
		if passes++; passes == 2 {
			requireWaiting(t, 1, created.Time)
			cancel()
		}
	}
	if err := w.loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	requireWaiting(t, 0, time.Time{})
}
