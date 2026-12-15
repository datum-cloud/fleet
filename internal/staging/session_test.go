package staging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
)

// servingGateway stands in for the site's session gateway. It publishes
// the example connection as progress, as the gateway does once the relay
// holds its route, then serves until it is stopped or reaches its
// deadline. At its deadline it reports one proven power cycle, so a result
// carries a step.
type servingGateway struct{}

func (servingGateway) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (servingGateway) Run(ctx context.Context, work *site.Work) (any, error) {
	connection := ops.SessionConnection{Route: exampleConnection.RouteID, GatewayPin: exampleConnection.GatewayPin}
	if err := work.Publish(ops.PhaseDispatched, ops.SessionEvidence{Connection: &connection}); err != nil {
		return nil, err
	}
	<-ctx.Done()
	if site.DeadlinePassed(ctx) {
		return ops.SessionEvidence{Commands: []ops.SessionCommandEvidence{{Command: ops.SessionPowerCycle, SentAt: metav1.Now(), Proven: true}}}, nil
	}
	return nil, context.Cause(ctx)
}

func (servingGateway) ObserveStep(context.Context, *site.Work, string, json.RawMessage) (bool, error) {
	return true, nil
}

func (servingGateway) Stopped(*site.Work, []site.SettledStep) (any, error) {
	return ops.SessionEvidence{}, nil
}

// reportedGateways is the site's report of where a session's gateway
// listens, for every operation the coordinator admitted.
type reportedGateways struct{}

var exampleConnection = fleetv1.SessionConnection{
	RelayURLs:  []string{"https://relay.example.invalid"},
	RouteID:    "route-example-0123456789",
	GatewayPin: strings.Repeat("ab", 32),
}

func (reportedGateways) Gateway(_ context.Context, operation *ops.DeviceManagementSession) (SessionGateway, bool, error) {
	if operation.Status.AdmittedAt == nil {
		return SessionGateway{}, false, nil
	}
	return SessionGateway{Fence: operation.Status.Fence, Connection: exampleConnection}, true, nil
}

// sessions is one consumer project that opens management sessions. Its
// API records every session status it writes, in order.
type sessions struct {
	*stack
	public   client.Client
	handler  SessionHandler
	machines Handler
	n        int

	mu      sync.Mutex
	written []fleetv1.MachineManagementSessionStatus
}

// sessioner offers every session profile on the stack's offering, then
// returns a consumer project that opens sessions.
func (s *stack) sessioner(access fleetv1.AccessPolicy) *sessions {
	s.t.Helper()
	s.setAccess(access)
	x := &sessions{stack: s}
	var uids int
	x.public = fake.NewClientBuilder().WithScheme(stackScheme(s.t)).
		WithStatusSubresource(&fleetv1.Machine{}, &fleetv1.MachineClass{}, &fleetv1.MachineProfile{}, &fleetv1.MachineManagementSession{}).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID("namespace-" + consumerProject.UID)}}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
				if object.GetGeneration() == 0 {
					object.SetGeneration(1)
				}
				if object.GetUID() == "" {
					uids++
					object.SetUID(types.UID(uid(3000 + uids)))
				}
				return c.Create(ctx, object, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, object client.Object, opts ...client.SubResourceUpdateOption) error {
				if session, ok := object.(*fleetv1.MachineManagementSession); ok {
					x.mu.Lock()
					x.written = append(x.written, session.DeepCopyObject().(*fleetv1.MachineManagementSession).Status)
					x.mu.Unlock()
				}
				return c.SubResource(subresource).Update(ctx, object, opts...)
			},
		}).Build()
	s.publish(x.public, consumerProject)
	handler := s.handlerFor(x.public, consumerProject)
	x.machines = handler
	x.handler = SessionHandler{Handler: handler, Gateways: reportedGateways{}}
	return x
}

// setAccess sets the management access of the stack's offering.
func (s *stack) setAccess(access fleetv1.AccessPolicy) {
	s.t.Helper()
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(s.offering), s.offering); err != nil {
		s.t.Fatal(err)
	}
	s.offering.Spec.Access = access
	if err := s.admin.Update(s.ctx, s.offering); err != nil {
		s.t.Fatal(err)
	}
}

// setAccess changes the offering's access and publishes the change to the
// consumer, as the publisher does on an offering event.
func (x *sessions) setAccess(access fleetv1.AccessPolicy) {
	x.t.Helper()
	x.stack.setAccess(access)
	x.publish(x.public, consumerProject)
}

var everyProfile = fleetv1.AccessPolicy{PowerControl: true, ManagementSessionProfiles: ops.ManagementProfiles}

// bound allocates a Machine to a free server.
func (x *sessions) bound(name string) *fleetv1.Machine {
	x.t.Helper()
	machine := x.claimIn(x.public, name, profileName)
	drive(x.t, x.ctx, x.machines, consumerProject, machine, 2)
	machine = x.getIn(x.public, machine)
	if machine.Status.Phase != "Ready" {
		x.t.Fatalf("machine %s is %s: %+v", name, machine.Status.Phase, machine.Status.Conditions)
	}
	return machine
}

func (x *sessions) open(machine string, profile ops.ManagementProfile, ttl time.Duration) *fleetv1.MachineManagementSession {
	x.t.Helper()
	x.n++
	session := &fleetv1.MachineManagementSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("%s-session-%d", machine, x.n)}, Spec: fleetv1.MachineManagementSessionSpec{
		MachineRef: fleetv1.MachineReference{Name: machine}, Profile: profile, ClientPublicKey: "ed25519:" + strings.Repeat("A", 43) + "=", TTL: &metav1.Duration{Duration: ttl},
	}}
	if err := x.public.Create(x.ctx, session); err != nil {
		x.t.Fatal(err)
	}
	return session
}

func (x *sessions) request(session *fleetv1.MachineManagementSession) manager.ProjectRequest {
	return manager.ProjectRequest{AuthorityID: consumerProject.AuthorityID, ProjectUID: consumerProject.UID, Namespace: session.Namespace, Name: session.Name, UID: session.UID}
}

func (x *sessions) reconcile(session *fleetv1.MachineManagementSession) {
	x.t.Helper()
	if out := x.handler.ReconcileEvent(x.ctx, x.request(session)); out.RetryError != nil {
		x.t.Fatal(out.RetryError)
	}
}

// current reads the session, or nil once it is gone.
func (x *sessions) current(session *fleetv1.MachineManagementSession) *fleetv1.MachineManagementSession {
	x.t.Helper()
	current := &fleetv1.MachineManagementSession{}
	if err := x.public.Get(x.ctx, client.ObjectKeyFromObject(session), current); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		x.t.Fatal(err)
	}
	return current
}

func (x *sessions) operations() []ops.DeviceManagementSession {
	x.t.Helper()
	var list ops.DeviceManagementSessionList
	if err := x.admin.List(x.ctx, &list, client.InNamespace(providerNamespace)); err != nil {
		x.t.Fatal(err)
	}
	return list.Items
}

func (x *sessions) operation(session *fleetv1.MachineManagementSession) *ops.DeviceManagementSession {
	x.t.Helper()
	operation, err := x.allocator.Session(x.ctx, consumerProject.UID, session.UID)
	if err != nil {
		x.t.Fatal(err)
	}
	return operation
}

// until runs the handler and coordinator passes until the session's phase
// is one of those given.
func (x *sessions) until(session *fleetv1.MachineManagementSession, phases ...string) *fleetv1.MachineManagementSession {
	x.t.Helper()
	var current *fleetv1.MachineManagementSession
	x.stack.until("the session is "+strings.Join(phases, " or "), func() bool {
		x.reconcile(session)
		current = x.current(session)
		return current != nil && slices.Contains(phases, current.Status.Phase)
	})
	return current
}

func readyReason(t *testing.T, session *fleetv1.MachineManagementSession) string {
	t.Helper()
	ready := apiMeta.FindStatusCondition(session.Status.Conditions, "Ready")
	if ready == nil {
		t.Fatalf("no Ready condition: %+v", session.Status)
	}
	return ready.Reason
}

// assertPrivate fails when a customer's status names anything of the
// provider's: its project, its namespace, the Device, the allocation, the
// operation, or the BMC.
func (x *sessions) assertPrivate(session *fleetv1.MachineManagementSession) {
	x.t.Helper()
	data, err := json.Marshal(session.Status)
	if err != nil {
		x.t.Fatal(err)
	}
	private := []string{providerProject.RouteName, providerNamespace, "server-example", "192.0.2.", "alloc-", "-session-1", "custody", "fence"}
	for _, operation := range x.operations() {
		private = append(private, operation.Name, operation.Spec.DeviceRef.Name, operation.Spec.Authority.AllocationRef.Name)
	}
	for _, word := range private {
		if strings.Contains(strings.ToLower(string(data)), strings.ToLower(word)) {
			x.t.Errorf("the customer's status names %q: %s", word, data)
		}
	}
}

func TestSessionMirrorsItsOperation(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileBoot, time.Hour)

	x.reconcile(session)
	x.reconcile(session)
	created := x.operations()
	if len(created) != 1 {
		t.Fatalf("operations after two reconciles = %d, want 1", len(created))
	}
	held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, machine))
	if err != nil || held == nil {
		t.Fatalf("allocation = %v, %v", held, err)
	}
	operation := created[0]
	if operation.Name != custody.SessionName(held.Name, 1) || operation.Spec.Profile != ops.ProfileBoot || operation.Spec.TTL.Duration != time.Hour ||
		operation.Spec.ClientPublicKey != session.Spec.ClientPublicKey || operation.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("operation = %s %+v", operation.Name, operation.Spec)
	}
	if operation.Labels[fleetv1.LabelSessionUID] != string(session.UID) || operation.Labels[fleetv1.LabelConsumerUID] != string(consumerProject.UID) {
		t.Fatalf("operation labels = %v", operation.Labels)
	}
	pending := x.current(session)
	if !slices.Contains(pending.Finalizers, fleetv1.SessionFinalizer) || pending.Status.Phase != fleetv1.SessionPending || pending.Status.Connection != nil {
		t.Fatalf("before admission: finalizers %v, status %+v", pending.Finalizers, pending.Status)
	}

	ready := x.until(session, fleetv1.SessionReady)
	admitted := x.operation(session)
	if ready.Status.Connection == nil || ready.Status.Connection.GatewayPin != exampleConnection.GatewayPin || ready.Status.Connection.RouteID != exampleConnection.RouteID ||
		!slices.Equal(ready.Status.Connection.RelayURLs, exampleConnection.RelayURLs) {
		t.Fatalf("connection = %+v", ready.Status.Connection)
	}
	if ready.Status.ExpiresAt == nil || !ready.Status.ExpiresAt.Equal(admitted.Status.Deadline) {
		t.Fatalf("expiresAt %v, deadline %v", ready.Status.ExpiresAt, admitted.Status.Deadline)
	}
	if readyReason(t, ready) != SessionReasonConnectable {
		t.Fatalf("Ready = %+v", ready.Status.Conditions)
	}
	x.assertPrivate(ready)

	// A real consumer API server accepts the status the handler wrote.
	remote := &fleetv1.MachineManagementSession{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: ready.Name}, Spec: ready.Spec}
	s.create(remote)
	remote.Status = ready.Status
	if err := s.admin.Status().Update(s.ctx, remote); err != nil {
		t.Fatalf("session status rejected by the schema: %v", err)
	}
	if len(x.operations()) != 1 {
		t.Fatalf("operations = %d, want 1", len(x.operations()))
	}
}

func TestDeletingASessionStopsItAndRecordsItsResultFirst(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	// Discovery reads the server again after the allocation's commissioning,
	// so its power is known before the session.
	time.Sleep(1100 * time.Millisecond)
	if err := fixture.Discover(s.ctx, s.admin, s.servers, time.Now()); err != nil {
		t.Fatal(err)
	}
	owner := machineIdentity(consumerProject, machine)
	if err := manager.ProjectPower(s.ctx, x.public, s.admin, providerNamespace, owner); err != nil {
		t.Fatal(err)
	}
	if power := x.getIn(x.public, machine).Status.Power; power == nil || power.State != "Off" {
		t.Fatalf("power before the session = %+v", power)
	}
	session := x.open(machine.Name, ops.ProfilePower, time.Hour)
	x.until(session, fleetv1.SessionReady)

	if err := x.public.Delete(s.ctx, x.current(session)); err != nil {
		t.Fatal(err)
	}
	x.reconcile(session)
	ending := x.current(session)
	if ending == nil || ending.Status.Phase != fleetv1.SessionEnding || ending.Status.Connection != nil || readyReason(t, ending) != SessionReasonEnding {
		t.Fatalf("after delete: %+v", ending)
	}
	if operation := x.operation(session); !operation.Spec.StopRequested {
		t.Fatalf("the operation was not asked to stop: %+v", operation.Spec)
	}
	s.until("the session is gone", func() bool {
		x.reconcile(session)
		return x.current(session) == nil
	})
	x.mu.Lock()
	last := x.written[len(x.written)-1]
	x.mu.Unlock()
	if last.Phase != fleetv1.SessionEnded || last.Result == nil || last.Result.Outcome != fleetv1.SessionSucceeded || last.Result.Reason != custody.ReasonStopped || last.Result.EndedAt == nil {
		t.Fatalf("last status written before the session went: %+v", last)
	}
	if operation := x.operation(session); operation.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("operation = %+v", operation.Status)
	}
	// The session proved no power state, so the Machine's power is unknown
	// until discovery reads the server again.
	if err := manager.ProjectPower(s.ctx, x.public, s.admin, providerNamespace, owner); err != nil {
		t.Fatal(err)
	}
	if power := x.getIn(x.public, machine).Status.Power; power == nil || power.State != "Unknown" {
		t.Fatalf("power after the session = %+v", power)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := fixture.Discover(s.ctx, s.admin, s.servers, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := manager.ProjectPower(s.ctx, x.public, s.admin, providerNamespace, owner); err != nil {
		t.Fatal(err)
	}
	if power := x.getIn(x.public, machine).Status.Power; power == nil || power.State != "Off" {
		t.Fatalf("power after discovery read it again = %+v", power)
	}
}

func TestDeletingASessionBeforeAdmissionCancelsIt(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileObserve, 15*time.Minute)
	// No coordinator pass runs, so the operation is still pending.
	x.reconcile(session)
	if operation := x.operation(session); operation == nil || operation.Status.Phase.Ended() || operation.Status.AdmittedAt != nil {
		t.Fatalf("operation = %+v", operation)
	}
	if err := x.public.Delete(s.ctx, x.current(session)); err != nil {
		t.Fatal(err)
	}
	x.reconcile(session)
	s.until("the session is gone", func() bool {
		x.reconcile(session)
		return x.current(session) == nil
	})
	operation := x.operation(session)
	if operation.Status.Phase != ops.PhaseCancelled || operation.Status.Reason != custody.ReasonStopped || operation.Status.AdmittedAt != nil {
		t.Fatalf("operation = %+v", operation.Status)
	}
	x.mu.Lock()
	last := x.written[len(x.written)-1]
	x.mu.Unlock()
	if last.Phase != fleetv1.SessionEnded || last.Result.Outcome != fleetv1.SessionCancelled || last.Result.Reason != custody.ReasonStopped {
		t.Fatalf("last status = %+v", last)
	}
}

func TestAForcedDeleteStillStopsTheSession(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileBoot, time.Hour)
	x.until(session, fleetv1.SessionReady)
	// Someone with update access removes the finalizer, then deletes.
	current := x.current(session)
	current.Finalizers = nil
	if err := x.public.Update(s.ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := x.public.Delete(s.ctx, current); err != nil {
		t.Fatal(err)
	}
	x.reconcile(session)
	if operation := x.operation(session); !operation.Spec.StopRequested {
		t.Fatalf("the operation of a removed session was not stopped: %+v", operation.Spec)
	}
	s.until("the operation ends", func() bool { return x.operation(session).Status.Phase.Ended() })
}

func TestDeletingTheMachineEndsItsSession(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileBoot, time.Hour)
	x.until(session, fleetv1.SessionReady)

	if err := x.public.Delete(s.ctx, x.getIn(x.public, machine)); err != nil {
		t.Fatal(err)
	}
	var phases []string
	s.until("the session ended", func() bool {
		if out := x.machines.ReconcileEvent(s.ctx, projectRequest(consumerProject, machine)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		x.reconcile(session)
		current := x.current(session)
		if len(phases) == 0 || phases[len(phases)-1] != current.Status.Phase {
			phases = append(phases, current.Status.Phase)
		}
		return current.Status.Phase == fleetv1.SessionEnded
	})
	ended := x.current(session)
	if ended.Status.Result.Outcome != fleetv1.SessionSucceeded || ended.Status.Result.Reason != custody.ReasonStopped || ended.Status.Connection != nil {
		t.Fatalf("result = %+v", ended.Status)
	}
	if !slices.Contains(phases, fleetv1.SessionEnding) {
		t.Errorf("phases = %v, want Ending before Ended", phases)
	}
	x.assertPrivate(ended)
	// The release goes on behind the stopped session.
	s.until("the Machine is released", func() bool {
		if out := x.machines.ReconcileEvent(s.ctx, projectRequest(consumerProject, machine)); out.RetryError != nil {
			t.Logf("release: %v", out.RetryError)
		}
		return apierrors.IsNotFound(x.public.Get(s.ctx, client.ObjectKeyFromObject(machine), &fleetv1.Machine{}))
	})
	// A deleted ended session goes at once.
	if err := x.public.Delete(s.ctx, ended); err != nil {
		t.Fatal(err)
	}
	x.reconcile(session)
	if x.current(session) != nil {
		t.Fatal("an ended session kept its finalizer")
	}
}

func TestASessionThatReachesItsDeadlineReportsItsSteps(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	// The consumer API server would refuse this lifetime; custody accepts
	// any lifetime up to an hour.
	session := x.open(machine.Name, ops.ProfileBoot, 2*time.Second)
	ended := x.until(session, fleetv1.SessionEnded)
	result := ended.Status.Result
	if result.Outcome != fleetv1.SessionSucceeded || len(result.Steps) != 1 || result.Steps[0].Action != ops.SessionPowerCycle || !result.Steps[0].Proven {
		t.Fatalf("result = %+v", result)
	}
	if !slices.Contains(ended.Finalizers, fleetv1.SessionFinalizer) {
		t.Fatalf("finalizers = %v", ended.Finalizers)
	}
	x.assertPrivate(ended)
}

func TestASessionNotAdmittedInTimeExpires(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileObserve, 15*time.Minute)
	x.reconcile(session)
	// The coordinator's clock passes the kind's admission window before it
	// first sees the operation.
	s.loop.Coordinator.Now = func() time.Time { return time.Now().Add(custody.SessionAdmitWithin + time.Minute) }
	ended := x.until(session, fleetv1.SessionEnded)
	if ended.Status.Result.Outcome != fleetv1.SessionCancelled || ended.Status.Result.Reason != custody.ReasonExpired || readyReason(t, ended) != custody.ReasonExpired {
		t.Fatalf("result = %+v", ended.Status)
	}
	if operation := x.operation(session); operation.Status.AdmittedAt != nil {
		t.Fatalf("an expired session was admitted: %+v", operation.Status)
	}
	x.assertPrivate(ended)
}

func TestSessionAdmissionRefusals(t *testing.T) {
	s := startStack(t)
	s.server(1)
	s.server(2)
	// The first Machine is allocated while the offering allows only Observe.
	x := s.sessioner(fleetv1.AccessPolicy{ManagementSessionProfiles: []ops.ManagementProfile{ops.ProfileObserve}})
	observeOnly := x.bound("observe-only")
	x.setAccess(everyProfile)
	full := x.bound("full")
	unallocated := x.claimIn(x.public, "unallocated", profileName)

	refused := func(name string, session *fleetv1.MachineManagementSession, reason string) {
		t.Helper()
		before := len(x.operations())
		x.reconcile(session)
		x.reconcile(session)
		got := x.current(session)
		if got.Status.Phase != fleetv1.SessionEnded || got.Status.Result == nil || got.Status.Result.Outcome != fleetv1.SessionCancelled || got.Status.Result.Reason != reason || readyReason(t, got) != reason {
			t.Errorf("%s: status = %+v", name, got.Status)
		}
		if after := len(x.operations()); after != before {
			t.Errorf("%s: a refused session created an operation", name)
		}
		x.assertPrivate(got)
	}
	refused("a profile the offering did not allow at allocation", x.open(observeOnly.Name, ops.ProfilePower, time.Hour), SessionReasonProfileNotOffered)
	refused("a Machine that holds no server", x.open(unallocated.Name, ops.ProfileObserve, time.Hour), SessionReasonMachineNotAllocated)
	refused("a Machine that does not exist", x.open("missing", ops.ProfileObserve, time.Hour), SessionReasonMachineNotFound)

	first := x.open(full.Name, ops.ProfileBoot, time.Hour)
	x.reconcile(first)
	refused("a second session on the Machine", x.open(full.Name, ops.ProfileObserve, time.Hour), SessionReasonSessionOpen)

	// A Machine allocated while the offering allowed only Observe never
	// gets Boot, whatever the offering allows now.
	x.setAccess(fleetv1.AccessPolicy{PowerControl: true, ManagementSessionProfiles: []ops.ManagementProfile{ops.ProfileObserve, ops.ProfilePower}})
	refused("a profile the offering did not allow at allocation, though it does now", x.open(observeOnly.Name, ops.ProfileBoot, time.Hour), SessionReasonProfileNotOffered)

	// Once the first session ends, the next one is admitted with the next
	// sequence number.
	if err := x.public.Delete(s.ctx, x.current(first)); err != nil {
		t.Fatal(err)
	}
	s.until("the first session is gone", func() bool {
		x.reconcile(first)
		return x.current(first) == nil
	})
	next := x.open(full.Name, ops.ProfilePower, time.Hour)
	x.reconcile(next)
	operation := x.operation(next)
	held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, full))
	if err != nil || operation == nil || operation.Name != custody.SessionName(held.Name, 2) || operation.Spec.Sequence != 2 {
		t.Fatalf("next operation = %+v, %v", operation, err)
	}
}

// TestAProfileTheProviderWithdrewIsRefused allocates a Machine while the
// offering allows Boot, then has the provider withdraw Boot. The Machine's
// accepted access still allows Boot, so only the offering's current access
// refuses the session.
func TestAProfileTheProviderWithdrewIsRefused(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	x.setAccess(fleetv1.AccessPolicy{PowerControl: true, ManagementSessionProfiles: []ops.ManagementProfile{ops.ProfileObserve, ops.ProfilePower}})

	boot := x.open(machine.Name, ops.ProfileBoot, time.Hour)
	x.reconcile(boot)
	x.reconcile(boot)
	got := x.current(boot)
	if got.Status.Phase != fleetv1.SessionEnded || got.Status.Result == nil || got.Status.Result.Reason != SessionReasonProfileNotOffered || readyReason(t, got) != SessionReasonProfileNotOffered {
		t.Fatalf("status = %+v", got.Status)
	}
	if len(x.operations()) != 0 {
		t.Fatal("a withdrawn profile created an operation")
	}
	// A profile the offering still allows opens.
	power := x.open(machine.Name, ops.ProfilePower, time.Hour)
	x.reconcile(power)
	if x.operation(power) == nil {
		t.Fatal("a profile still offered did not open")
	}
}

// staleProvider hides every session operation, as a provider cache that has
// not yet seen them does.
type staleProvider struct{ client.Client }

func (c staleProvider) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*ops.DeviceManagementSessionList); ok {
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

// TestADeleteBehindTheProviderCacheStopsTheOperation deletes a session whose
// operation the provider cache does not show yet. The finalizer stays until
// a live read, which finds the operation, has asked custody to stop it.
func TestADeleteBehindTheProviderCacheStopsTheOperation(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileObserve, time.Hour)
	x.reconcile(session)
	if x.operation(session) == nil {
		t.Fatal("no operation")
	}
	if err := x.public.Delete(x.ctx, x.current(session)); err != nil {
		t.Fatal(err)
	}

	cached := *s.allocator
	cached.Provider = staleProvider{s.admin}
	x.handler.Allocator = &cached
	x.reconcile(session)
	if x.current(session) == nil {
		t.Fatal("the finalizer went while an operation ran")
	}
	if operation := x.operation(session); !operation.Spec.StopRequested {
		t.Fatalf("the operation was not asked to stop: %+v", operation.Spec)
	}
}

// staleGateways reports a gateway served at an earlier fence.
type staleGateways struct{}

func (staleGateways) Gateway(_ context.Context, operation *ops.DeviceManagementSession) (SessionGateway, bool, error) {
	return SessionGateway{Fence: operation.Status.Fence - 1, Connection: exampleConnection}, true, nil
}

func TestAGatewayOfAnotherFenceDoesNotMakeASessionReady(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileObserve, time.Hour)
	x.handler.Gateways = staleGateways{}
	s.until("the operation is admitted", func() bool {
		x.reconcile(session)
		operation := x.operation(session)
		return operation != nil && operation.Status.AdmittedAt != nil
	})
	x.reconcile(session)
	got := x.current(session)
	if got.Status.Phase != fleetv1.SessionPending || got.Status.Connection != nil || readyReason(t, got) != SessionReasonAwaitingGateway {
		t.Fatalf("a stale gateway report changed the session: %+v", got.Status)
	}
	x.handler.Gateways = reportedGateways{}
	if ready := x.until(session, fleetv1.SessionReady); ready.Status.Connection == nil {
		t.Fatalf("the current gateway did not make the session ready: %+v", ready.Status)
	}
}

func TestASessionWaitsOutAnIdentityMismatchBeforeRefusing(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	allocationName := allocation.Name(machineIdentity(consumerProject, machine))
	setUID := func(value string) {
		t.Helper()
		held := &fleetv1.MachineAllocation{}
		if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: allocationName}, held); err != nil {
			t.Fatal(err)
		}
		held.Labels[fleetv1.LabelMachineUID] = value
		if err := s.admin.Update(s.ctx, held); err != nil {
			t.Fatal(err)
		}
	}
	held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, machine))
	if err != nil || held == nil {
		t.Fatalf("allocation = %v, %v", held, err)
	}
	original := held.Labels[fleetv1.LabelMachineUID]
	session := x.open(machine.Name, ops.ProfileObserve, time.Hour)
	setUID("another-incarnation")
	out := x.handler.ReconcileEvent(s.ctx, x.request(session))
	var progress manager.InProgressError
	if !errors.As(out.RetryError, &progress) {
		t.Fatalf("a mismatched allocation returned %v, want a retry", out.RetryError)
	}
	if got := x.current(session); got.Status.Phase == fleetv1.SessionEnded || len(x.operations()) != 0 {
		t.Fatalf("a mismatch ended or served the session: %+v", got.Status)
	}
	setUID(original)
	x.reconcile(session)
	if x.operation(session) == nil {
		t.Fatal("the session was not admitted once the identities agreed")
	}
}

// lagging answers Machine reads as if its cache had not seen them yet.
type lagging struct{ client.Client }

func (c lagging) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*fleetv1.Machine); ok {
		return apierrors.NewNotFound(schema.GroupResource{Group: "metal.datumapis.com", Resource: "machines"}, key.Name)
	}
	return c.Client.Get(ctx, key, object, opts...)
}

func TestAMachineMissingFromTheCacheIsRefusedOnlyWhenGone(t *testing.T) {
	s := startStack(t)
	s.server(1)
	x := s.sessioner(everyProfile)
	machine := x.bound("web-1")
	session := x.open(machine.Name, ops.ProfileObserve, time.Hour)
	live := x.handler
	live.Public = lagging{x.public}
	out := live.ReconcileEvent(s.ctx, x.request(session))
	var progress manager.InProgressError
	if !errors.As(out.RetryError, &progress) {
		t.Fatalf("a Machine the cache lacks returned %v, want a retry", out.RetryError)
	}
	if got := x.current(session); got.Status.Phase == fleetv1.SessionEnded {
		t.Fatalf("a cache lag ended the session: %+v", got.Status)
	}
}
