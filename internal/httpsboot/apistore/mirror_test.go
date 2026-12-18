package apistore

import (
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

// A relist delivers its objects in no order. One of them can move the
// cache's version past a deleted object's before the same relist adds that
// object, from a list read before the delete. The mirror must not take the
// late add for the object being back.
func TestAnObjectLearnedGoneStaysGoneWhenARelistAddsItLate(t *testing.T) {
	object := func(name, uid, version string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), ResourceVersion: version}}
	}
	m := &mirror[*corev1.Secret]{trust: time.Hour, cached: map[string]*corev1.Secret{}, learned: map[string]*learnt[*corev1.Secret]{}, buried: map[types.UID]struct{}{}}
	// What the informer's handlers do with an object of a list.
	add := func(o *corev1.Secret) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.cached[o.Name] = o
		if newer(o.ResourceVersion, m.seen) {
			m.seen = o.ResourceVersion
		}
	}
	answer := func() verdict {
		m.mu.Lock()
		defer m.mu.Unlock()
		_, v := m.resolve("a")
		return v
	}

	m.deleted("a", "uid-a", "5")
	if got := answer(); got != gone {
		t.Fatalf("a deleted object reads as %v", got)
	}
	// The relist's first object is newer than the delete.
	add(object("b", "uid-b", "9"))
	if got := answer(); got == have {
		t.Fatalf("a deleted object reads as %v once the cache is past it", got)
	}
	// Its next is the deleted object, as the list saw it.
	add(object("a", "uid-a", "4"))
	if got := answer(); got == have {
		t.Fatal("a relist brought a deleted object back")
	}
	if _, cached := m.inCache("a"); cached {
		t.Fatal("the deleted object is read from the cache")
	}
	// Another object written under the name is a different object.
	add(object("a", "uid-a2", "12"))
	if got := answer(); got != have {
		t.Fatalf("the next object under the name reads as %v", got)
	}

	// The mirror remembers a bounded number of them.
	for n := range maxBuried + 10 {
		m.mu.Lock()
		m.bury(types.UID(fmt.Sprintf("uid-%d", n)))
		m.mu.Unlock()
	}
	if len(m.buried) != maxBuried || len(m.buriedOrder) != maxBuried {
		t.Fatalf("the mirror remembers %d and %d UIDs, past its bound of %d", len(m.buried), len(m.buriedOrder), maxBuried)
	}
}

// The store names its two kinds itself, so a process that starts while the
// API server is away starts.
func TestTheStoreStartsWithoutTheAPIServer(t *testing.T) {
	store, err := New(&rest.Config{Host: "https://127.0.0.1:1"}, Options{Namespace: "boot-windows"})
	if err != nil {
		t.Fatalf("the store needs the API server to be built: %v", err)
	}
	if store.Synced() {
		t.Fatal("a store that read nothing reads as loaded")
	}
}
