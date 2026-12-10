package apistore

import (
	"context"
	"errors"
	"sync"
	"time"

	"k8s.io/client-go/util/flowcontrol"
)

// readTimeout bounds one direct read of the API server.
const readTimeout = 10 * time.Second

// reads makes the direct reads of one Secret that answer for a window whose
// Secret the cache does not hold. Callers that ask for the same key while a read is
// running share it, and a read that succeeded answers every caller for
// reuse after it. A Secret only ever loses values, and a Secret that is not
// there is answered as unsettled, never as a window that is gone, so a read
// that is reused can hand out a value that was dropped since and nothing
// worse. A read that failed is not reused: its callers are told the store
// could not answer, and the next caller reads again.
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

// errLimited means the store has read the API server as often as it may for
// now. It says nothing about the window.
var errLimited = errors.New("apistore: too many reads of the API server, so the window was not read")

// fresh makes the reads of every window that an answer of "no" rests on: no
// such window, or a window whose state does not allow what was asked. Such
// an answer must come from a read that started after the caller arrived,
// because anything older may predate another process's write.
//
// One read runs at a time. A caller may take the answer of a read that
// started after it arrived, and of no other: one that arrives while a read
// is running waits for the read after it, which every caller waiting then
// shares. So a burst of lookups makes two requests, not one each.
//
// Two budgets bound how often a read may start, so lookups cannot load the
// API server. A caller says whether its lookup matches a window this process
// already holds. A read that such a caller waits for draws on limiter. A
// read that only other callers wait for draws on probes, which is smaller:
// those lookups name a key, a secret or a MAC this process has never seen,
// which is what a caller guessing at the boot port sends. So guessing can
// use up probes and nothing else, and the refusals of an install in flight,
// which always concern a window this process holds, keep their own budget.
// A read that may not start fails with errLimited, as does every caller
// waiting for it.
type fresh struct {
	// load reads every window and keeps what it finds.
	load            func(context.Context) error
	limiter, probes flowcontrol.RateLimiter

	mu sync.Mutex
	// read is when the newest read that succeeded started.
	read time.Time
	// running is the read in flight, and waiting the one that starts when it
	// ends.
	running, waiting *listing
}

type listing struct {
	started time.Time
	done    chan struct{}
	err     error
	// held says that some caller waiting for the read asked about a window
	// this process holds.
	held bool
}

// since returns once what load keeps comes from a read that started after
// arrived, and fails when no such read could be made. held says whether the
// caller's lookup matches a window this process holds.
func (f *fresh) since(ctx context.Context, arrived time.Time, held bool) error {
	f.mu.Lock()
	if f.read.After(arrived) {
		f.mu.Unlock()
		return nil
	}
	var call *listing
	switch {
	case f.running == nil:
		call = &listing{done: make(chan struct{}), held: held}
		f.start(call)
	case f.running.started.After(arrived):
		call = f.running
	default:
		if f.waiting == nil {
			f.waiting = &listing{done: make(chan struct{})}
		}
		f.waiting.held = f.waiting.held || held
		call = f.waiting
	}
	f.mu.Unlock()
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// start runs call, or fails it when the limiter refuses. The read runs apart
// from the caller that started it, so that caller giving up does not fail
// the others. The caller holds mu.
func (f *fresh) start(call *listing) {
	limiter := f.probes
	if call.held {
		limiter = f.limiter
	}
	if !limiter.TryAccept() {
		call.err = errLimited
		close(call.done)
		return
	}
	call.started = time.Now()
	f.running = call
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		err := f.load(ctx)
		cancel()
		f.mu.Lock()
		call.err = err
		if err == nil && call.started.After(f.read) {
			f.read = call.started
		}
		f.running = nil
		if next := f.waiting; next != nil {
			f.waiting = nil
			f.start(next)
		}
		f.mu.Unlock()
		close(call.done)
	}()
}
