package apistore

import (
	"context"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// verdict is what a mirror knows about one name.
type verdict int

const (
	// miss: the cache holds nothing under the name and this process has
	// learned nothing about it. The cache may be behind, so a miss is not
	// an answer until the API server confirms it.
	miss verdict = iota
	// have: the object returned is the newest this process knows.
	have
	// gone: this process deleted the object, or a read of the API server
	// found nothing, and the cache has not caught up with that yet.
	gone
	// behind: the cache is behind what this process learned, and what it
	// learned is too old to answer from. Only a read of the API server
	// answers.
	behind
)

// mirror is what one process knows about the objects of one kind: the
// cache its informer feeds, and beside it what the process learned straight
// from the API server, from its own writes and from its direct reads, for
// as long as the cache is behind that.
//
// What was learned answers for trust. After that, while the cache is still
// behind it, the mirror answers behind and the store reads the API server
// again, so another process's later write is never hidden for longer.
//
// That an object is gone is kept until the cache has both added and dropped
// the object, or shows another under the name. The cache of a process that
// deletes what it just created may not have added it yet, and the add that
// follows must not bring the object back. If the watch never delivers the
// object at all, the next event of the kind that is later than it ends that.
//
// "Later" is only a safe test for events of the live watch, which arrive in
// resourceVersion order. The objects of a list, at the first sync and at
// every relist after a watch broke, arrive in no order, each at or before
// the list's own version. So an object of a relist can raise seen past a
// deleted object's version before the same relist adds that object, when
// the list was read before the delete. The mirror therefore also remembers
// the UID of every object it learned is gone, and ignores a cached object
// with such a UID: a UID is never used again, so that object is gone
// whatever the cache shows. The other direction needs nothing: when a
// relist makes the mirror drop an object it learned and the cache has yet to
// add, the answer is miss, which the store confirms with the API server
// before it says anything.
//
// An object a mirror returns is shared and must not be changed.
type mirror[T client.Object] struct {
	registration toolscache.ResourceEventHandlerRegistration
	trust        time.Duration

	mu     sync.Mutex
	cached map[string]T
	// seen is the newest resourceVersion the informer has delivered. Events
	// of the live watch arrive in resourceVersion order; the objects of a
	// list do not, so seen is the highest of them, not the last.
	seen    string
	learned map[string]*learnt[T]
	// buried holds the UIDs of objects this process learned are gone, until
	// the cache drops each, and at most maxBuried of them: buriedOrder is
	// the order they were added in.
	buried      map[types.UID]struct{}
	buriedOrder []types.UID
	// hold, when set, is handed every event instead of applying it. Tests
	// set it to keep a process's cache behind.
	hold func(apply func())
}

// maxBuried bounds the UIDs a mirror remembers as gone. An endpoint keeps at
// most a few hundred windows, so a UID that far back is one no cache still
// has to add.
const maxBuried = 1024

// bury remembers that the object with uid is gone. The caller holds mu.
func (m *mirror[T]) bury(uid types.UID) {
	if _, known := m.buried[uid]; known || uid == "" {
		return
	}
	if len(m.buriedOrder) == maxBuried {
		delete(m.buried, m.buriedOrder[0])
		m.buriedOrder = m.buriedOrder[1:]
	}
	m.buried[uid] = struct{}{}
	m.buriedOrder = append(m.buriedOrder, uid)
}

// kept returns what the cache holds under name, unless that is an object
// this process learned is gone. The caller holds mu.
func (m *mirror[T]) kept(name string) (T, bool) {
	object, cached := m.cached[name]
	if cached {
		if _, dead := m.buried[object.GetUID()]; dead {
			var none T
			return none, false
		}
	}
	return object, cached
}

// learnt is the state of one name as the API server last gave it to this
// process.
type learnt[T client.Object] struct {
	// version is the resourceVersion the state was read at.
	version string
	// present says whether an object was kept; object is that object.
	present bool
	object  T
	// uid, on a state that is not present, names the object that is gone.
	// It is empty when all that is known is that nothing was kept at
	// version.
	uid types.UID
	at  time.Time
}

// follow returns a mirror of the kind of object, fed by informers. changed
// is called with every object the informer adds or updates, and removed
// with every one it deletes.
func follow[T client.Object](ctx context.Context, informers cache.Cache, object T, trust time.Duration, changed, removed func(T)) (*mirror[T], error) {
	informer, err := informers.GetInformer(ctx, object)
	if err != nil {
		return nil, err
	}
	m := &mirror[T]{trust: trust, cached: map[string]T{}, learned: map[string]*learnt[T]{}, buried: map[types.UID]struct{}{}}
	deliver := func(apply func()) {
		m.mu.Lock()
		hold := m.hold
		m.mu.Unlock()
		if hold != nil {
			hold(apply)
			return
		}
		apply()
	}
	put := func(event any) {
		object, ok := event.(T)
		if !ok {
			return
		}
		deliver(func() {
			m.mu.Lock()
			m.cached[object.GetName()] = object
			if newer(object.GetResourceVersion(), m.seen) {
				m.seen = object.GetResourceVersion()
			}
			m.mu.Unlock()
			if changed != nil {
				changed(object)
			}
		})
	}
	m.registration, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    put,
		UpdateFunc: func(_, event any) { put(event) },
		DeleteFunc: func(event any) {
			// The last state of an object whose delete the watch missed is
			// not the state it was deleted at.
			unknown, missed := event.(toolscache.DeletedFinalStateUnknown)
			if missed {
				event = unknown.Obj
			}
			object, ok := event.(T)
			if !ok {
				return
			}
			deliver(func() {
				m.mu.Lock()
				if kept, ok := m.cached[object.GetName()]; ok && kept.GetUID() == object.GetUID() {
					delete(m.cached, object.GetName())
				}
				// The cache has dropped the object, so it cannot add it again.
				if _, dead := m.buried[object.GetUID()]; dead {
					delete(m.buried, object.GetUID())
					m.buriedOrder = slices.DeleteFunc(m.buriedOrder, func(uid types.UID) bool { return uid == object.GetUID() })
				}
				if !missed && newer(object.GetResourceVersion(), m.seen) {
					m.seen = object.GetResourceVersion()
				}
				m.mu.Unlock()
				if removed != nil {
					removed(object)
				}
			})
		},
	})
	return m, err
}

func (m *mirror[T]) synced() bool { return m.registration.HasSynced() }

// newer reports whether resourceVersion a is later than b. The API server
// hands out resourceVersions of one resource in increasing order. A version
// that cannot be compared is not newer.
func newer(a, b string) bool {
	if b == "" {
		return a != ""
	}
	order, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && order > 0
}

// caughtUp reports whether the cache shows what was learned, or something
// later. The caller holds mu.
func (m *mirror[T]) caughtUp(e *learnt[T], kept T, cached bool) bool {
	switch {
	case e.present && cached:
		return !newer(e.version, kept.GetResourceVersion())
	case e.present:
		// The cache is past the version and holds nothing: the object was
		// deleted since.
		return !newer(e.version, m.seen)
	case !cached:
		// An object this process knows is gone is not in the cache either
		// before the cache has heard of it or after the cache has dropped it.
		// Only the second is caught up: in the first the cache will still
		// add the object, and must not be believed when it does.
		return e.uid == "" || !newer(e.version, m.seen)
	case e.uid != "":
		return kept.GetUID() != e.uid
	}
	return newer(kept.GetResourceVersion(), e.version)
}

// resolve answers for one name. The caller holds mu.
func (m *mirror[T]) resolve(name string) (T, verdict) {
	var none T
	kept, cached := m.kept(name)
	e := m.learned[name]
	if e != nil && m.caughtUp(e, kept, cached) {
		delete(m.learned, name)
		e = nil
	}
	switch {
	case e == nil && cached:
		return kept, have
	case e == nil:
		return none, miss
	case time.Since(e.at) >= m.trust:
		return none, behind
	case e.present:
		return e.object, have
	}
	return none, gone
}

func (m *mirror[T]) get(name string) (T, verdict) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolve(name)
}

// inCache returns what the cache alone holds under name.
func (m *mirror[T]) inCache(name string) (T, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.kept(name)
}

// all returns every object the mirror has, and whether some name could not
// be answered because the cache is behind.
func (m *mirror[T]) all() (objects []T, unanswered bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range m.names() {
		switch object, state := m.resolve(name); state {
		case have:
			objects = append(objects, object)
		case behind:
			unanswered = true
		}
	}
	return objects, unanswered
}

// names is every name the cache or the learned states hold. The caller
// holds mu.
func (m *mirror[T]) names() []string {
	names := make([]string, 0, len(m.cached)+len(m.learned))
	for name := range m.cached {
		names = append(names, name)
	}
	for name := range m.learned {
		if _, cached := m.cached[name]; !cached {
			names = append(names, name)
		}
	}
	return names
}

// learn records an object the API server just returned: the answer to a
// write, or a direct read. It keeps what is already known when that is
// later, or says this very object is gone.
func (m *mirror[T]) learn(object T) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record(object)
}

func (m *mirror[T]) record(object T) {
	name, version := object.GetName(), object.GetResourceVersion()
	if kept, cached := m.kept(name); cached && !newer(version, kept.GetResourceVersion()) {
		return
	}
	if e := m.learned[name]; e != nil && (newer(e.version, version) || (!e.present && e.uid != "" && e.uid == object.GetUID())) {
		return
	}
	m.learned[name] = &learnt[T]{version: version, present: true, object: object, at: time.Now()}
}

// deleted records that this process deleted the object, whose last known
// resourceVersion is version.
func (m *mirror[T]) deleted(name string, uid types.UID, version string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.learned[name]; e != nil && e.present && e.object.GetUID() != uid && newer(e.version, version) {
		// Another object was written under the name since.
		return
	}
	m.bury(uid)
	m.learned[name] = &learnt[T]{version: version, uid: uid, at: time.Now()}
}

// lost records that a read of the API server found nothing under name: the
// newest object this process knows under it is gone.
func (m *mirror[T]) lost(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resolve(name)
	kept, cached := m.kept(name)
	e := m.learned[name]
	switch {
	case e != nil && e.present:
		m.bury(e.object.GetUID())
		m.learned[name] = &learnt[T]{version: e.version, uid: e.object.GetUID(), at: time.Now()}
	case e != nil:
		e.at = time.Now()
	case cached:
		m.learned[name] = &learnt[T]{version: kept.GetResourceVersion(), uid: kept.GetUID(), at: time.Now()}
		m.bury(kept.GetUID())
	}
}

// absorb records one list of every object, read from the API server at
// version: each object in it, and for every other name the mirror holds
// that nothing was kept under it at version.
func (m *mirror[T]) absorb(objects []T, version string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	listed := make(map[string]bool, len(objects))
	for _, object := range objects {
		listed[object.GetName()] = true
		m.record(object)
	}
	for _, name := range m.names() {
		if listed[name] {
			continue
		}
		e := m.learned[name]
		if e != nil && newer(e.version, version) {
			continue
		}
		kept, cached := m.kept(name)
		switch {
		case cached && !newer(kept.GetResourceVersion(), version):
			m.learned[name] = &learnt[T]{version: version, at: time.Now()}
		case cached || e == nil || (!e.present && e.uid == "") || !newer(e.version, m.seen):
			// The cache agrees, or holds an object written after the list.
			delete(m.learned, name)
		case e.present:
			// The cache has yet to add the object this process learned, and
			// the list shows it is gone already.
			m.bury(e.object.GetUID())
			m.learned[name] = &learnt[T]{version: e.version, uid: e.object.GetUID(), at: time.Now()}
		default:
			// The list confirms what this process learned is gone, and the
			// cache has yet to add it.
			e.at = time.Now()
		}
	}
}
