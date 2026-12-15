package manager

import (
	"context"
	"testing"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/source"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

type kindlessCache struct {
	cache.Cache
	asked chan struct{}
}

func (c kindlessCache) GetInformer(context.Context, client.Object, ...cache.InformerGetOption) (cache.Informer, error) {
	select {
	case c.asked <- struct{}{}:
	default:
	}
	return nil, &apiMeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: ops.GroupVersion.Group, Kind: "DeviceManagementSession"}, SearchedVersions: []string{ops.GroupVersion.Version}}
}

type kindlessCluster struct {
	ctrlcluster.Cluster
	cache kindlessCache
}

func (c kindlessCluster) GetCache() cache.Cache { return c.cache }

func TestAProviderKindThatIsNotInstalledDoesNotStopTheManager(t *testing.T) {
	provider := kindlessCluster{cache: kindlessCache{asked: make(chan struct{}, 1)}}
	watch := watchProvider(SetupOptions{ProviderCluster: provider}, &ops.DeviceManagementSession{})
	if _, waits := watch.(source.TypedSyncingSource[ProviderEventRequest]); waits {
		t.Fatal("the controller would wait for this source's cache and stop the manager when the wait times out")
	}
	if err := watch.Start(t.Context(), nil); err != nil {
		t.Fatalf("Start = %v", err)
	}
	<-provider.cache.asked
}
