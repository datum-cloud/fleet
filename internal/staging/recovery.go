package staging

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/serverstatus"
	"go.datum.net/fleet/internal/tenancy"
)

// Indexes of DeviceReleaseRecoveries on the release controller's cache.
const (
	recoveryDeviceIndex     = "spec.deviceRef.name"
	recoveryAllocationIndex = "spec.allocationRef.name"
)

// errRecovering means a recovery has not ended; the request is retried with
// backoff, and recovery, custody, wipe and allocation events wake it sooner.
var errRecovering = errors.New("the recovery is in progress")

// Recoverer consumes DeviceReleaseRecoveries as the release controller. It
// runs only on the provider's own objects.
type Recoverer struct {
	Allocator  *allocation.Allocator
	Departures *Departures
}

func (r Recoverer) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	if r.Allocator == nil {
		return reconcile.Result{}, errors.New("the recoverer has no allocator")
	}
	if request.Namespace != r.Allocator.Namespace {
		return reconcile.Result{}, nil
	}
	var departed allocation.Departure
	if r.Departures != nil {
		departed = r.Departures.Departed
	}
	result, err := r.Allocator.Recover(ctx, request.NamespacedName, departed)
	switch {
	case err != nil:
		return reconcile.Result{}, err
	case result.Done:
		return reconcile.Result{}, nil
	case result.RequeueAfter > 0:
		return reconcile.Result{RequeueAfter: result.RequeueAfter}, nil
	}
	return reconcile.Result{}, errRecovering
}

// MachineReleases reads a Machine live from its project's control plane, for
// a recovery of a server whose custody was lost. A project that is not
// engaged, or is engaged as another incarnation, cannot tell.
func MachineReleases(projects *manager.Projects) allocation.MachineReleases {
	return func(ctx context.Context, owner allocation.Machine) (bool, error) {
		if projects == nil || owner.Consumer != tenancy.Project(owner.Consumer.Name) {
			return false, fmt.Errorf("no engaged project serves consumer %s", owner.Consumer.Name)
		}
		var binding *manager.ProjectBinding
		if runtime := projects.Get(multicluster.ClusterName(owner.Consumer.Name)); runtime != nil {
			binding = &runtime.Binding
		}
		return machineReleased(ctx, binding, owner)
	}
}

// machineReleased reads the Machine live through the project it is engaged
// under.
func machineReleased(ctx context.Context, binding *manager.ProjectBinding, owner allocation.Machine) (bool, error) {
	switch {
	case binding == nil || binding.Live == nil:
		return false, fmt.Errorf("project %s is not engaged", owner.Consumer.Name)
	case binding.Project.UID != owner.ConsumerUID:
		return false, fmt.Errorf("project %s is engaged as another incarnation", owner.Consumer.Name)
	}
	current := &fleetv1.Machine{}
	if err := binding.Live.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name}, current); apierrors.IsNotFound(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return current.UID != owner.UID || !current.DeletionTimestamp.IsZero(), nil
}

// DefaultDepartureInterval is how far apart the two reads of the customers
// must be that show a project departed.
const DefaultDepartureInterval = 30 * time.Second

// customersKept is how long the last good read of the customers counts
// while no new one succeeds, as the server summaries count it.
const customersKept = 10 * time.Minute

// Departures decides whether an allocation's project departed, by the rule the
// server summaries use: the project is gone, or two good reads of the
// customers, at least Interval apart, did not name it. A failed read decides
// nothing. With no customer set, as where the manager serves a fixed set of
// projects, only a project the resolver finds gone departed.
type Departures struct {
	// Customers is the manager's own customer set. Nil says nothing.
	Customers serverstatus.Customers
	// Consumers resolves a consumer's current incarnation. Nil says nothing.
	Consumers tenancy.Resolver
	Interval  time.Duration
	Now       func() time.Time

	mu     sync.Mutex
	missed map[string]departureReads
}

type departureReads struct {
	count int
	last  time.Time
}

func (d *Departures) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Departures) interval() time.Duration {
	if d.Interval > 0 {
		return d.Interval
	}
	return DefaultDepartureInterval
}

// Departed is an allocation.Departure.
func (d *Departures) Departed(ctx context.Context, held *fleetv1.MachineAllocation) (bool, bool, time.Duration, error) {
	ref := held.Spec.ConsumerRef
	if d.Consumers != nil {
		// Without the incarnation label only a consumer that is gone counts,
		// never one whose UID differs from an empty one.
		var err error
		if uid := types.UID(held.Labels[fleetv1.LabelConsumerUID]); uid != "" {
			_, err = tenancy.Incarnation(ctx, d.Consumers, ref, uid)
		} else {
			_, err = d.Consumers.Resolve(ctx, ref)
		}
		if errors.Is(err, tenancy.ErrConsumerGone) {
			return true, true, 0, nil
		}
	}
	if d.Customers == nil || ref.APIGroup != tenancy.ProjectGroup || ref.Kind != tenancy.ProjectKind {
		return false, true, 0, nil
	}
	interval := d.interval()
	customers, err := d.Customers(ctx)
	if err != nil {
		return false, false, interval, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.missed == nil {
		d.missed = map[string]departureReads{}
	}
	if customers[ref.Name] {
		delete(d.missed, ref.Name)
		return false, true, 0, nil
	}
	now := d.now()
	reads := d.missed[ref.Name]
	if reads.count > 0 && now.Sub(reads.last) >= customersKept {
		reads = departureReads{}
	}
	if reads.count == 0 || now.Sub(reads.last) >= interval {
		reads.count++
		reads.last = now
		d.missed[ref.Name] = reads
	}
	if reads.count > 1 {
		return true, true, 0, nil
	}
	return false, false, interval - now.Sub(reads.last), nil
}

// SetupRecovery wires the Recoverer. Recoveries and wipes are watched on the
// release controller's cache, custody and allocations on the provider's. It is
// woken by a recovery's own changes, by custody changes of the Device a
// recovery names or that names a recovery, by changes of a recovery's wipes,
// and by changes of the allocation a recovery names. There is no periodic
// resync. It runs under the manager's leader lease. release is added to the
// manager here when it is not the provider cluster.
func SetupRecovery(ctx context.Context, mgr ctrl.Manager, provider, release ctrlcluster.Cluster, allocator *allocation.Allocator, departures *Departures) error {
	if mgr == nil || provider == nil || release == nil || allocator == nil || allocator.Namespace == "" {
		return fmt.Errorf("the recoverer requires a manager, the provider project, the release controller's cache and an allocator")
	}
	for name, field := range map[string]func(*ops.DeviceReleaseRecovery) string{
		recoveryDeviceIndex:     func(recovery *ops.DeviceReleaseRecovery) string { return recovery.Spec.DeviceRef.Name },
		recoveryAllocationIndex: func(recovery *ops.DeviceReleaseRecovery) string { return recovery.Spec.AllocationRef.Name },
	} {
		if err := release.GetFieldIndexer().IndexField(ctx, &ops.DeviceReleaseRecovery{}, name, func(object client.Object) []string {
			recovery, ok := object.(*ops.DeviceReleaseRecovery)
			if !ok || field(recovery) == "" {
				return nil
			}
			return []string{field(recovery)}
		}); err != nil {
			return err
		}
	}
	if release != provider {
		if err := mgr.Add(release); err != nil {
			return err
		}
	}
	namespace := allocator.Namespace
	reader := release.GetClient()
	byIndex := func(ctx context.Context, index, value string) []reconcile.Request {
		var recoveries ops.DeviceReleaseRecoveryList
		if err := reader.List(ctx, &recoveries, client.InNamespace(namespace), client.MatchingFields{index: value}); err != nil {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(recoveries.Items))
		for index := range recoveries.Items {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: recoveries.Items[index].Name}})
		}
		return requests
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("fleet-device-release-recovery").
		WatchesRawSource(source.Kind(release.GetCache(), client.Object(&ops.DeviceReleaseRecovery{}), handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			if object.GetNamespace() != namespace {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: object.GetName()}}}
		}))).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&ops.DeviceCustody{}), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			state, ok := object.(*ops.DeviceCustody)
			if !ok || state.Namespace != namespace {
				return nil
			}
			requests := byIndex(ctx, recoveryDeviceIndex, state.Name)
			if held := state.Spec.Holder.Recovery; held != nil {
				requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: held.Name}})
			}
			return requests
		}))).
		WatchesRawSource(source.Kind(release.GetCache(), client.Object(&ops.DeviceWipe{}), handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			wipe, ok := object.(*ops.DeviceWipe)
			if !ok || wipe.Namespace != namespace || wipe.Spec.Recovery == nil {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: wipe.Spec.Recovery.Name}}}
		}))).
		WatchesRawSource(source.Kind(provider.GetCache(), client.Object(&fleetv1.MachineAllocation{}), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []reconcile.Request {
			if object.GetNamespace() != namespace {
				return nil
			}
			return byIndex(ctx, recoveryAllocationIndex, object.GetName())
		}))).
		Complete(Recoverer{Allocator: allocator, Departures: departures})
}
