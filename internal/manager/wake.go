package manager

import (
	"context"
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"
)

// wakes puts a request back on its own controller's queue at the time its
// coordinator names in Outcome.WakeAfter. The request may have been handled
// for a dependency or a provider event, whose own retry waits longer each time
// and is shared with other objects.
type wakes struct {
	mu    sync.Mutex
	queue workqueue.TypedRateLimitingInterface[ProjectRequest]
}

// start is a controller source that only keeps the controller's queue.
func (w *wakes) start(_ context.Context, queue workqueue.TypedRateLimitingInterface[ProjectRequest]) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = queue
	return nil
}

// after wakes the request once. Of several times the queue keeps the earliest,
// and the pass it starts names the next one. A request handled before the
// controller started needs no wake: its first Add event is still to come.
func (w *wakes) after(request ProjectRequest, wait time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.queue != nil {
		w.queue.AddAfter(request, wait)
	}
}
