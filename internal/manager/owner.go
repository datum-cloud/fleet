package manager

import (
	"context"
	"sync"
	"time"
)

// LifecycleOwner serializes coordinator and projector work for one exact
// ProjectRequest across the direct and dependency-route controllers. The
// coordinator always runs first.
type LifecycleOwner struct {
	coordinator Handler
	projector   Handler
	// wake serves Outcome.WakeAfter. Nil serves none.
	wake func(ProjectRequest, time.Duration)

	mu    sync.Mutex
	locks map[ProjectRequest]*requestLock
}

type requestLock struct {
	gate chan struct{}
	refs int
}

func NewLifecycleOwner(coordinator, projector Handler) *LifecycleOwner {
	return &LifecycleOwner{coordinator: coordinator, projector: projector, locks: map[ProjectRequest]*requestLock{}}
}

func (o *LifecycleOwner) ReconcileEvent(ctx context.Context, request ProjectRequest) Outcome {
	if o == nil || o.coordinator == nil || o.projector == nil || !request.Valid() {
		return Outcome{RetryError: ErrEventWiringUnavailable}
	}
	lock, acquired := o.acquire(ctx, request)
	if !acquired {
		return Outcome{RetryError: ctx.Err()}
	}
	defer o.release(request, lock)

	coordinator := o.coordinator.ReconcileEvent(ctx, request)
	if coordinator.WakeAfter > 0 && o.wake != nil {
		o.wake(request, coordinator.WakeAfter)
	}
	if coordinator.RetryError != nil {
		return coordinator
	}
	projector := o.projector.ReconcileEvent(ctx, request)
	if projector.WakeAfter > 0 && o.wake != nil {
		o.wake(request, projector.WakeAfter)
	}
	return projector
}

func (o *LifecycleOwner) acquire(ctx context.Context, request ProjectRequest) (*requestLock, bool) {
	o.mu.Lock()
	lock := o.locks[request]
	if lock == nil {
		lock = &requestLock{gate: make(chan struct{}, 1)}
		lock.gate <- struct{}{}
		o.locks[request] = lock
	}
	lock.refs++
	o.mu.Unlock()
	select {
	case <-lock.gate:
		return lock, true
	case <-ctx.Done():
		o.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(o.locks, request)
		}
		o.mu.Unlock()
		return nil, false
	}
}

func (o *LifecycleOwner) release(request ProjectRequest, lock *requestLock) {
	lock.gate <- struct{}{}
	o.mu.Lock()
	lock.refs--
	if lock.refs == 0 {
		delete(o.locks, request)
	}
	o.mu.Unlock()
}
