package custody

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// recordedAgain admits a disk wipe on a server, then deletes its Device and
// records the same server again. Under another name the first Device's custody
// stays and still names the wipe. Under the same name that custody is lost.
func (e *env) recordedAgain(n int, sameName bool) (*inventory.Device, *ops.DeviceDiskWipe, ops.OperationStatus) {
	e.t.Helper()
	name, key := fmt.Sprintf("server-again-%d", n), fmt.Sprintf("%064x", n)
	device := e.wipeDevice(name, uid(n), key)
	earlier := e.diskWipe(diskWipeSpec(device))
	e.settle(name)
	before := e.requirePhase(earlier, ops.PhaseAdmitted, "")
	e.delete(device)
	if sameName {
		e.lose(name)
	} else {
		name += "-b"
	}
	return e.wipeDevice(name, uid(n), key), earlier, before
}

// hold gives a server to an allocation as a claim made before its earlier
// record was known to be in use would.
func (e *env) hold(device *inventory.Device, allocation string) {
	e.t.Helper()
	e.allocation(device, allocation, metal.AllocationActive)
	custody := e.custody(device.Name)
	custody.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: allocation}}
	if err := e.admin.Update(e.ctx, custody); err != nil {
		e.t.Fatal(err)
	}
}

// TestAServerRecordedAgainWaitsForItsEarlierOperation deletes a Device while
// its operation may run and records the server again. Until that operation's
// deadline nothing claims the server and nothing is admitted that reaches its
// host, and each operation says what it waits for and until when.
func TestAServerRecordedAgainWaitsForItsEarlierOperation(t *testing.T) {
	e := startEnv(t)
	for n, sameName := range []bool{false, true} {
		t.Run(fmt.Sprintf("same name %v", sameName), func(t *testing.T) {
			e := e.sub(t)
			device, earlier, before := e.recordedAgain(7000+n, sameName)
			until := before.Deadline.Add(DefaultSkewMargin)
			says := earlier.Name + " was admitted for an earlier record of this server and may still run there until " + until.UTC().Format(time.RFC3339)
			if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-early"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), says) {
				t.Fatalf("claim = %v, want it refused because %s", err, says)
			}
			refused := e.diskWipe(diskWipeSpec(device))
			e.settle(device.Name)
			if status := e.requirePhase(refused, ops.PhaseFailed, ReasonOperationInProgress); !strings.Contains(status.Message, says) || MayHaveRun(status) {
				t.Fatalf("status = %+v, want a refusal that says %s", status, says)
			}
			allocation := fmt.Sprintf("alloc-again-%d", n)
			e.hold(device, allocation)
			install := e.installation(device, allocation, "request-again")
			e.settle(device.Name)
			if status := e.requirePhase(install, ops.PhasePending, ReasonOperationInProgress); !strings.Contains(status.Message, says) {
				t.Fatalf("status = %+v, want it to wait because %s", status, says)
			}
			version := install.ResourceVersion
			e.settle(device.Name)
			if e.status(install); install.ResourceVersion != version {
				t.Fatal("a wait that did not change was written again")
			}
			e.clock.Advance(until.Sub(e.clock.Now()) - time.Second)
			e.discover(device, device.Status.Discovery.TLS.PublicKeySHA256, e.clock.Now())
			e.settle(device.Name)
			e.requirePhase(install, ops.PhasePending, ReasonOperationInProgress)
			e.clock.Advance(2 * time.Second)
			e.settle(device.Name)
			e.requirePhase(install, ops.PhaseAdmitted, "")
		})
	}
}

// TestAServerRecordedTwiceIsNotClaimedWhileOneRecordRuns records the server
// under a second name before its first Device is deleted, and claims it while an
// operation of the first runs.
func TestAServerRecordedTwiceIsNotClaimedWhileOneRecordRuns(t *testing.T) {
	e := startEnv(t)
	key := fmt.Sprintf("%064x", 7010)
	first := e.wipeDevice("server-again-7010", uid(7010), key)
	second := e.wipeDevice("server-again-7010-b", uid(7010), key)
	// Custody admits nothing for a server two Devices record, so the first is
	// alone when its operation is admitted.
	e.discover(second, fmt.Sprintf("%064x", 7011), e.clock.Now())
	earlier := e.diskWipe(diskWipeSpec(first))
	e.settle(first.Name)
	e.requirePhase(earlier, ops.PhaseAdmitted, "")
	e.discover(second, key, e.clock.Now())
	if err := e.coord.Claim(e.ctx, second.Name, second.UID, "alloc-early"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), earlier.Name) {
		t.Fatalf("claim = %v, want it refused for %s", err, earlier.Name)
	}
	if err := e.result(first.Name, ops.PhaseFailed, ""); err != nil {
		t.Fatal(err)
	}
	e.settle(first.Name)
	if err := e.coord.Claim(e.ctx, second.Name, second.UID, "alloc-early"); err != nil {
		t.Fatalf("claim after the operation ended = %v", err)
	}
}

// TestWhatAnEarlierRecordHolds decides which operations of other records hold a
// server.
func TestWhatAnEarlierRecordHolds(t *testing.T) {
	scheme := newScheme(t)
	now := time.Date(2000, 1, 2, 0, 0, 0, 0, time.UTC)
	key, other := fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)
	const placeholder = "03000200-0400-0500-0006-000700080009"
	recorded := func(name, incarnation string, lifecycle inventory.DeviceLifecycle) *inventory.Device {
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(incarnation)}, Spec: inventory.DeviceSpec{Lifecycle: lifecycle}}
		device.Spec.Identity.SystemUUID = uid(1)
		device.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{PublicKeySHA256: key}}
		return device
	}
	status := func(change func(*ops.OperationStatus)) ops.OperationStatus {
		deadline, at := metav1.NewTime(now.Add(time.Hour)), metav1.NewTime(now.Add(-time.Hour))
		out := ops.OperationStatus{Phase: ops.PhaseAdmitted, Admission: admitted(3), AdmittedAt: &at, Fence: 3, Deadline: &deadline, Snapshot: &ops.DeviceSnapshot{SystemUUID: strings.ToUpper(uid(1)), BMCPublicKeySHA256: other}}
		if change != nil {
			change(&out)
		}
		return out
	}
	wipe := func(change func(*ops.OperationStatus)) *ops.DeviceWipe {
		return &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: "earlier", Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: "uid-old"}}, Status: status(change)}
	}
	lost := func(s *ops.OperationStatus) {
		s.Phase, s.Reason = ops.PhaseFailed, ReasonDeviceIdentityMismatch
		s.Conditions = custodyLost(&ops.DeviceWipe{}, s.Reason, metav1.NewTime(now))
	}
	named := func(kind, incarnation string) *ops.DeviceCustody {
		s := status(nil)
		return &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: "server-old", Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: incarnation}},
			Spec: ops.DeviceCustodySpec{ActiveOperation: &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: kind, Name: "earlier"}, Deadline: *s.Deadline, Snapshot: *s.Snapshot}}}
	}
	for name, c := range map[string]struct {
		objects []client.Object
		uuid    string
		want    bool
	}{
		"nothing ran":                                                        {},
		"it runs and its Device is gone":                                     {objects: []client.Object{wipe(nil)}, want: true},
		"it runs and its Device is retired":                                  {objects: []client.Object{wipe(nil), recorded("server-old", "uid-old", inventory.DeviceRetired)}, want: true},
		"another recorded Device shares the UUID":                            {objects: []client.Object{wipe(nil), named("DeviceWipe", "uid-old"), recorded("server-old", "uid-old", inventory.DeviceActive)}},
		"another recorded Device has the BMC key":                            {objects: []client.Object{wipe(func(s *ops.OperationStatus) { s.Snapshot.BMCPublicKeySHA256 = key }), recorded("server-old", "uid-old", inventory.DeviceActive)}, want: true},
		"custody of it was lost":                                             {objects: []client.Object{wipe(lost)}, want: true},
		"custody of it was lost and another recorded Device shares the UUID": {objects: []client.Object{wipe(lost), recorded("server-old", "uid-old", inventory.DeviceActive)}},
		"custody of this Device's own was lost": {objects: []client.Object{func() client.Object {
			w := wipe(lost)
			w.Labels[ops.LabelDeviceUID] = "uid-new"
			return w
		}()}, want: true},
		"its deadline passed": {objects: []client.Object{wipe(func(s *ops.OperationStatus) {
			deadline := metav1.NewTime(now.Add(-DefaultSkewMargin))
			s.Deadline = &deadline
		})}},
		"its site ended it": {objects: []client.Object{wipe(func(s *ops.OperationStatus) { s.Phase, s.Reason = ops.PhaseFailed, ReasonStepFailed })}},
		"it was never admitted": {objects: []client.Object{wipe(func(s *ops.OperationStatus) {
			*s = ops.OperationStatus{Phase: ops.PhaseFailed, Reason: ReasonDeviceIdentityMismatch}
		})}},
		"it waits":                       {objects: []client.Object{wipe(func(s *ops.OperationStatus) { *s = ops.OperationStatus{Phase: ops.PhasePending} })}},
		"only custody still names it":    {objects: []client.Object{named("DeviceWipe", "uid-old")}, want: true},
		"custody names only a BMC reset": {objects: []client.Object{named("DeviceBMCReset", "uid-old")}},
		"it was a BMC reset":             {objects: []client.Object{&ops.DeviceBMCReset{ObjectMeta: wipe(nil).ObjectMeta, Status: status(nil)}}},
		"it ran on another server":       {objects: []client.Object{wipe(nil)}, uuid: uid(2)},
		"both record a placeholder UUID": {objects: []client.Object{wipe(func(s *ops.OperationStatus) { s.Snapshot.SystemUUID = placeholder })}, uuid: placeholder},
		"neither records a UUID":         {objects: []client.Object{wipe(func(s *ops.OperationStatus) { s.Snapshot.SystemUUID = "" })}, uuid: "none"},
		"only the BMC key is the same": {objects: []client.Object{wipe(func(s *ops.OperationStatus) {
			s.Snapshot.SystemUUID, s.Snapshot.BMCPublicKeySHA256 = placeholder, key
		})}, uuid: placeholder, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			device := recorded("server-new", "uid-new", inventory.DeviceActive)
			if c.uuid != "" {
				device.Spec.Identity.SystemUUID = c.uuid
			}
			registry, err := DefaultRegistry()
			if err != nil {
				t.Fatal(err)
			}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(c.objects, device)...).Build()
			coord := &Coordinator{Client: api, Registry: registry, Now: func() time.Time { return now }}
			found, err := coord.earlierRun(t.Context(), device)
			if err != nil || (found != nil) != c.want {
				t.Fatalf("earlier run = %v, %v, want one: %v", found, err, c.want)
			}
			if found != nil && (found.Name != "earlier" || !found.Until.Equal(now.Add(time.Hour+DefaultSkewMargin))) {
				t.Fatalf("earlier run = %v, want it until its own deadline", found)
			}
		})
	}
}
