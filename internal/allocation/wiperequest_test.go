package allocation

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
)

// newWipeRequest is a staff request to wipe the free Device.
func newWipeRequest(name string, device *inventory.Device) *ops.DeviceWipeRequest {
	return &ops.DeviceWipeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceWipeRequestSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: staffCreator, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic wipe of a free server"}}},
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID,
		},
	}
}

func (e *env) readWipeRequest(name string) *ops.DeviceWipeRequest {
	e.t.Helper()
	request := &ops.DeviceWipeRequest{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, request); err != nil {
		e.t.Fatal(err)
	}
	return request
}

// wipeFreeUntil runs request passes and coordinator passes until the request
// reaches the phase, and fails when it ends in another one.
func (e *env) wipeFreeUntil(allocator *Allocator, name string, want ops.WipeRequestPhase) *ops.DeviceWipeRequest {
	e.t.Helper()
	var request *ops.DeviceWipeRequest
	e.until("wipe request "+name+" is "+string(want), func() bool {
		if _, err := allocator.WipeFreeServer(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}); err != nil && !apierrors.IsConflict(err) {
			e.t.Logf("wipe request: %v", err)
		}
		request = e.readWipeRequest(name)
		if phase := request.Status.Phase; phase != want && phase.Ended() {
			e.t.Fatalf("wipe request %s ended %s: %s: %s", name, phase, request.Status.Reason, request.Status.Message)
		}
		return request.Status.Phase == want
	})
	return request
}

// refuseWipeRequest runs one decision and requires the request to fail for
// reason, with no acceptance, no wipe, and custody unchanged.
func (e *env) refuseWipeRequest(request *ops.DeviceWipeRequest, reason string) {
	e.t.Helper()
	before := e.custody(request.Spec.DeviceRef.Name)
	e.create(request)
	if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
		e.t.Fatal(err)
	}
	got := e.readWipeRequest(request.Name)
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != reason || got.Status.Acceptance != nil || len(got.Status.Wipes) != 0 {
		e.t.Fatalf("wipe request %s = %+v, want Failed %s", request.Name, got.Status, reason)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(request.Name, 1)}, &ops.DeviceWipe{}); !apierrors.IsNotFound(err) {
		e.t.Fatalf("a refused request made a wipe: %v", err)
	}
	if after := e.custody(request.Spec.DeviceRef.Name); before != nil && after.ResourceVersion != before.ResourceVersion {
		e.t.Fatalf("a refused request changed custody: %+v", after.Spec)
	}
}

// requireRequestWipes checks the request's wipes are its own: named and
// labelled for it, naming it, a service request, and for no allocation.
func (e *env) requireRequestWipes(request *ops.DeviceWipeRequest) {
	e.t.Helper()
	if len(request.Status.Wipes) == 0 {
		e.t.Fatal("the request made no wipe")
	}
	for _, recorded := range request.Status.Wipes {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: recorded.Name}, wipe); err != nil {
			e.t.Fatal(err)
		}
		if recorded.Name != custody.WipeName(request.Name, recorded.Step) || wipe.Spec.WipeRequest == nil || wipe.Spec.WipeRequest.Name != request.Name ||
			wipe.Labels[ops.LabelWipeRequestUID] != string(request.UID) || wipe.Spec.Authority.AllocationRef != nil || wipe.Spec.Authority.ServiceRequest == nil ||
			wipe.Spec.Recovery != nil || wipe.Spec.Creator != e.allocator.ReleaseCreator {
			e.t.Fatalf("wipe %s = %+v", recorded.Name, wipe.Spec)
		}
	}
}

// available is the capacity's Available condition for the Device.
func (e *env) available(device string) *metav1.Condition {
	e.t.Helper()
	return apiMeta.FindStatusCondition(e.capacity(device).Status.Conditions, custody.ConditionAvailable)
}

// requireUnavailable waits until the capacity reads Available=False for reason.
func (e *env) requireUnavailable(device, reason string) {
	e.t.Helper()
	e.until("the capacity reads "+reason, func() bool {
		condition := e.available(device)
		return condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == reason
	})
}

// usedServer allocates and releases the first server as a physical HTTPS
// install server, whose customers need a verified wipe: the release's wipe
// proves it clean by drive serial.
func usedServer(t *testing.T) (*env, *inventory.Device) {
	e := startEnv(t)
	return e, e.useServer(e.server(1), 1)
}

// useServer gives the server to customer n and releases it with a wipe, and
// then serves physical customers.
func (e *env) useServer(device *inventory.Device, n int) *inventory.Device {
	t := e.t
	t.Helper()
	cleaning.StorageOf(device).Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := e.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: cleaning.StorageOf(device).Drives[0].SerialNumber}
	if err := e.admin.Update(e.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	e.runner.Kinds["DeviceWipe"] = provenWipe{}
	held, err := e.allocator.Allocate(e.ctx, e.request(n))
	if err != nil {
		t.Fatal(err)
	}
	e.release(held, machine(n))
	e.until("the server is free", func() bool { return Free(e.custody(device.Name), e.device(device.Name)) })
	e.allocator.PhysicalHTTPS, e.projector.PhysicalHTTPS = true, true
	return e.device(device.Name)
}

// unwipe moves the fence past the release wipe's result, as a staff
// operation that was admitted and then failed does, so no verified wipe is
// custody's current result.
func (e *env) unwipe(device string) {
	e.t.Helper()
	state := e.custody(device)
	state.Spec.Fence++
	if err := e.admin.Update(e.ctx, state); err != nil {
		e.t.Fatal(err)
	}
}

// TestAWipeRequestFreesAServerThatNeedsAWipe wipes a free server whose last
// verified wipe is no longer custody's current result. Its own wipe is an
// ordinary DeviceWipe; its proof makes the capacity Available and the
// allocator's clean handoff gives the server to the next customer.
func TestAWipeRequestFreesAServerThatNeedsAWipe(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	e.requireUnavailable(device.Name, "WipeRequired")
	if _, err := e.allocator.Allocate(e.ctx, e.request(2)); err == nil {
		t.Fatal("a server with no current wipe was allocated")
	}
	request := newWipeRequest("wipe-free-a", device)
	e.create(request)
	accepted := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestWiping)
	if accepted.Status.Acceptance == nil || accepted.Status.Acceptance.Fence != e.custody(device.Name).Spec.Fence || accepted.Status.Acceptance.Pin.CleaningPolicy.Name == "" {
		t.Fatalf("acceptance = %+v", accepted.Status.Acceptance)
	}
	done := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestSucceeded)
	e.requireRequestWipes(done)
	if done.Status.Reason != WipeRequestWiped || len(done.Status.Wipes) != 1 || done.Status.Wipes[0].Phase != ops.PhaseSucceeded || done.Status.FinishedAt == nil {
		t.Fatalf("status = %+v", done.Status)
	}
	state := e.custody(device.Name)
	if last := custody.CurrentResult(&state.Spec); last == nil || last.Name != done.Status.Wipes[0].Name || state.Spec.Holder.Type != ops.HolderNone {
		t.Fatalf("custody = %+v", state.Spec)
	}
	e.until("the capacity is Available", func() bool {
		condition := e.available(device.Name)
		return condition != nil && condition.Status == metav1.ConditionTrue
	})
	if _, err := e.allocator.Allocate(e.ctx, e.request(2)); err != nil {
		t.Fatalf("the wiped server is not given to the next customer: %v", err)
	}
	if result, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil || !result.Done {
		t.Fatalf("an ended request = %+v, %v", result, err)
	}
}

// TestAWipeRequestReplacesAnEndedProof wipes a free server whose proof ended
// because a drive was seen elsewhere: the request's wipe is the later proof.
func TestAWipeRequestReplacesAnEndedProof(t *testing.T) {
	e, device := usedServer(t)
	state := e.custody(device.Name)
	last := state.Spec.LastResult
	if last == nil || last.Kind != "DeviceWipe" {
		t.Fatalf("the release's wipe is not the last result: %+v", last)
	}
	state.Spec.WipeProof = &ops.WipeProof{Wipe: last.Name, Fence: last.Fence, Began: last.FinishedAt, DriveSerials: []string{cleaning.StorageOf(device).Drives[0].SerialNumber},
		Ended: "synthetic: a drive of the server was read in another server"}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	e.requireUnavailable(device.Name, "WipeProofEnded")
	request := newWipeRequest("wipe-free-ended", device)
	e.create(request)
	e.requireRequestWipes(e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestSucceeded))
	e.until("the capacity is Available", func() bool {
		condition := e.available(device.Name)
		return condition != nil && condition.Status == metav1.ConditionTrue
	})
	if _, err := e.allocator.Allocate(e.ctx, e.request(2)); err != nil {
		t.Fatalf("the wiped server is not given to the next customer: %v", err)
	}
}

// TestAWipeRequestRefusesWhatItCannotShow refuses each request that is not
// staff's, does not match the Device, or names a server that is not free.
func TestAWipeRequestRefusesWhatItCannotShow(t *testing.T) {
	e, device := usedServer(t)
	n := 0
	next := func(change func(*ops.DeviceWipeRequest)) *ops.DeviceWipeRequest {
		n++
		request := newWipeRequest("wipe-refused-"+string(rune('a'+n)), device)
		change(request)
		return request
	}
	// The release's wipe is still the current proof.
	e.refuseWipeRequest(next(func(*ops.DeviceWipeRequest) {}), WipeRequestAlreadyWiped)
	e.unwipe(device.Name)
	e.refuseWipeRequest(next(func(r *ops.DeviceWipeRequest) { r.Spec.Creator = e.allocator.ReleaseCreator }), custody.ReasonCreatorNotPermitted)
	e.refuseWipeRequest(next(func(r *ops.DeviceWipeRequest) { r.Spec.Creator = e.allocator.ProviderCreator }), custody.ReasonCreatorNotPermitted)
	e.refuseWipeRequest(next(func(r *ops.DeviceWipeRequest) { r.Spec.ExpectedSystemUUID = uid(999) }), RecoverySystemUUIDMismatch)
	e.refuseWipeRequest(next(func(r *ops.DeviceWipeRequest) { r.Labels[ops.LabelDeviceUID] = uid(998) }), custody.ReasonDeviceIdentityMismatch)
	e.refuseWipeRequest(next(func(r *ops.DeviceWipeRequest) { r.Spec.DeviceRef.Name = "server-example-404" }), custody.ReasonDeviceIdentityMismatch)

	// A wipe the request would make exists and is not its own.
	taken := next(func(*ops.DeviceWipeRequest) {})
	wipes := &ops.DeviceWipeList{}
	if err := e.admin.List(e.ctx, wipes, client.InNamespace(namespace)); err != nil || len(wipes.Items) == 0 {
		t.Fatalf("wipes = %v", err)
	}
	squatter := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: custody.WipeName(taken.Name, 2), Namespace: namespace, Labels: wipes.Items[0].Labels}, Spec: wipes.Items[0].Spec}
	e.create(squatter)
	e.refuseWipeRequest(taken, WipeRequestNameTaken)

	// A manager that hands out boot addresses from claims runs no free wipe.
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	e.refuseWipeRequest(next(func(*ops.DeviceWipeRequest) {}), WipeRequestBootAddressClaims)
	e.allocator.BootAddresses = nil

	// A customer holds the server.
	state := e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "allocation-synthetic"}}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	e.refuseWipeRequest(next(func(*ops.DeviceWipeRequest) {}), WipeRequestNotFree)

	// Custody has no holder, but an allocation that has not ended names the
	// server: by name and UID, and by name alone for another incarnation.
	state = e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	allocations := &fleetv1.MachineAllocationList{}
	if err := e.admin.List(e.ctx, allocations, client.InNamespace(namespace)); err != nil || len(allocations.Items) != 1 {
		t.Fatalf("allocations = %d, %v", len(allocations.Items), err)
	}
	for index, label := range []string{string(device.UID), uid(990)} {
		named := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("allocation-occupant-%d", index), Namespace: namespace, Labels: map[string]string{fleetv1.LabelDeviceUID: label}},
			Spec: allocations.Items[0].Spec}
		e.create(named)
		named.Status.Phase = fleetv1.AllocationActive
		if err := e.admin.Status().Update(e.ctx, named); err != nil {
			t.Fatal(err)
		}
		e.refuseWipeRequest(next(func(*ops.DeviceWipeRequest) {}), WipeRequestNotFree)
		named.Status.Phase = fleetv1.AllocationReleased
		if err := e.admin.Status().Update(e.ctx, named); err != nil {
			t.Fatal(err)
		}
	}

	// A request not accepted within the staff expiry is cancelled.
	late := next(func(*ops.DeviceWipeRequest) {})
	e.create(late)
	clock := e.allocator.Now
	e.allocator.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(late)); err != nil {
		t.Fatal(err)
	}
	e.allocator.Now = clock
	if got := e.readWipeRequest(late.Name); got.Status.Phase != ops.WipeRequestCancelled || got.Status.Reason != custody.ReasonExpired {
		t.Fatalf("late = %+v", got.Status)
	}
}

// TestAWipeRequestRefusesARetiringDevice refuses a Device that is not Active.
func TestAWipeRequestRefusesARetiringDevice(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	device.Spec.Lifecycle = inventory.DeviceDecommissioning
	if err := e.admin.Update(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	e.refuseWipeRequest(newWipeRequest("wipe-retiring", e.device(device.Name)), WipeRequestDeviceNotActive)
}

// retire moves the Device out of Active, and keeps its discovery current, so
// only the lifecycle can stop an operation.
func (e *env) retire(name string) {
	e.t.Helper()
	device := e.device(name)
	device.Spec.Lifecycle = inventory.DeviceDecommissioning
	if err := e.admin.Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	for index := range device.Status.Conditions {
		device.Status.Conditions[index].ObservedGeneration = device.Generation
	}
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// TestAWipeRequestWhoseDeviceLeavesActiveSendsNothing moves the Device out of
// Active after the request was accepted. That moves no fence, so only the
// coordinator's check refuses the wipe, and the request ends with its reason.
func TestAWipeRequestWhoseDeviceLeavesActiveSendsNothing(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-retired-after", device)
	e.create(request)
	e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestWiping)
	e.retire(device.Name)
	got := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestFailed)
	if got.Status.Reason != custody.ReasonDeviceNotActive || len(got.Status.Wipes) != 1 {
		t.Fatalf("request = %+v, want Failed %s", got.Status, custody.ReasonDeviceNotActive)
	}
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: got.Status.Wipes[0].Name}, wipe); err != nil {
		t.Fatal(err)
	}
	if wipe.Status.Reason != custody.ReasonDeviceNotActive || wipe.Status.Admission != nil {
		t.Fatalf("wipe = %+v, want refused with %s", wipe.Status, custody.ReasonDeviceNotActive)
	}
}

// TestAReleaseWipesADeviceThatLeftActive releases a customer's server whose
// Device left Active: the customer's data is wiped all the same.
func TestAReleaseWipesADeviceThatLeftActive(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	e.retire(device.Name)
	e.release(held, machine(1))
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(held.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("wipe = %+v, %v", wipe.Status, err)
	}
}

// recreate records the deleted Device again under its name, as discovery left
// it, so it is a new incarnation of the same server.
func (e *env) recreate(old *inventory.Device) *inventory.Device {
	e.t.Helper()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: old.Name, Namespace: old.Namespace, Labels: old.Labels}, Spec: old.Spec}
	e.create(device)
	device.Status = old.DeepCopyObject().(*inventory.Device).Status
	for index := range device.Status.Conditions {
		device.Status.Conditions[index].ObservedGeneration = device.Generation
	}
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	return device
}

// wipeFree runs request passes with no coordinator pass between them.
func (e *env) wipeFree(name string, passes int) *ops.DeviceWipeRequest {
	e.t.Helper()
	for range passes {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}); err != nil {
			e.t.Fatal(err)
		}
	}
	return e.readWipeRequest(name)
}

// TestAWipeRequestWhoseDeviceIsGoneEnds deletes the Device before the
// request's wipe was created, and before it was admitted, with and without a
// new Device under its name. The request ends, the coordinator never admits
// the wipe, and a request for the new Device is accepted.
func TestAWipeRequestWhoseDeviceIsGoneEnds(t *testing.T) {
	server := serverPerCase(t)
	for name, test := range map[string]struct{ created, recreated bool }{
		"the wipe was not created":                           {},
		"the wipe was not created, the Device is recreated":  {recreated: true},
		"the wipe was not admitted":                          {created: true},
		"the wipe was not admitted, the Device is recreated": {created: true, recreated: true},
	} {
		t.Run(name, func(t *testing.T) {
			e, device := server(t, true)
			e.unwipe(device.Name)
			request := newWipeRequest("wipe-lost-"+device.Name, device)
			e.create(request)
			e.wipeFree(request.Name, 1)
			if test.created {
				e.wipeFree(request.Name, 1)
			} else {
				stopped := *e.allocator
				stopped.Releaser = failingCreates{e.admin}
				if _, err := stopped.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err == nil {
					t.Fatal("the create did not fail")
				}
			}
			if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
				t.Fatal(err)
			}
			if test.recreated {
				e.recreate(device)
			}
			got := e.wipeFree(request.Name, 2)
			if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonDeviceIdentityMismatch || len(got.Status.Wipes) != 1 {
				t.Fatalf("request = %+v, want Failed %s", got.Status, custody.ReasonDeviceIdentityMismatch)
			}
			if !test.recreated {
				device = e.recreate(device)
			}
			device = e.device(device.Name)
			e.until("custody follows the new Device", func() bool {
				state := e.custody(device.Name)
				return state != nil && state.Labels[ops.LabelDeviceUID] == string(device.UID)
			})
			for range 3 {
				if err := e.loop.Pass(e.ctx); err != nil {
					t.Fatal(err)
				}
			}
			wipe := &ops.DeviceWipe{}
			err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: got.Status.Wipes[0].Name}, wipe)
			if test.created && (err != nil || !wipe.Status.Phase.Ended() || wipe.Status.Admission != nil) || !test.created && !apierrors.IsNotFound(err) {
				t.Fatalf("wipe = %+v, %v", wipe.Status, err)
			}
			if active := e.custody(device.Name).Spec.ActiveOperation; active != nil {
				t.Fatalf("active = %+v", active)
			}
			next := newWipeRequest("wipe-next-"+device.Name, device)
			e.create(next)
			if got := e.wipeFree(next.Name, 1); got.Status.Phase != ops.WipeRequestWiping {
				t.Fatalf("the new Device's request = %+v", got.Status)
			}
		})
	}
}

// admitting runs before once, just before the coordinator records a wipe's
// admission in its status, and named once, after that record and just before
// custody names the wipe.
type admitting struct {
	client.Client
	before, named func()
}

func (a *admitting) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	if state, ok := object.(*ops.DeviceCustody); ok && state.Spec.ActiveOperation != nil && a.named != nil {
		named := a.named
		a.named = nil
		named()
	}
	return a.Client.Update(ctx, object, options...)
}

func (a *admitting) Status() client.SubResourceWriter {
	return admittingStatus{a.Client.Status(), a}
}

type admittingStatus struct {
	client.SubResourceWriter
	parent *admitting
}

func (s admittingStatus) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	if wipe, ok := object.(*ops.DeviceWipe); ok && wipe.Status.Admission != nil && s.parent.before != nil {
		before := s.parent.before
		s.parent.before = nil
		before()
	}
	return s.SubResourceWriter.Update(ctx, object, options...)
}

// beginDeletion deletes a Device that a finalizer holds, and keeps its
// discovery current, so only the deletion can stop an operation.
func (e *env) beginDeletion(name string) {
	e.t.Helper()
	device := e.device(name)
	device.Finalizers = append(device.Finalizers, "example.com/hold")
	if err := e.admin.Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	if err := e.admin.Delete(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	device = e.device(name)
	if device.DeletionTimestamp.IsZero() || inventory.LifecycleOf(device) != inventory.DeviceActive {
		e.t.Fatalf("device = %+v, want an Active Device being deleted", device.ObjectMeta)
	}
	for index := range device.Status.Conditions {
		device.Status.Conditions[index].ObservedGeneration = device.Generation
	}
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// requireNotAdmitted requires that no wipe of the request was admitted.
func (e *env) requireNotAdmitted(request *ops.DeviceWipeRequest) {
	e.t.Helper()
	if state := e.custody(request.Spec.DeviceRef.Name); state.Spec.ActiveOperation != nil || state.Spec.Holder.Type != ops.HolderNone {
		e.t.Fatalf("custody = %+v, want a free server", state.Spec)
	}
	for _, recorded := range request.Status.Wipes {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: recorded.Name}, wipe); err != nil || !wipe.Status.Phase.Ended() || wipe.Status.Admission != nil {
			e.t.Fatalf("wipe %s = %+v, %v, want ended and not admitted", recorded.Name, wipe.Status, err)
		}
	}
}

// TestAWipeRequestRefusesADeviceBeingDeleted deletes a Device that a
// finalizer holds, so its lifecycle still reads Active, before each step of a
// request. No step goes on for a server that is leaving service.
func TestAWipeRequestRefusesADeviceBeingDeleted(t *testing.T) {
	server := serverPerCase(t)
	start := func(t *testing.T, passes int) (*env, *ops.DeviceWipeRequest) {
		e, device := server(t, true)
		e.unwipe(device.Name)
		request := newWipeRequest("wipe-deleting-"+device.Name, device)
		if passes == 0 {
			return e, request
		}
		e.create(request)
		return e, e.wipeFree(request.Name, passes)
	}
	requireEnded := func(t *testing.T, got *ops.DeviceWipeRequest, reason string, wipes int) {
		t.Helper()
		if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != reason || len(got.Status.Wipes) != wipes {
			t.Fatalf("request = %+v, want Failed %s with %d wipes", got.Status, reason, wipes)
		}
	}
	t.Run("before the request is accepted", func(t *testing.T) {
		e, request := start(t, 0)
		e.beginDeletion(request.Spec.DeviceRef.Name)
		e.refuseWipeRequest(request, WipeRequestDeviceNotActive)
	})
	t.Run("before the wipe is recorded", func(t *testing.T) {
		e, request := start(t, 1)
		e.beginDeletion(request.Spec.DeviceRef.Name)
		requireEnded(t, e.wipeFree(request.Name, 1), custody.ReasonDeviceIdentityMismatch, 0)
	})
	t.Run("before the recorded wipe is created", func(t *testing.T) {
		e, request := start(t, 1)
		stopped := *e.allocator
		stopped.Releaser = failingCreates{e.admin}
		if _, err := stopped.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err == nil {
			t.Fatal("the create did not fail")
		}
		e.beginDeletion(request.Spec.DeviceRef.Name)
		got := e.wipeFree(request.Name, 1)
		requireEnded(t, got, custody.ReasonDeviceIdentityMismatch, 1)
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: got.Status.Wipes[0].Name}, &ops.DeviceWipe{}); !apierrors.IsNotFound(err) {
			t.Fatalf("the wipe was created: %v", err)
		}
	})
	t.Run("before the coordinator admits the wipe", func(t *testing.T) {
		e, request := start(t, 2)
		e.beginDeletion(request.Spec.DeviceRef.Name)
		if _, err := e.loop.Coordinator.Reconcile(e.ctx, request.Spec.DeviceRef.Name); err != nil {
			t.Fatal(err)
		}
		got := e.wipeFree(request.Name, 1)
		requireEnded(t, got, custody.ReasonDeviceNotActive, 1)
		e.requireNotAdmitted(got)
	})
	t.Run("before the wipe is admitted, with no coordinator pass", func(t *testing.T) {
		e, request := start(t, 2)
		e.beginDeletion(request.Spec.DeviceRef.Name)
		got := e.wipeFree(request.Name, 2)
		requireEnded(t, got, custody.ReasonDeviceIdentityMismatch, 1)
		e.requireNotAdmitted(got)
	})
}

// TestAWipeThatRunsOutlivesItsDevicesDeletion begins the deletion after the
// site took the wipe: the wipe is left to end by its result.
func TestAWipeThatRunsOutlivesItsDevicesDeletion(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	e.site.mu.Lock()
	e.site.holdDeliver = true
	e.site.mu.Unlock()
	request := newWipeRequest("wipe-kept", device)
	e.create(request)
	name := e.wipeFree(request.Name, 2).Status.Wipes[0].Name
	if err := e.loop.Pass(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.beginDeletion(device.Name)
	for range 2 {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Fatal(err)
		}
		if got := e.wipeFree(request.Name, 1); got.Status.Phase != ops.WipeRequestWiping {
			t.Fatalf("the request ended while its wipe runs: %+v", got.Status)
		}
	}
	if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Name != name {
		t.Fatalf("active = %+v, want wipe %s", active, name)
	}
}

// refusing runs before once, just before the coordinator ends a wipe in its
// status.
type refusing struct {
	client.Client
	before func()
}

func (r *refusing) Status() client.SubResourceWriter {
	return refusingStatus{r.Client.Status(), r}
}

type refusingStatus struct {
	client.SubResourceWriter
	parent *refusing
}

func (s refusingStatus) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	if wipe, ok := object.(*ops.DeviceWipe); ok && wipe.Status.Phase == ops.PhaseFailed && s.parent.before != nil {
		before := s.parent.before
		s.parent.before = nil
		before()
	}
	return s.SubResourceWriter.Update(ctx, object, options...)
}

// TestARefusalThatLosesToAnAdmissionIsTriedAgain records the Device again
// while the coordinator admits its wipe, and lets the admission write the
// wipe's status between the refusal's read and its write. The refusal's
// conflict is reported, so the request tries again, and the wipe for the
// earlier Device never runs for the new one.
func TestARefusalThatLosesToAnAdmissionIsTriedAgain(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-refusal-raced", device)
	e.create(request)
	name := e.wipeFree(request.Name, 2).Status.Wipes[0].Name

	// The admission stops before its first write until release closes.
	stopped, release, admitted := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	admission := &custody.Coordinator{Client: &admitting{Client: e.admin, before: func() { close(stopped); <-release }},
		Registry: e.loop.Coordinator.Registry, Sites: e.loop.Coordinator.Sites, Config: e.loop.Coordinator.Config}
	go func() {
		_, err := admission.Reconcile(e.ctx, device.Name)
		admitted <- err
	}()
	<-stopped
	if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
		t.Fatal(err)
	}
	again := e.recreate(device)

	raced := false
	e.loop.Coordinator.Client = &refusing{Client: e.admin, before: func() {
		raced = true
		close(release)
		if err := <-admitted; err != nil {
			t.Fatal(err)
		}
	}}
	_, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request))
	if !raced {
		t.Fatal("the refusal wrote nothing")
	}
	if !apierrors.IsConflict(err) {
		t.Errorf("the refusal's lost write = %v, want a conflict that makes the request try again", err)
	}
	if active := e.custody(device.Name).Spec.ActiveOperation; active != nil {
		t.Errorf("custody names wipe %s, which is for the earlier Device", active.Name)
	}
	got := e.wipeFree(request.Name, 2)
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonDeviceIdentityMismatch {
		t.Errorf("request = %+v, want Failed %s", got.Status, custody.ReasonDeviceIdentityMismatch)
	}
	// Any delivery fails from here on, so an error would show one.
	e.site.mu.Lock()
	e.site.failDeliver = true
	e.site.mu.Unlock()
	for range 3 {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Fatalf("wipe %s was delivered for Device %s: %v", name, again.UID, err)
		}
	}
}

// TestAnAdmissionChecksTheDeviceAgainBeforeCustodyNamesTheWipe changes the
// Device after the coordinator checked it and before custody names the wipe.
func TestAnAdmissionChecksTheDeviceAgainBeforeCustodyNamesTheWipe(t *testing.T) {
	server := serverPerCase(t)
	for name, change := range map[string]func(*env, *inventory.Device){
		"deleted": func(e *env, device *inventory.Device) {
			if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
				e.t.Fatal(err)
			}
		},
		"recorded again": func(e *env, device *inventory.Device) {
			if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
				e.t.Fatal(err)
			}
			e.recreate(device)
		},
		"being deleted": func(e *env, device *inventory.Device) { e.beginDeletion(device.Name) },
		"retired":       func(e *env, device *inventory.Device) { e.retire(device.Name) },
	} {
		t.Run(name, func(t *testing.T) {
			e, device := server(t, true)
			e.unwipe(device.Name)
			request := newWipeRequest("wipe-rechecked-"+device.Name, device)
			e.create(request)
			e.wipeFree(request.Name, 2)
			changed := false
			e.loop.Coordinator.Client = &admitting{Client: e.admin, before: func() { changed = true; change(e, device) }}
			if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
				t.Fatal(err)
			}
			if active := e.custody(device.Name).Spec.ActiveOperation; !changed || active != nil {
				t.Fatalf("changed %v, active = %+v, want the wipe not admitted", changed, active)
			}
		})
	}
}

// TestAnAdmissionThatRacesALostDeviceLoses deletes the Device and ends the
// request after the coordinator decided to admit the wipe and before it wrote
// the admission: the admission loses, and nothing runs.
func TestAnAdmissionThatRacesALostDeviceLoses(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-admission-raced", device)
	e.create(request)
	made := e.wipeFree(request.Name, 2)
	raced := false
	e.loop.Coordinator.Client = &admitting{Client: e.admin, before: func() {
		raced = true
		if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
			t.Fatal(err)
		}
		if got := e.wipeFree(request.Name, 2); got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonDeviceIdentityMismatch {
			t.Fatalf("request = %+v", got.Status)
		}
	}}
	if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	if !raced {
		t.Fatal("the coordinator admitted no wipe")
	}
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil || !wipe.Status.Phase.Ended() || wipe.Status.Admission != nil {
		t.Fatalf("wipe = %+v, %v", wipe.Status, err)
	}
	if state := e.custody(device.Name); state.Spec.ActiveOperation != nil {
		t.Fatalf("custody = %+v", state.Spec)
	}
}

// TestAWipeEndedWhileCustodyNamesItNeverRuns deletes the Device and ends the
// request between an admission's two writes: the wipe's status records the
// admission, and custody does not name the wipe yet. Custody then names a wipe
// that ended and records no admission. It is never delivered, and custody keeps
// it active until its deadline.
func TestAWipeEndedWhileCustodyNamesItNeverRuns(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-half-admitted", device)
	e.create(request)
	name := e.wipeFree(request.Name, 2).Status.Wipes[0].Name
	wipe := &ops.DeviceWipe{}
	raced := false
	e.loop.Coordinator.Client = &admitting{Client: e.admin, named: func() {
		raced = true
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, wipe); err != nil || wipe.Status.Admission == nil {
			t.Fatalf("the wipe records no admission: %+v, %v", wipe.Status, err)
		}
		if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
			t.Fatal(err)
		}
		if got := e.wipeFree(request.Name, 2); got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonDeviceIdentityMismatch {
			t.Fatalf("request = %+v", got.Status)
		}
	}}
	if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	if active := e.custody(device.Name).Spec.ActiveOperation; !raced || active == nil || active.Name != name {
		t.Fatalf("raced %v, active = %+v, want custody to name the ended wipe", raced, active)
	}
	// Any delivery fails from here on, so an error would show one.
	e.site.mu.Lock()
	e.site.failDeliver = true
	e.site.mu.Unlock()
	if err := e.loop.Courier.Deliver(e.ctx, device.Name); err != nil {
		t.Fatalf("the ended wipe was delivered: %v", err)
	}
	if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Name != name {
		t.Fatalf("active = %+v, want the wipe until its deadline", active)
	}
	e.loop.Coordinator.Now = func() time.Time { return time.Now().Add(1000 * time.Hour) }
	if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	state := e.custody(device.Name)
	if last := state.Spec.LastResult; state.Spec.ActiveOperation != nil || last == nil || last.Name != name || last.Phase != ops.PhaseFailed || last.Reason != custody.ReasonDeadlineExceeded {
		t.Fatalf("custody = %+v, want the wipe ended at its deadline", state.Spec)
	}
}

// TestAnAdmittedWipeKeepsItsRequestUntilItEnds deletes the Device, and in one
// case the wipe's object too, while the wipe runs. The request stays Wiping
// until custody ends the wipe at its deadline.
func TestAnAdmittedWipeKeepsItsRequestUntilItEnds(t *testing.T) {
	for name, deleted := range map[string]bool{"the wipe exists": false, "the wipe was deleted": true} {
		t.Run(name, func(t *testing.T) {
			e, device := usedServer(t)
			e.unwipe(device.Name)
			e.site.mu.Lock()
			e.site.holdDeliver = true
			e.site.mu.Unlock()
			request := newWipeRequest("wipe-running", device)
			e.create(request)
			made := e.wipeFree(request.Name, 2)
			// One reconcile admits the wipe in custody, and the next would
			// copy that to the wipe's status.
			for range 5 {
				if e.custody(device.Name).Spec.ActiveOperation != nil {
					break
				}
				if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
				t.Fatal(err)
			}
			if got := e.wipeFree(request.Name, 1); got.Status.Phase != ops.WipeRequestWiping {
				t.Fatalf("the request ended before the wipe's status was copied: %+v", got.Status)
			}
			if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
				t.Fatal(err)
			}
			if deleted {
				if err := e.admin.Delete(e.ctx, &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: made.Status.Wipes[0].Name, Namespace: namespace}}); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				_ = e.loop.Pass(e.ctx)
				if got := e.wipeFree(request.Name, 1); got.Status.Phase != ops.WipeRequestWiping {
					t.Fatalf("the request ended while its wipe may run: %+v", got.Status)
				}
			}
			if e.custody(device.Name).Spec.ActiveOperation == nil {
				t.Fatal("the wipe does not run")
			}
			e.loop.Coordinator.Now = func() time.Time { return time.Now().Add(1000 * time.Hour) }
			got := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestFailed)
			if got.Status.Reason != custody.ReasonDeviceIdentityMismatch {
				t.Fatalf("request = %+v", got.Status)
			}
		})
	}
}

// TestAWipeRequestEndsOnceItsWipesCustodyAndDeviceAreGone loses custody of a
// request's wipe while it runs, and then deletes the Device. Nothing else ends
// the wipe, so the request ends it, and ends Failed without another wipe.
func TestAWipeRequestEndsOnceItsWipesCustodyAndDeviceAreGone(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	e.site.mu.Lock()
	e.site.holdDeliver = true
	e.site.mu.Unlock()
	request := newWipeRequest("wipe-custody-lost", device)
	e.create(request)
	name := e.wipeFree(request.Name, 2).Status.Wipes[0].Name
	wipe := &ops.DeviceWipe{}
	e.until("the wipe is admitted", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, wipe); err != nil {
			t.Fatal(err)
		}
		return wipe.Status.Phase == ops.PhaseAdmitted
	})
	state := e.custody(device.Name)
	state.Finalizers = nil
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Delete(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	if got := e.wipeFree(request.Name, 1); got.Status.Phase != ops.WipeRequestWiping {
		t.Fatalf("the request ended while the coordinator can still decide its wipe: %+v", got.Status)
	}
	if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
		t.Fatal(err)
	}
	got := e.wipeFree(request.Name, 2)
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonDeviceIdentityMismatch || len(got.Status.Wipes) != 1 || got.Status.Wipes[0].Phase != ops.PhaseFailed {
		t.Fatalf("request = %+v, want Failed %s after one wipe", got.Status, custody.ReasonDeviceIdentityMismatch)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, wipe); err != nil {
		t.Fatal(err)
	}
	if wipe.Status.Deadline != nil && !strings.Contains(got.Status.Message, "until "+wipe.Status.Deadline.UTC().Format(time.RFC3339)+": wait") {
		t.Fatalf("message = %q, want it to say how long to wait", got.Status.Message)
	}
	if wipe.Status.Fence == 0 || wipe.Status.Deadline == nil || wipe.Status.InputDigest == "" || wipe.Status.Snapshot == nil {
		t.Fatalf("wipe = %+v, want what its admission recorded", wipe.Status)
	}
	if !custody.MayHaveRun(wipe.Status) || !strings.Contains(wipe.Status.Message, "nothing shows whether the disks were erased") {
		t.Fatalf("wipe = %+v, want it to say that it may have run", wipe.Status)
	}
}

// TestAWipeRequestWhoseDeviceIsGoneAfterItsWipeEnds deletes the Device after
// the wipe succeeded and before the request read its proof.
func TestAWipeRequestWhoseDeviceIsGoneAfterItsWipeEnds(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-lost-after", device)
	e.create(request)
	made := e.wipeFree(request.Name, 2)
	wipe := &ops.DeviceWipe{}
	e.until("the wipe succeeds", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil {
			t.Fatal(err)
		}
		return wipe.Status.Phase == ops.PhaseSucceeded
	})
	if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
		t.Fatal(err)
	}
	got := e.wipeFree(request.Name, 1)
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonWipeUnproven || !strings.Contains(got.Status.Message, "the Device was deleted") {
		t.Fatalf("request = %+v, want Failed %s", got.Status, custody.ReasonWipeUnproven)
	}
}

// TestAWipeRequestOfAnEarlierDeviceBlocksNoOther accepts a request for a
// Device recorded again while one for its earlier incarnation has not ended.
func TestAWipeRequestOfAnEarlierDeviceBlocksNoOther(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	earlier := newWipeRequest("wipe-earlier", device)
	e.create(earlier)
	e.wipeFree(earlier.Name, 1)
	if err := e.admin.Delete(e.ctx, e.device(device.Name)); err != nil {
		t.Fatal(err)
	}
	again := e.recreate(device)
	e.until("custody follows the new Device", func() bool { return e.custody(device.Name).Labels[ops.LabelDeviceUID] == string(again.UID) })
	later := newWipeRequest("wipe-later", again)
	e.create(later)
	if got := e.wipeFree(later.Name, 1); got.Status.Phase != ops.WipeRequestWiping {
		t.Fatalf("request = %+v", got.Status)
	}
	if got := e.readWipeRequest(earlier.Name); got.Status.Phase != ops.WipeRequestWiping {
		t.Fatalf("the earlier request ended: %+v", got.Status)
	}
}

// TestAWipeRequestWhoseServerChangedSendsNothing moves the fence after the
// request was accepted and before it made a wipe: another operation ran, so
// the request fails and makes no wipe.
func TestAWipeRequestWhoseServerChangedSendsNothing(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-fence-moved", device)
	e.create(request)
	if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
		t.Fatal(err)
	}
	if got := e.readWipeRequest(request.Name); got.Status.Phase != ops.WipeRequestWiping {
		t.Fatalf("request = %+v", got.Status)
	}
	e.unwipe(device.Name)
	if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
		t.Fatal(err)
	}
	got := e.readWipeRequest(request.Name)
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != WipeRequestServerChanged || len(got.Status.Wipes) != 0 {
		t.Fatalf("request = %+v, want Failed %s", got.Status, WipeRequestServerChanged)
	}
}

// TestAClaimBeatsAWipeRequest gives the server to a holder after the request
// made its wipe and before the coordinator admitted it. The coordinator
// refuses the wipe, nothing is sent, and the holder keeps the server.
func TestAClaimBeatsAWipeRequest(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-raced", device)
	e.create(request)
	for range 2 {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
			t.Fatal(err)
		}
	}
	made := e.readWipeRequest(request.Name)
	if len(made.Status.Wipes) != 1 {
		t.Fatalf("request = %+v", made.Status)
	}
	state := e.custody(device.Name)
	state.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "allocation-synthetic"}}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	var got *ops.DeviceWipeRequest
	e.until("the request ends", func() bool {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil && !apierrors.IsConflict(err) {
			t.Logf("wipe request: %v", err)
		}
		got = e.readWipeRequest(request.Name)
		return got.Status.Phase.Ended()
	})
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonHolderMismatch {
		t.Fatalf("request = %+v, want Failed %s", got.Status, custody.ReasonHolderMismatch)
	}
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil {
		t.Fatal(err)
	}
	if wipe.Status.Admission != nil || wipe.Status.AdmittedAt != nil {
		t.Fatalf("the wipe was admitted under a holder: %+v", wipe.Status)
	}
	if after := e.custody(device.Name); after.Spec.Holder.Type != ops.HolderAllocation || after.Spec.ActiveOperation != nil {
		t.Fatalf("custody = %+v", after.Spec)
	}
}

// resetBMC runs a BMC reset of the free server to its end.
func (e *env) resetBMC(device *inventory.Device) {
	e.t.Helper()
	reset := &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-bmcreset-", Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceBMCResetSpec{OperationEnvelope: staffEnvelope(device), ExpectedSystemUUID: device.Spec.Identity.SystemUUID}}
	e.create(reset)
	e.until("the BMC reset ends", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(reset), reset); err != nil {
			e.t.Fatal(err)
		}
		return reset.Status.Phase.Ended()
	})
	if reset.Status.Admission == nil {
		e.t.Fatalf("the BMC reset was not admitted: %+v", reset.Status)
	}
}

// rediscover records a read of the server that is newer than any operation.
func (e *env) rediscover(name string) {
	e.t.Helper()
	device := e.device(name)
	device.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(time.Now().Add(time.Minute))
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// TestAWipeRequestDuringABMCResetKeepsTheProof asks for a wipe of a server that
// its release's wipe proved clean, while a real reset runs. The proof is
// custody's current one again once the reset ended, so nothing wipes the server
// and it stays available.
func TestAWipeRequestDuringABMCResetKeepsTheProof(t *testing.T) {
	e, device := usedServer(t)
	proof := e.custody(device.Name).Spec.LastResult
	reset := &ops.DeviceBMCReset{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-bmcreset-", Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceBMCResetSpec{OperationEnvelope: staffEnvelope(device), ExpectedSystemUUID: device.Spec.Identity.SystemUUID}}
	e.create(reset)
	for range 20 {
		if active := e.custody(device.Name).Spec.ActiveOperation; active != nil {
			break
		}
		if _, err := e.loop.Coordinator.Reconcile(e.ctx, device.Name); err != nil {
			t.Fatal(err)
		}
	}
	if state := e.custody(device.Name); !runsBMCReset(state) || custody.CurrentResult(&state.Spec) != nil {
		t.Fatalf("custody = %+v, want a running reset that hides the proof", state.Spec)
	}
	request := newWipeRequest("wipe-during-reset", device)
	e.create(request)
	if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
		t.Fatal(err)
	}
	if got := e.readWipeRequest(request.Name); got.Status.Acceptance == nil {
		t.Fatalf("request = %+v, want it accepted", got.Status)
	}
	e.until("the reset and the request end", func() bool {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil && !apierrors.IsConflict(err) {
			t.Logf("wipe request: %v", err)
		}
		return e.readWipeRequest(request.Name).Status.Phase.Ended()
	})
	got, state := e.readWipeRequest(request.Name), e.custody(device.Name)
	if got.Status.Reason != WipeRequestAlreadyWiped || len(got.Status.Wipes) != 0 {
		t.Fatalf("request = %+v, want it ended by the proof", got.Status)
	}
	if state.Spec.LastBMCResult == nil || state.Spec.LastResult.Name != proof.Name || custody.CurrentProof(&state.Spec, proof.Name, proof.Fence) != nil {
		t.Fatalf("custody = %+v, want the proof kept after the reset", state.Spec)
	}
	e.until("the server is available", func() bool {
		condition := e.available(device.Name)
		return condition != nil && condition.Status == metav1.ConditionTrue
	})
}

// TestAWipeRequestRetriesAFailedWipe fails the first wipe at the site, which
// may have changed the server: it never counts as clean. The request waits
// while the BMC is reset and until discovery reads the server again, and then
// the next step wipes again once the site can.
func TestAWipeRequestRetriesAFailedWipe(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	e.addDrive(device.Name, "disk-1")
	request := newWipeRequest("wipe-retried", device)
	e.create(request)
	until := func(what string, done func(ops.DeviceWipeRequestStatus) bool) {
		e.until(what, func() bool {
			if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil && !apierrors.IsConflict(err) {
				t.Logf("wipe request: %v", err)
			}
			got := e.readWipeRequest(request.Name)
			if got.Status.Phase.Ended() {
				t.Fatalf("request ended %+v", got.Status)
			}
			return done(got.Status)
		})
	}
	until("the first wipe fails", func(status ops.DeviceWipeRequestStatus) bool {
		return status.Reason == WipeRequestWaitingForBMC && len(status.Wipes) == 1
	})
	// Two resets run. Custody keeps only the last one's result.
	for range 2 {
		e.resetBMC(device)
	}
	e.rediscover(device.Name)
	until("the second wipe is made", func(status ops.DeviceWipeRequestStatus) bool { return status.Reason == "" && len(status.Wipes) == 2 })
	failed := e.readWipeRequest(request.Name).Status.Wipes[0]
	if failed.Phase != ops.PhaseFailed {
		t.Fatalf("first wipe = %+v", failed)
	}
	if condition := e.available(device.Name); condition == nil || condition.Status == metav1.ConditionTrue {
		t.Fatalf("a failed wipe made the capacity Available: %+v", condition)
	}
	e.enrollDrive(device.Name, "disk-1")
	done := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestSucceeded)
	e.requireRequestWipes(done)
	if len(done.Status.Wipes) < 2 || done.Status.Wipes[len(done.Status.Wipes)-1].Fence <= failed.Fence {
		t.Fatalf("wipes = %+v", done.Status.Wipes)
	}
}

// failingCreates fails every DeviceWipe create, as a manager that stopped
// between recording a wipe and creating it.
type failingCreates struct{ client.Client }

func (f failingCreates) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	if _, ok := object.(*ops.DeviceWipe); ok {
		return errors.New("synthetic: the manager stopped")
	}
	return f.Client.Create(ctx, object, options...)
}

// TestAWipeRequestResumesAfterTheManagerRestarts records the wipe and loses
// its create. A new manager reads the record and makes the same wipe, which
// frees the server.
func TestAWipeRequestResumesAfterTheManagerRestarts(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-restarted", device)
	e.create(request)
	stopped := *e.allocator
	stopped.Releaser = failingCreates{e.admin}
	if _, err := stopped.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := stopped.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err == nil {
		t.Fatal("the create did not fail")
	}
	recorded := e.readWipeRequest(request.Name)
	if len(recorded.Status.Wipes) != 1 {
		t.Fatalf("request = %+v", recorded.Status)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: recorded.Status.Wipes[0].Name}, &ops.DeviceWipe{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the wipe exists: %v", err)
	}
	restarted := *e.allocator
	done := e.wipeFreeUntil(&restarted, request.Name, ops.WipeRequestSucceeded)
	if len(done.Status.Wipes) != 1 || done.Status.Wipes[0].Name != recorded.Status.Wipes[0].Name {
		t.Fatalf("wipes = %+v", done.Status.Wipes)
	}
	e.requireRequestWipes(done)
}

// TestAWipeRequestWipeIsAdmittedOnlyForItsRequest creates wipes that name a
// request the coordinator cannot match: one the request does not list, one
// for another request, one misnamed, and one whose fence moved. Each fails at
// admission and sends nothing, and the server stays free.
func TestAWipeRequestWipeIsAdmittedOnlyForItsRequest(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-admission", device)
	e.create(request)
	accepted := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestWiping)
	pin := accepted.Status.Acceptance.Pin
	forged := func(name, by string, step int32, requestUID string) *ops.DeviceWipe {
		drives, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(e.device(device.Name)), nil)
		if err != nil {
			t.Fatal(err)
		}
		return &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID), ops.LabelWipeRequestUID: requestUID}}, Spec: ops.DeviceWipeSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: e.allocator.ReleaseCreator, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic forged wipe"}}},
			Step:              step, Policy: pin.CleaningPolicy.CleaningPolicyReference, Assurance: pin.CleaningPolicy.Spec.Assurance, Drives: drives, BootInterface: pin.BootInterface,
			WipeRequest: &ops.LocalReference{Name: by},
		}}
	}
	refused := func(object *ops.DeviceWipe, reason string) {
		t.Helper()
		e.create(object)
		e.until("wipe "+object.Name+" ends", func() bool {
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(object), object); err != nil {
				t.Fatal(err)
			}
			return object.Status.Phase.Ended()
		})
		if object.Status.Phase != ops.PhaseFailed || object.Status.Reason != reason || object.Status.Admission != nil {
			t.Fatalf("wipe %s = %+v, want Failed %s", object.Name, object.Status, reason)
		}
		if !Free(e.custody(device.Name), e.device(device.Name)) {
			t.Fatalf("a refused wipe took the server: %+v", e.custody(device.Name).Spec)
		}
	}
	// The request has listed no wipe yet: its own first name is refused.
	refused(forged(custody.WipeName(request.Name, 1), request.Name, 1, string(accepted.UID)), custody.ReasonWipeRequestMismatch)
	refused(forged(custody.WipeName("wipe-other", 1), "wipe-other", 1, string(accepted.UID)), custody.ReasonWipeRequestMismatch)
	refused(forged("wipe-misnamed-1", request.Name, 1, string(accepted.UID)), custody.ReasonNameMismatch)
	// A wipe with no request names none.
	orphan := forged(custody.WipeName(request.Name, 3), request.Name, 3, string(accepted.UID))
	orphan.Spec.WipeRequest = nil
	if err := e.admin.Create(e.ctx, orphan); err == nil {
		t.Fatal("the API accepted a service-request wipe that names no request")
	}

	// The request made its first wipe step, and the fence moved before the
	// coordinator admitted it: the wipe is refused, and so the request ends.
	// The first request has not ended, so it is deleted first.
	if err := e.admin.Delete(e.ctx, accepted); err != nil {
		t.Fatal(err)
	}
	stale := newWipeRequest("wipe-admission-stale", device)
	e.create(stale)
	for range 2 {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(stale)); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.readWipeRequest(stale.Name); len(got.Status.Wipes) != 1 {
		t.Fatalf("stale = %+v", got.Status)
	}
	e.unwipe(device.Name)
	var got *ops.DeviceWipeRequest
	e.until("the stale request ends", func() bool {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(stale)); err != nil && !apierrors.IsConflict(err) {
			t.Logf("wipe request: %v", err)
		}
		got = e.readWipeRequest(stale.Name)
		return got.Status.Phase.Ended()
	})
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != custody.ReasonWipeRequestMismatch {
		t.Fatalf("stale = %+v, want Failed %s", got.Status, custody.ReasonWipeRequestMismatch)
	}
}

// TestAnUnadmittedRequestWipeExpires leaves a request's wipe unadmitted past
// the staff expiry, as staff operations are: the coordinator cancels it, and
// the request ends with nothing sent.
func TestAnUnadmittedRequestWipeExpires(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-expiring", device)
	e.create(request)
	for range 2 {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
			t.Fatal(err)
		}
	}
	made := e.readWipeRequest(request.Name)
	if len(made.Status.Wipes) != 1 {
		t.Fatalf("request = %+v", made.Status)
	}
	e.loop.Coordinator.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	wipe := &ops.DeviceWipe{}
	e.until("the wipe ends", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil {
			t.Fatal(err)
		}
		return wipe.Status.Phase.Ended()
	})
	e.loop.Coordinator.Now = nil
	if wipe.Status.Phase != ops.PhaseCancelled || wipe.Status.Reason != custody.ReasonExpired || wipe.Status.Admission != nil {
		t.Fatalf("wipe = %+v, want Cancelled %s", wipe.Status, custody.ReasonExpired)
	}
	got := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestFailed)
	if got.Status.Reason != custody.ReasonExpired {
		t.Fatalf("request = %+v", got.Status)
	}
}

// TestAWipeRequestWipesNoAdoptedServer refuses a request for a server whose
// capacity adopts it, and refuses at admission the wipe of a request that was
// accepted before the capacity adopted it. Nothing is sent.
func TestAWipeRequestWipesNoAdoptedServer(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-before-adoption", device)
	e.create(request)
	for range 2 {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
			t.Fatal(err)
		}
	}
	made := e.readWipeRequest(request.Name)
	if len(made.Status.Wipes) != 1 {
		t.Fatalf("request = %+v", made.Status)
	}
	e.adopt(device.Name, fleetv1.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-adopted"})
	wipe := &ops.DeviceWipe{}
	e.until("the wipe ends", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil {
			t.Fatal(err)
		}
		return wipe.Status.Phase.Ended()
	})
	if wipe.Status.Phase != ops.PhaseFailed || wipe.Status.Reason != custody.ReasonAdoptedDevice || wipe.Status.Admission != nil {
		t.Fatalf("wipe = %+v, want refused with %s", wipe.Status, custody.ReasonAdoptedDevice)
	}
	got := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestFailed)
	if got.Status.Reason != custody.ReasonAdoptedDevice {
		t.Fatalf("request = %+v", got.Status)
	}
	e.refuseWipeRequest(newWipeRequest("wipe-adopted", device), custody.ReasonAdoptedDevice)
}

// TestAWipeRequestStopsWhenAnOperationRanBetweenSteps fails the first wipe,
// then lets other operations move the fence before the request makes its next
// step: the request ends with nothing more sent.
func TestAWipeRequestStopsWhenAnOperationRanBetweenSteps(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	e.addDrive(device.Name, "disk-1")
	request := newWipeRequest("wipe-between-steps", device)
	e.create(request)
	for range 2 {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
			t.Fatal(err)
		}
	}
	first := e.readWipeRequest(request.Name).Status.Wipes[0]
	wipe := &ops.DeviceWipe{}
	e.until("the first wipe fails", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: first.Name}, wipe); err != nil {
			t.Fatal(err)
		}
		return wipe.Status.Phase.Ended()
	})
	if wipe.Status.Phase != ops.PhaseFailed || wipe.Status.Admission == nil {
		t.Fatalf("first wipe = %+v", wipe.Status)
	}
	e.unwipe(device.Name)
	e.unwipe(device.Name)
	if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
		t.Fatal(err)
	}
	got := e.readWipeRequest(request.Name)
	if got.Status.Phase != ops.WipeRequestFailed || got.Status.Reason != WipeRequestServerChanged || len(got.Status.Wipes) != 1 {
		t.Fatalf("request = %+v, want Failed %s after one wipe", got.Status, WipeRequestServerChanged)
	}
}

// TestAWipeRequestWhoseEvidenceProvesNothingStops runs a wipe whose site
// reports no drive by serial: it succeeds and proves nothing, and since every
// wipe would end the same way the request stops after one.
func TestAWipeRequestWhoseEvidenceProvesNothingStops(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	e.runner.Kinds["DeviceWipe"] = simwork.Wipe{}
	request := newWipeRequest("wipe-no-serials", device)
	e.create(request)
	got := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestFailed)
	if got.Status.Reason != custody.ReasonWipeUnproven || len(got.Status.Wipes) != 1 || got.Status.Wipes[0].Phase != ops.PhaseSucceeded {
		t.Fatalf("request = %+v", got.Status)
	}
	e.requireUnavailable(device.Name, "WipeRequired")
}

// TestTwoWipeRequestsOfOneServer accepts the first and refuses the second.
func TestTwoWipeRequestsOfOneServer(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	first := newWipeRequest("wipe-first", device)
	e.create(first)
	e.wipeFreeUntil(e.allocator, first.Name, ops.WipeRequestWiping)
	e.refuseWipeRequest(newWipeRequest("wipe-second", device), WipeRequestInProgress)
	long := newWipeRequest(strings.Repeat("w", 250), device)
	e.refuseWipeRequest(long, WipeRequestNameTooLong)
}

// markWorkload records the next state of an external workload on the Device,
// and the discovery that follows the change.
func (e *env) markWorkload(name string, state inventory.ExternalWorkloadState) {
	e.t.Helper()
	device := e.device(name)
	revision := int32(1)
	if device.Spec.ExternalWorkload != nil {
		revision = device.Spec.ExternalWorkload.Revision + 1
	}
	device.Spec.ExternalWorkload = &inventory.ExternalWorkload{State: state, Revision: revision, Reason: "synthetic"}
	if err := e.admin.Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
	storage := *cleaning.StorageOf(device)
	if err := fixture.Discover(e.ctx, e.admin, fixture.Enrollment{namespace + "/" + name: e.enrollment[namespace+"/"+name]}, time.Now()); err != nil {
		e.t.Fatal(err)
	}
	device = e.device(name)
	*cleaning.StorageOf(device) = storage
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		e.t.Fatal(err)
	}
}

// TestAWipeRequestWipesNoServerWithAnExternalWorkload refuses a request for a
// server that records a running workload, and refuses at admission the wipe of
// a request that was accepted before the mark. Nothing is sent. A request made
// once the workload ended wipes the server.
func TestAWipeRequestWipesNoServerWithAnExternalWorkload(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	request := newWipeRequest("wipe-before-mark", device)
	e.create(request)
	for range 2 {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
			t.Fatal(err)
		}
	}
	made := e.readWipeRequest(request.Name)
	if len(made.Status.Wipes) != 1 {
		t.Fatalf("request = %+v", made.Status)
	}
	e.markWorkload(device.Name, inventory.ExternalWorkloadRunning)
	got := e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestFailed)
	if got.Status.Reason != custody.ReasonExternalWorkload {
		t.Fatalf("request = %+v", got.Status)
	}
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: made.Status.Wipes[0].Name}, wipe); err != nil {
		t.Fatal(err)
	}
	if wipe.Status.Phase != ops.PhaseFailed || wipe.Status.Reason != custody.ReasonExternalWorkload || wipe.Status.Admission != nil {
		t.Fatalf("wipe = %+v, want refused with %s", wipe.Status, custody.ReasonExternalWorkload)
	}
	e.refuseWipeRequest(newWipeRequest("wipe-marked", device), custody.ReasonExternalWorkload)

	e.markWorkload(device.Name, inventory.ExternalWorkloadEnded)
	after := newWipeRequest("wipe-after-end", device)
	e.create(after)
	e.wipeFreeUntil(e.allocator, after.Name, ops.WipeRequestSucceeded)
}

// TestAServerWithAnExternalWorkloadIsOnlyAdopted offers a marked server to no
// ordinary Machine and withdraws an allocation made before the mark, yet a
// Machine of the project its capacity adopts still binds it with no effect.
func TestAServerWithAnExternalWorkloadIsOnlyAdopted(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	ordinary := e.request(1)
	selected, err := e.allocator.newAllocation(e.ctx, ordinary, e.capacity(device.Name), e.device(device.Name), declared(), "")
	if err != nil {
		t.Fatal(err)
	}
	e.create(selected)
	e.markWorkload(device.Name, inventory.ExternalWorkloadRunning)
	e.requireUnavailable(device.Name, custody.ReasonExternalWorkload)
	if bound, err := e.allocator.Allocate(e.ctx, ordinary); err == nil && bound != nil && bound.Status.Phase == fleetv1.AllocationActive {
		t.Fatalf("a marked server was given to an ordinary Machine: %+v", bound.Spec)
	}
	if !e.withdrawn(selected) {
		t.Fatal("the allocation made before the mark was not withdrawn")
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("holder = %+v", holder)
	}

	owner := e.reservedOnly(2)
	e.adopt(device.Name, owner.Machine.Consumer)
	before := e.operations(device.Name)
	bound, err := e.allocator.Allocate(e.ctx, owner)
	if err != nil || !bound.Spec.Adopted() || bound.Spec.DeviceRef.Name != device.Name {
		t.Fatalf("adoption of a marked server = %+v, %v", bound, err)
	}
	if after := e.operations(device.Name); !reflect.DeepEqual(before, after) {
		t.Fatalf("adoption ran an operation: %v, then %v", before, after)
	}
}

// markOnRead runs after once, just after the first read of a Device.
type markOnRead struct {
	client.Client
	after func()
}

func (m *markOnRead) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	err := m.Client.Get(ctx, key, object, options...)
	if _, ok := object.(*inventory.Device); ok && m.after != nil {
		after := m.after
		m.after = nil
		after()
	}
	return err
}

// TestAClaimThatRacesAnExternalWorkloadLoses records the workload after the
// allocator checked the Device and before it claims custody.
func TestAClaimThatRacesAnExternalWorkloadLoses(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	selected, err := e.allocator.newAllocation(e.ctx, e.request(1), e.capacity(device.Name), e.device(device.Name), declared(), "")
	if err != nil {
		t.Fatal(err)
	}
	e.create(selected)
	e.allocator.Provider = &markOnRead{Client: e.allocator.Provider, after: func() { e.markWorkload(device.Name, inventory.ExternalWorkloadRunning) }}
	if claimed, err := e.allocator.claim(e.ctx, e.read(selected)); claimed || err != nil {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("holder = %+v", holder)
	}
	if !e.withdrawn(selected) {
		t.Fatal("the allocation that lost the race was not withdrawn")
	}
}
