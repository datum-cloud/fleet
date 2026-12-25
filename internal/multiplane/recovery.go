package multiplane

import (
	"context"
	"fmt"
	"path/filepath"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.datum.net/fleet/internal/allocation"
	fleet "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/staging"
)

// recoverer is the coordinator process's controller manager, with the
// release controller's recoverer of DeviceReleaseRecoveries wired as
// fleet-manager wires it: the manager's own cache is the provider project
// under the Metal provider's token, where custody and allocations are
// watched, and a second cache under the release controller's token watches
// recoveries and wipes. The allocator is the phases' allocator on the
// process's own custody coordinator. Nothing serves metrics or probes, and
// there is one coordinator process, so there is no leader election.
func recoverer(ctx context.Context, c Config, r *Runner) (ctrl.Manager, error) {
	// The caches watch, so their connections carry no request timeout.
	providerConfig, err := clientcmd.BuildConfigFromFlags("", filepath.Join(c.State, "provider", "management-project.json"))
	if err != nil {
		return nil, err
	}
	releaseConfig, err := clientcmd.BuildConfigFromFlags("", filepath.Join(c.State, "provider", "release-project.json"))
	if err != nil {
		return nil, err
	}
	scheme := Scheme()
	mgr, err := ctrl.NewManager(providerConfig, ctrl.Options{
		Scheme:                 scheme,
		Cache:                  manager.ProjectCacheOptions(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		return nil, err
	}
	release, err := ctrlcluster.New(releaseConfig, func(options *ctrlcluster.Options) {
		options.Scheme = scheme
		options.Cache = manager.ProjectCacheOptions()
	})
	if err != nil {
		return nil, err
	}
	// A recovery of lost custody reads the Machine from its project, as
	// the manager does through the engaged project.
	r.Allocator.Machines = r.machineReleased
	// The lab's consumers are fixed: only a project the lab does not know
	// departed.
	if err := staging.SetupRecovery(ctx, mgr, mgr, release, r.Allocator, &staging.Departures{Consumers: r}); err != nil {
		return nil, err
	}
	if err := staging.SetupWipeRequests(ctx, mgr, mgr, release, r.Allocator); err != nil {
		return nil, err
	}
	return mgr, nil
}

// machineReleased reads the allocation's Machine live through its project
// with the Metal provider's token. A Machine that is gone, deleting or another
// incarnation asked for its release. A project the lab does not know, or
// knows as another incarnation, cannot tell.
func (r *Runner) machineReleased(ctx context.Context, owner allocation.Machine) (bool, error) {
	consumer, err := r.Resolve(ctx, owner.Consumer)
	if err != nil {
		return false, err
	}
	if consumer.UID != owner.ConsumerUID {
		return false, fmt.Errorf("project %s is another incarnation", owner.Consumer.Name)
	}
	current := &fleet.Machine{}
	if err := consumer.Client.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name}, current); apierrors.IsNotFound(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return current.UID != owner.UID || !current.DeletionTimestamp.IsZero(), nil
}
