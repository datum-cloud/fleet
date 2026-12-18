package delivery

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type failingStatus struct{}

func (failingStatus) ProjectAll(context.Context) error { return errors.New("unavailable") }

func TestOnlyACompletedPassAdvancesTheLastPass(t *testing.T) {
	for name, test := range map[string]struct {
		prepare  func(w *waitingReset)
		complete bool
	}{
		"a pass with no error": {prepare: func(*waitingReset) {}, complete: true},
		"the provider project cannot be verified": {prepare: func(w *waitingReset) {
			w.loop.VerifyProvider = func(context.Context) error { return errors.New("unavailable") }
		}},
		"a Device cannot be placed":       {prepare: func(w *waitingReset) { w.unreadable = true }},
		"a Device cannot be reconciled":   {prepare: func(w *waitingReset) { w.unlisted = true }},
		"server status cannot be written": {prepare: func(w *waitingReset) { w.loop.ServerStatus = failingStatus{} }},
	} {
		for _, before := range []float64{0, 1000} {
			t.Run(name, func(t *testing.T) {
				w := newWaitingReset(t, metav1.Now())
				w.unreadable = false
				test.prepare(w)
				lastPass.Set(before)
				start := time.Now().Unix()
				if err := w.loop.Pass(w.ctx); (err == nil) != test.complete {
					t.Fatalf("pass error = %v, want a completed pass %v", err, test.complete)
				}
				got := testutil.ToFloat64(lastPass)
				if test.complete && got < float64(start) {
					t.Errorf("last pass = %v, want %d or later", got, start)
				}
				if !test.complete && got != before {
					t.Errorf("a failed pass moved the last pass from %v to %v", before, got)
				}
			})
		}
	}
}

type onProject func()

func (f onProject) ProjectAll(context.Context) error { f(); return nil }

func TestAFormerLeaderReportsNoLastPass(t *testing.T) {
	w := newWaitingReset(t, metav1.Now())
	w.unreadable = false
	lastPass.Set(0)
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	passes := 0
	w.loop.Interval = time.Millisecond
	w.loop.ServerStatus = onProject(func() {
		if passes++; passes == 2 {
			if testutil.ToFloat64(lastPass) == 0 {
				t.Error("the leader reports no completed pass")
			}
			cancel()
		}
	})
	if err := w.loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(lastPass); got != 0 {
		t.Errorf("a former leader reports a pass at %v", got)
	}
}
