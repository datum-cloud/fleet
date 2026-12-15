package manager

import (
	"time"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// A handler asks for one look at its object at a known instant, such as
// when a read it relies on stops being current, by setting the Outcome's
// RequeueAfter. That is a deadline, not a poll: nothing else wakes the
// object then, and it is asked for once per reconcile. This file is the one
// place the delay is merged and reaches a reconcile result.

// soonest keeps the shorter of two requeue delays, where zero means none.
func soonest(a, b time.Duration) time.Duration {
	if a <= 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// requeued returns the outcome with the shorter of its delay and after.
func (o Outcome) requeued(after time.Duration) Outcome {
	o.RequeueAfter = soonest(o.RequeueAfter, after)
	return o
}

// requeueResult returns the result with the delay a handler asked for.
func requeueResult(result reconcile.Result, after time.Duration) reconcile.Result {
	result.RequeueAfter = after
	return result
}
