package redfishwork

import (
	"errors"
	"time"

	"go.datum.net/fleet/internal/redfish"
)

// readOutage bounds how long a BMC may fail the reads that watch a step
// already sent. The reads are made again; the step's command never is.
type readOutage struct {
	now    func() time.Time
	within time.Duration
	since  time.Time
}

func (c Config) readOutage() *readOutage {
	_, _, within, _ := c.durations()
	return &readOutage{now: c.now, within: within}
}

// passing reports whether the watch may go on after a read that ended with
// err: it succeeded, or the BMC did not answer, or answered 5xx, for no longer
// than within since the last read that succeeded.
func (o *readOutage) passing(err error) bool {
	if err == nil {
		o.since = time.Time{}
		return true
	}
	if refusedForGood(err) || !redfish.Unrenderable(err) {
		return false
	}
	if o.since.IsZero() {
		o.since = o.now()
	}
	return o.now().Sub(o.since) <= o.within
}

// refusedForGood reports an error that another read does not clear: a BMC
// that presents another key than its pin, refuses the login, which repeating
// can lock the account, or reports another system.
func refusedForGood(err error) bool {
	return errors.Is(err, redfish.ErrPinMismatch) || errors.Is(err, redfish.ErrUnauthorized) || errors.Is(err, redfish.ErrIdentity)
}
