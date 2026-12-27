package staging

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
)

// stopReason is why the allocation says its release stopped, or "".
func (s *stack) stopReason(held *fleetv1.MachineAllocation) string {
	s.t.Helper()
	current := &fleetv1.MachineAllocation{}
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(held), current); err != nil {
		s.t.Fatal(err)
	}
	if condition := apiMeta.FindStatusCondition(current.Status.Conditions, allocation.ConditionCleaning); condition != nil {
		return condition.Reason
	}
	return ""
}

// recoveryOf is a staff recovery of the allocation's server, expecting custody
// as it reads now.
func (s *stack) recoveryOf(name string, held *fleetv1.MachineAllocation) *ops.DeviceReleaseRecovery {
	s.t.Helper()
	device := &inventory.Device{}
	if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: held.Spec.DeviceRef.Name}, device); err != nil {
		s.t.Fatal(err)
	}
	state := s.custody(device.Name)
	return &ops.DeviceReleaseRecovery{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: providerNamespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceReleaseRecoverySpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "operator@example.com"}, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic recovery"}}},
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID, AllocationRef: ops.LocalReference{Name: held.Name},
			ExpectedHolder: state.Spec.Holder.Type, ExpectedFence: state.Spec.Fence,
		},
	}
}

// changes are the provider changes that can move a stopped release and that
// the provider project's watches report, each made by an edit of its own.
func (s *stack) changes(held *fleetv1.MachineAllocation) map[string]func() error {
	key := func(name string) client.ObjectKey {
		return client.ObjectKey{Namespace: providerNamespace, Name: name}
	}
	annotate := func(object client.Object, name string) error {
		if err := s.admin.Get(s.ctx, key(name), object); err != nil {
			return err
		}
		object.SetAnnotations(map[string]string{"example.com/changed": "true"})
		return s.admin.Update(s.ctx, object)
	}
	device := held.Spec.DeviceRef.Name
	return map[string]func() error{
		"custody changes":        func() error { return annotate(&ops.DeviceCustody{}, device) },
		"the allocation changes": func() error { return annotate(&fleetv1.MachineAllocation{}, held.Name) },
		"a drive comes back": func() error {
			current := &inventory.Device{}
			if err := s.admin.Get(s.ctx, key(device), current); err != nil {
				return err
			}
			storage := current.Status.Discovery.Inventory.Systems[0].Storage
			back := storage.Drives[0]
			back.ID, back.SerialNumber = "disk-1", "SIM-BACK"
			storage.Drives = append(storage.Drives, back)
			return s.admin.Status().Update(s.ctx, current)
		},
		"the capacity names another policy": func() error {
			policy := examplePolicy(providerNamespace)
			policy.Name = "newer-cleaning"
			if err := s.admin.Create(s.ctx, policy); err != nil {
				return err
			}
			capacity := s.capacity(device)
			capacity.Spec.CleaningPolicyRef.Name = policy.Name
			return s.admin.Update(s.ctx, capacity)
		},
	}
}

// countPasses counts the reads of the allocation's custody by the allocator,
// which every pass of a release makes.
func (s *stack) countPasses(held *fleetv1.MachineAllocation) *atomic.Int64 {
	passes := &atomic.Int64{}
	s.allocator.Provider = countingReads{s.admin, held.Spec.DeviceRef.Name, passes}
	return passes
}

// countingReads counts the reads of one Device's custody.
type countingReads struct {
	client.Client
	device string
	reads  *atomic.Int64
}

func (c countingReads) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*ops.DeviceCustody); ok && key.Name == c.device {
		c.reads.Add(1)
	}
	return c.Client.Get(ctx, key, object, opts...)
}

var errUnwritten = errors.New("synthetic status write failure")

// unrecordable cannot write an allocation that says its release stopped.
type unrecordable struct{ client.Client }

func (c unrecordable) Status() client.SubResourceWriter {
	return unrecordableStatus{c.Client.Status()}
}

type unrecordableStatus struct{ client.SubResourceWriter }

func (c unrecordableStatus) Update(ctx context.Context, object client.Object, opts ...client.SubResourceUpdateOption) error {
	if record, ok := object.(*fleetv1.MachineAllocation); ok && apiMeta.FindStatusCondition(record.Status.Conditions, allocation.ConditionCleaning) != nil {
		return errUnwritten
	}
	return c.SubResourceWriter.Update(ctx, object, opts...)
}

// quiet waits until no pass was made for the given time. Nothing else is
// running, so only a retry could make one.
func (s *stack) quiet(passes *atomic.Int64, still time.Duration) int64 {
	s.t.Helper()
	last, since := passes.Load(), time.Now()
	for deadline := time.Now().Add(20*time.Second + 3*still); time.Since(since) < still; time.Sleep(20 * time.Millisecond) {
		if now := passes.Load(); now != last {
			last, since = now, time.Now()
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("a stopped release is still retried: %d passes", last)
		}
	}
	return last
}

// lastRetry outlasts the retries still due when a release stops: every step
// before the stop asked for one, each later than the one before. One that came
// after a change would be taken for its wake.
const lastRetry = 15 * time.Second

// TestAStoppedReleaseSleepsUntilSomethingChanges runs the manager over a
// deleted Machine whose every wipe failed. The release falls quiet, and each
// change that can move it wakes it, a recovery included, which then frees the
// server.
func TestAStoppedReleaseSleepsUntilSomethingChanges(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	device := s.server(1)
	project := s.project()
	claim, held := s.bindIn(project, "stopped")
	s.kinds["DeviceWipe"] = failingWipe{s.kinds["DeviceWipe"]}
	if err := project.Client.Delete(s.ctx, s.getIn(project.Client, claim)); err != nil {
		t.Fatal(err)
	}
	passes := s.countPasses(held)
	s.startManager(project, consumerProject.UID)
	s.until("the release stops", func() bool { return s.stopReason(held) == custody.ReasonWipeFailed })
	s.quiet(passes, lastRetry)
	for name, change := range s.changes(held) {
		before := s.quiet(passes, 2*time.Second)
		if err := change(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s.eventually("the release is tried again when "+name, func() bool { return passes.Load() > before })
	}
	s.quiet(passes, 2*time.Second)
	s.kinds["DeviceWipe"] = simwork.Wipe{}
	s.servers[providerNamespace+"/"+device.Name] = withDisk(s.servers[providerNamespace+"/"+device.Name], "disk-1")
	s.startRecoverer()
	s.create(s.recoveryOf("recovery-wakes", held))
	s.until("the recovery frees the server and the Machine goes", func() bool {
		return s.phase(held) == fleetv1.AllocationReleased && client.IgnoreNotFound(project.Client.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{})) == nil &&
			project.Client.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}) != nil
	})
}

// TestAStoppedReleaseIsNotAnError stops a deleted Machine's release for a site
// that offers no way to boot a wipe, which no watch reports. The handler asks
// for a later pass and returns no error, and that pass goes on once the site
// offers it. A stop that could not be recorded is still an error.
func TestAStoppedReleaseIsNotAnError(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	s.server(1)
	handler := s.handler()
	claim, held := s.bind(handler, "stopped")
	if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
		t.Fatal(err)
	}
	pass := func() manager.Outcome { return handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)) }
	sites := s.allocator.Sites
	s.allocator.Sites = bootless{sites}
	provider := s.allocator.Provider
	s.allocator.Provider = unrecordable{s.admin}
	s.until("the stop cannot be recorded", func() bool { return errors.Is(pass().RetryError, errUnwritten) })
	s.allocator.Provider = provider

	for range 2 {
		if out := pass(); out.RetryError != nil || out.WakeAfter != releaseRecheck {
			t.Fatalf("outcome = %+v, want only a pass after %s", out, releaseRecheck)
		}
	}
	if reason := s.stopReason(held); reason != custody.ReasonNoWipeMethod {
		t.Fatalf("the allocation says %q", reason)
	}
	s.allocator.Sites = sites
	s.until("the release goes on", func() bool { pass(); return s.phase(held) == fleetv1.AllocationReleased })
}

// TestAGoneMachinesStoppedReleaseIsRetriedQuietly: provider events reach only
// Machines that exist, so the release of one that is gone keeps its retry,
// which is not logged as an error.
func TestAGoneMachinesStoppedReleaseIsRetriedQuietly(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	s.server(1)
	handler := s.handler()
	claim, held := s.bind(handler, "gone")
	s.stripAndDelete(claim)
	sites := s.allocator.Sites
	s.allocator.Sites = bootless{sites}
	var out manager.Outcome
	s.until("the release stops", func() bool {
		out = handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
		return s.stopReason(held) == custody.ReasonNoWipeMethod
	})
	if waits := (manager.InProgressError{}); !errors.As(out.RetryError, &waits) {
		t.Fatalf("outcome = %+v, want a quiet retry", out)
	}
	s.allocator.Sites = sites
	s.settle(handler, claim)
}

// TestAGoneMachinesStoppedReleaseIsWoken runs the manager over the stopped
// release of a Machine that is gone. The orphan check wakes it when custody or
// the allocation changes.
func TestAGoneMachinesStoppedReleaseIsWoken(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	s.server(1)
	project := s.project()
	claim, held := s.bindIn(project, "gone")
	s.strip(project.Client, claim)
	s.allocator.Sites = bootless{s.allocator.Sites}
	passes := s.countPasses(held)
	s.startManager(project, consumerProject.UID)
	s.until("the release stops", func() bool { return s.stopReason(held) == custody.ReasonNoWipeMethod })
	changes := s.changes(held)
	for _, name := range []string{"custody changes", "the allocation changes"} {
		s.quiet(passes, lastRetry)
		before := passes.Load()
		if err := changes[name](); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for passes.Load() == before {
			if time.Now().After(deadline) {
				t.Fatalf("the release was not tried again when %s", name)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// TestAStoppedReclaimIsTriedAgainLater stops a reclaim's release. The reclaimer
// returns no error. It is woken by what it watches, and asks for a later pass
// for what it does not, such as the Device.
func TestAStoppedReclaimIsTriedAgainLater(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	s.reserve(device.Name, consumerProject.RouteName)
	s.publish(s.public, consumerProject)
	claim := dedicatedClaim("dedicated")
	s.createIn(s.public, claim)
	drive(t, s.ctx, s.handler(), consumerProject, claim, 2)
	held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || held == nil {
		t.Fatalf("allocation = %v, %v", held, err)
	}
	sites := s.allocator.Sites
	s.allocator.Sites = bootless{sites}
	passes := s.countPasses(held)
	s.startReclaimer()
	s.releasePolicy(device.Name, nil, fleetv1.ReservationReleaseReclaim)
	s.until("the reclaim stops", func() bool { return s.stopReason(held) == custody.ReasonNoWipeMethod })
	s.quiet(passes, lastRetry)
	changes := s.changes(held)
	delete(changes, "a drive comes back")
	for name, change := range changes {
		before := s.quiet(passes, 2*time.Second)
		if err := change(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s.eventually("the reclaim is tried again when "+name, func() bool { return passes.Load() > before })
	}
	result, err := Reclaimer{Allocator: s.allocator}.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(held)})
	if err != nil || result.RequeueAfter != releaseRecheck {
		t.Fatalf("reconcile = %+v, %v, want only a pass after %s", result, err, releaseRecheck)
	}
}

// bootless is a site that offers no network boot, the only method a wipe uses.
type bootless struct{ custody.Sites }

func (bootless) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return []custody.OfferedMethod{{Method: ops.DeliveryVirtualMedia, Addresses: ops.AddressesDataNetwork, MediaService: "https://192.0.2.10:8443"}}, true, nil
}

// withDisk is the target with one more enrolled disk.
func withDisk(target fixture.Target, disk string) fixture.Target {
	target.Disks = append(slices.Clone(target.Disks), disk)
	return target
}
