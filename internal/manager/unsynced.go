package manager

import (
	"context"
	"fmt"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	sideProject  = "project"
	sideProvider = "provider"
)

var unsyncedProjects = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "fleet_manager_unsynced_watch_projects",
	Help: "Projects in which the manager cannot yet read a kind it watches, by side: engaged projects, or the provider project.",
}, []string{"side", "group", "kind"})

func init() { metrics.Registry.MustRegister(unsyncedProjects) }

type watchedKind struct {
	side string
	kind schema.GroupKind
}

// unsyncedWatches counts the projects in which a kind's first read has not
// finished. Several controllers watch the same kind, so it counts a project
// once however many of its watches wait.
type unsyncedWatches struct {
	mu      sync.Mutex
	waiting map[watchedKind]map[string]int
	gauge   *prometheus.GaugeVec
}

var unsynced = &unsyncedWatches{waiting: map[watchedKind]map[string]int{}, gauge: unsyncedProjects}

// begin records that a watch waits for its first read. The returned function
// records that the read finished. The end of ctx does too, because a project
// that left is not waited for. A kind the scheme lacks is counted by its Go
// type, because counting must not stop a watch.
func (u *unsyncedWatches) begin(ctx context.Context, side, project string, object client.Object, scheme *runtime.Scheme) func() {
	key := watchedKind{side: side}
	if gvk, err := apiutil.GVKForObject(object, scheme); err == nil {
		key.kind = gvk.GroupKind()
	} else {
		key.kind.Kind = fmt.Sprintf("%T", object)
	}
	u.add(key, project, 1)
	synced := sync.OnceFunc(func() { u.add(key, project, -1) })
	context.AfterFunc(ctx, synced)
	return synced
}

func (u *unsyncedWatches) add(key watchedKind, project string, change int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	projects := u.waiting[key]
	if projects == nil {
		projects = map[string]int{}
		u.waiting[key] = projects
	}
	projects[project] += change
	if projects[project] == 0 {
		delete(projects, project)
	}
	u.gauge.WithLabelValues(key.side, key.kind.Group, key.kind.Kind).Set(float64(len(projects)))
}
