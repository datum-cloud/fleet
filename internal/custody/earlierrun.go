package custody

import (
	"context"
	"fmt"
	"sync"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// earlierRunsMaxAge is how long one read of the operations that may still run
// serves admission's waits and the capacity projector. Both look every second,
// and the read lists every kind.
const earlierRunsMaxAge = time.Minute

// EarlierRun is an operation admitted for another record of a server, and when
// custody stops holding the server for it.
type EarlierRun struct {
	Kind, Name string
	Until      time.Time
}

func (r EarlierRun) String() string {
	return fmt.Sprintf("%s %s was admitted for an earlier record of this server and may still run there until %s", r.Kind, r.Name, r.Until.UTC().Format(time.RFC3339))
}

// admittedRun is an admitted operation that may still run, as custody or its own
// status records it.
type admittedRun struct {
	EarlierRun
	// device is the UID of the Device it was admitted for.
	device   string
	snapshot ops.DeviceSnapshot
	// lost is set for one whose custody was lost and that the coordinator
	// refused, so custody of its own Device does not wait for it.
	lost bool
}

// EarlierRuns is every admitted operation that may still run, read at once.
type EarlierRuns struct {
	runs []admittedRun
	// recorded are the Devices that exist and are not retired.
	recorded map[types.UID]bool
}

// EarlierRuns reads the operations that may still run. A BMC reset is not one:
// it runs nothing on the host.
func (c *Coordinator) EarlierRuns(ctx context.Context) (*EarlierRuns, error) {
	return c.listRuns(ctx, false)
}

// listRuns reads the operations that may still run. With ended set it also reads
// those that ended, each until it ended, or until custody stopped holding the
// server for it when its end was recorded later.
func (c *Coordinator) listRuns(ctx context.Context, ended bool) (*EarlierRuns, error) {
	namespace, margin := client.InNamespace(c.config().Namespace), c.config().SkewMargin
	out := &EarlierRuns{recorded: map[types.UID]bool{}}
	// Custody names an operation before its status says so, and still does after
	// the operation is deleted.
	var custodies ops.DeviceCustodyList
	if err := c.Client.List(ctx, &custodies, namespace); err != nil {
		return nil, err
	}
	for index := range custodies.Items {
		custody := &custodies.Items[index]
		active := custody.Spec.ActiveOperation
		if active == nil {
			continue
		}
		if kind := c.Registry.Kind(active.Kind); kind != nil && !kind.BMCOnly {
			out.runs = append(out.runs, admittedRun{EarlierRun: EarlierRun{Kind: active.Kind, Name: active.Name, Until: active.Deadline.Add(margin)},
				device: custody.Labels[ops.LabelDeviceUID], snapshot: active.Snapshot})
		}
	}
	for _, kind := range c.Registry.Kinds() {
		if kind.BMCOnly {
			continue
		}
		list := kind.NewList()
		if err := c.Client.List(ctx, list, namespace); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, err
		}
		for _, operation := range kind.Items(list) {
			status := operation.OperationStatus()
			lost := CustodyWasLost(*status)
			if status.Deadline == nil || status.Snapshot == nil {
				continue
			}
			until := status.Deadline.Add(margin)
			if !lost && !status.Phase.Running() {
				if !ended {
					continue
				}
				if finished := status.FinishedAt; finished != nil && finished.Time.Before(until) {
					until = finished.Time
				}
			}
			out.runs = append(out.runs, admittedRun{EarlierRun: EarlierRun{Kind: kind.GVK.Kind, Name: operation.GetName(), Until: until},
				device: operation.GetLabels()[ops.LabelDeviceUID], snapshot: *status.Snapshot, lost: lost})
		}
	}
	if len(out.runs) == 0 {
		return out, nil
	}
	var devices inventory.DeviceList
	if err := c.Client.List(ctx, &devices, namespace); err != nil {
		return nil, err
	}
	for index := range devices.Items {
		if device := &devices.Items[index]; inventory.LifecycleOf(device) != inventory.DeviceRetired {
			out.recorded[device.UID] = true
		}
	}
	return out, nil
}

// For returns the operation that holds the Device's server the longest although
// custody of the Device does not name it, or nil.
//
// An operation of another Device counts when it was admitted for the same BMC
// key, or for the same system UUID while its own Device is gone or retired: two
// recorded Devices that share only a UUID are two servers, also when custody of
// the operation was lost. A placeholder UUID
// identifies no server. An operation of this Device counts only when its custody
// was lost and the coordinator refused it. Custody holds the server for any other.
//
// It counts until its own deadline and the clock skew, which is when custody ends
// an operation it names. Every admission records a deadline, so the hold always
// ends. An operation that was never admitted, or that its site ended, does not
// count.
func (r *EarlierRuns) For(device *inventory.Device, now time.Time) *EarlierRun {
	return r.longest(device, func(until time.Time) bool { return now.Before(until) })
}

func (r *EarlierRuns) longest(device *inventory.Device, counts func(until time.Time) bool) *EarlierRun {
	uuid, key := identityKey(device.Spec.Identity.SystemUUID), ""
	if discovery := device.Status.Discovery; discovery != nil && discovery.TLS != nil {
		key = discovery.TLS.PublicKeySHA256
	}
	var found *EarlierRun
	for index := range r.runs {
		run := &r.runs[index]
		if !counts(run.Until) || found != nil && !run.Until.After(found.Until) {
			continue
		}
		sameBMC := key != "" && run.snapshot.BMCPublicKeySHA256 == key
		sameUUID := uuid != "" && identityKey(run.snapshot.SystemUUID) == uuid
		own := run.device == string(device.UID)
		switch {
		case own && !run.lost, !sameBMC && !sameUUID:
		case own, sameBMC, !r.recorded[types.UID(run.device)]:
			found = &run.EarlierRun
		}
	}
	return found
}

// earlierCache is the last read of EarlierRuns, and when it began.
type earlierCache struct {
	sync.Mutex
	runs *EarlierRuns
	at   time.Time
}

// readEarlierRuns reads the operations that may still run now and keeps the
// result for CachedEarlierRuns.
func (c *Coordinator) readEarlierRuns(ctx context.Context) (*EarlierRuns, error) {
	at := c.now()
	runs, err := c.EarlierRuns(ctx)
	if err != nil {
		return nil, err
	}
	c.earlier.Lock()
	defer c.earlier.Unlock()
	if c.earlier.runs == nil || !at.Before(c.earlier.at) {
		c.earlier.runs, c.earlier.at = runs, at
	}
	return runs, nil
}

// CachedEarlierRuns is EarlierRuns as read within the last earlierRunsMaxAge, so
// it may miss an operation that came to count since. Nothing may be admitted or
// claimed on it. A failed read is not kept.
func (c *Coordinator) CachedEarlierRuns(ctx context.Context) (*EarlierRuns, error) {
	if runs := c.cachedEarlierRuns(); runs != nil {
		return runs, nil
	}
	return c.readEarlierRuns(ctx)
}

// cachedEarlierRuns is the kept read, or nil when it is too old.
func (c *Coordinator) cachedEarlierRuns() *EarlierRuns {
	now := c.now()
	c.earlier.Lock()
	defer c.earlier.Unlock()
	if age := now.Sub(c.earlier.at); age < 0 || age >= earlierRunsMaxAge {
		return nil
	}
	return c.earlier.runs
}

// earlierRun is the operation that admission waits for, or nil. A wait may rest
// on the cached read. That there is none always rests on a new read, and the
// operation is then admitted, so that read does not repeat.
func (c *Coordinator) earlierRun(ctx context.Context, device *inventory.Device) (*EarlierRun, error) {
	if runs := c.cachedEarlierRuns(); runs != nil {
		if found := runs.For(device, c.now()); found != nil {
			return found, nil
		}
	}
	runs, err := c.readEarlierRuns(ctx)
	if err != nil {
		return nil, err
	}
	return runs.For(device, c.now()), nil
}

// EarlierRun is the operation that admission waits for now, or nil.
func (c *Coordinator) EarlierRun(ctx context.Context, device *inventory.Device) (*EarlierRun, error) {
	return c.earlierRun(ctx, device)
}

// EarlierRunEnd is when the last operation that For counts, or counted, ended or
// stops holding the server, or the zero time when no record shows one. It rests
// on the operations' own records, so it is the same after a restart.
func (c *Coordinator) EarlierRunEnd(ctx context.Context, device *inventory.Device) (time.Time, error) {
	runs, err := c.listRuns(ctx, true)
	if err != nil {
		return time.Time{}, err
	}
	if last := runs.longest(device, func(time.Time) bool { return true }); last != nil {
		return last.Until, nil
	}
	return time.Time{}, nil
}
