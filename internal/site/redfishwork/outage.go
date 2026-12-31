package redfishwork

import (
	"errors"
	"net/http"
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
// err: it succeeded, or the BMC did not answer, or answered 5xx, and no more
// than within has passed since the first of the reads in a row that failed.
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

// refusedForGood reports an error after which these waits do not read again: a
// BMC that presents another key than its pin, refuses the login, reports
// another system, or does not implement the read. The waits that follow an
// installer or an image read on after a refused login, since the server works
// on meanwhile, and end by their own windows.
func refusedForGood(err error) bool {
	return errors.Is(err, redfish.ErrPinMismatch) || errors.Is(err, redfish.ErrUnauthorized) || errors.Is(err, redfish.ErrIdentity) ||
		errors.Is(err, redfish.Status{Code: http.StatusNotImplemented})
}

// settling follows restored boot settings until they have read back as
// restored for a whole window, the last two reads with no gap between them. A
// gap in the reads starts the window again, once, and no read that fails past
// limit is made again.
type settling struct {
	outage     *readOutage
	window     time.Duration
	end, limit time.Time
	// reads counts the reads in a row that succeeded.
	reads          int
	gap, restarted bool
}

func (o *readOutage) settling(window time.Duration) *settling {
	end := o.now().Add(window)
	return &settling{outage: o, window: window, end: end, limit: end.Add(window + o.within)}
}

// read counts a read that ended with err, and reports whether the wait may go
// on after it.
func (s *settling) read(err error) bool {
	if !s.outage.passing(err) {
		return false
	}
	if err != nil {
		s.gap, s.reads = true, 0
		return s.outage.now().Before(s.limit)
	}
	if s.gap && !s.restarted {
		s.restarted, s.end = true, s.outage.now().Add(s.window)
	}
	s.reads++
	return true
}

// settled reports whether the window passed and the last two reads succeeded.
func (s *settling) settled() bool { return s.reads >= 2 && !s.outage.now().Before(s.end) }
