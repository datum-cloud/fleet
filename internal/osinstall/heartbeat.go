package osinstall

import (
	"context"
	"net/http"
	"sync"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// heartbeatRetry is one post of the heartbeat: a single try, since the next
// one follows within a minute.
var heartbeatRetry = retryPolicy{attempts: 1, pause: func(int) time.Duration { return 0 }, perAttempt: 15 * time.Second, total: 15 * time.Second}

// heartbeat posts started again every StartedEvery while the install runs,
// so the boot endpoint records the time of the installer's last post and
// the site can tell a working install from one that stopped. Once the image
// is written, each beat posts started with the boot-data code. A post that fails is logged and the next beat tries again; the
// heartbeat never fails the install.
type heartbeat struct {
	mu       sync.Mutex
	booting  bool
	cancel   context.CancelFunc
	finished chan struct{}
}

func (in *Installer) startHeartbeat(ctx context.Context, client *http.Client, statusURL string) *heartbeat {
	every := in.StartedEvery
	if every <= 0 {
		every = httpsboot.InstallerStartedEvery
	}
	ctx, cancel := context.WithCancel(ctx)
	beat := &heartbeat{cancel: cancel, finished: make(chan struct{})}
	go func() {
		defer close(beat.finished)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			status := httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}
			if beat.bootingData() {
				status.Code = httpsboot.InstallerCodeBootData
			}
			if err := in.postStatus(ctx, client, statusURL, status, heartbeatRetry); err != nil && ctx.Err() == nil {
				in.logf("post heartbeat: %v", err)
			}
		}
	}()
	return beat
}

func (b *heartbeat) bootingData() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.booting
}

// bootData marks the first-boot data begun, for the next beat to post.
func (b *heartbeat) bootData() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.booting = true
}

// stop ends the heartbeat and waits for a post in flight.
func (b *heartbeat) stop() {
	if b == nil {
		return
	}
	b.cancel()
	<-b.finished
}
