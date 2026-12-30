package staging

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
)

// eventWrites counts the Event creates through a consumer client, and with
// refuse set fails them, as an Activity outage would.
type eventWrites struct {
	mu      sync.Mutex
	creates []string
	refuse  bool
}

func (w *eventWrites) reasons() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.creates)
}

func withEventWrites(public client.Client, writes *eventWrites) client.Client {
	return interceptor.NewClient(public.(client.WithWatch), interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
		if event, ok := object.(*corev1.Event); ok {
			writes.mu.Lock()
			refuse := writes.refuse
			if !refuse {
				writes.creates = append(writes.creates, event.Reason)
			}
			writes.mu.Unlock()
			if refuse {
				return apierrors.NewServiceUnavailable("the events API is unavailable")
			}
		}
		return c.Create(ctx, object, opts...)
	}})
}

// resultEvents is every result Event in the consumer project, by reason.
func resultEvents(t *testing.T, ctx context.Context, public client.Reader) map[string][]corev1.Event {
	t.Helper()
	var list corev1.EventList
	if err := public.List(ctx, &list, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	found := map[string][]corev1.Event{}
	for _, event := range list.Items {
		if event.Source.Component == manager.PowerEventReporter {
			found[event.Reason] = append(found[event.Reason], event)
		}
	}
	return found
}

// TestInstallResultsAreRecordedOnceOnTheMachine installs, reinstalls and
// fails a reinstall. Each ending, and the replacement of the first install,
// is one Event on the Machine that relates its Installation and carries what
// its History sentence needs. Reconciling again, and a restarted manager,
// record none twice: the Event is read by name before it is created.
func TestInstallResultsAreRecordedOnceOnTheMachine(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	writes := &eventWrites{}
	restart := func() {
		i.handler = InstallationHandler{Handler: s.handlerFor(withEventWrites(i.public, writes), i.project), Images: i.handler.Images}
	}
	restart()
	machine := i.bound("history")
	first := i.ask(machine, imageName, "")
	first.Spec.Creator = &fleetv1.MachineCreator{Username: "alice@example.com", UID: "user-3f9a"}
	if err := i.public.Update(i.ctx, first); err != nil {
		t.Fatal(err)
	}
	i.finish(first, InstallationReady)
	for range 3 {
		i.reconcile(first)
	}
	restart()
	i.reconcile(first)

	found := resultEvents(t, i.ctx, i.public)
	if len(found) != 1 || len(found[manager.EventInstallSucceeded]) != 1 {
		t.Fatalf("after one install: %v", found)
	}
	succeeded := found[manager.EventInstallSucceeded][0]
	ended := i.current(first)
	if got := succeeded.InvolvedObject; got.Kind != "Machine" || got.Name != machine.Name || got.UID != machine.UID || got.Namespace != "default" {
		t.Fatalf("regarding = %+v", got)
	}
	if got := succeeded.Related; got == nil || got.Kind != "Installation" || got.Name != first.Name || got.UID != first.UID {
		t.Fatalf("related = %+v", got)
	}
	annotations := succeeded.Annotations
	if annotations[manager.AnnotationRequester] != "alice@example.com" || annotations[manager.AnnotationRequesterUID] != "user-3f9a" ||
		annotations[manager.AnnotationImageDisplayName] != imageDisplayName || annotations[manager.AnnotationReinstall] != "false" {
		t.Fatalf("annotations = %v", annotations)
	}
	var steps []fleetv1.InstallationStep
	if err := json.Unmarshal([]byte(annotations[manager.AnnotationSteps]), &steps); err != nil || len(steps) != len(fleetv1.InstallSteps) || steps[0].Name != fleetv1.InstallStepWaitingForSite {
		t.Fatalf("steps = %s, %v", annotations[manager.AnnotationSteps], err)
	}
	if succeeded.Type != corev1.EventTypeNormal || succeeded.ReportingController != manager.PowerEventReporter || !succeeded.LastTimestamp.Equal(ended.Status.CompletedAt) {
		t.Fatalf("event = %+v, completed %v", succeeded, ended.Status.CompletedAt)
	}
	event, _ := manager.InstallResult(ended, &ended.Status)
	if succeeded.Name != event.Name() || succeeded.UID != event.UID() {
		t.Fatalf("event %s/%s, want the derived %s/%s", succeeded.Name, succeeded.UID, event.Name(), event.UID())
	}

	// A reinstall succeeds and replaces the first install.
	second := i.ask(machine, imageName, first.Name)
	i.finish(second, InstallationReady)
	i.reconcile(first)
	i.reconcile(first)
	if phase := i.current(first).Status.Phase; phase != InstallationReplaced {
		t.Fatalf("the first install is %s", phase)
	}

	// A second reinstall fails.
	third := i.ask(machine, imageName, second.Name)
	i.reconcile(third)
	i.until("the reinstall is admitted", func() bool { return i.operationFor(machine, third).Status.Admission != nil })
	operation := i.operationFor(machine, third)
	admission, fence := operation.Status.Admission, operation.Status.Fence
	operation.Status = endedStatus(ops.PhaseFailed, custody.ReasonStepFailed, true)
	operation.Status.Admission, operation.Status.Fence = admission, fence
	if err := i.admin.Status().Update(i.ctx, operation); err != nil {
		t.Fatal(err)
	}
	i.reconcile(third)
	restart()
	for _, installation := range []*fleetv1.Installation{first, second, third, first, second, third} {
		i.reconcile(installation)
	}

	found = resultEvents(t, i.ctx, i.public)
	if len(found[manager.EventInstallSucceeded]) != 2 || len(found[manager.EventInstallReplaced]) != 1 || len(found[manager.EventInstallFailed]) != 1 || len(found) != 3 {
		t.Fatalf("events = %v", found)
	}
	if created := writes.reasons(); len(created) != 4 {
		t.Fatalf("Event creates = %v, want 4", created)
	}
	for _, event := range found[manager.EventInstallSucceeded] {
		if want := event.Related.Name == second.Name; (event.Annotations[manager.AnnotationReinstall] == "true") != want {
			t.Fatalf("%s: reinstall %q", event.Related.Name, event.Annotations[manager.AnnotationReinstall])
		}
	}
	if replaced := found[manager.EventInstallReplaced][0]; replaced.Related.Name != first.Name || !replaced.LastTimestamp.Equal(i.current(first).Status.ReplacedAt) {
		t.Fatalf("replaced = %+v", replaced)
	}
	if failed := found[manager.EventInstallFailed][0]; failed.Related.Name != third.Name || failed.Type != corev1.EventTypeWarning || failed.Annotations[manager.AnnotationReinstall] != "true" {
		t.Fatalf("failed = %+v", failed)
	}
	// The sentence says no software detail and no object name.
	for _, events := range found {
		for _, event := range events {
			for _, internal := range []string{"Fleet", first.Name, second.Name, third.Name, string(machine.UID), imageName} {
				if strings.Contains(event.Message, internal) {
					t.Fatalf("%s: %q names %s", event.Reason, event.Message, internal)
				}
			}
		}
	}
}

// TestAnInstallResultWaitsForItsEventNoLongerThanTheHold makes the events API
// fail. The status that records how the install ended waits for the Event,
// then is written without it once resultHold has passed since the first
// failure.
func TestAnInstallResultWaitsForItsEventNoLongerThanTheHold(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("held")
	installation := i.ask(machine, imageName, "")
	writes := &eventWrites{refuse: true}
	clock := time.Now()
	handler := InstallationHandler{Handler: s.handlerFor(withEventWrites(i.public, writes), i.project), Images: i.handler.Images}
	handler.Now = func() time.Time { return clock }
	request := i.request(installation)
	var held error
	i.until("the result waits for its Event", func() bool {
		out := handler.ReconcileEvent(i.ctx, request)
		held = out.RetryError
		return held != nil && strings.Contains(held.Error(), "is not recorded yet")
	})
	if phase := i.current(installation).Status.Phase; final(phase) {
		t.Fatalf("the result was written before its Event: %s", phase)
	}
	clock = clock.Add(resultHold - time.Second)
	if out := handler.ReconcileEvent(i.ctx, request); out.RetryError == nil || final(i.current(installation).Status.Phase) {
		t.Fatalf("the result was written within the hold: %v", out.RetryError)
	}
	clock = clock.Add(2 * time.Second)
	if out := handler.ReconcileEvent(i.ctx, request); out.RetryError != nil {
		t.Fatal(out.RetryError)
	}
	if phase := i.current(installation).Status.Phase; phase != InstallationReady {
		t.Fatalf("after the hold: %s", phase)
	}
	// The Event is lost; the result is not, and nothing tries again.
	writes.mu.Lock()
	writes.refuse = false
	writes.mu.Unlock()
	i.handler = handler
	i.reconcile(installation)
	if found := resultEvents(t, i.ctx, i.public); len(found) != 0 {
		t.Fatalf("events = %v", found)
	}
}

// TestAReleaseRecordsTheEraseAndItsEndBeforeTheMachineGoes releases a Machine
// whose wipe succeeds. DisksErased and Released are each recorded once, both
// before the finalizer is removed.
func TestAReleaseRecordsTheEraseAndItsEndBeforeTheMachineGoes(t *testing.T) {
	s := startStack(t)
	s.server(1)
	claim := s.claim("released")
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	writes := &eventWrites{}
	var early []string
	public := interceptor.NewClient(withEventWrites(s.public, writes).(client.WithWatch), interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.UpdateOption) error {
		if machine, ok := object.(*fleetv1.Machine); ok && !slices.Contains(machine.Finalizers, allocation.MachineFinalizer) {
			if created := writes.reasons(); !slices.Contains(created, manager.EventReleased) || !slices.Contains(created, manager.EventDisksErased) {
				early = append(early, strings.Join(created, ","))
			}
		}
		return c.Update(ctx, object, opts...)
	}})
	handler := s.handlerFor(public, consumerProject)
	s.until("the Machine is gone", func() bool {
		handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
		return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}))
	})
	if len(early) != 0 {
		t.Fatalf("the finalizer was removed after only %v", early)
	}
	// A restarted manager finds nothing left to record.
	handler = s.handlerFor(public, consumerProject)
	handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	found := resultEvents(t, s.ctx, s.public)
	if len(found) != 2 || len(found[manager.EventDisksErased]) != 1 || len(found[manager.EventReleased]) != 1 || len(writes.reasons()) != 2 {
		t.Fatalf("events = %v, creates %v", found, writes.reasons())
	}
	for _, event := range append(found[manager.EventDisksErased], found[manager.EventReleased]...) {
		if event.InvolvedObject.Name != claim.Name || event.InvolvedObject.UID != claim.UID || event.Related != nil {
			t.Fatalf("%s regards %+v, relates %+v", event.Reason, event.InvolvedObject, event.Related)
		}
	}
	var steps []fleetv1.InstallationStep
	if err := json.Unmarshal([]byte(found[manager.EventDisksErased][0].Annotations[manager.AnnotationSteps]), &steps); err != nil || len(steps) != 4 || steps[3].Name != fleetv1.EraseStepVerifying {
		t.Fatalf("erase steps = %+v, %v", steps, err)
	}
}

// TestAResultEventIsHeldThenGivenUp checks the hold on its own: a failed
// Event is retried until resultHold has passed since its first failure, a
// written one forgets it, and a handler without a hold record gives up at
// once.
func TestAResultEventIsHeldThenGivenUp(t *testing.T) {
	failing := errors.New("the events API is unavailable")
	public := fake.NewClientBuilder().WithScheme(stackScheme(t)).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
		return failing
	}}).Build()
	clock := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	handler := Handler{Public: public, Live: public, Now: func() time.Time { return clock }, resultHolds: &sync.Map{}}
	event := manager.ReleasedResult(&fleetv1.Machine{}, clock)
	event.Namespace, event.Machine, event.MachineUID = "default", "web-1", "0b6d9c4e-1f2a-4c3d-8e5f-7a9b0c1d2e3f"
	ctx := context.Background()
	if err := handler.recordResult(ctx, event); !errors.Is(err, failing) {
		t.Fatalf("first failure: %v", err)
	}
	clock = clock.Add(resultHold - time.Second)
	if err := handler.recordResult(ctx, event); !errors.Is(err, failing) {
		t.Fatalf("within the hold: %v", err)
	}
	clock = clock.Add(time.Second)
	if err := handler.recordResult(ctx, event); err != nil {
		t.Fatalf("after the hold: %v", err)
	}
	// Given up, the next failure starts a new hold.
	if err := handler.recordResult(ctx, event); !errors.Is(err, failing) {
		t.Fatalf("a later failure: %v", err)
	}
	handler.resultHolds = nil
	if err := handler.recordResult(ctx, event); err != nil {
		t.Fatalf("without a hold record: %v", err)
	}
}

// TestAFailedResultWriteRecordsItsEventOnce fails the status write that
// records how an install ended, after its Event was written. The retry finds
// the Event by name and records no second one.
func TestAFailedResultWriteRecordsItsEventOnce(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("retried")
	installation := i.ask(machine, imageName, "")
	writes := &eventWrites{}
	failed := false
	public := interceptor.NewClient(withEventWrites(i.public, writes).(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if ended, ok := object.(*fleetv1.Installation); ok && ended.Status.Outcome != nil && !failed {
			failed = true
			return apierrors.NewConflict(fleetv1.GroupVersion.WithResource("installations").GroupResource(), ended.Name, errors.New("synthetic conflict"))
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}})
	handler := InstallationHandler{Handler: s.handlerFor(public, i.project), Images: i.handler.Images}
	i.until("the Installation is Ready", func() bool {
		handler.ReconcileEvent(i.ctx, i.request(installation))
		return i.current(installation).Status.Phase == InstallationReady
	})
	if !failed {
		t.Fatal("the result write never failed")
	}
	if found, created := resultEvents(t, i.ctx, i.public), writes.reasons(); len(found[manager.EventInstallSucceeded]) != 1 || len(created) != 1 {
		t.Fatalf("events = %v, creates %v", found, created)
	}
}
