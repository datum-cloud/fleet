package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

var (
	_ site.WindowCloser = HTTPSInstall{}
	_ site.WindowCloser = HTTPSBurnIn{}
	_ site.WindowCloser = HTTPSWipe{}
	_ site.WindowCloser = HTTPSDeviceWipe{}
)

const noBootEndpoint = "this site has no HTTPS boot settings, so a window at the boot endpoint could not be looked for"

// unclosedCollection holds the windows this process was to close and could
// not show closed, by their operation, until a wipe of the Device closes them.
const unclosedCollection = "unclosed-window"

type unclosedWindow struct {
	Operation string `json:"operation"`
	Fence     int64  `json:"fence"`
}

func (k HTTPSInstall) CloseLeftWindow(ctx context.Context, work *site.Work) string {
	if k.Endpoint == nil {
		return noBootEndpoint
	}
	return k.closeLeftWindow(ctx, work, k.recoverLookup())
}

// untilShutdown is ctx for a close that only a site shutdown may cut short:
// the next process then makes it. Nothing repeats a close that a newer
// operation or the recovery's own time limit cut short, and the window would
// keep that operation's own window out.
func untilShutdown(ctx context.Context, work *site.Work) (context.Context, context.CancelFunc) {
	closing, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || superseded(work) {
			select {
			case <-work.Leaving():
			case <-closing.Done():
			}
		}
		cancel()
	})
	return closing, func() { stop(); cancel() }
}

// recordUnclosed keeps the window for closeUnclosed. A newer operation may
// hold the Device by now, and it is the one that needs the record.
func recordUnclosed(work *site.Work) error {
	fence, err := work.Store().Current(work.Device)
	if err != nil {
		return err
	}
	return work.Store().PutRecord(work.Device, max(fence, work.Fence), unclosedCollection, work.Key(), unclosedWindow{Operation: work.Key(), Fence: work.Fence})
}

func (k HTTPSInstall) closeLeftWindow(ctx context.Context, work *site.Work, within time.Duration) string {
	const unread = ". The server's power and boot override were not read"
	noun := k.as().noun
	ctx, cancel := untilShutdown(ctx, work)
	defer cancel()
	found, err := k.closeLeft(ctx, work.Key(), work.Fence, within)
	switch {
	case err != nil:
		_ = recordUnclosed(work)
		return "the " + noun + " window at the boot endpoint could not be shown closed, so it may stay open until it expires" + unread
	case found:
		return "the " + noun + " window at the boot endpoint was closed" + unread
	}
	return "the boot endpoint shows this site no window of this " + noun + unread
}

// closeUnread is closeLeftWindow for a caller that already asked the endpoint
// for the window for as long as it may: it looks once more, briefly, and sends
// the close as closeLeft does.
func (k HTTPSInstall) closeUnread(ctx context.Context, work *site.Work) string {
	return k.closeLeftWindow(ctx, work, min(proofReadWithin, k.recoverLookup()))
}

// closeLeft closes the window the operation left at the boot endpoint under
// its own key and fence, and reports whether there was one. It sends the
// server nothing.
//
// When the window could not be shown closed, or the endpoint shows none, it
// sends a close all the same, so what the window booted does not go on because
// its status could not be read. That close proves nothing, and the caller
// still gets the error. It names only the operation, since the owner and the
// fence were not read: the endpoint refuses it for a window that closes only
// for its owner, as a customer install's does, and a window of another fence
// is left alone only when the endpoint shows it. Looking is limited to within, and that last close to wipeUndoTimeout.
func (k HTTPSInstall) closeLeft(ctx context.Context, operation string, fence int64, within time.Duration) (bool, error) {
	looking, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	found, err := k.closeShown(looking, operation, fence, within)
	if (err != nil || !found) && !errors.Is(err, httpsboot.ErrWindowConflict) {
		closing, cancel := context.WithTimeout(ctx, wipeUndoTimeout)
		defer cancel()
		_ = k.endpoint().CloseWindow(closing, httpsboot.WindowKey(operation))
	}
	return found, err
}

// closeShown closes the window once the endpoint shows it. It asks an endpoint
// that does not answer again until within has passed.
func (k HTTPSInstall) closeShown(ctx context.Context, operation string, fence int64, within time.Duration) (bool, error) {
	key, until := httpsboot.WindowKey(operation), time.Now().Add(within)
	for {
		status, found, err := k.Endpoint.Window(ctx, key)
		switch {
		case err == nil && !found:
			return false, nil
		case err == nil && (status.Operation != operation || status.Fence != fence):
			return true, httpsboot.ErrWindowConflict
		case err == nil:
			// Closing a closed window again finishes a close the endpoint
			// answered with an error.
			err = k.Endpoint.CloseOwnedWindow(ctx, key, httpsboot.DiskBootConfirmation{Operation: operation, Fence: fence, BootSecretSHA256: status.BootSecretSHA256})
		}
		if err == nil || !time.Now().Before(until) {
			return true, err
		}
		if sleepErr := sleep(ctx, k.poll()); sleepErr != nil {
			return true, errors.Join(err, sleepErr)
		}
	}
}

// closeUnclosed closes the windows of the Device's earlier operations that
// this process could not show closed. A wipe calls it before it sends
// anything, since such a window means an earlier installer may still run and
// the endpoint would refuse the wipe's own.
func (k HTTPSInstall) closeUnclosed(ctx context.Context, work *site.Work) error {
	records, err := work.Store().Records(unclosedCollection)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Device != work.Device {
			continue
		}
		var left unclosedWindow
		if err := json.Unmarshal(record.Data, &left); err != nil {
			return err
		}
		if _, err := k.closeLeft(ctx, left.Operation, left.Fence, k.recoverLookup()); err != nil {
			return &site.Cause{Message: "the boot endpoint's window of an earlier operation on this server could not be shown closed, so an earlier installer may still run; nothing was sent", Err: err}
		}
		if err := work.Store().DeleteRecord(work.Device, unclosedCollection, record.Name); err != nil {
			return err
		}
	}
	return nil
}
