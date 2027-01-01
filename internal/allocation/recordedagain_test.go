package allocation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// runsUnderAnEarlierRecord creates an operation that was admitted for a Device
// that is gone, on the same server as device. It ends at the deadline.
func (e *env) runsUnderAnEarlierRecord(device *inventory.Device, deadline time.Time) *ops.DeviceCommissioning {
	e.t.Helper()
	earlier, err := custody.NewCommissioning(device, e.plan, ops.Creator{Username: "operator@example.com", UID: uid(805)}, "fixture intake")
	if err != nil {
		e.t.Fatal(err)
	}
	earlier.Spec.DeviceRef.Name = device.Name + "-old"
	earlier.Labels[ops.LabelDeviceUID] = uid(900)
	e.create(earlier)
	admitted, until := metav1.Now(), metav1.NewTime(deadline)
	earlier.Status = ops.OperationStatus{Phase: ops.PhaseAdmitted, Fence: 1, Admission: &ops.OperationAdmission{Fence: 1}, AdmittedAt: &admitted, Deadline: &until, InputDigest: fixtureDigest,
		Snapshot: &ops.DeviceSnapshot{SystemUUID: device.Spec.Identity.SystemUUID, BMCEndpoint: device.Spec.BMC.Endpoint, BMCPublicKeySHA256: device.Status.Discovery.TLS.PublicKeySHA256, DeviceGeneration: 1}}
	if err := e.admin.Status().Update(e.ctx, earlier); err != nil {
		e.t.Fatal(err)
	}
	return earlier
}

// TestCapacityIsWithheldForAnEarlierRecord keeps a server out of the pool while
// an operation may run under an earlier record of it, so the allocator does not
// pick it, and offers it again after that operation's deadline.
func TestCapacityIsWithheldForAnEarlierRecord(t *testing.T) {
	e := startEnv(t)
	e.projector.EarlierRuns = e.allocator.Custody.CachedEarlierRuns
	device := e.server(1)
	deadline := time.Now().Add(time.Hour).Truncate(time.Second)
	earlier := e.runsUnderAnEarlierRecord(device, deadline)
	// The read from before that operation is kept for a minute.
	e.loop.Coordinator.Now = func() time.Time { return time.Now().Add(time.Minute) }
	until := deadline.Add(e.allocator.Custody.SkewMargin())
	available := func() *metav1.Condition {
		return apiMeta.FindStatusCondition(e.capacity(device.Name).Status.Conditions, custody.ConditionAvailable)
	}
	e.until("the capacity says what it waits for", func() bool {
		found := available()
		return found != nil && found.Status == metav1.ConditionFalse && found.Reason == custody.ReasonOperationInProgress &&
			strings.Contains(found.Message, earlier.Name) && strings.Contains(found.Message, until.UTC().Format(time.RFC3339))
	})
	if allocation, err := e.allocator.Allocate(e.ctx, e.request(1)); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("allocate = %+v, %v, want the server left out", allocation, err)
	}
	var allocations fleetv1.MachineAllocationList
	if err := e.admin.List(e.ctx, &allocations, client.InNamespace(namespace)); err != nil || len(allocations.Items) != 0 {
		t.Fatalf("allocations = %+v, %v, want none made for a server that is refused", allocations.Items, err)
	}
	// A failed read leaves only this server undecided, and offers nobody it.
	cached := e.projector.EarlierRuns
	e.projector.EarlierRuns = func(context.Context) (*custody.EarlierRuns, error) { return nil, errors.New("unavailable") }
	if err := e.projector.ProjectAll(e.ctx); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("project = %v, want the failed read reported", err)
	}
	if found := available(); found.Status != metav1.ConditionUnknown || found.Reason != custody.ReasonEarlierWorkUnknown {
		t.Fatalf("available = %+v, want it unknown", found)
	}
	if offered, _, err := e.projector.Offer(e.ctx, e.capacity(device.Name)); offered || err == nil {
		t.Fatalf("offered %v, %v on a failed read", offered, err)
	}
	e.projector.EarlierRuns = cached
	later := func() time.Time { return until }
	e.projector.Now, e.projector.DiscoveryMaxAge = later, 24*time.Hour
	e.until("the capacity is offered again", func() bool { return available().Status == metav1.ConditionTrue })
}

// TestAWipeRequestWaitsOutAnEarlierRecord asks for a wipe of a free server while
// an operation may still run under an earlier record of it. Custody would refuse
// the wipe, so the request makes none until custody admits it.
func TestAWipeRequestWaitsOutAnEarlierRecord(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	deadline := time.Now().Add(time.Hour).Truncate(time.Second)
	earlier := e.runsUnderAnEarlierRecord(e.device(device.Name), deadline)
	request := newWipeRequest("wipe-after-earlier", device)
	e.create(request)
	e.until("the request says what it waits for", func() bool {
		if _, err := e.allocator.WipeFreeServer(e.ctx, client.ObjectKeyFromObject(request)); err != nil {
			t.Logf("wipe request: %v", err)
		}
		got := e.readWipeRequest(request.Name)
		if got.Status.Phase.Ended() || len(got.Status.Wipes) != 0 {
			t.Fatalf("request = %+v, want it to make no wipe and go on", got.Status)
		}
		return got.Status.Reason == WipeRequestWaitingForEarlierRun && strings.Contains(got.Status.Message, earlier.Name)
	})
	// The operation's site ends it.
	finished := metav1.Now()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(earlier), earlier); err != nil {
		t.Fatal(err)
	}
	earlier.Status.Phase, earlier.Status.FinishedAt = ops.PhaseSucceeded, &finished
	if err := e.admin.Status().Update(e.ctx, earlier); err != nil {
		t.Fatal(err)
	}
	// The coordinator keeps what it read for a minute.
	e.loop.Coordinator.Now = func() time.Time { return time.Now().Add(time.Minute) }
	e.requireRequestWipes(e.wipeFreeUntil(e.allocator, request.Name, ops.WipeRequestSucceeded))
}

// custodyLists counts how often custody is listed. Only the lookup of earlier
// records lists it through the coordinator for a server that is held.
type custodyLists struct {
	client.Client
	lists int
}

func (c *custodyLists) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if _, ok := list.(*ops.DeviceCustodyList); ok {
		c.lists++
	}
	return c.Client.List(ctx, list, options...)
}

// TestAHeldOperationIsNotLookedUpOnEveryPass runs the coordinator's loop while an
// installation waits for an operation of an earlier record, and another server is
// free. The passes come each second, and the lookup lists every kind, so one a
// minute serves both. That a read from before that operation is kept admits
// nothing.
func TestAHeldOperationIsNotLookedUpOnEveryPass(t *testing.T) {
	e := startEnv(t)
	e.projector.EarlierRuns = e.allocator.Custody.CachedEarlierRuns
	device := e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	free := e.server(2)
	e.runsUnderAnEarlierRecord(device, time.Now().Add(time.Hour))
	install, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")})
	if err != nil {
		t.Fatal(err)
	}
	reads := &custodyLists{Client: e.admin}
	coordinator, started := e.loop.Coordinator, time.Now()
	coordinator.Client = reads
	passes := func(at time.Duration, want int) {
		t.Helper()
		reads.lists = 0
		coordinator.Now = func() time.Time { return started.Add(at) }
		for range 5 {
			if err := e.loop.Pass(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(install), install); err != nil || install.Status.Phase != ops.PhasePending || install.Status.Reason != custody.ReasonOperationInProgress {
			t.Fatalf("installation = %+v, %v, want it to wait", install.Status, err)
		}
		if reads.lists != want {
			t.Errorf("5 passes after %s looked up earlier records %d times, want %d", at, reads.lists, want)
		}
	}
	passes(0, 1)
	passes(59*time.Second, 0)
	passes(61*time.Second, 1)
	if found := apiMeta.FindStatusCondition(e.capacity(free.Name).Status.Conditions, custody.ConditionAvailable); found == nil || found.Status != metav1.ConditionTrue {
		t.Errorf("available = %+v, want the free server offered", found)
	}
}
