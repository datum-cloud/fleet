package httpsboot

import (
	"context"
	"errors"
	"time"
)

const (
	// RefusalDraining is the RefusalHeader of the HTTP 503 a draining
	// endpoint answers a new window with.
	RefusalDraining = "draining"
	// DefaultDrainTimeout is how long a stopping endpoint waits for its live
	// windows: the 60 minute report window is the longest one can last, and
	// half of it covers an install that is already under way.
	DefaultDrainTimeout = 30 * time.Minute
	// DefaultDrainSettle is how long a stopping endpoint keeps answering
	// after its last window ended, so the worker that closed the window can
	// still read it.
	DefaultDrainSettle = 30 * time.Second
)

// ErrDraining is HTTP 503 with RefusalDraining: the endpoint is stopping and
// opens no new window. It opened nothing, so the caller has sent nothing and
// may ask again once the endpoint is back.
var ErrDraining = errors.New("httpsboot: the endpoint is stopping and opens no new window")

// StartDrain makes the endpoint refuse every new window from now on. Windows
// already open are served as before, an identical repeat of their open
// included.
func (s *Server) StartDrain() {
	if s.installs == nil {
		return
	}
	s.installs.mu.Lock()
	s.installs.draining = true
	s.installs.mu.Unlock()
}

// LiveWindows is how many windows still hold a slot. It is zero when the
// store cannot say; Drain does not read that as drained.
func (s *Server) LiveWindows() int {
	if s.installs == nil {
		return 0
	}
	live, _, _ := s.installs.idle(context.Background(), s.now())
	return live
}

// Drain starts the drain and returns once no window is live and the last one
// ended at least settle ago, or when ctx ends. It returns the number of
// windows still live, which is zero unless ctx ended first. It looks again
// every interval, because a window also ends by its report expiry.
func (s *Server) Drain(ctx context.Context, interval, settle time.Duration) int {
	s.StartDrain()
	if s.installs == nil {
		return 0
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		live, done := s.drained(settle)
		if done {
			return 0
		}
		select {
		case <-ctx.Done():
			return live
		case <-ticker.C:
		}
	}
}

// drained reports the live windows, and whether none is live and the last
// one ended at least settle ago. A store that cannot say is not drained.
func (s *Server) drained(settle time.Duration) (int, bool) {
	now := s.now()
	live, ended, err := s.installs.idle(context.Background(), now)
	return live, err == nil && live == 0 && now.Sub(ended) >= settle
}

// idle counts the live windows and returns when the last ended one ended:
// the zero time when none is kept.
func (i *installs) idle(ctx context.Context, now time.Time) (int, time.Time, error) {
	windows, err := i.store.List(ctx, WindowSelector{})
	if err != nil {
		return 0, time.Time{}, err
	}
	live := 0
	var ended time.Time
	for _, w := range windows {
		if w.Live(now) {
			live++
			continue
		}
		at := w.ReportExpires
		if w.Closed && w.ClosedAt.Before(at) {
			at = w.ClosedAt
		}
		if at.After(ended) {
			ended = at
		}
	}
	return live, ended, nil
}
