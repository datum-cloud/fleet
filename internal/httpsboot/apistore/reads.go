package apistore

import (
	"context"
	"sync"
	"time"
)

// readTimeout bounds one direct read of the API server.
const readTimeout = 10 * time.Second

// reads makes the direct reads of the API server that confirm what the
// cache cannot answer. Callers that ask for the same key while a read is
// running share it, and a read that succeeded answers every caller for
// reuse after it. So a burst of lookups the cache misses makes one request,
// and lookups of keys that do not exist make at most one request per reuse,
// however many arrive. A read that failed is not reused: its callers are
// told the store could not answer, and the next caller reads again.
type reads[K comparable, V any] struct {
	reuse time.Duration

	mu    sync.Mutex
	calls map[K]*read[V]
}

type read[V any] struct {
	done  chan struct{}
	value V
	err   error
	at    time.Time
}

func newReads[K comparable, V any](reuse time.Duration) *reads[K, V] {
	return &reads[K, V]{reuse: reuse, calls: map[K]*read[V]{}}
}

// usable reports whether a caller arriving now may take the read's answer.
func (r *reads[K, V]) usable(call *read[V]) bool {
	select {
	case <-call.done:
		return call.err == nil && time.Since(call.at) < r.reuse
	default:
		return true
	}
}

// do returns load's answer for key. load runs apart from the caller that
// started it, so that caller giving up does not fail the others.
func (r *reads[K, V]) do(ctx context.Context, key K, load func(context.Context) (V, error)) (V, error) {
	r.mu.Lock()
	call := r.calls[key]
	if call == nil || !r.usable(call) {
		for other, old := range r.calls {
			if !r.usable(old) {
				delete(r.calls, other)
			}
		}
		call = &read[V]{done: make(chan struct{})}
		r.calls[key] = call
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
			defer cancel()
			call.value, call.err = load(ctx)
			call.at = time.Now()
			close(call.done)
		}()
	}
	r.mu.Unlock()
	select {
	case <-call.done:
		return call.value, call.err
	case <-ctx.Done():
		var none V
		return none, ctx.Err()
	}
}

// forget stops the last read of key from answering later callers: this
// process has changed what it read.
func (r *reads[K, V]) forget(key K) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.calls, key)
}
