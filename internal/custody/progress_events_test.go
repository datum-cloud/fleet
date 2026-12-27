package custody

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestHungEventsDoNotHoldBackWipeStatus runs a pass's worth of step reports
// and a result while every Event create hangs until its context ends. The
// first change spends the pass's limit, the rest try no Event, and every
// status is still written with the caller's own context. The next pass
// records Events again.
func TestHungEventsDoNotHoldBackWipeStatus(t *testing.T) {
	const limit = 50 * time.Millisecond
	// The caller's own deadline stands in for a pass that never ends: a
	// create without its own limit hangs until then.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	callers, _ := ctx.Deadline()
	e := &env{t: t, ctx: ctx}
	logged := e.logs()

	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var objects []client.Object
	var wipes []*ops.DeviceWipe
	var states []*ops.DeviceCustody
	for n := range 3 {
		wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("wipe-example-%d", n)}}
		wipe.Spec.DeviceRef.Name = fmt.Sprintf("server-example-%d", n)
		wipe.Status.Phase = ops.PhaseAdmitted
		wipe.Status.Admission = &ops.OperationAdmission{Fence: 1}
		state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: wipe.Spec.DeviceRef.Name}}
		state.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: 1}
		objects, wipes, states = append(objects, wipe, state), append(wipes, wipe), append(states, state)
	}

	creates, conflicts := 0, 0
	api := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).WithStatusSubresource(&ops.DeviceWipe{}).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, under client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if _, ok := object.(*corev1.Event); !ok {
				return under.Create(ctx, object, options...)
			}
			creates++
			<-ctx.Done()
			return ctx.Err()
		},
		// The fake client takes a write under an ended context, which an API
		// server's client would not send.
		SubResourceUpdate: func(ctx context.Context, under client.Client, sub string, object client.Object, options ...client.SubResourceUpdateOption) error {
			if deadline, _ := ctx.Deadline(); ctx.Err() != nil || !deadline.Equal(callers) {
				t.Errorf("status write under a context ending %v (%v), want the caller's, ending %v", deadline, ctx.Err(), callers)
			}
			if conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(schema.GroupResource{Resource: "devicewipes"}, object.GetName(), nil)
			}
			return under.SubResource(sub).Update(ctx, object, options...)
		},
	}).Build()
	coordinator := &Coordinator{Client: api, Registry: testRegistry(t), Now: func() time.Time { return started }, eventTimeout: limit}
	status := func(n int) ops.OperationStatus {
		t.Helper()
		if err := api.Get(ctx, client.ObjectKeyFromObject(wipes[n]), wipes[n]); err != nil {
			t.Fatal(err)
		}
		return wipes[n].Status
	}
	// report accepts a step report and requires the status to show it.
	report := func(pass context.Context, n int, step string, sequence int64) {
		t.Helper()
		if err := coordinator.AcceptActivity(pass, "", SiteActivity{Device: states[n].Name, Operation: states[n].Spec.ActiveOperation.OperationReference, Fence: 1, Step: step,
			StepStartedAt: started, ReportedAt: started, Series: started, Sequence: sequence}); err != nil {
			t.Fatalf("the step report: %v", err)
		}
		if progress := status(n).Progress; progress == nil || progress.Step != step {
			t.Fatalf("progress = %+v, want %s", progress, step)
		}
	}
	tried := func(want int, when string) {
		t.Helper()
		if creates != want {
			t.Fatalf("%s: %d Event creates, want %d", when, creates, want)
		}
		creates = 0
	}

	pass := WithEventBudget(e.ctx)
	report(pass, 0, ops.WipeStepErasing, 1)
	tried(2, "the pass's first change")
	report(pass, 1, ops.WipeStepErasing, 1)

	// A result whose status write conflicts is copied again in the pass.
	ended := states[2].DeepCopy()
	ended.Spec.LastResult = &ops.OperationResult{OperationReference: ended.Spec.ActiveOperation.OperationReference, Fence: 1, Phase: ops.PhaseFailed, Reason: "Example", FinishedAt: metav1.NewTime(started)}
	ended.Spec.ActiveOperation = nil
	conflicts = 1
	for range 2 {
		if _, err := coordinator.copyStatus(pass, ended, nil); err != nil {
			t.Fatalf("the result: %v", err)
		}
	}
	if got := status(2).Phase; got != ops.PhaseFailed || conflicts != 0 {
		t.Fatalf("phase = %s with %d conflicts left, want Failed after one", got, conflicts)
	}
	tried(0, "the rest of the pass")
	if got := strings.Count(logged.String(), "the rest of this pass records none"); got != 1 {
		t.Fatalf("the skip was logged %d times, want once:\n%s", got, logged)
	}

	report(WithEventBudget(e.ctx), 0, ops.WipeStepVerifying, 2)
	tried(2, "the next pass")
	if ctx.Err() != nil {
		t.Fatal("the Events held the caller until its own deadline")
	}
}
