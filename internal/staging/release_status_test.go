package staging

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/site"
)

var errUnread = errors.New("synthetic read failure")

// unreadable is an API whose every read of one object fails.
type unreadable struct{ client.Client }

func (unreadable) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errUnread
}

// failingWipe is a site whose wipe always fails.
type failingWipe struct{ site.Kind }

func (failingWipe) Run(context.Context, *site.Work) (any, error) {
	return nil, errors.New("synthetic wipe failure")
}

// countingStatus counts the writes of Machine status.
func countingStatus(public client.Client, writes *int) client.Client {
	return interceptor.NewClient(public.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if _, ok := object.(*fleetv1.Machine); ok {
			*writes++
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}})
}

// TestADeletedMachineSaysHowItsReleaseStands deletes a Machine whose server
// cannot be wiped. The Machine says that its release runs, then that it is
// blocked, without what the allocation says of the wipe, and is written only
// when what it says changes. A failed wipe leaves no erase on it. While a
// staff recovery runs it says that the release runs, and that it is blocked
// once that recovery failed.
func TestADeletedMachineSaysHowItsReleaseStands(t *testing.T) {
	s := startStack(t)
	s.server(1)
	claim := s.claim("stuck")
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionTrue, "")
	s.kinds["DeviceWipe"] = failingWipe{s.kinds["DeviceWipe"]}
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}

	writes := 0
	handler := s.handlerFor(countingStatus(s.public, &writes), consumerProject)
	for range 3 {
		handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	}
	got := s.get(claim)
	assertCondition(t, got, "Ready", metav1.ConditionFalse, ReasonReleasing)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	if writes != 1 {
		t.Fatalf("status was written %d times while the release ran, want 1", writes)
	}

	s.until("the release stops", func() bool {
		out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
		return out.RetryError == nil && out.WakeAfter == releaseRecheck
	})
	handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	got = s.get(claim)
	assertCondition(t, got, "Ready", metav1.ConditionFalse, ReasonReleaseBlocked)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	// Each wipe showed its drives Pending until it failed, so the count
	// depends on which of them a pass saw. Once blocked, nothing changes.
	blocked := writes
	for range 2 {
		handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	}
	if writes != blocked {
		t.Fatalf("status was written %d more times once the release was blocked", writes-blocked)
	}
	if got := s.get(claim); got.Status.Release != nil || got.Status.Storage == nil || slices.ContainsFunc(got.Status.Storage.Drives, func(d fleetv1.MachineDrive) bool { return d.Erase != nil }) {
		t.Fatalf("a failed wipe left release %+v, storage %+v", got.Status.Release, got.Status.Storage)
	}
	// A wipe whose evidence was never accepted erased nothing in History.
	if found := resultEvents(t, s.ctx, s.public); len(found) != 0 {
		t.Fatalf("a stopped release recorded %v", found)
	}
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}
	message := apiMeta.FindStatusCondition(got.Status.Conditions, "Ready").Message
	if message != "The release of this Machine's server is blocked. Contact the provider." || strings.Contains(message, record.Spec.DeviceRef.Name) {
		t.Fatalf("message = %q", message)
	}

	// A staff recovery takes the release, which removes the allocation's
	// condition. If it fails, or is deleted, it still holds the release.
	device := &inventory.Device{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: record.Spec.DeviceRef.Name}, device); err != nil {
		t.Fatal(err)
	}
	state := s.custody(device.Name)
	recovery := &ops.DeviceReleaseRecovery{
		ObjectMeta: metav1.ObjectMeta{Name: "recovery-example", Namespace: providerNamespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceReleaseRecoverySpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "operator@example.com", UID: uid(806)}, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic recovery"}}},
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID, AllocationRef: ops.LocalReference{Name: record.Name},
			ExpectedHolder: ops.HolderRelease, ExpectedFence: state.Spec.Fence,
		},
	}
	s.create(recovery)
	state.Spec.Holder.Recovery = &ops.LocalReference{Name: recovery.Name}
	if err := s.admin.Update(s.ctx, state); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		phase ops.RecoveryPhase
		want  string
	}{{ops.RecoveryWiping, ReasonReleasing}, {ops.RecoveryFailed, ReasonReleaseBlocked}} {
		recovery.Status.Phase = step.phase
		if err := s.admin.Status().Update(s.ctx, recovery); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
		}
		if record, err = s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim)); err != nil || apiMeta.FindStatusCondition(record.Status.Conditions, allocation.ConditionCleaning) != nil {
			t.Fatalf("allocation = %+v, %v; the recovery took over its stop", record, err)
		}
		assertCondition(t, s.get(claim), "Ready", metav1.ConditionFalse, step.want)
		// While the recovery cannot be read, the Machine says what it said.
		s.allocator.Releaser = unreadable{s.admin}
		if err := handler.reportRelease(s.ctx, s.get(claim), machineIdentity(consumerProject, claim), nil); !errors.Is(err, errUnread) {
			t.Fatalf("report = %v, want %v", err, errUnread)
		}
		s.allocator.Releaser = s.admin
		assertCondition(t, s.get(claim), "Ready", metav1.ConditionFalse, step.want)
	}
	if err := s.admin.Delete(s.ctx, recovery); err != nil {
		t.Fatal(err)
	}
	handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionFalse, ReasonReleaseBlocked)
	if writes != blocked+2 {
		t.Fatalf("status was written %d times after the release was blocked, want 2", writes-blocked)
	}
}

// errQuotaDown is a quota owner that cannot be reached.
var errQuotaDown = errors.New("synthetic quota outage")

type unreleasableQuota struct{ recordedQuota }

func (*unreleasableQuota) Release(context.Context, allocation.Machine) error { return errQuotaDown }

// TestAMachineThatNeverHadAServerIsNotSaidToReleaseOne deletes a waiting
// Machine while its quota cannot be released.
func TestAMachineThatNeverHadAServerIsNotSaidToReleaseOne(t *testing.T) {
	s := startStack(t)
	handler := s.handler()
	claim := s.claim("waiting")
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	s.allocator.Quota = &unreleasableQuota{}
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); !errors.Is(out.RetryError, errQuotaDown) {
		t.Fatalf("release = %v, want %v", out.RetryError, errQuotaDown)
	}
	assertCondition(t, s.get(claim), "Ready", metav1.ConditionFalse, "InsufficientCapacity")
}

// TestADeletedMachineWhoseCustodyWasLostSaysItsReleaseIsBlocked deletes a
// Machine whose Active allocation custody no longer names.
func TestADeletedMachineWhoseCustodyWasLostSaysItsReleaseIsBlocked(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	handler := s.handler()
	claim := s.claim("lost")
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	state := s.custody(device.Name)
	state.Spec.Holder.AllocationRef.Name = "another-allocation"
	if err := s.admin.Update(s.ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError != nil || out.WakeAfter != releaseRecheck {
		t.Fatalf("release = %+v, want a stop that is tried again after %s", out, releaseRecheck)
	}
	got := s.get(claim)
	assertCondition(t, got, "Ready", metav1.ConditionFalse, ReasonReleaseBlocked)
	assertCondition(t, got, "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil || record.Status.Phase != fleetv1.AllocationActive {
		t.Fatalf("allocation = %+v, %v; it stays Active", record, err)
	}
}

// TestARefusedReleaseIsNotSaidToRunAfterAnotherError keeps ReleaseUnproven
// while the release fails for a reason that resolves nothing.
func TestARefusedReleaseIsNotSaidToRunAfterAnotherError(t *testing.T) {
	s := startStack(t)
	s.server(1)
	handler := s.handler()
	claim := s.claim("refused")
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	machine := machineIdentity(consumerProject, claim)
	for _, step := range []struct {
		cause error
		want  string
	}{
		{allocation.ErrEffectsUnproven, ReasonReleaseUnproven},
		{apierrors.NewServiceUnavailable("synthetic"), ReasonReleaseUnproven},
		{nil, ReasonReleasing},
	} {
		if err := handler.reportRelease(s.ctx, s.get(claim), machine, step.cause); err != nil {
			t.Fatal(err)
		}
		assertCondition(t, s.get(claim), "Ready", metav1.ConditionFalse, step.want)
	}
}
