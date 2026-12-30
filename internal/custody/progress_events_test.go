package custody

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
// first change's Event on the wipe spends the pass's limit, so its Event on
// the Device and the rest of the pass try none, and every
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
	report(pass, 0, ops.StepErasing, 1)
	tried(1, "the pass's first change")
	report(pass, 1, ops.StepErasing, 1)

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

	report(WithEventBudget(e.ctx), 0, ops.StepVerifying, 2)
	tried(1, "the next pass")
	if ctx.Err() != nil {
		t.Fatal("the Events held the caller until its own deadline")
	}
}

// miloEvents stands in for Milo's Events API, which does not refuse a second
// Event of one name: every create stores a copy. A read by name finds any.
type miloEvents struct {
	stored map[string][]corev1.Event
	// readErr, while set, fails every read by name.
	readErr error
}

func (m *miloEvents) funcs(status func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, under client.WithWatch, object client.Object, options ...client.CreateOption) error {
			event, ok := object.(*corev1.Event)
			if !ok {
				return under.Create(ctx, object, options...)
			}
			m.stored[event.Name] = append(m.stored[event.Name], *event.DeepCopy())
			return nil
		},
		Get: func(ctx context.Context, under client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, ok := object.(*corev1.Event); !ok {
				return under.Get(ctx, key, object, options...)
			}
			if m.readErr != nil {
				return m.readErr
			}
			if copies := m.stored[key.Name]; len(copies) > 0 {
				copies[0].DeepCopyInto(object.(*corev1.Event))
				return nil
			}
			return apierrors.NewNotFound(schema.GroupResource{Resource: "events"}, key.Name)
		},
		SubResourceUpdate: status,
	}
}

// TestEachStepEventIsRecordedOnce runs the passes that write a step Event
// again before the status holds it: a pass whose status write conflicts, a
// restarted coordinator, and a status write that fails. Against an Events
// API that keeps every copy, each step and each end still records one Event
// on the wipe and one on its Device, named and identified the same way by
// every coordinator.
func TestEachStepEventIsRecordedOnce(t *testing.T) {
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	type setup struct {
		api   client.WithWatch
		milo  *miloEvents
		wipe  *ops.DeviceWipe
		state *ops.DeviceCustody
		// fail is the status write's error for the next writes, one each.
		fail *[]error
		new  func() *Coordinator
	}
	start := func(t *testing.T) setup {
		wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "wipe-example", UID: "11111111-2222-4333-8444-555555555555"}}
		wipe.Spec.DeviceRef.Name = "server-example"
		wipe.Status.Phase = ops.PhaseAdmitted
		wipe.Status.Admission = &ops.OperationAdmission{Fence: 1}
		state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: wipe.Spec.DeviceRef.Name, Labels: map[string]string{ops.LabelDeviceUID: "66666666-7777-4888-9999-000000000000"}}}
		state.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: 1}
		milo := &miloEvents{stored: map[string][]corev1.Event{}}
		var fail []error
		api := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(wipe, state).WithStatusSubresource(&ops.DeviceWipe{}).
			WithInterceptorFuncs(milo.funcs(func(ctx context.Context, under client.Client, sub string, object client.Object, options ...client.SubResourceUpdateOption) error {
				if len(fail) > 0 {
					err := fail[0]
					fail = fail[1:]
					return err
				}
				return under.SubResource(sub).Update(ctx, object, options...)
			})).Build()
		registry := testRegistry(t)
		return setup{api: api, milo: milo, wipe: wipe, state: state, fail: &fail, new: func() *Coordinator {
			return &Coordinator{Client: api, Registry: registry, Now: func() time.Time { return started }}
		}}
	}
	activity := func(s setup, step string, sequence int64, at time.Time) SiteActivity {
		return SiteActivity{Device: s.state.Name, Operation: s.state.Spec.ActiveOperation.OperationReference, Fence: 1, Step: step,
			StepStartedAt: at, ReportedAt: at, Series: started, Sequence: sequence}
	}
	progress := func(t *testing.T, s setup) *ops.OperationProgress {
		t.Helper()
		wipe := &ops.DeviceWipe{}
		if err := s.api.Get(t.Context(), client.ObjectKeyFromObject(s.wipe), wipe); err != nil {
			t.Fatal(err)
		}
		return wipe.Status.Progress
	}
	// once requires one Event on the wipe and one on its Device for each
	// key, each stored once with the name and UID the key derives, and no
	// other Event.
	once := func(t *testing.T, s setup, keys ...string) {
		t.Helper()
		for _, key := range keys {
			for _, regarding := range []string{"DeviceWipe", "Device"} {
				name, uid := eventIdentity("DeviceWipe", s.wipe.Name, regarding, key)
				copies := s.milo.stored[name]
				if len(copies) != 1 || copies[0].UID != uid || copies[0].InvolvedObject.Kind != regarding {
					t.Errorf("%s Event %s on the %s: %d copies %+v, want one with UID %s", key, name, regarding, len(copies), copies, uid)
				}
			}
		}
		if len(s.milo.stored) != 2*len(keys) {
			t.Fatalf("%d Events stored, want %d", len(s.milo.stored), 2*len(keys))
		}
	}
	step := func(name string, at time.Time) string {
		return "step." + name + ".1." + strconv.FormatInt(at.Unix(), 10)
	}

	t.Run("a repeated pass", func(t *testing.T) {
		s := start(t)
		coordinator := s.new()
		*s.fail = []error{apierrors.NewConflict(schema.GroupResource{Resource: "devicewipes"}, s.wipe.Name, nil)}
		for range 2 {
			if err := coordinator.AcceptActivity(WithEventBudget(t.Context()), "", activity(s, ops.StepErasing, 1, started)); err != nil {
				t.Fatal(err)
			}
		}
		if got := progress(t, s); got == nil || got.Step != ops.StepErasing {
			t.Fatalf("progress = %+v, want Erasing", got)
		}
		ended := s.state.DeepCopy()
		ended.Spec.LastResult = &ops.OperationResult{OperationReference: ended.Spec.ActiveOperation.OperationReference, Fence: 1, Phase: ops.PhaseFailed, Reason: "Example", FinishedAt: metav1.NewTime(started)}
		ended.Spec.ActiveOperation = nil
		*s.fail = []error{apierrors.NewConflict(schema.GroupResource{Resource: "devicewipes"}, s.wipe.Name, nil)}
		for range 2 {
			if _, err := coordinator.copyStatus(WithEventBudget(t.Context()), ended, nil); err != nil {
				t.Fatal(err)
			}
		}
		once(t, s, step(ops.StepErasing, started), "end.1")
	})

	t.Run("a coordinator restart", func(t *testing.T) {
		s := start(t)
		*s.fail = []error{apierrors.NewConflict(schema.GroupResource{Resource: "devicewipes"}, s.wipe.Name, nil)}
		if err := s.new().AcceptActivity(WithEventBudget(t.Context()), "", activity(s, ops.StepPoweringOff, 1, started)); err != nil {
			t.Fatal(err)
		}
		// The restarted coordinator keeps nothing from the first one.
		if err := s.new().AcceptActivity(WithEventBudget(t.Context()), "", activity(s, ops.StepPoweringOff, 1, started)); err != nil {
			t.Fatal(err)
		}
		if got := progress(t, s); got == nil || got.Step != ops.StepPoweringOff {
			t.Fatalf("progress = %+v, want PoweringOff", got)
		}
		if err := s.new().AcceptActivity(WithEventBudget(t.Context()), "", activity(s, ops.StepErasing, 2, started.Add(time.Minute))); err != nil {
			t.Fatal(err)
		}
		once(t, s, step(ops.StepPoweringOff, started), step(ops.StepErasing, started.Add(time.Minute)))
	})

	t.Run("a failed status write", func(t *testing.T) {
		s := start(t)
		coordinator := s.new()
		*s.fail = []error{apierrors.NewServiceUnavailable("the API server is unavailable"), errors.New("the connection closed")}
		for range 2 {
			if err := coordinator.AcceptActivity(WithEventBudget(t.Context()), "", activity(s, ops.StepErasing, 1, started)); err == nil {
				t.Fatal("a failed status write returned nil")
			}
		}
		if got := progress(t, s); got != nil {
			t.Fatalf("progress = %+v after failed writes, want none", got)
		}
		if err := coordinator.AcceptActivity(WithEventBudget(t.Context()), "", activity(s, ops.StepErasing, 1, started)); err != nil {
			t.Fatal(err)
		}
		once(t, s, step(ops.StepErasing, started))
	})

	t.Run("an Event whose read fails is skipped", func(t *testing.T) {
		s := start(t)
		s.milo.readErr = apierrors.NewServiceUnavailable("the Events API is unavailable")
		if err := s.new().AcceptActivity(WithEventBudget(t.Context()), "", activity(s, ops.StepErasing, 1, started)); err != nil {
			t.Fatal(err)
		}
		if got := progress(t, s); got == nil || got.Step != ops.StepErasing {
			t.Fatalf("progress = %+v, want the report written", got)
		}
		once(t, s)
	})
}
