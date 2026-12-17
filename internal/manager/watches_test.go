package manager

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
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
	cache  kindlessCache
	scheme *runtime.Scheme
}

func (c kindlessCluster) GetCache() cache.Cache      { return c.cache }
func (c kindlessCluster) GetScheme() *runtime.Scheme { return c.scheme }

func TestAProviderKindThatIsNotInstalledDoesNotStopTheManager(t *testing.T) {
	provider := kindlessCluster{scheme: fleetScheme(t), cache: kindlessCache{asked: make(chan struct{}, 1)}}
	watch := watchProvider(SetupOptions{ProviderCluster: provider}, &ops.DeviceManagementSession{})
	if _, waits := watch.(source.TypedSyncingSource[ProviderEventRequest]); waits {
		t.Fatal("the controller would wait for this source's cache and stop the manager when the wait times out")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := func() float64 {
		return testutil.ToFloat64(unsyncedProjects.WithLabelValues(sideProvider, ops.GroupVersion.Group, "DeviceManagementSession"))
	}
	if err := watch.Start(ctx, nil); err != nil {
		t.Fatalf("Start = %v", err)
	}
	<-provider.cache.asked
	if got := waiting(); got != 1 {
		t.Fatalf("the metric counts %v provider projects waiting, want 1", got)
	}
	cancel()
	for deadline := time.Now().Add(10 * time.Second); waiting() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the metric still counts a watch that ended")
		}
	}
}

func TestAProjectCountsOnceHoweverManyWatchesWait(t *testing.T) {
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test"}, []string{"side", "group", "kind"})
	waits := &unsyncedWatches{waiting: map[watchedKind]map[string]int{}, gauge: gauge}
	want := func(projects float64) {
		t.Helper()
		if got := testutil.ToFloat64(gauge.WithLabelValues(sideProject, ops.GroupVersion.Group, "DeviceManagementSession")); got != projects {
			t.Fatalf("waiting projects = %v, want %v", got, projects)
		}
	}
	begin := func(project string) func() {
		t.Helper()
		return waits.begin(t.Context(), sideProject, project, &ops.DeviceManagementSession{}, fleetScheme(t))
	}
	first, second, other := begin("east"), begin("east"), begin("west")
	want(2)
	first()
	first()
	want(2)
	second()
	want(1)
	other()
	want(0)
}

func TestAKindTheSchemeLacksDoesNotStopItsWatch(t *testing.T) {
	provider := kindlessCluster{scheme: runtime.NewScheme(), cache: kindlessCache{asked: make(chan struct{}, 1)}}
	if err := watchProvider(SetupOptions{ProviderCluster: provider}, &ops.DeviceManagementSession{}).Start(t.Context(), nil); err != nil {
		t.Fatalf("Start = %v", err)
	}
	<-provider.cache.asked
	if got := testutil.ToFloat64(unsyncedProjects.WithLabelValues(sideProvider, "", "*v1alpha1.DeviceManagementSession")); got != 1 {
		t.Fatalf("the metric counts %v provider projects waiting, want 1", got)
	}
}
