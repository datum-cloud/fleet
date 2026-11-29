// Package burnin times a commissioning's burn-in the same way at every site
// that boots its burn-in image from the network.
//
// Burn-in starts when the boot server finished delivering the image, not when
// the server or guest started, so firmware start and the network boot do not
// count. It ends at the last time a worker saw the console without the
// image's receipt, which is never after the image reported. A worker stores
// that time at least every PersistEvery while burn-in runs, and exactly when
// it sees the receipt appear, so a worker restart can shorten the measured
// burn-in but never lengthen it.
package burnin

import (
	"errors"
	"os"
	"strings"
	"time"

	"go.datum.net/fleet/internal/site"
)

// Records holds, for each operation, the last time a worker saw no burn-in
// receipt on the console, on the store's clock.
const Records = "burnin-receipt"

// PersistEvery is how often a worker stores the time it last saw no receipt
// while burn-in runs. A worker restarted after the receipt appeared uses the
// stored time, at most this much earlier than the truth plus the restart's
// gap.
const PersistEvery = 30 * time.Second

// The two reasons a burn-in that reported a pass still fails as too short.
// Both are Failed verdicts; the second tells staff a re-run may pass.
const (
	// TooShort: a worker watched the receipt appear, so the measured length
	// is exact, and it is shorter than the plan's duration.
	TooShort = "the burn-in image reported before the plan's duration"
	// Restarted: no worker watched the receipt appear, because a worker
	// restart fell inside the burn-in, so the measured length is only a lower
	// bound and that bound is shorter than the plan's duration.
	Restarted = "burn-in could not be proven long enough across a worker restart"
)

// Record is an operation's stored sighting.
type Record struct {
	// AbsentAt is the last time a worker saw no receipt.
	AbsentAt time.Time `json:"absentAt"`
	// Exact is set by the worker that saw the receipt appear: AbsentAt is
	// then its last sighting before the receipt, not a periodic one.
	Exact bool `json:"exact,omitempty"`
}

// Absence tracks one worker's sightings of the burn-in console. Its zero
// value is ready to use.
type Absence struct {
	last, stored time.Time
	seen         bool
}

// Observe records one read of the console: at is the store's time taken
// before the read, and receipts the number of burn-in receipts for the
// operation found on it. Taking the time first keeps a sighting of none from
// postdating a receipt written during the read.
func (a *Absence) Observe(work *site.Work, at time.Time, receipts int) error {
	store := work.Store()
	switch {
	case a.seen:
		return nil
	case receipts == 0:
		a.last = at
		if a.stored.IsZero() || a.last.Sub(a.stored) >= PersistEvery {
			a.stored = a.last
			return store.PutRecord(work.Device, work.Fence, Records, work.Key(), Record{AbsentAt: a.last})
		}
		return nil
	}
	a.seen = true
	if a.last.IsZero() {
		// This worker never saw the console without the receipt: keep what
		// an earlier worker stored.
		return nil
	}
	return store.PutRecord(work.Device, work.Fence, Records, work.Key(), Record{AbsentAt: a.last, Exact: true})
}

// Measurement is a burn-in's measured start and end, and why it is too
// short, if it is.
type Measurement struct {
	StartedAt, CompletedAt time.Time
	// Short is TooShort or Restarted when the burn-in is shorter than the
	// plan's duration, and empty otherwise.
	Short string
}

// Measure times the operation's burn-in from the boot server's delivery log
// at deliveryLog and the stored sighting. With no sighting stored, nothing
// shows the burn-in ran at all, and it measures zero.
func Measure(work *site.Work, deliveryLog string, duration time.Duration) (Measurement, error) {
	started, ok := DeliveredAt(deliveryLog)
	if !ok {
		return Measurement{}, errors.New("the boot log does not record when burn-in began")
	}
	var record Record
	if _, err := work.Store().GetRecord(work.Device, Records, work.Key(), &record); err != nil {
		return Measurement{}, err
	}
	m := Measurement{StartedAt: started, CompletedAt: record.AbsentAt}
	if m.CompletedAt.Before(started) {
		m.CompletedAt = started
	}
	if m.CompletedAt.Sub(started) < duration {
		m.Short = Restarted
		if record.Exact {
			m.Short = TooShort
		}
	}
	return m, nil
}

// DeliveredAt is when the boot server finished delivering the operation's
// last boot file, rounded up to the next second because the log records
// whole seconds. The boot server and the worker share the site's clock.
func DeliveredAt(deliveryLog string) (time.Time, bool) {
	data, _ := os.ReadFile(deliveryLog)
	var last time.Time
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[1] != "write-complete" {
			continue
		}
		at, err := time.Parse(time.RFC3339, fields[0])
		if err != nil {
			return time.Time{}, false
		}
		if at.After(last) {
			last = at
		}
	}
	if last.IsZero() {
		return time.Time{}, false
	}
	return last.Add(time.Second), true
}
